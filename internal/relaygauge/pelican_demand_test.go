package relaygauge

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/responses"
)

func TestPelicanDemandInterruptedAfterStartMySQL(t *testing.T) {
	database := newTestDatabase(t)
	key := bytes.Repeat([]byte{73}, 32)
	identity := enrollTestDatabase(t, database, key)
	first, err := startTestStoreOnNode(t, database, identity, key, "first")
	if err != nil {
		t.Fatal(err)
	}
	fixture := newRequestRetryFixture(t, first, 1, 2, map[string]int{"gpt-5": 3})
	station := fixture.station(t, "interruption")
	target := detectionTarget{station.ID, station.Groups[0].ID, "gpt-5"}
	fixture.record(t, station, target.Model)
	fixture.waitRetries(t, 1)
	var sessionID int64
	if err := database.QueryRow("SELECT IS_USED_LOCK(?)", instanceLockPrefix+first.instanceID).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(fmt.Sprintf("KILL CONNECTION %d", sessionID)); err != nil {
		t.Fatal(err)
	}
	if _, err := first.state(); err == nil {
		t.Fatal("expected entry to lose its database connection")
	}
	second, err := startTestStoreOnNode(t, database, identity, key, "second")
	if err != nil {
		t.Fatal(err)
	}
	defer second.close()
	if err := second.processAutoPelican(); err != nil {
		t.Fatal(err)
	}
	interrupted := waitRequestRetryResults(t, second, map[string]string{"gpt-5": "error"})
	if interrupted[0].Error == nil || *interrupted[0].Error != stoppedMessage {
		t.Fatal("missing interrupted result")
	}
	fixture.checkCalls(t, map[string]int{"gpt-5": 2})
	if _, err := second.startDetectionRun(target); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		state, err := second.state()
		if err != nil {
			t.Fatal(err)
		}
		runs := state.(benchmarkState).Runs
		if len(runs) == 2 && runs[0].Status == "success" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("manual generation did not recover")
		}
	}
	setPelicanTestClock(t, time.Now().Add(121*time.Minute), second)
	if err := second.pelicanChannelSelected(target); err != nil {
		t.Fatal(err)
	}
	state, err := second.state()
	if err != nil {
		t.Fatal(err)
	}
	view := state.(benchmarkState)
	if len(view.Runs)+len(view.PelicanDemands) != 3 || !slices.Equal(view.Runs[len(view.Runs)-1].PelicanReasons, []string{"count"}) {
		t.Fatal("new submission incorrectly merged into interrupted generation")
	}
}

func TestPelicanDemandSurvivesSubmittingEntryMySQL(t *testing.T) {
	first, second, database := testNodePair(t)
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		writeGenerationStream(response, "<html><svg>pelican</svg></html>")
	}))
	defer upstream.Close()
	saved, err := first.saveStation(StationInput{Name: "shared", BaseURL: upstream.URL, Model: "gpt-5", APIKey: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	groupID := station.Groups[0].ID
	work := insertReviewableWork(t, database, station.ID, groupID, "direct")
	second.fingerprintPackage = testFingerprintPackage()
	release := make(chan struct{})
	second.fingerprintRunner = func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return testFingerprintResult(), nil
	}
	if _, err := second.startFingerprintRun(work, "fe5a5aa6-9047-4b22-9c30-c340d5710022"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(6 * time.Minute)
	setPelicanTestRoutes(t, first, detectionTarget{station.ID, groupID, "gpt-5"})
	setCountThreshold(t, first, 1)
	if err := first.recordCodexRequest(responses.RequestRecord{ID: "fingerprint-busy", CodexCLI: true, StationID: station.ID, GroupID: groupID, Model: "gpt-5", Status: "success", StartedAt: now.Add(-time.Minute), FinishedAt: now.Add(-time.Second)}); err != nil {
		t.Fatal(err)
	}
	if err := first.processAutoPelican(); err != nil {
		t.Fatal(err)
	}
	first.close()
	state, err := second.state()
	if err != nil {
		t.Fatal(err)
	}
	demands := state.(benchmarkState).PelicanDemands
	if len(demands) != 1 || demands[0].Model != "gpt-5" || calls.Load() != 0 {
		t.Fatalf("blocked demands=%d calls=%d", len(demands), calls.Load())
	}
	close(release)
	for deadline := time.Now().Add(6 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		state, err := second.state()
		if err != nil {
			t.Fatal(err)
		}
		runs := state.(benchmarkState).Runs
		if len(runs) == 2 && runs[0].Model == "gpt-5" && runs[0].Status == "success" && calls.Load() == 1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("runs=%d calls=%d", len(runs), calls.Load())
		}
	}
}

func TestPelicanDemandConcurrentReasonsMySQL(t *testing.T) {
	first, second, _ := testNodePair(t)
	var calls atomic.Int32
	started, release := make(chan struct{}, 8), make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		started <- struct{}{}
		select {
		case <-release:
		case <-request.Context().Done():
			return
		}
		writeGenerationStream(response, "<html><svg>pelican</svg></html>")
	}))
	defer upstream.Close()
	defer first.close()
	defer second.close()
	saved, err := first.saveStation(StationInput{Name: "concurrent", BaseURL: upstream.URL, Model: "gpt-5", APIKey: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	target := detectionTarget{station.ID, station.Groups[0].ID, "gpt-5"}
	setPelicanTestRoutes(t, first, target)
	setCountThreshold(t, first, 2)
	if err := first.recordCodexRequest(countBusinessRecord("combined", target)); err != nil {
		t.Fatal(err)
	}
	setCountThreshold(t, second, 1)
	results := make(chan error, 8)
	for range 4 {
		go func() { results <- first.submitPelicanDemand(target, "first") }()
		go func() { results <- second.submitPelicanDemand(target, "count") }()
	}
	for range 8 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("generation did not start")
	}
	if err := first.submitPelicanDemand(target, "recovery"); err != nil {
		t.Fatal(err)
	}
	close(release)
	runs := waitRequestRetryResults(t, second, map[string]string{"gpt-5": "success"})
	reasons := runs[0].PelicanReasons
	page, err := second.notificationFeed(0, 0, "pending")
	if err != nil || len(page.Items) != 1 || len(reasons) == 0 {
		t.Fatalf("expected one pending review with trigger reasons: %v", err)
	}
	if event := page.Items[0].Event; event != reasons[0] {
		t.Fatalf("review event = %q, want original trigger %q", event, reasons[0])
	}
	slices.Sort(reasons)
	if !slices.Equal(reasons, []string{"count", "first", "recovery"}) || calls.Load() != 1 {
		t.Fatalf("reasons=%v calls=%d", reasons, calls.Load())
	}
}

func TestPelicanDemandDuringManualMySQL(t *testing.T) {
	for _, outcome := range []string{"success", "failure"} {
		t.Run(outcome, func(t *testing.T) {
			first, second, _ := testNodePair(t)
			var calls atomic.Int32
			started, release := make(chan struct{}), make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				if calls.Add(1) == 1 {
					close(started)
					select {
					case <-release:
					case <-request.Context().Done():
						return
					}
					if outcome == "failure" {
						http.Error(response, "fixture", http.StatusBadGateway)
						return
					}
				}
				writeGenerationStream(response, "<html><svg>pelican</svg></html>")
			}))
			defer upstream.Close()
			defer first.close()
			saved, err := first.saveStation(StationInput{Name: "manual", BaseURL: upstream.URL, Model: "gpt-5", APIKey: "fixture"})
			if err != nil {
				t.Fatal(err)
			}
			station := saved.(stationView)
			target := detectionTarget{station.ID, station.Groups[0].ID, "gpt-5"}
			setPelicanTestRoutes(t, second, target)
			autoSettingsAPI(t, second, `,"auto_pelican_enabled":true,"auto_pelican_request_threshold":1,"auto_pelican_retry_count":2`)
			if _, err := first.startDetectionRun(target); err != nil {
				t.Fatal(err)
			}
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("manual did not start")
			}
			now := time.Now().Add(5*time.Minute + time.Second)
			if err := second.recordCodexRequest(responses.RequestRecord{ID: "during-manual", CodexCLI: true, StationID: target.StationID, GroupID: target.GroupID, Model: target.Model, Status: "success", StartedAt: now.Add(-time.Minute), FinishedAt: now.Add(-time.Second)}); err != nil {
				t.Fatal(err)
			}
			if err := second.processAutoPelican(); err != nil {
				t.Fatal(err)
			}
			close(release)
			want := 1
			if outcome == "failure" {
				want = 2
			}
			for deadline := time.Now().Add(6 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				state, err := second.state()
				if err != nil {
					t.Fatal(err)
				}
				runs := state.(benchmarkState).Runs
				if len(runs) == want && runs[0].Status == "success" && calls.Load() == int32(want) && len(state.(benchmarkState).PelicanDemands) == 0 {
					if want == 2 && (runs[1].Status != "error" || !*runs[0].Automatic) {
						t.Fatal("manual failure should be followed by an automatic run")
					}
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("runs=%d calls=%d want=%d", len(runs), calls.Load(), want)
				}
			}
		})
	}
}
