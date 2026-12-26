package relaygauge

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"relaygauge/internal/responses"
)

func TestAutoPelicanCodexClientsMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	s, _ := openRelayTestStore(t)
	fixture := newRequestRetryFixture(t, s, 1, 0, map[string]int{"gpt-5.1": 1, "gpt-5.2": 1, "gpt-5.4": 1, "gpt-5.6": 1})
	saved := fixture.station(t, "clients")
	station, group := saved.ID, saved.Groups[0].ID
	var routes []detectionTarget
	for _, model := range []string{"gpt-5.1", "gpt-5.2", "gpt-5.3", "gpt-5.4", "gpt-5.5", "gpt-5.6", "gpt-5.7", "gpt-5.8"} {
		routes = append(routes, detectionTarget{station, group, model})
	}
	setPelicanTestRoutes(t, s, routes...)
	at := time.Now().UTC()
	status := http.StatusOK
	proxy := responses.NewProxy(func(string) error { return nil }, func(_, model string) (responses.Upstream, error) {
		return responses.Upstream{StationID: station, GroupID: group, BaseURL: "https://unused.example/v1", APIKey: "fixture", Models: []string{model}}, nil
	}, relayTestTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"status":"completed","output":[]}`)), Request: r}, nil
	}))
	proxy.SetRecorder(func(record responses.RequestRecord) error {
		record.StartedAt = at.Add(-time.Second)
		if !record.FinishedAt.IsZero() {
			record.FinishedAt = at
		}
		return s.recordCodexRequest(record)
	})
	send := func(model, origin, agent string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"`+model+`"}`))
		req.Header.Set("Authorization", "Bearer fixture-client")
		req.Header.Set("Originator", origin)
		req.Header.Set("User-Agent", agent)
		w := httptest.NewRecorder()
		proxy.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("%s: %d %s", model, w.Code, w.Body.String())
		}
	}
	status = http.StatusBadRequest
	send("gpt-5.8", "codex-tui", "codex-tui/0.179.0")
	status = http.StatusOK
	send("gpt-5.4", "codex-tui", "codex-tui/0.179.0")
	send("gpt-5.3", "codex_vscode", "codex_vscode/0.179.0")
	send("gpt-5.2", "", "relaygauge-pelican/1")
	send("gpt-5.1", "codex_exec", "codex_exec/0.179.0")
	send("gpt-5.2", "codex_cli_rs", "codex_cli_rs/0.100.0")
	send("gpt-5.3", "codex-tui", "relaygauge-pelican/1")
	send("gpt-5.5", "codex_vscode", "codex_cli_rs/0.179.0")
	send("gpt-5.6", "codex-tui", "codex-tui/0.179.0")
	status = http.StatusBadRequest
	send("gpt-5.7", "codex_exec", "codex_exec/0.179.0")
	works := waitRequestRetryResults(t, s, map[string]string{"gpt-5.1": "success", "gpt-5.2": "success", "gpt-5.4": "success", "gpt-5.6": "success", "gpt-5.7": "error", "gpt-5.8": "error"})
	for _, work := range works {
		if work.Status == "error" && (len(work.PelicanReasons) != 1 || work.PelicanReasons[0] != "first") {
			t.Fatal("failed business request contributed to count")
		}
	}
	state, err := s.state()
	if err != nil || len(state.(benchmarkState).PelicanDemands) != 0 {
		t.Fatalf("unexpected pending client detections: %v", err)
	}
}
