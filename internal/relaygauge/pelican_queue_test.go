package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func setPelicanTestRoutes(t *testing.T, entry *store, targets ...detectionTarget) {
	t.Helper()
	channels := make(map[string][]int64)
	for _, target := range targets {
		channels[target.Model] = append(channels[target.Model], target.GroupID)
	}
	if err := entry.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if _, err := lockCodexModelRoutes(ctx, tx); err != nil {
			return err
		}
		return writeCodexRouteChannels(ctx, tx, channels)
	}); err != nil {
		t.Fatal(err)
	}
}

func holdPelicanGroup(t *testing.T, entry *store, relay bool) (detectionTarget, func(), *atomic.Int32) {
	t.Helper()
	started, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	var calls atomic.Int32
	generate := func(response http.ResponseWriter, request *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-request.Context().Done():
				return
			}
		}
		writeGenerationStream(response, "<html><svg>pelican</svg></html>")
	}
	var target detectionTarget
	if relay {
		mockRecoveryGeneration(t, generate)
		target = recoveryRelay(t, entry, "https://queue.fixture.example", "queue", "gpt-5", "gpt-5-mini", "gpt-5-nano", "gpt-4o")
	} else {
		target = pelicanTestTarget(t, entry, generate)
	}
	t.Cleanup(resume)
	blocker := target
	blocker.Model = "gpt-4o"
	if _, err := entry.startDetectionRun(blocker); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("manual blocker did not start")
	}
	return target, resume, &calls
}

func planQueueRecovery(t *testing.T, database *sql.DB, entry *store, target detectionTarget, due time.Time) {
	t.Helper()
	work := saveCodexRouteTestWork(t, database, target.GroupID, target.Model, "2026-01-01T00:00:00Z")
	setPelicanTestClock(t, due.Add(-30*time.Minute), entry)
	if err := entry.saveDetectionJudgment(work, "fail"); err != nil {
		t.Fatal(err)
	}
	setPelicanTestClock(t, due, entry)
}

func blockPelicanExit(t *testing.T, database *sql.DB, entry *store, target detectionTarget) func() {
	t.Helper()
	if _, err := database.Exec(`INSERT INTO station_egress_settings
		(node_id,station_id,mode,blocked,config_version,sequence_no,fingerprint,snapshot,due_at)
		VALUES (?,?,'auto',1,1,0,'','{}',0)`, entry.nodeID, target.StationID); err != nil {
		t.Fatal(err)
	}
	return func() {
		if _, err := database.Exec(`DELETE FROM station_egress_settings WHERE node_id=? AND station_id=?`, entry.nodeID, target.StationID); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPelicanQueueLocalExitMySQL(t *testing.T) {
	var calls atomic.Int32
	mockRecoveryGeneration(t, func(response http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		writeGenerationStream(response, "<html><svg>pelican</svg></html>")
	})
	first, second, database := testNodePair(t)
	blocked := recoveryRelay(t, first, "https://blocked.fixture.example", "blocked", "gpt-5")
	healthy := recoveryRelay(t, first, "https://healthy.fixture.example", "healthy", "gpt-5-mini")
	setPelicanTestRoutes(t, first, blocked, healthy)
	setCountThreshold(t, first, 1)
	resume := blockPelicanExit(t, database, first, blocked)
	blockPelicanExit(t, database, second, blocked)
	for _, target := range []detectionTarget{blocked, healthy} {
		if err := second.pelicanChannelSelected(target); err != nil {
			t.Fatal(err)
		}
	}
	if err := second.drainAutoPelican(); err != nil {
		t.Fatal(err)
	}
	state, err := first.state()
	if err != nil {
		t.Fatal(err)
	}
	view := state.(benchmarkState)
	if len(view.Runs) != 1 || view.Runs[0].Model != healthy.Model || len(view.PelicanDemands) != 1 || view.PelicanDemands[0].Model != blocked.Model {
		t.Fatal("only the locally blocked demand should still be waiting")
	}
	resume()
	if err := first.drainAutoPelican(); err != nil {
		t.Fatal(err)
	}
	waitPelicanWorks(t, first, 2, "success")
	if calls.Load() != 2 {
		t.Fatalf("expected a single takeover, got %d total attempts", calls.Load())
	}
}

func TestPelicanQueueRecheckOnTakeoverMySQL(t *testing.T) {
	t.Run("prepared", func(t *testing.T) {
		t.Setenv("RELAYGAUGE_TEST_INTERPOLATE", "0")
		testPelicanQueueRecheckOnTakeover(t)
	})
	t.Run("interpolated", func(t *testing.T) {
		t.Setenv("RELAYGAUGE_TEST_INTERPOLATE", "1")
		testPelicanQueueRecheckOnTakeover(t)
	})
}

func testPelicanQueueRecheckOnTakeover(t *testing.T) {
	t.Helper()
	first, second, database := testNodePair(t)
	removed, resume, calls := holdPelicanGroup(t, second, true)
	changed, merged := removed, removed
	changed.Model, merged.Model = "gpt-5-mini", "gpt-5-nano"
	setPelicanTestRoutes(t, first, removed, changed, merged)
	setCountThreshold(t, first, 1)
	if code := pelicanBusinessRequest(first, removed, true, func() int { return 200 }); code != 200 {
		t.Fatalf("business response %d", code)
	}
	for _, target := range []detectionTarget{changed, merged} {
		if err := first.recordCodexRequest(countBusinessRecord(target.Model, target)); err != nil {
			t.Fatal(err)
		}
	}
	planQueueRecovery(t, database, first, merged, time.Now())
	if err := first.processAutoPelican(); err != nil {
		t.Fatal(err)
	}
	state, err := second.state()
	if err != nil || len(state.(benchmarkState).PelicanDemands) != 3 {
		t.Fatalf("expected three queued demands: %v", err)
	}
	first.close()
	if err := second.deleteResponsesRoute(removed.Model); err != nil {
		t.Fatal(err)
	}
	setCountThreshold(t, second, 2)
	second.close()
	resume()
	restarted := secondRelayTestStore(t, database)
	work := waitPelicanWorks(t, restarted, 3, "success")
	if calls.Load() != 2 || work.Model != merged.Model || !slices.Equal(work.PelicanReasons, []string{"recovery"}) {
		t.Fatalf("expected only valid recovery, got %s %v after %d calls", work.Model, work.PelicanReasons, calls.Load())
	}
}

func TestPelicanQueueMixedRecoverySwitchMySQL(t *testing.T) {
	first, second, database := testNodePair(t)
	target, resume, calls := holdPelicanGroup(t, second, true)
	setPelicanTestRoutes(t, first, target)
	setCountThreshold(t, first, 1)
	if err := first.recordCodexRequest(countBusinessRecord("mixed", target)); err != nil {
		t.Fatal(err)
	}
	planQueueRecovery(t, database, first, target, time.Now())
	if err := first.processAutoPelican(); err != nil {
		t.Fatal(err)
	}
	state, err := second.state()
	if err != nil || len(state.(benchmarkState).PelicanDemands) != 1 || len(state.(benchmarkState).PelicanDemands[0].Reasons) != 2 {
		t.Fatalf("expected one mixed demand: %v", err)
	}
	autoSettingsAPI(t, second, `,"auto_pelican_recovery_enabled":false`)
	resume()
	work := waitPelicanWorks(t, first, 3, "success")
	if calls.Load() != 2 || !slices.Equal(work.PelicanReasons, []string{"count"}) {
		t.Fatalf("expected one count task after disabling recovery, got %v", work.PelicanReasons)
	}
}

func TestPelicanQueueIdleMySQL(t *testing.T) {
	first, second, database := testNodePair(t)
	start := time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC)
	setPelicanTestClock(t, start, first, second)
	idle, resume, calls := holdPelicanGroup(t, second, true)
	active, recovery := idle, idle
	active.Model, recovery.Model = "gpt-5-mini", "gpt-5-nano"
	setPelicanTestRoutes(t, first, idle, active, recovery)
	setCountThreshold(t, first, 1)
	for _, target := range []detectionTarget{idle, active, recovery} {
		if err := first.recordCodexRequest(countBusinessRecord(target.Model, target)); err != nil {
			t.Fatal(err)
		}
	}
	setPelicanTestClock(t, start.Add(29*time.Minute), first, second)
	planQueueRecovery(t, database, first, recovery, start.Add(29*time.Minute))
	if err := first.processAutoPelican(); err != nil {
		t.Fatal(err)
	}
	if code := pelicanBusinessRequest(second, active, true, func() int { return 400 }); code != 400 {
		t.Fatalf("business response %d", code)
	}
	check := func(elapsed time.Duration, want int) []pelicanDemand {
		t.Helper()
		now := start.Add(elapsed)
		setPelicanTestClock(t, now, first, second)
		if err := first.processAutoPelican(); err != nil {
			t.Fatal(err)
		}
		state, err := second.state()
		if err != nil {
			t.Fatal(err)
		}
		demands := state.(benchmarkState).PelicanDemands
		if calls.Load() != 1 || len(demands) != want {
			t.Fatalf("at %s got %d demands and %d calls, want %d waiting", elapsed, len(demands), calls.Load(), want)
		}
		return demands
	}
	check(30*time.Minute, 3)
	remaining := check(30*time.Minute+time.Second, 2)
	if remaining[0].Model != active.Model || remaining[1].Model != recovery.Model || !slices.Equal(remaining[1].Reasons, []string{"recovery"}) {
		t.Fatal("only new usage and recovery should survive idle cleanup")
	}
	resume()
	waitPelicanWorks(t, first, 4, "success")
	setCountThreshold(t, first, 2)
	if err := second.recordCodexRequest(countBusinessRecord("after-idle", idle)); err != nil {
		t.Fatal(err)
	}
	work := waitPelicanWorks(t, first, 5, "success")
	if work.Model != idle.Model || !slices.Equal(work.PelicanReasons, []string{"count"}) {
		t.Fatal("idle cleanup must preserve progress until next use")
	}
}

func TestPelicanQueueInvalidGroupMySQL(t *testing.T) {
	for _, scenario := range []string{"disabled", "unavailable", "unsupported-model"} {
		t.Run(scenario, func(t *testing.T) {
			entry, database := openRelayTestStore(t)
			target, resume, calls := holdPelicanGroup(t, entry, false)
			setCountThreshold(t, entry, 1)
			if err := entry.recordCodexRequest(countBusinessRecord("waiting", target)); err != nil {
				t.Fatal(err)
			}
			if scenario == "disabled" {
				if _, err := database.Exec("UPDATE station_groups SET active=0 WHERE id=?", target.GroupID); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := database.Exec(`INSERT INTO relay_group_bindings(group_id,connection_id,remote_id,remote_key_id,stable_id,unavailable)
					VALUES(?,1,'fixture','fixture',1,?)`, target.GroupID, scenario == "unavailable"); err != nil {
					t.Fatal(err)
				}
			}
			resume()
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				state, err := entry.state()
				if err != nil {
					t.Fatal(err)
				}
				view := state.(benchmarkState)
				if len(view.Runs) > 1 || time.Now().After(deadline) {
					t.Fatalf("invalid demand: %d runs, %d pending", len(view.Runs), len(view.PelicanDemands))
				}
				if len(view.PelicanDemands) == 0 {
					break
				}
			}
			if calls.Load() != 1 {
				t.Fatal("invalid group consumed a generation slot")
			}
		})
	}
}

func TestPelicanQueuePriorityMySQL(t *testing.T) {
	first, second, database := testNodePair(t)
	start := time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC)
	clock := func(elapsed time.Duration) { setPelicanTestClock(t, start.Add(elapsed), first, second) }
	clock(0)
	started := make(chan string, 16)
	release := make(chan struct{})
	mockRecoveryGeneration(t, func(response http.ResponseWriter, request *http.Request) {
		var body struct{ Model string }
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		started <- body.Model
		select {
		case <-release:
			writeGenerationStream(response, "<html><svg>pelican</svg></html>")
		case <-request.Context().Done():
		}
	})
	defer close(release)
	station := func(index int, model string) detectionTarget {
		t.Helper()
		name := fmt.Sprintf("queue-%d", index)
		return recoveryRelay(t, first, "https://"+name+".fixture.example", name, model)
	}
	expect := func(model string) {
		t.Helper()
		select {
		case got := <-started:
			if got != model {
				t.Fatalf("started %s, want %s", got, model)
			}
		case <-time.After(6 * time.Second):
			t.Fatalf("did not start %s", model)
		}
	}
	for index := range 4 {
		if _, err := first.startDetectionRun(station(index, "gpt-5")); err != nil {
			t.Fatal(err)
		}
		expect("gpt-5")
	}
	setCountThreshold(t, first, 1)
	models := []string{"gpt-5.1", "gpt-5.2", "gpt-5.3", "gpt-5.4", "gpt-5-mini", "gpt-5-nano", "gpt-5-codex"}
	var targets []detectionTarget
	for index, model := range models {
		targets = append(targets, station(4+index, model))
	}
	setPelicanTestRoutes(t, first, targets...)
	for index, item := range []struct {
		at     time.Duration
		reason string
	}{
		{0, "recovery"}, {10 * time.Minute, "recovery"}, {10 * time.Minute, "count"},
		{10*time.Minute + time.Second, "recovery"}, {10*time.Minute + time.Second, "count"},
		{20 * time.Minute, "first"}, {20 * time.Minute, "first"},
	} {
		clock(item.at)
		var err error
		if item.reason == "count" {
			err = second.recordCodexRequest(countBusinessRecord(models[index], targets[index]))
		} else if item.reason == "recovery" {
			planQueueRecovery(t, database, first, targets[index], start.Add(item.at))
			err = first.processAutoPelican()
		} else {
			err = first.submitPelicanDemand(targets[index], item.reason)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	state, err := first.state()
	if err != nil {
		t.Fatal(err)
	}
	if view := state.(benchmarkState); len(view.Runs) != 7 || len(view.PelicanDemands) != len(models) {
		t.Fatal("waiting demands must not preempt running work")
	}
	if _, err := second.startDetectionRun(station(11, "gpt-4o")); err != nil {
		t.Fatal(err)
	}
	for _, model := range []string{"gpt-4o", models[0], models[2], models[5], models[6], models[1], models[4], models[3]} {
		release <- struct{}{}
		expect(model)
	}
}

func TestPelicanQueueSharedExpiredMySQL(t *testing.T) {
	for _, scenario := range []string{"fingerprint", "manual-success", "manual-failure"} {
		t.Run(scenario, func(t *testing.T) {
			first, second, _ := testNodePair(t)
			start := time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC)
			setPelicanTestClock(t, start, first, second)
			started, release := make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(release) })
			defer resume()
			var calls atomic.Int32
			target := pelicanTestTarget(t, first, func(response http.ResponseWriter, request *http.Request) {
				if calls.Add(1) == 2 && scenario != "fingerprint" {
					close(started)
					<-release
					if scenario == "manual-failure" {
						response.WriteHeader(http.StatusBadGateway)
						return
					}
				}
				writeGenerationStream(response, "<html><svg>pelican</svg></html>")
			})
			setCountThreshold(t, first, 8)
			if _, err := first.startDetectionRun(target); err != nil {
				t.Fatal(err)
			}
			work := waitPelicanWorks(t, second, 1, "success")
			if err := first.saveDetectionJudgment(work.ID, "pass"); err != nil {
				t.Fatal(err)
			}
			setPelicanTestClock(t, start.Add(2*time.Hour), first, second)
			if scenario == "fingerprint" {
				second.fingerprintPackage = testFingerprintPackage()
				second.fingerprintRunner = func(context.Context, fingerprintTask) (fingerprintResult, error) {
					close(started)
					<-release
					return testFingerprintResult(), nil
				}
				if _, err := second.startFingerprintRun(work.ID, "fe5a5aa6-9047-4b22-9c30-c340d5710360"); err != nil {
					t.Fatal(err)
				}
			} else if _, err := second.startDetectionRun(target); err != nil {
				t.Fatal(err)
			}
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("group was not occupied")
			}
			var requests sync.WaitGroup
			for index := range 8 {
				entry := []*store{first, second}[index%2]
				requests.Go(func() {
					if code := pelicanBusinessRequest(entry, target, true, func() int { return 200 }); code != 200 {
						t.Errorf("business response %d", code)
					}
				})
			}
			requests.Wait()
			state, err := first.state()
			if err != nil {
				t.Fatal(err)
			}
			demands := state.(benchmarkState).PelicanDemands
			if len(demands) != 1 || !slices.Equal(demands[0].Reasons, []string{"expired", "count"}) {
				t.Fatal("eight successful requests must reach the threshold in one shared demand")
			}
			resume()
			want := 2
			if scenario == "manual-failure" {
				want++
			}
			latest := waitPelicanWorks(t, first, want, "success")
			if calls.Load() != int32(want) || *latest.Automatic != (scenario != "manual-success") {
				t.Fatalf("unexpected generation after release: %d calls", calls.Load())
			}
		})
	}
}
