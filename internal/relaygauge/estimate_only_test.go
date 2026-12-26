package relaygauge

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/responses"
)

func TestEstimateOnlyBillingAcrossNodesMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := make([]byte, 32)
	target := enrollTestDatabase(t, db, key)
	var management, inference atomic.Int32
	start := func(node string) *benchmarkHandler {
		s, err := startTestStoreOnNode(t, db, target, key, node)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.close)
		h := newHandler(s, false)
		mockPersonal(t, h.relay, func(*http.Request) (int, string) { management.Add(1); return 403, "" })
		h.responses.SetTransportOverride(relayTestTransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/v1/responses" {
				t.Error("unexpected upstream path")
			}
			n := inference.Add(1)
			usage := `,"usage":{"input_tokens":100,"output_tokens":10,"input_tokens_details":{"cached_tokens":0},"cost":99,"currency":"USD"}`
			if n == 2 {
				usage = ""
			}
			header := http.Header{"Content-Type": {"application/json"}}
			header.Set(responses.NewAPIRequestIDHeader, fmt.Sprintf("fixture-%d", n))
			return &http.Response{StatusCode: 200, Header: header, Body: io.NopCloser(strings.NewReader(`{"status":"completed","output":[]` + usage + `}`)), Request: r}, nil
		}))
		return h
	}
	a := start("node-a")
	s := a.workspace
	const model = "gpt-6.2-astra"
	group := saveCodexFixtureGroup(t, s, "estimate", model)
	saveCodexRoutePassingWork(t, s, db, group, model)
	if err := s.saveCodexModelRoute(model, group); err != nil {
		t.Fatal(err)
	}
	client, _, err := s.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	send := func(h *benchmarkHandler) {
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.2-astra","stream":false}`))
		req.Header.Set("Authorization", "Bearer "+client)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("proxy status %d", w.Code)
		}
	}
	send(a)
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM codex_relay_billing").Scan(&count); err != nil || count != 0 {
		t.Fatalf("new jobs %d: %v", count, err)
	}
	// A due legacy row with an expired lease must survive startup untouched.
	if _, err := db.Exec(`INSERT INTO codex_relay_billing(request_id,status,next_at,lease_owner,lease_until,provider,connection_id,station_id,account_id_hash,remote_key_id)
 SELECT request_id,'retrying',UTC_TIMESTAMP(), 'old',UTC_TIMESTAMP()-INTERVAL 1 SECOND,provider,connection_id,s.station_id,account_id_hash,remote_key_id FROM codex_relay_request_costs JOIN codex_relay_request_stations s USING(request_id)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO codex_relay_billing_metadata(request_id,billing_request_id,billing_source) SELECT request_id,upstream_id,id_source FROM codex_relay_request_upstreams`); err != nil {
		t.Fatal(err)
	}
	b := start("node-b")
	send(b)
	s.close()
	a = start("node-a")
	send(a)
	// Simulate a fleet rollback to this estimate-only baseline on the same DB.
	a.workspace.close()
	b.workspace.close()
	a, b = start("node-a"), start("node-b")
	send(b)
	time.Sleep(2200 * time.Millisecond) // exceed the retired poll interval
	if err := db.QueryRow(`SELECT COUNT(*) FROM codex_relay_billing`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("queue size %d: %v", count, err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM codex_relay_billing WHERE status='retrying' AND lease_owner='old' AND lease_version=0 AND attempt=0`).Scan(&count); err != nil || count != 1 || management.Load() != 0 || inference.Load() != 4 {
		t.Fatalf("unchanged jobs %d, management %d, inference %d: %v", count, management.Load(), inference.Load(), err)
	}
	period, err := a.workspace.codexPeriod(t.Context(), "", "all", "", "", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if period.Requests.Success != 4 || period.Unestimated != 1 || period.Estimated != 3 || len(period.Estimates) != 1 || period.Estimates[0] != (codexPeriodEstimate{Currency: "USD", Amount: "0.0036", Requests: 3}) {
		t.Fatalf("period %+v", period)
	}
	items, err := b.workspace.listCodexRequests()
	if err != nil || len(items) != 4 {
		t.Fatalf("history %d: %v", len(items), err)
	}
	for _, item := range items {
		if item.UpstreamRequest == nil || item.UpstreamRequest.ID == "" || item.Status != "success" || item.FinishedAt == nil || item.Estimate == nil {
			t.Fatal("terminal snapshot missing")
		}
		if item.UpstreamRequest.ID == "fixture-2" {
			if item.Estimate.Amount != nil || item.Estimate.Reason == nil || *item.Estimate.Reason != "usage_missing" {
				t.Fatal("missing usage not preserved")
			}
		} else if item.Estimate.Amount == nil || *item.Estimate.Amount != "0.0012" {
			t.Fatal("expected captured estimate, not reported cost")
		}
	}
}
