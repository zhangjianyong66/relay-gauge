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
		`"auto_pelican_enabled":null`, `"auto_pelican_enabled":"false"`,
		`"auto_pelican_enabled":true,"auto_pelican_interval_minutes":5`,
		`"auto_pelican_mode":"requests","auto_pelican_request_threshold":2`,
		`"auto_pelican_mode":"time","auto_pelican_enabled":true,"auto_pelican_interval_minutes":5,"auto_pelican_request_threshold":200`,
		`"auto_pelican_retry_count":1,"extra":true`, `"auto_pelican_retry_count":-1`,
		`"auto_pelican_retry_count":11`, `"auto_pelican_retry_count":1.5`, `"auto_pelican_retry_count":null`,
		`"auto_pelican_request_threshold":0`, `"auto_pelican_request_threshold":-1`,
		`"auto_pelican_request_threshold":1.5`, `"auto_pelican_request_threshold":null`,
		`"auto_pelican_request_threshold":4294967296`, `"auto_pelican_concurrency":4`,
	} {
		resp := callWeb(h, newWebJSON("/api/workspace-settings", `{"proxy_url":"","total_timeout_ms":600000,"idle_timeout_ms":120000,`+fields+`}`), cookie)
		if resp.Code != 400 {
			t.Errorf("invalid settings case %d returned %d", index, resp.Code)
		}
	}
	for _, fields := range []string{
		`"auto_pelican_enabled":true`, `"auto_pelican_request_threshold":4294967295`,
		`"auto_pelican_enabled":false,"auto_pelican_request_threshold":1,"auto_pelican_retry_count":10`,
		`"auto_pelican_validity_minutes":5,"auto_pelican_cooldown_minutes":5,"auto_pelican_retry_count":0`,
	} {
		resp := callWeb(h, newWebJSON("/api/workspace-settings", `{"proxy_url":"","total_timeout_ms":600000,"idle_timeout_ms":120000,`+fields+`}`), cookie)
		if resp.Code != 200 {
			t.Errorf("valid settings %s returned %d", fields, resp.Code)
		}
	}
}

func TestAutoPelicanThresholdAndToggleKeepProgressMySQL(t *testing.T) {
	first, peer, db := testNodePair(t)
	target := pelicanTestTarget(t, first, func(response http.ResponseWriter, request *http.Request) {
		writeGenerationStream(response, "<html><svg>pelican</svg></html>")
	})
	now := time.Now().UTC()
	setPelicanTestClock(t, now, first, peer)
	if _, err := first.startDetectionRun(target); err != nil {
		t.Fatal(err)
	}
	work := waitPelicanWorks(t, first, 1, "success")
	if err := peer.saveDetectionJudgment(work.ID, "pass"); err != nil {
		t.Fatal(err)
	}
	autoSettingsAPI(t, first, `,"auto_pelican_enabled":true`)
	setPelicanTestClock(t, now.Add(15*time.Minute), first, peer)
	for index := range 150 {
		if err := first.recordCodexRequest(countBusinessRecord(fmt.Sprintf("volume-%d", index), target)); err != nil {
			t.Fatal(err)
		}
	}
	autoSettingsAPI(t, peer, `,"auto_pelican_enabled":false`)
	for index := range 50 {
		if err := first.recordCodexRequest(countBusinessRecord(fmt.Sprintf("disabled-%d", index), target)); err != nil {
			t.Fatal(err)
		}
	}
	autoSettingsAPI(t, peer, `,"auto_pelican_enabled":true`)
	if err := first.processAutoPelican(); err != nil {
		t.Fatal(err)
	}
	waitPelicanWorks(t, peer, 1, "success")
	first.close()
	peer.close()
	restarted := secondRelayTestStore(t, db)
	setPelicanTestClock(t, now.Add(16*time.Minute), restarted)
	if pelicanBusinessRequest(restarted, target, true, func() int { return 400 }) != 400 {
		t.Fatal("unexpected business response")
	}
	waitPelicanWorks(t, restarted, 1, "success")
	autoSettingsAPI(t, restarted, `,"auto_pelican_request_threshold":100,"auto_pelican_retry_count":2`)
	if err := restarted.processAutoPelican(); err != nil {
		t.Fatal(err)
	}
	waitPelicanWorks(t, restarted, 1, "success")
	if pelicanBusinessRequest(restarted, target, true, func() int { return 400 }) != 400 {
		t.Fatal("unexpected business response")
	}
	if run := waitPelicanWorks(t, restarted, 2, "success"); len(run.PelicanReasons) != 1 || run.PelicanReasons[0] != "count" {
		t.Fatal("progress was lost or misattributed")
	}
}

func TestAutoPelicanCountKeepsSuccessAfterFailedReplayMySQL(t *testing.T) {
	entry, _ := openRelayTestStore(t)
	fixture := newRequestRetryFixture(t, entry, 2, 0, map[string]int{"gpt-5": 1, "gpt-5-mini": 1})
	station := fixture.station(t, "replay")
	setPelicanTestRoutes(t, entry, detectionTarget{station.ID, station.Groups[0].ID, "gpt-5"}, detectionTarget{station.ID, station.Groups[0].ID, "gpt-5-mini"})
	now := time.Now().UTC()
	for _, status := range []string{"success", "error"} {
		if err := entry.recordCodexRequest(responses.RequestRecord{ID: "replayed", CodexCLI: true, StationID: station.ID,
			GroupID: station.Groups[0].ID, Model: "gpt-5", Status: status, StartedAt: now.Add(-time.Second), FinishedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	fixture.record(t, station, "gpt-5-mini", "gpt-5", "gpt-5-mini")
	waitRequestRetryResults(t, entry, map[string]string{"gpt-5": "success", "gpt-5-mini": "success"})
}

func TestAutoPelicanRequestCountPersistsAndTriggersAtThresholdMySQL(t *testing.T) {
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
	setPelicanTestRoutes(t, first, detectionTarget{station.ID, station.Groups[0].ID, "gpt-5"}, detectionTarget{station.ID, station.Groups[0].ID, "gpt-5-mini"})
	setCountThreshold(t, first, 3)
	record(first, "one", "success", "gpt-5", true)
	first.close()
	second := open("first")
	peer := open("peer")
	current := autoSettingsAPI(t, peer, `,"auto_pelican_enabled":true`)
	if current["auto_pelican_request_threshold"] != 3.0 {
		t.Fatal("restart reset request threshold")
	}
	record(peer, "one", "success", "gpt-5", true)
	record(peer, "non-cli", "success", "gpt-5", false)
	record(peer, "failed", "error", "gpt-5", true)
	record(second, "two", "running", "", true)
	record(second, "two", "success", "gpt-5", true)
	history := func() []runView {
		t.Helper()
		state, err := second.state()
		if err != nil {
			t.Fatal(err)
		}
		return state.(benchmarkState).Runs
	}
	if err := second.processAutoPelican(); err != nil {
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
	if err := second.processAutoPelican(); err != nil {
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

func TestAutoPelicanSettingsSharedMySQL(t *testing.T) {
	first, second, _ := testNodePair(t)
	initial, err := first.workspaceSettings()
	if err != nil || initial.Enabled || initial.ValidityMinutes != 120 || initial.CooldownMinutes != 15 || initial.RequestThreshold != 200 || initial.RetryCount != 3 || !initial.PassSlowdown || !initial.PendingLimit || !initial.RecoveryEnabled {
		t.Fatalf("unexpected new installation defaults: %v", err)
	}
	autoSettingsAPI(t, first, `,"auto_pelican_enabled":true,"auto_pelican_request_threshold":7,"auto_pelican_validity_minutes":1440`)
	autoSettingsAPI(t, second, `,"auto_pelican_retry_count":0`)
	current := autoSettingsAPI(t, first, "")
	if current["auto_pelican_enabled"] != true || current["auto_pelican_request_threshold"] != 7.0 || current["auto_pelican_retry_count"] != 0.0 || current["auto_pelican_validity_minutes"] != 1440.0 {
		t.Fatal("partial saves overwrote shared settings")
	}
	for _, field := range []string{"auto_pelican_mode", "auto_pelican_interval_minutes", "auto_pelican_next_check_ms"} {
		if _, exists := current[field]; exists {
			t.Errorf("obsolete field %s", field)
		}
	}
}
