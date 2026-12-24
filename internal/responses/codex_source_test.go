package responses_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"relaygauge/internal/responses"
)

func TestResponsesRecordsCodexCLIUsage(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"status":"completed","output":[]}`)
	}))
	defer upstream.Close()
	for _, tc := range []struct {
		name, origin, agent string
		want                bool
	}{
		{"interactive", "codex-tui", "codex-tui/0.179.0", true},
		{"exec", "codex_exec", "codex_exec/0.179.0", true},
		{"legacy CLI", "codex_cli_rs", "codex_cli_rs/0.100.0", true},
		{"extension", "codex_vscode", "codex_vscode/0.179.0", false},
		{"pelican", "", "relaygauge-pelican/1", false},
		{"unmatched headers", "codex-tui", "relaygauge-pelican/1", false},
		{"missing origin", "", "codex-tui/0.179.0", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy := responses.NewProxy(func(string) error { return nil }, func(string, string) (responses.Upstream, error) {
				return responses.Upstream{BaseURL: upstream.URL, APIKey: "fixture", Models: []string{"gpt-5.4"}}, nil
			}, http.DefaultTransport)
			var records []responses.RequestRecord
			proxy.SetRecorder(func(record responses.RequestRecord) error { records = append(records, record); return nil })
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5.4"}`))
			req.Header.Set("Authorization", "Bearer fixture")
			req.Header.Set("Originator", tc.origin)
			req.Header.Set("User-Agent", tc.agent)
			w := httptest.NewRecorder()
			proxy.ServeHTTP(w, req)
			if w.Code != http.StatusOK || len(records) == 0 {
				t.Fatalf("response %d, records %d: %s", w.Code, len(records), w.Body.String())
			}
			for _, record := range records {
				if record.CodexCLI != tc.want {
					t.Fatalf("%s record CodexCLI=%v, want %v", record.Status, record.CodexCLI, tc.want)
				}
			}
		})
	}
}
