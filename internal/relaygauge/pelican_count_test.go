package relaygauge

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/responses"
)

func setCountThreshold(t *testing.T, entry *store, threshold int) {
	t.Helper()
	autoSettingsAPI(t, entry, fmt.Sprintf(`,"auto_pelican_enabled":true,"auto_pelican_mode":"combined","auto_pelican_request_threshold":%d,"auto_pelican_retry_count":0`, threshold))
}

func countBusinessRecord(id string, target detectionTarget) responses.RequestRecord {
	started := time.Now().UTC()
	return responses.RequestRecord{ID: id, StationID: target.StationID, GroupID: target.GroupID, Model: target.Model,
		CodexCLI: true, Status: "success", StartedAt: started, FinishedAt: started.Add(time.Second)}
}

func TestPelicanCountCombinedReasonsMySQL(t *testing.T) {
	first, second, _ := testNodePair(t)
	start := time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC)
	setPelicanTestClock(t, start, first, second)
	var calls atomic.Int32
	target := pelicanTestTarget(t, first, func(response http.ResponseWriter, request *http.Request) {
		if calls.Add(1) == 1 {
			response.WriteHeader(http.StatusBadGateway)
			return
		}
		writeGenerationStream(response, "<html><svg>pelican</svg></html>")
	})
	setCountThreshold(t, first, 1)
	use := func(entry *store, status int) {
		if code := pelicanBusinessRequest(entry, target, true, func() int { return status }); code != status {
			t.Errorf("business status %d, want %d", code, status)
		}
	}
	use(first, 400)
	waitPelicanWorks(t, first, 1, "error")
	setPelicanTestClock(t, start.Add(4*time.Minute), first, second)
	use(second, 200)
	waitPelicanWorks(t, first, 1, "error")
	check := func(count int, reason string, at time.Time) {
		t.Helper()
		setPelicanTestClock(t, at, first, second)
		var requests sync.WaitGroup
		for index := range 8 {
			entry := []*store{first, second}[index%2]
			requests.Go(func() { use(entry, 400) })
		}
		requests.Wait()
		work := waitPelicanWorks(t, second, count, "success")
		if !slices.Equal(work.PelicanReasons, []string{reason, "count"}) || calls.Load() != int32(count) {
			t.Fatalf("want one %s + count work; got %v after %d calls", reason, work.PelicanReasons, calls.Load())
		}
		if err := first.saveDetectionJudgment(work.ID, "pass"); err != nil {
			t.Fatal(err)
		}
	}
	check(2, "first", start.Add(5*time.Minute))
	use(first, 200)
	check(3, "expired", start.Add(125*time.Minute))
}

func TestPelicanCountTerminalMySQL(t *testing.T) {
	first, second, _ := testNodePair(t)
	start := time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC)
	setPelicanTestClock(t, start, first, second)
	target := pelicanTestTarget(t, first, func(response http.ResponseWriter, request *http.Request) {
		writeGenerationStream(response, "<html><svg>pelican</svg></html>")
	})
	setCountThreshold(t, first, 3)
	if _, err := first.startDetectionRun(target); err != nil {
		t.Fatal(err)
	}
	work := waitPelicanWorks(t, first, 1, "success")
	if err := first.saveDetectionJudgment(work.ID, "pass"); err != nil {
		t.Fatal(err)
	}
	setPelicanTestClock(t, start.Add(15*time.Minute), first, second)
	first.fingerprintPackage = testFingerprintPackage()
	first.fingerprintRunner = func(context.Context, fingerprintTask) (fingerprintResult, error) {
		return testFingerprintResult(), nil
	}
	if _, err := first.startFingerprintRun(work.ID, "fe5a5aa6-9047-4b22-9c30-c340d5710357"); err != nil {
		t.Fatal(err)
	}
	fingerprintHistoryAt(t, second, work.ID, "success")
	record := func(entry *store, item responses.RequestRecord) {
		t.Helper()
		if err := entry.recordCodexRequest(item); err != nil {
			t.Fatal(err)
		}
	}
	for failure, status := range map[string]string{"upstream_error": "error", "network_timeout": "error", "client_cancel": "disconnected", "interrupted": "interrupted"} {
		item := countBusinessRecord(failure, target)
		item.Status, item.FailureKind = status, failure
		record(first, item)
	}
	other := countBusinessRecord("other", target)
	other.CodexCLI = false
	record(second, other)
	for index, different := range []detectionTarget{
		{target.StationID + 1, target.GroupID, target.Model},
		{target.StationID, target.GroupID + 1, target.Model},
		{target.StationID, target.GroupID, "gpt-5-mini"},
	} {
		record(first, countBusinessRecord(fmt.Sprintf("different-%d", index), different))
	}
	tool := countBusinessRecord("tool", target)
	tool.ToolCallCount = 1
	record(first, tool)
	record(second, tool)
	next := countBusinessRecord("result", target)
	next.ToolResultCount = 1
	record(second, next)
	waitPelicanWorks(t, first, 1, "success")
	if code := pelicanBusinessRequest(first, target, true, func() int { return 200 }); code != 200 {
		t.Fatalf("business status %d", code)
	}
	work = waitPelicanWorks(t, second, 2, "success")
	if !slices.Equal(work.PelicanReasons, []string{"count"}) {
		t.Fatalf("expected immediate count trigger, got %v", work.PelicanReasons)
	}
	page, err := second.notificationFeed(0, 0, "pending")
	if err != nil || len(page.Items) != 1 || page.Items[0].Event != "count" {
		t.Fatalf("missing count notification: %v", err)
	}
}

func TestPelicanCountFirstRequestAcrossRestartMySQL(t *testing.T) {
	database := newTestDatabase(t)
	key := bytes.Repeat([]byte{73}, 32)
	identity := enrollTestDatabase(t, database, key)
	open := func() *store {
		t.Helper()
		entry, err := startTestStoreOnNode(t, database, identity, key, "first")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(entry.close)
		return entry
	}
	entry := open()
	start := time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC)
	setPelicanTestClock(t, start, entry)
	started, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	var calls atomic.Int32
	target := pelicanTestTarget(t, entry, func(response http.ResponseWriter, request *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		writeGenerationStream(response, "<html><svg>pelican</svg></html>")
	})
	setCountThreshold(t, entry, 2)
	if code := pelicanBusinessRequest(entry, target, true, func() int {
		select {
		case <-started:
			return 200
		case <-time.After(5 * time.Second):
			return 503
		}
	}); code != 200 {
		t.Fatalf("first request status %d", code)
	}
	resume()
	work := waitPelicanWorks(t, entry, 1, "success")
	if err := entry.saveDetectionJudgment(work.ID, "pass"); err != nil {
		t.Fatal(err)
	}
	entry.close()
	entry = open()
	setPelicanTestClock(t, start.Add(15*time.Minute), entry)
	if code := pelicanBusinessRequest(entry, target, true, func() int { return 200 }); code != 200 {
		t.Fatalf("second request status %d", code)
	}
	if !slices.Equal(waitPelicanWorks(t, entry, 2, "success").PelicanReasons, []string{"count"}) {
		t.Fatal("first request completed after generation started and must carry over")
	}
}

func TestPelicanCountSettingsMySQL(t *testing.T) {
	first, second, _ := testNodePair(t)
	defaults := autoSettingsAPI(t, first, "")
	if defaults["auto_pelican_request_threshold"] != 200.0 || defaults["auto_pelican_cooldown_minutes"] != 15.0 {
		t.Fatal("expected 200 requests and 15 minutes by default")
	}
	const combined = `,"auto_pelican_enabled":true,"auto_pelican_mode":"combined","auto_pelican_request_threshold":`
	autoSettingsAPI(t, first, combined+`1,"auto_pelican_cooldown_minutes":1`)
	saved := autoSettingsAPI(t, second, `,"auto_pelican_cooldown_minutes":120`)
	if saved["auto_pelican_request_threshold"] != 1.0 || saved["auto_pelican_cooldown_minutes"] != 120.0 || saved["auto_pelican_enabled"] != true {
		t.Fatal("cooldown-only save should preserve the schedule")
	}
	handler := newHandler(first, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	for _, fields := range []string{combined + "0", combined + "4294967296", `,"auto_pelican_cooldown_minutes":0`,
		`,"auto_pelican_cooldown_minutes":1.5`, `,"auto_pelican_cooldown_minutes":null`, `,"auto_pelican_cooldown_minutes":121`,
		`,"auto_pelican_validity_minutes":119`, `,"auto_pelican_validity_minutes":5,"auto_pelican_cooldown_minutes":6`} {
		request := newWebJSON("/api/workspace-settings", `{"proxy_url":"","total_timeout_ms":600000,"idle_timeout_ms":120000`+fields+`}`)
		if response := callWeb(handler, request, cookie); response.Code != http.StatusBadRequest {
			t.Fatalf("invalid settings %s: got %d", fields, response.Code)
		}
	}
	saved = autoSettingsAPI(t, first, combined+"4294967295")
	if saved["auto_pelican_request_threshold"] != 4294967295.0 || saved["auto_pelican_cooldown_minutes"] != 120.0 {
		t.Fatal("expected maximum threshold and unchanged cooldown")
	}
}

func TestPelicanCountSnapshotMySQL(t *testing.T) {
	for _, scenario := range []struct {
		name   string
		manual bool
		fail   bool
	}{
		{name: "auto"}, {name: "manual", manual: true},
		{name: "auto-timeout", fail: true}, {name: "manual-timeout", manual: true, fail: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			first, second, _ := testNodePair(t)
			start := time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC)
			at := func(minute int) {
				setPelicanTestClock(t, start.Add(time.Duration(minute)*time.Minute), first, second)
			}
			at(0)
			var calls atomic.Int32
			started, release := make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(release) })
			defer resume()
			target := pelicanTestTarget(t, first, func(response http.ResponseWriter, request *http.Request) {
				if calls.Add(1) == 2 {
					close(started)
					<-release
					if scenario.fail {
						response.WriteHeader(http.StatusGatewayTimeout)
						return
					}
				}
				writeGenerationStream(response, "<html><svg>pelican</svg></html>")
			})
			manual := func() {
				t.Helper()
				if _, err := first.startDetectionRun(target); err != nil {
					t.Fatal(err)
				}
			}
			pass := func(count int) {
				t.Helper()
				work := waitPelicanWorks(t, second, count, "success")
				if err := second.saveDetectionJudgment(work.ID, "pass"); err != nil {
					t.Fatal(err)
				}
			}
			use := func(status int) {
				t.Helper()
				if code := pelicanBusinessRequest(second, target, true, func() int { return status }); code != status {
					t.Fatalf("business status %d, want %d", code, status)
				}
			}
			batch := func(prefix string, size int) {
				t.Helper()
				var group sync.WaitGroup
				for offset, entry := range []*store{first, second} {
					group.Go(func() {
						for index := offset; index < size; index += 2 {
							item := countBusinessRecord(fmt.Sprintf("%s-%d", prefix, index), target)
							if err := entry.recordCodexRequest(item); err != nil {
								t.Error(err)
								return
							}
						}
					})
				}
				group.Wait()
			}
			setCountThreshold(t, first, 200)
			manual()
			pass(1)
			at(5)
			batch("early", 200)
			at(10)
			batch("late", 200)
			at(15)
			if err := first.processAutoPelican(start.Add(15 * time.Minute)); err != nil {
				t.Fatal(err)
			}
			waitPelicanWorks(t, first, 1, "success")
			at(20)
			if scenario.manual {
				manual()
			} else {
				use(400)
			}
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("expected one generation at 08:20")
			}
			if scenario.manual && scenario.fail {
				setCountThreshold(t, first, 431)
			}
			batch("during", 30)
			resume()
			status := "success"
			if scenario.fail {
				status = "timeout"
				waitPelicanWorks(t, second, 2, status)
				setCountThreshold(t, first, 431)
				at(25)
			} else {
				pass(2)
				setCountThreshold(t, first, 31)
				at(35)
			}
			use(400)
			waitPelicanWorks(t, first, 2, status)
			use(200)
			work := waitPelicanWorks(t, first, 3, "success")
			if !slices.Equal(work.PelicanReasons, []string{"count"}) || calls.Load() != 3 {
				t.Fatalf("expected one further count trigger, got %v after %d calls", work.PelicanReasons, calls.Load())
			}
		})
	}
}
