package relaygauge

import (
	"bytes"
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/responses"
)

func setPelicanBackoffTime(t *testing.T, entry *store, now time.Time) {
	t.Helper()
	if err := entry.withConnection(func(ctx context.Context, conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, "SET SESSION timestamp = ?", now.Unix())
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPelicanBackoffAcrossEntriesMySQL(t *testing.T) {
	database := newTestDatabase(t)
	key := bytes.Repeat([]byte{73}, 32)
	identity := enrollTestDatabase(t, database, key)
	open := func(name string) *store {
		t.Helper()
		entry, err := startTestStoreOnNode(t, database, identity, key, name)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(entry.close)
		return entry
	}
	var calls atomic.Int32
	var succeedNext atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		if succeedNext.Swap(false) {
			writeGenerationStream(response, "<html><svg>pelican</svg></html>")
			return
		}
		http.Error(response, "fixture", http.StatusGatewayTimeout)
	}))
	t.Cleanup(upstream.Close)
	entry := open("first")
	now := time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)
	setPelicanBackoffTime(t, entry, now)
	autoSettingsAPI(t, entry, `,"auto_pelican_enabled":true,"auto_pelican_validity_minutes":5,"auto_pelican_cooldown_minutes":5`)
	saved, err := entry.saveStation(StationInput{Name: "backoff", BaseURL: upstream.URL, Model: "gpt-5", APIKey: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	target := detectionTarget{station.ID, station.Groups[0].ID, "gpt-5"}
	setPelicanTestRoutes(t, entry, target)
	checkIdle := func(want int) {
		t.Helper()
		if err := entry.processAutoPelican(); err != nil {
			t.Fatal(err)
		}
		state, err := entry.state()
		if err != nil {
			t.Fatal(err)
		}
		view := state.(benchmarkState)
		if len(view.Runs) != want || len(view.PelicanDemands) != 0 || calls.Load() != int32(want*4) {
			t.Fatalf("%s: got %d runs, %d pending, %d calls after %d failures", now, len(view.Runs), len(view.PelicanDemands), calls.Load(), want)
		}
	}
	for index, minutes := range []time.Duration{5, 15, 30, 60, 60} {
		if err := entry.submitPelicanDemand(target, "first"); err != nil {
			t.Fatal(err)
		}
		waitPelicanOutcome(t, entry, index+1, "timeout", "auto_failed")
		if index == 0 {
			autoSettingsAPI(t, entry, `,"auto_pelican_retry_count":0`)
			entry.close()
			entry = open("second")
			if saved := autoSettingsAPI(t, entry, ""); saved["auto_pelican_retry_count"] != 0.0 {
				t.Fatal("restart overwrote explicit zero retries")
			}
			autoSettingsAPI(t, entry, `,"auto_pelican_retry_count":3`)
		}
		now = now.Add(minutes*time.Minute - time.Second)
		setPelicanBackoffTime(t, entry, now)
		if err := entry.submitPelicanDemand(target, "count"); err != nil {
			t.Fatal(err)
		}
		checkIdle(index + 1)
		now = now.Add(time.Second)
		setPelicanBackoffTime(t, entry, now)
		checkIdle(index + 1)
	}
	succeedNext.Store(true)
	if err := entry.submitPelicanDemand(target, "first"); err != nil {
		t.Fatal(err)
	}
	waitPelicanOutcome(t, entry, 6, "success", "first")
	now = now.Add(5 * time.Minute)
	setPelicanBackoffTime(t, entry, now)
	if err := entry.pelicanChannelSelected(target); err != nil {
		t.Fatal(err)
	}
	waitPelicanOutcome(t, entry, 7, "timeout", "auto_failed")
	setPelicanBackoffTime(t, entry, now.Add(5*time.Minute))
	if err := entry.pelicanChannelSelected(target); err != nil {
		t.Fatal(err)
	}
	waitPelicanOutcome(t, entry, 8, "timeout", "auto_failed")
}

func waitPelicanOutcome(t *testing.T, entry *store, count int, status, event string) runView {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		page, err := entry.notificationFeed(0, 0, "all")
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Items) == count {
			latest := page.Items[count-1]
			if latest.Run.Status != status || latest.Event != event {
				t.Fatalf("notification %d: got %s/%s, want %s/%s", count, latest.Run.Status, latest.Event, status, event)
			}
			return latest.Run
		}
		if len(page.Items) > count || time.Now().After(deadline) {
			t.Fatalf("got %d notifications, want %d", len(page.Items), count)
		}
	}
}

func TestPelicanBackoffIgnoresEarlierUsageMySQL(t *testing.T) {
	entry, _ := openRelayTestStore(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		http.Error(response, "fixture", http.StatusBadGateway)
	}))
	defer upstream.Close()
	now := time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)
	setPelicanBackoffTime(t, entry, now)
	setCountThreshold(t, entry, 1)
	saved, err := entry.saveStation(StationInput{Name: "batch", BaseURL: upstream.URL, Model: "gpt-5", APIKey: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	target := detectionTarget{station.ID, station.Groups[0].ID, "gpt-5"}
	setPelicanTestRoutes(t, entry, target)
	if err := entry.submitPelicanDemand(target, "first"); err != nil {
		t.Fatal(err)
	}
	waitPelicanOutcome(t, entry, 1, "error", "auto_failed")
	record := func(id string, finished time.Time) {
		t.Helper()
		if err := entry.recordCodexRequest(responses.RequestRecord{ID: id, CodexCLI: true, StationID: target.StationID,
			GroupID: target.GroupID, Model: target.Model, Status: "success", StartedAt: finished.Add(-time.Second), FinishedAt: finished}); err != nil {
			t.Fatal(err)
		}
	}
	record("before", now.Add(4*time.Minute))
	setPelicanBackoffTime(t, entry, now.Add(5*time.Minute))
	if err := entry.processAutoPelican(); err != nil {
		t.Fatal(err)
	}
	state, err := entry.state()
	if err != nil {
		t.Fatal(err)
	}
	if len(state.(benchmarkState).Runs) != 1 || len(state.(benchmarkState).PelicanDemands) != 0 {
		t.Fatal("traffic during backoff triggered a generation after expiry")
	}
	record("after", now.Add(5*time.Minute))
	setPelicanBackoffTime(t, entry, now.Add(10*time.Minute))
	if err := entry.processAutoPelican(); err != nil {
		t.Fatal(err)
	}
	waitPelicanOutcome(t, entry, 2, "error", "auto_failed")
}

func TestPelicanBackoffManualAndRecoveryMySQL(t *testing.T) {
	entry, peer, _ := testNodePair(t)
	fixture := newRequestRetryFixture(t, entry, 1, 3, map[string]int{"gpt-5": 6, "gpt-5-mini": 1})
	t.Cleanup(peer.close)
	station := fixture.station(t, "manual")
	target := detectionTarget{station.ID, station.Groups[0].ID, "gpt-5"}
	other := detectionTarget{station.ID, target.GroupID, "gpt-5-mini"}
	setPelicanTestRoutes(t, entry, target, other)
	autoSettingsAPI(t, entry, `,"auto_pelican_cooldown_minutes":1`)
	start := time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)
	advance := func(minutes int) {
		t.Helper()
		now := start.Add(time.Duration(minutes) * time.Minute)
		setPelicanBackoffTime(t, entry, now)
		setPelicanBackoffTime(t, peer, now)
	}
	advance(0)
	if err := entry.submitPelicanDemand(target, "first"); err != nil {
		t.Fatal(err)
	}
	fixture.waitRetries(t, 1)
	advance(2)
	close(fixture.release)
	waitPelicanOutcome(t, peer, 1, "error", "auto_failed")
	if _, err := peer.startDetectionRun(target); err != nil {
		t.Fatal(err)
	}
	waitPelicanOutcome(t, entry, 2, "error", "manual_failed")
	if err := peer.submitPelicanDemand(other, "first"); err != nil {
		t.Fatal(err)
	}
	waitPelicanOutcome(t, peer, 3, "success", "first")
	advance(5)
	if err := peer.submitPelicanDemand(target, "recovery"); err != nil {
		t.Fatal(err)
	}
	if err := entry.processAutoPelican(); err != nil {
		t.Fatal(err)
	}
	fixture.checkCalls(t, map[string]int{"gpt-5": 5, "gpt-5-mini": 1})
	if _, err := peer.startDetectionRun(target); err != nil {
		t.Fatal(err)
	}
	work := waitPelicanOutcome(t, entry, 4, "success", "manual")
	if err := entry.saveDetectionJudgment(work.ID, "pass"); err != nil {
		t.Fatal(err)
	}
	advance(6)
	if err := peer.recordCodexRequest(countBusinessRecord("after-manual", target)); err != nil {
		t.Fatal(err)
	}
	waitPelicanOutcome(t, entry, 5, "error", "auto_failed")
	if err := peer.submitPelicanDemand(target, "recovery"); err != nil {
		t.Fatal(err)
	}
	advance(11)
	if err := entry.processAutoPelican(); err != nil {
		t.Fatal(err)
	}
	fixture.checkCalls(t, map[string]int{"gpt-5": 10, "gpt-5-mini": 1})
	if err := peer.pelicanChannelSelected(target); err != nil {
		t.Fatal(err)
	}
	waitPelicanOutcome(t, entry, 6, "error", "auto_failed")
	fixture.checkCalls(t, map[string]int{"gpt-5": 14, "gpt-5-mini": 1})
	state, err := peer.state()
	if err != nil {
		t.Fatal(err)
	}
	for _, conclusion := range state.(benchmarkState).DetectionConclusions {
		if conclusion.detectionTarget == target && conclusion.Judgment != nil && *conclusion.Judgment == "pass" && conclusion.LatestWorkID == work.ID {
			return
		}
	}
	t.Fatal("technical failure replaced the approved work or judgment")
}
