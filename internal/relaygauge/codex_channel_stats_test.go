package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"relaygauge/internal/responses"
)

func TestCodexChannelAPIAccessAndFilters(t *testing.T) {
	h := newHandler(nil, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	for _, route := range []string{"/api/codex/channel-stats", "/api/codex/channel-requests"} {
		if got := callWeb(h, httptest.NewRequest(http.MethodGet, route, nil), nil).Code; got != http.StatusUnauthorized {
			t.Errorf("GET %s without a session = %d", route, got)
		}
		if got := callWeb(h, httptest.NewRequest(http.MethodGet, route+"?node=current&station_id=0&group_id=0", nil), cookie).Code; got != http.StatusServiceUnavailable {
			t.Errorf("GET %s with a valid query and unavailable store = %d", route, got)
		}
		for _, query := range []string{
			"node=remote", "station_id=-1", "group_id=x", "protocol=guess", "from=2026-12-11",
			"from=2026-12-11T09:00:00Z&to=2026-12-11T09:00:00Z",
		} {
			if got := callWeb(h, httptest.NewRequest(http.MethodGet, route+"?"+query, nil), cookie).Code; got != http.StatusBadRequest {
				t.Errorf("GET %s?%s = %d", route, query, got)
			}
		}
	}
	for _, query := range []string{
		"before_time=2026-12-11T09:00:00.123456Z",
		"before_id=r-1",
		"before_time=&before_id=",
		"before_time=2026-12-11&before_id=r-1",
		"before_time=2026-12-11T09:00:00.123456789Z&before_id=r-1",
	} {
		if got := callWeb(h, httptest.NewRequest(http.MethodGet, "/api/codex/channel-requests?"+query, nil), cookie).Code; got != http.StatusBadRequest {
			t.Errorf("GET channel requests with invalid cursor %s = %d", query, got)
		}
	}
	for _, query := range []string{"page=0", "page_size=201", "status=success"} {
		if got := callWeb(h, httptest.NewRequest(http.MethodGet, "/api/codex/requests?"+query, nil), cookie).Code; got != http.StatusBadRequest {
			t.Errorf("GET requests with invalid pagination or status %s = %d", query, got)
		}
	}
}

func TestCodexChannelStatsMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	s, db := openRelayTestStore(t)
	start := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	var zero, input, cached, output, largerInput, otherCache, canceledOutput int64 = 0, 100, 50, 20, 300, 10, 8
	write := func(id, status string, offset, duration, firstByte time.Duration, in, out, hits *int64) {
		t.Helper()
		record := responses.RequestRecord{
			ID: id, Protocol: "responses", Model: "main", StationID: 11, StationName: "Original station",
			GroupID: 21, GroupName: "Original group", StartedAt: start.Add(offset),
			Status: status, InputTokens: in, OutputTokens: out, CachedTokens: hits,
		}
		if duration >= 0 {
			record.FinishedAt = record.StartedAt.Add(duration)
		}
		if firstByte >= 0 {
			record.FirstByteAt = record.StartedAt.Add(firstByte)
		}
		if id == "zero-output" {
			record.StationName, record.GroupName = "Renamed station", "Renamed group"
		}
		if err := s.recordCodexRequest(record); err != nil {
			t.Fatal(err)
		}
	}
	write("success", "success", 0, 2*time.Second, 0, &input, &output, &cached)
	write("error", "error", time.Second, 20*time.Second, -1, nil, nil, nil)
	write("canceled-after", "disconnected", 2*time.Second, 4*time.Second, 2*time.Second, &input, &canceledOutput, nil)
	write("canceled-before", "disconnected", 3*time.Second, 3*time.Second, -1, nil, nil, nil)
	write("running", "running", 4*time.Second, -1, 500*time.Millisecond, nil, &output, nil)
	write("zero-output", "success", 5*time.Second, 8*time.Second, time.Second, &largerInput, &zero, &otherCache)
	write("at-end", "success", 10*time.Second, time.Second, -1, &input, &output, nil)

	if _, err := db.Exec(`INSERT INTO codex_relay_requests
		(id, model, group_id, group_name, started_at, status) VALUES
		('legacy', 'historic', 31, 'Old group', ?, 'success'),
		('unmatched', 'Historic', NULL, '', ?, 'error'),
		('other-station', 'main', 21, 'Original group', ?, 'disconnected'),
		('other-protocol', 'main', 21, 'Original group', ?, 'running')`,
		start.Add(6*time.Second), start.Add(7*time.Second), start.Add(8*time.Second), start.Add(9*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO codex_relay_request_details
		(request_id, protocol, node, station_id, station_name, input_tokens, cached_tokens) VALUES
		('other-station', 'responses', ?, 12, 'Original station', 0, 0),
		('other-protocol', 'chat_completions', ?, 11, 'Original station', NULL, NULL)`, "other-"+s.node, s.node); err != nil {
		t.Fatal(err)
	}

	h := newHandler(s, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	get := func(path string, result any) {
		t.Helper()
		res := callWeb(h, httptest.NewRequest(http.MethodGet, path, nil), cookie)
		if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), result) != nil {
			t.Fatalf("GET %s = %d %s", path, res.Code, res.Body.String())
		}
	}
	for page, wantID := range map[string]string{"1": "unmatched", "2": "error"} {
		var failures codexRequestListResult
		get("/api/codex/requests?status=error&page_size=1&page="+page, &failures)
		if failures.Total != 2 || len(failures.Requests) != 1 || failures.Requests[0].ID != wantID {
			t.Fatalf("failed requests page %s = %+v", page, failures)
		}
	}
	filters := url.Values{
		"node": {"current"}, "model": {"main"}, "protocol": {"responses"},
		"from": {start.Format(time.RFC3339)}, "to": {start.Add(10 * time.Second).Format(time.RFC3339)},
	}
	var stats codexChannelStatsResult
	get("/api/codex/channel-stats?"+filters.Encode(), &stats)
	if len(stats.Channels) != 1 || !slices.Equal(stats.Models, []string{"Historic", "historic", "main"}) {
		t.Fatalf("filtered statistics = %+v", stats)
	}
	channel := stats.Channels[0]
	if channel.StationID != 11 || channel.GroupID != 21 || channel.StationName != "Renamed station" || channel.GroupName != "Renamed group" ||
		channel.Requests != 6 || channel.Success != 2 || channel.Failed != 1 || channel.Canceled != 2 || channel.Running != 1 ||
		channel.CacheSamples != 2 {
		t.Fatalf("channel = %+v", channel)
	}
	checkMetric := func(name string, got *float64, want float64) {
		t.Helper()
		if got == nil || math.Abs(*got-want) > 1e-9 {
			if got == nil {
				t.Errorf("%s = nil, want %v", name, want)
			} else {
				t.Errorf("%s = %v, want %v", name, *got, want)
			}
		}
	}
	checkMetric("success rate", channel.SuccessRate, 2.0/3)
	checkMetric("complete duration", channel.AvgDurationMS, 5000)
	checkMetric("first byte", channel.AvgFirstByteMS, 1000)
	checkMetric("output speed", channel.OutputTPS, 2)
	checkMetric("cache rate", channel.CacheRate, 0.15)

	filters.Set("station_id", "11")
	filters.Set("group_id", "21")
	var detail codexChannelRequestsResult
	get("/api/codex/channel-requests?"+filters.Encode(), &detail)
	if len(detail.Requests) != int(channel.Requests) || detail.HasMore || detail.Requests[0].ID != "zero-output" ||
		detail.Requests[0].OutputTPS == nil || *detail.Requests[0].OutputTPS != 0 || detail.Requests[5].ID != "success" {
		t.Fatalf("matching details = %+v", detail)
	}
	filters.Set("from", start.Add(time.Nanosecond).Format(time.RFC3339Nano))
	filters.Set("to", start.Add(time.Second+time.Nanosecond).Format(time.RFC3339Nano))
	get("/api/codex/channel-requests?"+filters.Encode(), &detail)
	if len(detail.Requests) != 1 || detail.Requests[0].ID != "error" {
		t.Fatalf("sub-microsecond window details = %+v", detail)
	}

	get("/api/codex/channel-stats?protocol=responses", &stats)
	got := make(map[[2]int64]codexChannelView)
	for _, channel := range stats.Channels {
		got[[2]int64{channel.StationID, channel.GroupID}] = channel
	}
	if len(got) != 4 || got[[2]int64{0, 31}].GroupName != "Old group" || got[[2]int64{0, 0}].Failed != 1 || got[[2]int64{11, 21}].Requests != 7 {
		t.Fatalf("all-node responses statistics = %+v", stats)
	}
	other := got[[2]int64{12, 21}]
	if other.Requests != 1 || other.Canceled != 1 || other.SuccessRate != nil || other.AvgDurationMS != nil || other.AvgFirstByteMS != nil ||
		other.OutputTPS != nil || other.CacheRate != nil || other.CacheSamples != 0 {
		t.Fatalf("cancel-only channel without token denominator = %+v", other)
	}
	get("/api/codex/channel-requests?station_id=0&group_id=31&protocol=responses", &detail)
	if len(detail.Requests) != 1 || detail.Requests[0].ID != "legacy" || detail.Requests[0].Protocol != nil {
		t.Fatalf("legacy Responses details = %+v", detail)
	}
	get("/api/codex/channel-stats?protocol=chat_completions", &stats)
	if len(stats.Channels) != 1 || stats.Channels[0].Running != 1 || stats.Channels[0].Requests != 1 {
		t.Fatalf("chat-only statistics = %+v", stats)
	}
	get("/api/codex/channel-requests?station_id=0&group_id=0", &detail)
	if len(detail.Requests) != 1 || detail.Requests[0].ID != "unmatched" {
		t.Fatalf("unmatched details = %+v", detail)
	}
	get("/api/codex/channel-requests?model=Historic", &detail)
	if len(detail.Requests) != 1 || detail.Requests[0].ID != "unmatched" {
		t.Fatalf("exact model details = %+v", detail)
	}
}

func TestCodexChannelRequestsPaginationMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	s, db := openRelayTestStore(t)
	if _, err := db.Exec(`INSERT INTO codex_relay_requests (id, model, group_name, started_at, status)
		WITH RECURSIVE numbers(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM numbers WHERE n < 102)
		SELECT CONCAT('r-', LPAD(n, 3, '0')), 'archived', '',
			IF(n = 1, '2026-12-11 09:00:00.123455', '2026-12-11 09:00:00.123456'), 'success' FROM numbers`); err != nil {
		t.Fatal(err)
	}
	h := newHandler(s, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	get := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		res := callWeb(h, httptest.NewRequest(http.MethodGet, path, nil), cookie)
		if res.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, res.Code, res.Body.String())
		}
		return res
	}
	var stats codexChannelStatsResult
	if err := json.Unmarshal(get("/api/codex/channel-stats").Body.Bytes(), &stats); err != nil || len(stats.Channels) != 1 || stats.Channels[0].Requests != 102 {
		t.Fatalf("complete history statistics = %+v, error %v", stats, err)
	}
	var page codexChannelRequestsResult
	window := url.Values{"from": {"2026-12-11T09:00:00Z"}, "to": {"2026-12-11T09:01:00Z"}}
	if err := json.Unmarshal(get("/api/codex/channel-requests?"+window.Encode()).Body.Bytes(), &page); err != nil || !page.HasMore || len(page.Requests) != 100 ||
		page.Requests[0].ID != "r-102" || page.Requests[99].ID != "r-003" {
		t.Fatalf("page 1 = %d requests, more %t, error %v", len(page.Requests), page.HasMore, err)
	}
	if _, err := db.Exec(`INSERT INTO codex_relay_requests (id, model, group_name, started_at, status) VALUES
		('r-999', 'archived', '', '2026-12-11 09:00:00.123457', 'success'),
		('r-009x', 'archived', '', '2026-12-11 09:00:00.123456', 'success'),
		('outside-window', 'older-model', '', '2026-12-11 08:59:59.999999', 'success')`); err != nil {
		t.Fatal(err)
	}
	last := page.Requests[len(page.Requests)-1]
	window.Set("before_time", last.StartedAt)
	window.Set("before_id", last.ID)
	if err := json.Unmarshal(get("/api/codex/channel-requests?"+window.Encode()).Body.Bytes(), &page); err != nil || page.HasMore || len(page.Requests) != 2 ||
		page.Requests[0].ID != "r-002" || page.Requests[1].ID != "r-001" {
		t.Fatalf("page 2 = %d requests, more %t, error %v", len(page.Requests), page.HasMore, err)
	}
	last = page.Requests[len(page.Requests)-1]
	window.Set("before_time", last.StartedAt)
	window.Set("before_id", last.ID)
	if got := get("/api/codex/channel-requests?" + window.Encode()).Body.String(); got != `{"requests":[],"has_more":false}` {
		t.Fatalf("cursor after the last row = %s", got)
	}
	window.Del("before_time")
	window.Del("before_id")
	window.Set("model", "missing-in-this-window")
	if err := json.Unmarshal(get("/api/codex/channel-stats?"+window.Encode()).Body.Bytes(), &stats); err != nil ||
		len(stats.Channels) != 0 || !slices.Equal(stats.Models, []string{"archived"}) {
		t.Fatalf("time-scoped model options = %+v, error %v", stats, err)
	}
	if body := get("/api/codex/requests").Body.String(); !strings.Contains(body, `"id":"r-999"`) || strings.Contains(body, `"id":"r-002"`) {
		t.Fatal("the request endpoint page does not return the latest requests")
	}
	var requestPage codexRequestListResult
	if err := json.Unmarshal(get("/api/codex/requests?page=2&page_size=50").Body.Bytes(), &requestPage); err != nil ||
		requestPage.Page != 2 || requestPage.PageSize != 50 || requestPage.Total != 105 || len(requestPage.Requests) != 50 {
		t.Fatalf("request page 2 = %+v, error %v", requestPage, err)
	}
}

func TestCodexChannelAndRequestAPIsUseIndependentConnectionMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	s, _ := openRelayTestStore(t)
	h := newHandler(s, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	s.connMu.Lock()
	defer s.connMu.Unlock()
	for _, path := range []string{"/api/codex/channel-stats", "/api/codex/channel-requests", "/api/codex/requests?page_size=10"} {
		t.Run(path, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			status := make(chan int, 1)
			go func() {
				request := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
				status <- callWeb(h, request, cookie).Code
			}()
			select {
			case code := <-status:
				if code != http.StatusOK {
					t.Fatalf("GET %s = %d while the work connection is busy", path, code)
				}
			case <-ctx.Done():
				t.Fatalf("GET %s waited for the work connection", path)
			}
		})
	}
}

func TestCodexChannelReadDeadlinePreservesWorkLeaseMySQL(t *testing.T) {
	s, _ := openRelayTestStore(t)
	var workConnectionID int64
	if err := s.withConnection(func(ctx context.Context, conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, "SELECT CONNECTION_ID()").Scan(&workConnectionID)
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	var readConnectionID int64
	err := s.withCodexChannelRead(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, "SELECT CONNECTION_ID()").Scan(&readConnectionID); err != nil {
			return err
		}
		var slept int
		return tx.QueryRowContext(ctx, "SELECT SLEEP(5)").Scan(&slept)
	})
	if !errors.Is(err, context.DeadlineExceeded) || readConnectionID == 0 || readConnectionID == workConnectionID {
		t.Fatalf("work MySQL connection %d, read connection %d, read error %v", workConnectionID, readConnectionID, err)
	}
	handler := newHandler(s, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	canceled, cancelRequest := context.WithCancel(t.Context())
	cancelRequest()
	request := httptest.NewRequestWithContext(canceled, http.MethodGet, "/api/codex/requests", nil)
	if code := callWeb(handler, request, cookie).Code; code != http.StatusServiceUnavailable {
		t.Fatalf("canceled request list read = %d", code)
	}
	if err := s.recordCodexRequest(responses.RequestRecord{
		ID: "after-read-timeout", Protocol: "responses", Model: "fixture", StartedAt: time.Now().UTC(), Status: "running",
	}); err != nil {
		t.Fatalf("work connection could not record a relay request after a read timeout: %v", err)
	}
	select {
	case <-s.lost():
		t.Fatal("the work connection lost its lease after a read timeout")
	default:
	}

	if err := s.withConnection(func(ctx context.Context, conn *sql.Conn) error {
		return releaseLock(ctx, conn, instanceLockPrefix+s.instanceID)
	}); err != nil {
		t.Fatal(err)
	}
	err = s.withCodexChannelRead(t.Context(), func(context.Context, *sql.Tx) error {
		return errors.New("read entered the transaction without an instance lease")
	})
	if !errors.Is(err, errStoreUnavailable) {
		t.Fatalf("channel read after lease loss = %v", err)
	}
}
