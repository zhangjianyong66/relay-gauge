package relaygauge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"relaygauge/internal/responses"
)

func TestAutoPelicanSettingsAPIValidation(t *testing.T) {
	h := newHandler(nil, false)
	h.store = &stubHTTPStore{}
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	for index, fields := range []string{
		`"auto_pelican_retry_count":null`,
		`"auto_pelican_retry_count":1,"extra":true`,
		`"auto_pelican_retry_count":1,"auto_pelican_enabled":false`,
		`"auto_pelican_mode":"requests","auto_pelican_request_threshold":2`,
		`"auto_pelican_enabled":true,"auto_pelican_interval_minutes":4`,
		`"auto_pelican_enabled":null,"auto_pelican_interval_minutes":1441`,
		`"auto_pelican_enabled":true`,
		`"auto_pelican_enabled":"false","auto_pelican_interval_minutes":5`,
		`"auto_pelican_enabled":true,"auto_pelican_interval_minutes":5,"auto_pelican_retry_count":-1`,
		`"auto_pelican_enabled":true,"auto_pelican_interval_minutes":5,"auto_pelican_retry_count":11`,
		`"auto_pelican_enabled":true,"auto_pelican_interval_minutes":5,"auto_pelican_retry_count":1.5`,
		`"auto_pelican_enabled":true,"auto_pelican_interval_minutes":5,"auto_pelican_retry_count":null`,
		`"auto_pelican_enabled":true,"auto_pelican_interval_minutes":5,"auto_pelican_retry_count":1,"extra":true`,
		`"auto_pelican_enabled":true,"auto_pelican_interval_minutes":5,"auto_pelican_mode":"time","auto_pelican_request_threshold":200,"extra":true`,
		`"auto_pelican_enabled":true,"auto_pelican_interval_minutes":5,"auto_pelican_mode":"requests","auto_pelican_request_threshold":0`,
		`"auto_pelican_enabled":true,"auto_pelican_interval_minutes":5,"auto_pelican_mode":"requests","auto_pelican_request_threshold":-1`,
		`"auto_pelican_enabled":true,"auto_pelican_interval_minutes":5,"auto_pelican_mode":"requests","auto_pelican_request_threshold":1.5`,
		`"auto_pelican_enabled":true,"auto_pelican_interval_minutes":5,"auto_pelican_mode":"requests","auto_pelican_request_threshold":null`,
		`"auto_pelican_enabled":true,"auto_pelican_interval_minutes":5,"auto_pelican_mode":"requests","auto_pelican_request_threshold":4294967296`,
		`"auto_pelican_enabled":true,"auto_pelican_interval_minutes":5,"auto_pelican_mode":null,"auto_pelican_request_threshold":1`,
		`"auto_pelican_enabled":true,"auto_pelican_interval_minutes":5,"auto_pelican_mode":"unknown","auto_pelican_request_threshold":200`,
	} {
		resp := callWeb(h, newWebJSON("/api/workspace-settings", `{"proxy_url":"","total_timeout_ms":600000,"idle_timeout_ms":120000,`+fields+`}`), cookie)
		if resp.Code != 400 {
			t.Errorf("invalid settings case %d returned %d", index, resp.Code)
		}
	}
	for _, interval := range []int{5, 10, 15, 30, 60, 120, 1440} {
		body := fmt.Sprintf(`{"proxy_url":"","total_timeout_ms":600000,"idle_timeout_ms":120000,"auto_pelican_enabled":true,"auto_pelican_interval_minutes":%d}`, interval)
		resp := callWeb(h, newWebJSON("/api/workspace-settings", body), cookie)
		if resp.Code != 200 {
			t.Errorf("valid %d-minute settings returned %d", interval, resp.Code)
		}
	}
	for _, mode := range []string{"time", "requests"} {
		body := fmt.Sprintf(`{"proxy_url":"","total_timeout_ms":600000,"idle_timeout_ms":120000,"auto_pelican_enabled":true,"auto_pelican_interval_minutes":5,"auto_pelican_mode":%q,"auto_pelican_request_threshold":200,"auto_pelican_retry_count":10}`, mode)
		resp := callWeb(h, newWebJSON("/api/workspace-settings", body), cookie)
		if resp.Code != 200 {
			t.Errorf("valid %s mode returned %d", mode, resp.Code)
		}
	}
}

func TestAutoPelicanRequestThresholdResetsButRetryOnlyPreservesProgressMySQL(t *testing.T) {
	entry, peer, _ := testNodePair(t)
	fixture := newRequestRetryFixture(t, entry, 4, 0, map[string]int{"gpt-5": 1, "gpt-5-mini": 1})
	station := fixture.station(t, "settings")
	fixture.record(t, station, "gpt-5-nano")
	autoSettingsAPI(t, entry, `,"auto_pelican_enabled":true,"auto_pelican_interval_minutes":5,"auto_pelican_mode":"requests","auto_pelican_request_threshold":2`)
	fixture.record(t, station, "gpt-5")
	updated := autoSettingsAPI(t, peer, `,"auto_pelican_retry_count":2`)
	if updated["auto_pelican_enabled"] != true || updated["auto_pelican_interval_minutes"] != 5.0 || updated["auto_pelican_mode"] != "requests" ||
		updated["auto_pelican_request_threshold"] != 2.0 || updated["auto_pelican_retry_count"] != 2.0 {
		t.Fatal("retry-only save did not preserve the other entry's trigger settings")
	}
	if err := entry.processAutoPelican(time.Now()); err != nil {
		t.Fatal(err)
	}
	waitRequestRetryResults(t, entry, nil)
	fixture.record(t, station, "gpt-5-mini")
	waitRequestRetryResults(t, entry, map[string]string{"gpt-5": "success", "gpt-5-mini": "success"})
}

func TestAutoPelicanRequestBatchKeepsSuccessAfterFailedReplayMySQL(t *testing.T) {
	entry, _ := openRelayTestStore(t)
	fixture := newRequestRetryFixture(t, entry, 2, 0, map[string]int{"gpt-5": 1, "gpt-5-mini": 1})
	station := fixture.station(t, "replay")
	now := time.Now().UTC()
	for _, status := range []string{"success", "error"} {
		if err := entry.recordCodexRequest(responses.RequestRecord{ID: "replayed", CodexCLI: true, StationID: station.ID,
			GroupID: station.Groups[0].ID, Model: "gpt-5", Status: status, StartedAt: now.Add(-time.Second), FinishedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	fixture.record(t, station, "gpt-5-mini")
	waitRequestRetryResults(t, entry, map[string]string{"gpt-5": "success", "gpt-5-mini": "success"})
}

func TestAutoPelicanRequestModePersistsAndTriggersAtThresholdMySQL(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		response.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(response, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"<html><svg>pelican</svg></html>\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
	}))
	defer upstream.Close()
	db := newTestDatabase(t)
	key := bytes.Repeat([]byte{73}, 32)
	target := enrollTestDatabase(t, db, key)
	open := func(node string) *store {
		t.Helper()
		entry, err := startTestStoreOnNode(t, db, target, key, node)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(entry.close)
		return entry
	}
	first := open("first")
	saved, err := first.saveStation(StationInput{Name: "request trigger", BaseURL: upstream.URL, Model: "gpt-5", APIKey: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	at := time.Now().UTC().Add(time.Minute)
	record := func(entry *store, id, status, model string, cli bool) {
		t.Helper()
		item := responses.RequestRecord{ID: id, CodexCLI: cli, StationID: station.ID, GroupID: station.Groups[0].ID,
			Model: model, Status: status, StartedAt: at.Add(-time.Second)}
		if status != "running" {
			item.FinishedAt = at
		}
		if err := entry.recordCodexRequest(item); err != nil {
			t.Fatal(err)
		}
	}
	record(first, "disabled", "success", "gpt-5", true)
	autoSettingsAPI(t, first, `,"auto_pelican_enabled":true,"auto_pelican_interval_minutes":5,"auto_pelican_mode":"requests","auto_pelican_request_threshold":3`)
	record(first, "one", "success", "gpt-5", true)
	first.close()
	second := open("first")
	peer := open("peer")
	current := autoSettingsAPI(t, peer, `,"auto_pelican_enabled":true,"auto_pelican_interval_minutes":5`)
	if current["auto_pelican_mode"] != "requests" || current["auto_pelican_request_threshold"] != 3.0 || current["auto_pelican_next_check_ms"] != 0.0 {
		t.Fatalf("after restart and legacy save: mode=%v threshold=%v due=%v", current["auto_pelican_mode"], current["auto_pelican_request_threshold"], current["auto_pelican_next_check_ms"])
	}
	record(peer, "one", "success", "gpt-5", true)
	record(peer, "non-cli", "success", "gpt-5", false)
	record(peer, "failed", "error", "gpt-5", true)
	record(second, "two", "running", "gpt-5", true)
	record(second, "two", "success", "gpt-5", true)
	history := func() []runView {
		t.Helper()
		state, err := second.state()
		if err != nil {
			t.Fatal(err)
		}
		return state.(benchmarkState).Runs
	}
	if err := second.processAutoPelican(at.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if runs := history(); len(runs) != 0 {
		t.Fatalf("triggered below threshold: %d runs", len(runs))
	}
	waitForBatch := func(count int, model string) {
		t.Helper()
		for deadline := time.Now().Add(8 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			runs := history()
			if len(runs) == count && runs[0].Status == "success" && runs[0].Model == model {
				return
			}
			if len(runs) > count || time.Now().After(deadline) {
				t.Fatalf("want %d runs, latest %s; got %d runs", count, model, len(runs))
			}
		}
	}
	record(peer, "three", "success", "gpt-5", true)
	record(second, "four", "success", "gpt-5-mini", true)
	waitForBatch(1, "gpt-5")
	record(peer, "five", "success", "gpt-5-mini", true)
	if err := second.processAutoPelican(at); err != nil {
		t.Fatal(err)
	}
	if runs := history(); len(runs) != 1 {
		t.Fatalf("triggered before second batch completed: %d runs", len(runs))
	}
	record(second, "six", "success", "gpt-5-mini", true)
	waitForBatch(2, "gpt-5-mini")
}

func autoSettingsAPI(t *testing.T, store *store, fields string) map[string]any {
	t.Helper()
	handler := newHandler(store, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	request := newWebJSON("/api/workspace-settings", `{"proxy_url":"","total_timeout_ms":600000,"idle_timeout_ms":120000`+fields+`}`)
	response := callWeb(handler, request, cookie)
	if response.Code != 200 {
		t.Fatalf("settings response status %d", response.Code)
	}
	var result map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestAutoPelicanSettingsSharedAndRescheduledMySQL(t *testing.T) {
	first, second, _ := testNodePair(t)
	initial, err := first.workspaceSettings()
	if err != nil {
		t.Fatal(err)
	}
	if initial.Enabled || initial.IntervalMinutes != 5 || initial.NextCheckMS != 0 || initial.Mode != "time" || initial.RequestThreshold != 200 || initial.RetryCount != 0 {
		t.Fatalf("defaults: enabled=%t interval=%d due=%d mode=%s threshold=%d retries=%d", initial.Enabled, initial.IntervalMinutes, initial.NextCheckMS, initial.Mode, initial.RequestThreshold, initial.RetryCount)
	}
	before := time.Now()
	enabled := autoSettingsAPI(t, first, `,"auto_pelican_enabled":true,"auto_pelican_interval_minutes":10`)
	due := int64(enabled["auto_pelican_next_check_ms"].(float64))
	if due < before.Add(10*time.Minute).UnixMilli()-1 || due > time.Now().Add(10*time.Minute).UnixMilli() {
		t.Fatalf("unexpected due %d", due)
	}
	time.Sleep(10 * time.Millisecond)
	threshold := autoSettingsAPI(t, first, `,"auto_pelican_enabled":true,"auto_pelican_interval_minutes":10,"auto_pelican_mode":"time","auto_pelican_request_threshold":7`)
	if threshold["auto_pelican_request_threshold"] != 7.0 || threshold["auto_pelican_next_check_ms"] != float64(due) {
		t.Fatal("inactive request threshold was not saved or changed the time-mode deadline")
	}
	updated := autoSettingsAPI(t, second, `,"auto_pelican_enabled":true,"auto_pelican_interval_minutes":10,"auto_pelican_retry_count":3`)
	if updated["auto_pelican_retry_count"] != 3.0 || updated["auto_pelican_next_check_ms"] != float64(due) {
		t.Fatal("retry-only change reset the check interval or failed to persist")
	}
	unchanged := autoSettingsAPI(t, first, "")
	if unchanged["auto_pelican_enabled"] != true || unchanged["auto_pelican_interval_minutes"] != 10.0 || unchanged["auto_pelican_next_check_ms"] != float64(due) || unchanged["auto_pelican_retry_count"] != 3.0 {
		t.Fatal("legacy save changed automatic settings")
	}
	before = time.Now()
	changed := autoSettingsAPI(t, second, `,"auto_pelican_enabled":true,"auto_pelican_interval_minutes":5`)
	if changed["auto_pelican_retry_count"] != 3.0 {
		t.Fatal("legacy interval change reset retry count")
	}
	due = int64(changed["auto_pelican_next_check_ms"].(float64))
	if due < before.Add(5*time.Minute).UnixMilli()-1 || due > time.Now().Add(5*time.Minute).UnixMilli() {
		t.Fatalf("changed due %d", due)
	}
	disabled := autoSettingsAPI(t, first, `,"auto_pelican_enabled":false,"auto_pelican_interval_minutes":5`)
	if disabled["auto_pelican_next_check_ms"] != 0.0 {
		t.Fatalf("disabled due=%v", disabled["auto_pelican_next_check_ms"])
	}
}

func TestAutoPelicanRestartWaitsFullIntervalMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := bytes.Repeat([]byte{73}, 32)
	target := enrollTestDatabase(t, db, key)
	first, err := startTestStoreOnNode(t, db, target, key, "restart-node")
	if err != nil {
		t.Fatal(err)
	}
	defer first.close()
	saved := autoSettingsAPI(t, first, `,"auto_pelican_enabled":true,"auto_pelican_interval_minutes":5,"auto_pelican_retry_count":2`)
	previous := int64(saved["auto_pelican_next_check_ms"].(float64))
	first.close()
	time.Sleep(20 * time.Millisecond)
	before := time.Now()
	second, err := startTestStoreOnNode(t, db, target, key, "restart-node")
	if err != nil {
		t.Fatal(err)
	}
	defer second.close()
	current, err := second.workspaceSettings()
	if err != nil {
		t.Fatal(err)
	}
	if !current.Enabled || current.RetryCount != 2 || current.NextCheckMS <= previous || current.NextCheckMS < before.Add(5*time.Minute).UnixMilli()-1 {
		t.Fatalf("restart: enabled=%t retries=%d due=%d old due=%d", current.Enabled, current.RetryCount, current.NextCheckMS, previous)
	}
}
