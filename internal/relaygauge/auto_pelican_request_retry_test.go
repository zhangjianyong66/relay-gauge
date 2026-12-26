package relaygauge

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/responses"
)

func TestAutoPelicanRequestRetriesPerModelMySQL(t *testing.T) {
	entry, _ := openRelayTestStore(t)
	fixture := newRequestRetryFixture(t, entry, 4, 2, map[string]int{"gpt-5": 2, "gpt-5-nano": 1, "gpt-5.1": 1})
	station := fixture.station(t, "shared")
	for range 4 {
		fixture.record(t, station, "gpt-5", "gpt-5-mini", "gpt-5-nano")
	}
	fixture.waitRetries(t, 1)
	fixture.record(t, station, "gpt-5.1", "gpt-5.1", "gpt-5.1")
	close(fixture.release)
	want := map[string]string{"gpt-5": "success", "gpt-5-mini": "error", "gpt-5-nano": "success"}
	waitRequestRetryResults(t, entry, want)
	if err := entry.processAutoPelican(); err != nil {
		t.Fatal(err)
	}
	waitRequestRetryResults(t, entry, want)
	fixture.record(t, station, "gpt-5.1")
	want["gpt-5.1"] = "success"
	waitRequestRetryResults(t, entry, want)
	fixture.checkCalls(t, map[string]int{"gpt-5": 2, "gpt-5-mini": 3, "gpt-5-nano": 1, "gpt-5.1": 1})
}

func TestAutoPelicanRequestZeroRetriesMySQL(t *testing.T) {
	entry, _ := openRelayTestStore(t)
	fixture := newRequestRetryFixture(t, entry, 1, 0, nil)
	fixture.record(t, fixture.station(t, "zero"), "gpt-5")
	waitRequestRetryResults(t, entry, map[string]string{"gpt-5": "error"})
	fixture.checkCalls(t, map[string]int{"gpt-5": 1})
}

func TestAutoPelicanRequestRetriesRespectSlotsAndDisableMySQL(t *testing.T) {
	entry, _ := openRelayTestStore(t)
	models := []string{"gpt-5", "gpt-5-mini", "gpt-5-nano", "gpt-5.1", "gpt-5.2"}
	fixture := newRequestRetryFixture(t, entry, 1, 2, nil)
	for _, model := range models {
		fixture.record(t, fixture.station(t, model), model)
	}
	calls := fixture.waitRetries(t, 4)
	want := make(map[string]string)
	for model := range calls {
		want[model] = "error"
	}
	autoSettingsAPI(t, entry, `,"auto_pelican_enabled":false`)
	close(fixture.release)
	waitRequestRetryResults(t, entry, want)
	fixture.checkCalls(t, calls)
}

func TestAutoPelicanRequestRetryInterruptedMySQL(t *testing.T) {
	entry, peer, _ := testNodePair(t)
	fixture := newRequestRetryFixture(t, entry, 1, 2, nil)
	t.Cleanup(peer.close)
	station := fixture.station(t, "interruption")
	fixture.record(t, station, "gpt-5")
	fixture.waitRetries(t, 1)
	if _, err := peer.startDetectionRun(detectionTarget{station.ID, station.Groups[0].ID, "gpt-5-mini"}); err != errGroupRunActive {
		t.Fatalf("group not occupied during retry: %v", err)
	}
	entry.close()
	if err := peer.processAutoPelican(); err != nil {
		t.Fatal(err)
	}
	runs := waitRequestRetryResults(t, peer, map[string]string{"gpt-5": "error"})
	if runs[0].Error == nil || *runs[0].Error != stoppedMessage {
		t.Fatal("interrupted retry did not record the service stop")
	}
	fixture.checkCalls(t, map[string]int{"gpt-5": 2})
}

func TestAutoPelicanDisableAndReenableStopsCurrentRetryMySQL(t *testing.T) {
	entry, _ := openRelayTestStore(t)
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		close(started)
		<-release
		http.Error(response, "fixture failure", http.StatusBadGateway)
	}))
	defer upstream.Close()
	defer entry.close()
	autoSettingsAPI(t, entry, `,"auto_pelican_enabled":true,"auto_pelican_request_threshold":1,"auto_pelican_retry_count":2`)
	saved, err := entry.saveStation(StationInput{Name: "toggle", BaseURL: upstream.URL, Model: "gpt-5", APIKey: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	setPelicanTestRoutes(t, entry, detectionTarget{station.ID, station.Groups[0].ID, "gpt-5"})
	if err := entry.recordCodexRequest(responses.RequestRecord{ID: "toggle-request", CodexCLI: true, StationID: station.ID,
		GroupID: station.Groups[0].ID, Model: "gpt-5", Status: "success", StartedAt: time.Now().Add(-time.Second), FinishedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("initial request did not start")
	}
	autoSettingsAPI(t, entry, `,"auto_pelican_enabled":false`)
	autoSettingsAPI(t, entry, `,"auto_pelican_enabled":true,"auto_pelican_request_threshold":1`)
	close(release)
	waitRequestRetryResults(t, entry, map[string]string{"gpt-5": "error"})
	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream calls=%d, want 1", got)
	}
}

type requestRetryFixture struct {
	entry    *store
	url      string
	sequence int
	routes   []detectionTarget
	retrying chan string
	release  chan struct{}
	mu       sync.Mutex
	calls    map[string]int
}

func newRequestRetryFixture(t *testing.T, entry *store, threshold, retries int, successAt map[string]int) *requestRetryFixture {
	t.Helper()
	autoSettingsAPI(t, entry, fmt.Sprintf(`,"auto_pelican_enabled":true,"auto_pelican_request_threshold":%d,"auto_pelican_retry_count":%d`, threshold, retries))
	fixture := &requestRetryFixture{entry: entry, calls: make(map[string]int), retrying: make(chan string, workerCount), release: make(chan struct{})}
	upstream := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		var body generationResponsesRequest
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		fixture.mu.Lock()
		fixture.calls[body.Model]++
		attempt := fixture.calls[body.Model]
		fixture.mu.Unlock()
		if attempt == 2 {
			fixture.retrying <- body.Model
			select {
			case <-fixture.release:
			case <-request.Context().Done():
				return
			}
		}
		if attempt == successAt[body.Model] {
			writeGenerationStream(response, "<html><svg>pelican</svg></html>")
		} else {
			http.Error(response, "fixture failure", http.StatusBadGateway)
		}
	}))
	fixture.url = upstream.URL
	t.Cleanup(upstream.Close)
	t.Cleanup(entry.close)
	return fixture
}

func (fixture *requestRetryFixture) station(t *testing.T, name string) stationView {
	t.Helper()
	saved, err := fixture.entry.saveStation(StationInput{Name: name, BaseURL: fixture.url, Model: "gpt-5", APIKey: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	return saved.(stationView)
}

func (fixture *requestRetryFixture) record(t *testing.T, station stationView, models ...string) {
	t.Helper()
	for _, model := range models {
		target := detectionTarget{station.ID, station.Groups[0].ID, model}
		if !slices.Contains(fixture.routes, target) {
			fixture.routes = append(fixture.routes, target)
			setPelicanTestRoutes(t, fixture.entry, fixture.routes...)
		}
		fixture.sequence++
		now := time.Now().UTC()
		err := fixture.entry.recordCodexRequest(responses.RequestRecord{ID: fmt.Sprintf("source-%d", fixture.sequence), CodexCLI: true,
			StationID: station.ID, GroupID: station.Groups[0].ID, Model: model, Status: "success", StartedAt: now.Add(-time.Second), FinishedAt: now})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func (fixture *requestRetryFixture) checkCalls(t *testing.T, want map[string]int) {
	t.Helper()
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if !maps.Equal(fixture.calls, want) {
		t.Fatalf("upstream calls %v, want %v", fixture.calls, want)
	}
}

func (fixture *requestRetryFixture) waitRetries(t *testing.T, count int) map[string]int {
	t.Helper()
	calls := make(map[string]int)
	for range count {
		select {
		case model := <-fixture.retrying:
			calls[model] = 2
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d of %d retries started", len(calls), count)
		}
	}
	fixture.checkCalls(t, calls)
	return calls
}

func waitRequestRetryResults(t *testing.T, entry *store, want map[string]string) []runView {
	t.Helper()
	for deadline := time.Now().Add(8 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		state, err := entry.state()
		if err != nil {
			t.Fatal(err)
		}
		runs := state.(benchmarkState).Runs
		outcomes := make(map[string]string)
		byID := make(map[int64]string)
		for _, run := range runs {
			outcomes[run.Model] = run.Status
			byID[run.ID] = run.Status
		}
		if len(runs) == len(want) && maps.Equal(outcomes, want) {
			page, err := entry.notifications(0, 0)
			if err != nil || len(page.Items) != len(want) {
				t.Fatalf("got %d notifications, want %d: %v", len(page.Items), len(want), err)
			}
			for _, item := range page.Items {
				if byID[item.Run.ID] != item.Run.Status {
					t.Fatalf("unexpected notification for run %d: %s", item.Run.ID, item.Run.Status)
				}
				delete(byID, item.Run.ID)
			}
			return runs
		}
		if len(runs) > len(want) || time.Now().After(deadline) {
			t.Fatalf("got %d runs %v, want %v", len(runs), outcomes, want)
		}
	}
}
