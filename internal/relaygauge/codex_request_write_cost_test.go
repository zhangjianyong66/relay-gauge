package relaygauge

import (
	"bytes"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"relaygauge/internal/dbtraffic"
	"relaygauge/internal/responses"
)

func meteredRequestStore(t *testing.T, db *sql.DB) (*store, *dbtraffic.Meter) {
	t.Helper()
	key := bytes.Repeat([]byte{73}, 32)
	config := preflightTestTarget(t, db)
	config.Target = enrollTestDatabase(t, db, key)
	config.meter = new(dbtraffic.Meter)
	pool, err := config.openPool(false, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })
	s, err := startTestStoreOnNode(t, pool, config.Target, key, "write-node")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	return s, config.meter
}

func TestCodexRequestWriteCostMySQL(t *testing.T) {
	db := newTestDatabase(t)
	s, meter := meteredRequestStore(t, db)
	const model = "gpt-6.2-astra"
	group := saveCodexFixtureGroup(t, s, "write-cost", model)
	saveCodexRoutePassingWork(t, s, db, group, model)
	if err := s.saveCodexModelRoute(model, group); err != nil {
		t.Fatal(err)
	}
	clientKey, _, err := s.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	h := newHandler(s, false)
	calls := 0
	var beforeUpstream dbtraffic.Sample
	h.responses.SetTransportOverride(relayTestTransport(func(r *http.Request) (*http.Response, error) {
		beforeUpstream = meter.Drain()
		calls++
		const reply = `{"status":"completed","output":[],"usage":{"input_tokens":100000,"output_tokens":10000,"total_tokens":110000,"input_tokens_details":{"cached_tokens":0},"cost":0.29,"currency":"USD"}}`
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(reply)), Request: r}, nil
	}))
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.2-astra","reasoning":{"effort":"low"},"input":[]}`))
	request.Header.Set("Authorization", "Bearer "+clientKey)
	request.Header.Set("Idempotency-Key", "fixture-retry")
	meter.Drain()
	result := callWeb(h, request, nil)
	afterUpstream := meter.Drain()
	if result.Code != http.StatusOK || calls != 1 {
		t.Fatalf("relay HTTP %d, upstream calls %d", result.Code, calls)
	}
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	history := callWeb(h, httptest.NewRequest(http.MethodGet, "/api/codex/requests?scope=current", nil), cookie)
	var page codexRequestListResult
	if history.Code != http.StatusOK || json.Unmarshal(history.Body.Bytes(), &page) != nil || len(page.Requests) != 1 {
		t.Fatal("expected one request in history")
	}
	item := page.Requests[0]
	if item.Status != "success" || item.FinishedAt == nil || item.FirstByteAt == nil || item.Model != model || item.GroupID != group ||
		item.StationName == nil || *item.StationName != "write-cost" || item.RoutePosition == nil || item.EgressMode != "direct" ||
		item.ReasoningEffort == nil || *item.ReasoningEffort != "low" || item.RetryAttempt != 1 || item.RetryGroup == nil ||
		item.UpstreamRequest == nil || item.UpstreamRequest.HTTPStatus != http.StatusOK || item.TotalTokens == nil || *item.TotalTokens != 110000 ||
		item.CostAmount == nil || *item.CostAmount != "0.29" || item.Estimate == nil || item.Estimate.Amount == nil || *item.Estimate.Amount != "1.2" {
		t.Fatal("incomplete route, terminal details or estimate")
	}
	// Compare the request and pricing contributions across both sides of forwarding.
	var sql, traffic int64
	for i, sample := range []dbtraffic.Sample{beforeUpstream, afterUpstream} {
		var attempts, size int64
		for _, row := range sample.Rows {
			if row.Business == "requests" || row.Business == "cost" {
				attempts += row.SQL
				size += row.Sent + row.Received
			}
		}
		t.Logf("write-cost: window=%d SQL=%d bytes=%d", i, attempts, size)
		if attempts == 0 || size == 0 {
			t.Fatal("missing snapshot traffic")
		}
		sql += attempts
		traffic += size
	}
	if sql > 20 || traffic > 10000 {
		t.Error("request snapshots exceed the per-relay traffic budget")
	}
}

// A failed selection transaction must leave acceptance durable and allow the
// terminal snapshot to fill in the route without forwarding the request again.
func TestCodexRequestRouteRollbackMySQL(t *testing.T) {
	db := newTestDatabase(t)
	// Reject the selected position until the first upstream call. The constraint
	// exercises a real statement failure after earlier snapshot writes.
	for _, query := range []string{
		`CREATE TABLE available_positions (id INT UNSIGNED PRIMARY KEY) ENGINE=InnoDB`,
		`CREATE TABLE codex_relay_request_routes (
			request_id VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
			position INT UNSIGNED NULL, auto_switched BOOLEAN NOT NULL, route_reason TEXT NULL,
			FOREIGN KEY (position) REFERENCES available_positions(id)) ENGINE=InnoDB`,
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	s, meter := meteredRequestStore(t, db)
	h := newHandler(s, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	history := func() []codexRelayRequestView {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, "/api/codex/requests?scope=current", nil)
		request.Header.Set("Cache-Control", "no-cache")
		result := callWeb(h, request, cookie)
		var page codexRequestListResult
		if result.Code != http.StatusOK || json.Unmarshal(result.Body.Bytes(), &page) != nil {
			t.Fatal("failed to read request history")
		}
		return page.Requests
	}
	calls := 0
	multiplier := "0.5"
	h.responses = responses.NewProxy(func(string) error { return nil }, func(_, model string) (responses.Upstream, error) {
		mode := "direct"
		if calls == 1 {
			mode = "pending" // Only finalized at completion.
		}
		return responses.Upstream{BaseURL: "https://fixture.example/v1", Models: []string{model},
			StationID: 1, StationName: "station", GroupID: 2, GroupName: "group", RoutePosition: 1,
			EgressMode: mode, CostSnapshot: responses.CostSnapshot{StationID: 1, Currency: "USD",
				InputPricePerMillion: "2", OutputPricePerMillion: "5", GroupMultiplier: &multiplier}}, nil
	}, relayTestTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		beforeForward := meter.Drain()
		if calls == 1 {
			if beforeForward.Total.Failed != 1 {
				t.Fatal("expected a failed route write before forwarding")
			}
			if _, err := db.Exec(`INSERT INTO available_positions VALUES (1)`); err != nil {
				t.Fatal(err)
			}
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Request: r,
			Body: io.NopCloser(strings.NewReader(`{"status":"completed","output":[],"usage":{"input_tokens":100000,"output_tokens":0}}`))}, nil
	}))
	h.responses.SetRecorder(s.recordCodexRequest)
	clientKey := rand.Text()
	for i, wantMode := range []string{"direct", "unselected", "direct"} {
		attempt := i + 1
		meter.Drain()
		request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5","reasoning":{"effort":"low"}}`))
		request.Header.Set("Authorization", "Bearer "+clientKey)
		request.Header.Set("Idempotency-Key", "fixture-retry")
		result := callWeb(h, request, nil)
		rows := history()
		if result.Code != http.StatusOK || calls != attempt || len(rows) != attempt {
			t.Fatalf("attempt %d: HTTP %d, calls %d, rows %d", attempt, result.Code, calls, len(rows))
		}
		item := rows[0]
		if item.Status != "success" || item.GroupID != 2 || item.StationID == nil || *item.StationID != 1 ||
			item.RoutePosition == nil || *item.RoutePosition != 1 || item.ReasoningEffort == nil || *item.ReasoningEffort != "low" ||
			item.RetryAttempt != attempt || item.Estimate == nil || item.Estimate.Amount == nil || *item.Estimate.Amount != "0.1" {
			t.Fatalf("attempt %d lost route, retry audit or pricing", attempt)
		}
		if item.EgressMode != wantMode {
			t.Fatalf("attempt %d has incorrect terminal egress", attempt)
		}
	}
}
