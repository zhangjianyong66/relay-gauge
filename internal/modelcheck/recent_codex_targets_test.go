package modelcheck

import (
	"context"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"modelcheck/internal/responses"
)

func TestRecentCodexTargetsMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	s, _ := openRelayTestStore(t)
	until := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	at := until.Add(-8 * time.Minute)
	station, group := int64(11), int64(22)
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
	check := func(window time.Duration, want ...detectionTarget) {
		t.Helper()
		var got []detectionTarget
		err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
			var err error
			got, err = recentCodexTargets(ctx, tx, until.Add(-window), until)
			return err
		})
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("window %s: got %+v, %v; want %+v", window, got, err, want)
		}
	}
	check(10 * time.Minute)
	status = http.StatusBadRequest
	send("gpt-5.8", "codex-tui", "codex-tui/0.179.0")
	check(10 * time.Minute)
	status = http.StatusOK
	send("gpt-5.4", "codex-tui", "codex-tui/0.179.0")
	send("gpt-5.3", "codex_vscode", "codex_vscode/0.179.0")
	send("gpt-5.2", "", "modelcheck-pelican/1")
	check(10*time.Minute, detectionTarget{11, 22, "gpt-5.4"})
	check(5 * time.Minute)
	at = until.Add(-5 * time.Minute)
	send("gpt-5.1", "codex_exec", "codex_exec/0.179.0")
	send("gpt-5.2", "codex_cli_rs", "codex_cli_rs/0.100.0")
	send("gpt-5.3", "codex-tui", "modelcheck-pelican/1")
	send("gpt-5.5", "codex_vscode", "codex_cli_rs/0.179.0")
	at = until
	send("gpt-5.6", "codex-tui", "codex-tui/0.179.0")
	check(5*time.Minute, detectionTarget{11, 22, "gpt-5.1"}, detectionTarget{11, 22, "gpt-5.2"})

	at = until.Add(-time.Minute)
	send("gpt-5.1", "codex-tui", "codex-tui/0.179.0")
	group = 23
	send("gpt-5.1", "codex_exec", "codex_exec/0.179.0")
	station, group = 12, 24
	send("gpt-5.1", "codex_exec", "codex_exec/0.179.0")
	status = http.StatusBadRequest
	send("gpt-5.7", "codex_exec", "codex_exec/0.179.0")
	check(5*time.Minute, detectionTarget{11, 22, "gpt-5.1"}, detectionTarget{11, 22, "gpt-5.2"},
		detectionTarget{11, 23, "gpt-5.1"}, detectionTarget{12, 24, "gpt-5.1"})
}
