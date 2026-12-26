package relaygauge

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"relaygauge/internal/responses"
)

func TestCodexCacheHTTPValidation(t *testing.T) {
	h := newHandler(nil, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	for _, path := range []string{
		"/api/codex/overview/cache?minutes=10",
		"/api/codex/overview/cache?view=unknown",
		"/api/codex/overview/cache?scope=all&scope=current",
		"/api/codex/overview/cache?protocol=unknown",
		"/api/codex/overview/cache?station_id=-1",
		"/api/codex/overview/cache?model=%FF",
		"/api/codex/overview/cache/requests",
		"/api/codex/overview/cache/requests?as_of=2026-12-10T09:15:30Z&page=0",
	} {
		if response := callWeb(h, httptest.NewRequest(http.MethodGet, path, nil), cookie); response.Code != http.StatusBadRequest {
			t.Errorf("%s returned %d, want 400", path, response.Code)
		}
	}
	if response := callWeb(h, httptest.NewRequest(http.MethodGet, "/api/codex/overview/cache", nil), nil); response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated cache request returned %d, want 401", response.Code)
	}
}

func TestCodexCacheStatsAndRequestsMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	s, _, _ := testNodePair(t)
	asOf := time.Date(2026, 12, 10, 9, 15, 30, 0, time.UTC)
	start := asOf.Add(-10 * time.Minute)
	ptr := func(value int64) *int64 { return &value }
	status := func(value string) *string { return &value }
	write := func(id, model string, station, group int64, offset time.Duration, input, cached *int64, inputStatus, cacheStatus string) {
		t.Helper()
		record := responses.RequestRecord{
			ID: id, Protocol: "responses", Model: model, StationID: station, StationName: "station",
			GroupID: group, GroupName: "group", StartedAt: start.Add(offset), FinishedAt: start.Add(offset + time.Second),
			Status: "success", InputTokens: input, CachedTokens: cached,
			InputUsageStatus: status(inputStatus), CachedUsageStatus: status(cacheStatus),
		}
		if err := s.recordCodexRequest(record); err != nil {
			t.Fatal(err)
		}
	}
	write("reported-hit", "m", 1, 11, 0, ptr(100), ptr(80), "valid", "valid")
	write("missing-cache", "m", 1, 11, time.Minute, ptr(300), nil, "valid", "missing")
	write("missing-input", "m", 1, 11, 2*time.Minute, nil, nil, "missing", "missing")
	write("zero-input", "m", 1, 11, 3*time.Minute, ptr(0), ptr(1), "valid", "valid")
	write("invalid-cache", "m", 1, 11, 4*time.Minute, ptr(50), nil, "valid", "invalid")
	write("over-cache", "m", 1, 11, 5*time.Minute, ptr(10), ptr(12), "valid", "valid")
	write("next-minute-boundary", "m", 1, 11, 5*time.Minute+29*time.Second, ptr(100), ptr(50), "valid", "valid")
	write("other-combination", "other", 2, 22, 6*time.Minute, ptr(100), ptr(50), "valid", "valid")
	write("outside", "m", 1, 11, -16*time.Minute, ptr(400), ptr(400), "valid", "valid")
	failed := responses.RequestRecord{
		ID: "failed", Protocol: "responses", Model: "m", StationID: 1, StationName: "station",
		GroupID: 11, GroupName: "group", StartedAt: start.Add(7 * time.Minute), FinishedAt: start.Add(7*time.Minute + time.Second), Status: "error",
		InputTokens: ptr(100), CachedTokens: ptr(100), InputUsageStatus: status("valid"), CachedUsageStatus: status("valid"),
	}
	if err := s.recordCodexRequest(failed); err != nil {
		t.Fatal(err)
	}
	// Unknown identity stays out of real-time samples even with a matching hostname.
	if _, err := s.db.Exec(`INSERT INTO codex_relay_requests
		(id, model, group_id, group_name, started_at, finished_at, status)
		VALUES ('legacy-cache', 'm', 11, 'group', ?, ?, 'success')`, start, start.Add(8*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO codex_relay_request_details
		(request_id, protocol, node, station_id, station_name, input_tokens, cached_tokens)
		VALUES ('legacy-cache', 'responses', ?, 1, 'station', 200, NULL)`, s.node); err != nil {
		t.Fatal(err)
	}
	invalid, missing := "invalid", "missing"
	transition := responses.RequestRecord{
		ID: "status-transition", Protocol: "responses", Model: "m", GroupID: 11, GroupName: "group",
		StartedAt: start, Status: "running", InputUsageStatus: &invalid, CachedUsageStatus: &invalid,
	}
	if err := s.recordCodexRequest(transition); err != nil {
		t.Fatal(err)
	}
	transition.InputUsageStatus, transition.CachedUsageStatus = &missing, &missing
	if err := s.recordCodexRequest(transition); err != nil {
		t.Fatal(err)
	}
	var inputState, cacheState string
	if err := s.db.QueryRow(`SELECT input_status, cached_status FROM codex_relay_request_usage WHERE request_id = 'status-transition'`).Scan(&inputState, &cacheState); err != nil || inputState != "invalid" || cacheState != "invalid" {
		t.Fatalf("missing usage update overwrote previously observed invalid status: %q / %q, %v", inputState, cacheState, err)
	}

	h := newHandler(s, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	call := func(path string, result any) {
		t.Helper()
		response := callWeb(h, httptest.NewRequest(http.MethodGet, path, nil), cookie)
		if response.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, response.Code, response.Body.String())
		}
		if err := json.Unmarshal(response.Body.Bytes(), result); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
	}
	query := url.Values{
		"minutes": {"15"}, "as_of": {asOf.Format(time.RFC3339Nano)}, "page_size": {"3"},
	}
	filter, err := parseCodexCacheFilter(query, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.codexCacheStats(t.Context(), filter); err != nil {
		t.Fatalf("read cache stats: %v", err)
	}
	var result codexCacheResult
	call("/api/codex/overview/cache?"+query.Encode(), &result)
	if result.AsOf != asOf || result.Summary.Requests != 8 || result.Summary.CacheSamples != 5 ||
		result.Summary.InputTokens != "610" || result.Summary.CachedTokens != "192" ||
		result.Summary.InputMissing != 1 || result.Summary.CacheMissing != 2 ||
		result.Summary.CacheAssumedZero != 1 || result.Summary.InvalidUsage != 1 || result.Summary.CacheExceedsInput != 2 {
		t.Fatalf("cache summary = %+v", result.Summary)
	}
	if result.Summary.CacheRate == nil || math.Abs(*result.Summary.CacheRate-192.0/610) > 1e-9 {
		t.Fatalf("cache rate = %v, want %g", result.Summary.CacheRate, 192.0/610)
	}
	if len(result.Trend) != 16 || len(result.Combinations) != 2 || result.Total != 2 ||
		result.Combinations[0].Model != "m" || result.Combinations[0].Requests != 7 || result.Combinations[1].Model != "other" {
		t.Fatalf("trend or combinations = %d / %+v (total %d)", len(result.Trend), result.Combinations, result.Total)
	}
	if result.Trend[11].Requests != 2 || result.Trend[11].CacheSamples != 2 {
		t.Fatalf("per-minute cache summary = %+v", result.Trend[11])
	}

	var combinations map[string]json.RawMessage
	call("/api/codex/overview/cache?view=combinations&"+query.Encode(), &combinations)
	if string(combinations["total"]) != "2" || combinations["combinations"] == nil || combinations["summary"] != nil || combinations["trend"] != nil || combinations["models"] != nil {
		t.Fatal("combination page should not include analysis or filters")
	}
	query.Set("model", "none")
	var empty codexCacheResult
	call("/api/codex/overview/cache?"+query.Encode(), &empty)
	if empty.Summary.Requests != 0 || empty.Summary.InputTokens != "0" || empty.Summary.CacheRate != nil || len(empty.Trend) != 16 {
		t.Fatal("empty analysis lost its time window or zero totals")
	}
	query.Set("model", "m")
	query.Set("station_id", "1")
	query.Set("group_id", "11")
	query.Set("protocol", "responses")
	query.Set("as_of", asOf.Format(time.RFC3339Nano))
	var page codexCacheRequestPage
	call("/api/codex/overview/cache/requests?"+query.Encode(), &page)
	if page.Total != 7 || len(page.Requests) != 3 || page.Requests[2].ID != "invalid-cache" ||
		page.Requests[0].ID != "next-minute-boundary" ||
		page.Requests[0].InputTokensStatus != "valid" || page.Requests[0].CachedTokensStatus != "valid" ||
		page.Requests[1].ID != "over-cache" || page.Requests[1].CachedTokensStatus != "valid" {
		t.Fatalf("cache request page = %+v", page)
	}
	query.Set("minute", start.Add(5*time.Minute).Truncate(time.Minute).Format(time.RFC3339))
	call("/api/codex/overview/cache/requests?"+query.Encode(), &page)
	if page.Total != 1 || len(page.Requests) != 1 || page.Requests[0].ID != "over-cache" {
		t.Fatalf("minute cache request page = %+v", page)
	}
}
