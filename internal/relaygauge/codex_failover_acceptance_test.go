package relaygauge

import (
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"relaygauge/internal/responses"
)

func freezeCodexRouteForTest(t *testing.T, db *sql.DB, model string, groupID int64) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), `INSERT INTO codex_model_route_health
		(model, group_id, failure_count, frozen_at, frozen_until, freeze_reason, updated_at)
		VALUES (?, ?, 0, UTC_TIMESTAMP(6), DATE_ADD(UTC_TIMESTAMP(6), INTERVAL 5 MINUTE), 'http', UTC_TIMESTAMP(6))
		ON DUPLICATE KEY UPDATE failure_count=0, window_started_at=NULL, frozen_at=VALUES(frozen_at),
		frozen_until=VALUES(frozen_until), freeze_reason=VALUES(freeze_reason), updated_at=VALUES(updated_at)`, model, groupID); err != nil {
		t.Fatal(err)
	}
}

func TestCodexFailoverProxyEntrypointsMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	store, db := openRelayTestStore(t)
	const (
		responsesModel = "gpt-6.3-astra"
		chatModel      = "gpt-5.5"
	)
	primary := saveCodexFixtureGroup(t, store, "failover-primary", responsesModel, chatModel)
	backup := saveCodexFixtureGroup(t, store, "failover-backup", responsesModel, chatModel)
	for _, groupID := range []int64{primary, backup} {
		for _, model := range []string{responsesModel, chatModel} {
			saveCodexRoutePassingWork(t, store, db, groupID, model)
		}
	}
	for _, model := range []string{responsesModel, chatModel} {
		if err := store.saveCodexModelChannels(model, []int64{primary, backup}); err != nil {
			t.Fatal(err)
		}
	}
	clientKey, _, err := store.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}

	var callsMu sync.Mutex
	calls := map[string][]string{"primary": {}, "backup": {}}
	newUpstream := func(name, groupName string, fail bool) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, readErr := io.ReadAll(r.Body)
			if readErr != nil {
				t.Errorf("read %s upstream body: %v", name, readErr)
			}
			callsMu.Lock()
			calls[name] = append(calls[name], string(body))
			callsMu.Unlock()
			if r.Host != groupName+".fixture.example" || r.Method != http.MethodPost {
				t.Errorf("%s upstream request = %s %s host=%q", name, r.Method, r.URL.Path, r.Host)
			}
			if fail {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"error":{"message":"primary fixture failure"}}`)
				return
			}
			if r.URL.Path == "/v1/responses" {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"type\":\"response.created\",\"response\":{\"id\":\"fallback\"}}\n\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"fallback\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"fallback\"}}\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"chatcmpl-fallback","object":"chat.completion","model":"gpt-5.5","choices":[{"index":0,"message":{"role":"assistant","content":"fallback"},"finish_reason":"stop"}]}`)
		}))
	}
	primaryUpstream := newUpstream("primary", "failover-primary", true)
	backupUpstream := newUpstream("backup", "failover-backup", false)
	t.Cleanup(primaryUpstream.Close)
	t.Cleanup(backupUpstream.Close)
	addresses := map[string]string{
		"failover-primary.fixture.example": strings.TrimPrefix(primaryUpstream.URL, "http://"),
		"failover-backup.fixture.example":  strings.TrimPrefix(backupUpstream.URL, "http://"),
	}
	transport := relayTestTransport(func(r *http.Request) (*http.Response, error) {
		address, ok := addresses[r.URL.Host]
		if !ok || r.URL.Scheme != "https" {
			return nil, fmt.Errorf("unexpected failover upstream %q", r.URL)
		}
		out := r.Clone(r.Context())
		out.Host = r.URL.Host
		out.URL.Scheme = "http"
		out.URL.Host = address
		return http.DefaultTransport.RoundTrip(out)
	})
	h := newHandler(store, false)
	h.responses = responses.NewProxy(store.authorizeCodexKey, store.responsesUpstream, transport)
	h.responses.SetTransportOverride(transport)
	h.responses.SetRecorder(store.recordCodexRequest)
	proxy := httptest.NewServer(h)
	t.Cleanup(proxy.Close)
	client := proxy.Client()
	post := func(t *testing.T, path, body string) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, proxy.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+clientKey)
		req.Header.Set("Content-Type", "application/json")
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode, string(data)
	}
	assertCalls := func(t *testing.T, wantPrimary, wantBackup []string) {
		t.Helper()
		callsMu.Lock()
		defer callsMu.Unlock()
		if fmt.Sprint(calls["primary"]) != fmt.Sprint(wantPrimary) || fmt.Sprint(calls["backup"]) != fmt.Sprint(wantBackup) {
			t.Fatalf("upstream calls = primary=%v backup=%v, want primary=%v backup=%v", calls["primary"], calls["backup"], wantPrimary, wantBackup)
		}
	}

	responsesFailure := `{"model":"gpt-6.3-astra","stream":true,"label":"responses-primary-failure"}`
	responsesFallback := `{"model":"gpt-6.3-astra","stream":true,"label":"responses-backup-success"}`
	if status, body := post(t, "/v1/responses", responsesFailure); status != http.StatusTooManyRequests || !strings.Contains(body, "upstream_error") {
		t.Fatalf("Responses primary failure = HTTP %d %q", status, body)
	}
	assertCalls(t, []string{responsesFailure}, nil)
	freezeCodexRouteForTest(t, db, responsesModel, primary)
	if status, body := post(t, "/v1/responses", responsesFallback); status != http.StatusOK || !strings.Contains(body, "response.completed") {
		t.Fatalf("Responses fallback = HTTP %d %q", status, body)
	}
	assertCalls(t, []string{responsesFailure}, []string{responsesFallback})

	chatFailure := `{"model":"gpt-5.5","messages":[{"role":"user","content":"chat-primary-failure"}],"stream":false}`
	chatFallback := `{"model":"gpt-5.5","messages":[{"role":"user","content":"chat-backup-success"}],"stream":false}`
	if status, body := post(t, "/v1/chat/completions", chatFailure); status != http.StatusTooManyRequests || !strings.Contains(body, "upstream_error") {
		t.Fatalf("Chat primary failure = HTTP %d %q", status, body)
	}
	assertCalls(t, []string{responsesFailure, chatFailure}, []string{responsesFallback})
	freezeCodexRouteForTest(t, db, chatModel, primary)
	if status, body := post(t, "/v1/chat/completions", chatFallback); status != http.StatusOK || !strings.Contains(body, "fallback") {
		t.Fatalf("Chat fallback = HTTP %d %q", status, body)
	}
	assertCalls(t, []string{responsesFailure, chatFailure}, []string{responsesFallback, chatFallback})

	rows, err := store.listCodexRequests()
	if err != nil {
		t.Fatal(err)
	}
	foundRouteSnapshot := false
	for _, row := range rows {
		if row.Model == chatModel {
			foundRouteSnapshot = true
			if row.RoutePosition == nil || *row.RoutePosition != 2 || row.RouteSwitched == nil || !*row.RouteSwitched {
				t.Fatalf("Chat fallback route snapshot = %+v", row)
			}
			break
		}
	}
	if !foundRouteSnapshot {
		t.Fatalf("Chat fallback request record is missing from %+v", rows)
	}
	callsMu.Lock()
	backupBodies := append([]string(nil), calls["backup"]...)
	callsMu.Unlock()
	if len(backupBodies) != 2 {
		t.Fatalf("backup calls = %v, want two successful fallback calls", backupBodies)
	}
	if strings.Contains(backupBodies[1], "chat-primary-failure") {
		t.Fatal("failed Chat request body was copied to the backup channel")
	}
}
