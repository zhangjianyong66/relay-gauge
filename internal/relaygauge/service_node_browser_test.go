package relaygauge

import (
	"crypto/rand"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"relaygauge/internal/responses"
)

// This fixture exposes only synthetic observer events on two disposable HTTPS
// servers. The sessions, shared store, EventSource and page are the real ones.
func checkServiceNodeBrowser(t *testing.T) {
	db := newTestDatabase(t)
	key := make([]byte, 32)
	rand.Read(key)
	target := enrollTestDatabase(t, db, key)
	password := rand.Text()
	entries := []serviceNode{{ID: strings.Repeat("a", 32), Name: "A"}, {ID: strings.Repeat("b", 32), Name: "B"}}
	var servers []*httptest.Server
	for i, entry := range entries {
		s, err := startTestStoreOnNode(t, db, target, key, entry.ID)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.close)
		s.serviceNodes = entries
		h := newTestHandler(t, s, password, true)
		started := time.Now().UTC().Add(-time.Second)
		codexOverviewFixture(t, s, "history-"+entry.Name, started, started, "success", codexOverviewTokens(int64(i+1)))
		h.activeRequests.update(responses.RequestRecord{ID: "live-" + entry.Name, Model: "live-" + entry.Name, Protocol: "responses", StartedAt: started, Status: "running"})
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/fixture/event" {
				h.ServeHTTP(w, r)
				return
			}
			if r.Method != http.MethodPost || r.Header.Get("Origin") != entries[i].URL || !h.active(sessionToken(r)) {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			record := responses.RequestRecord{ID: "sample", Model: "sample", Protocol: "responses", StartedAt: started, Status: "running"}
			switch r.URL.RawQuery {
			case "start":
			case "progress":
				record.ReceivedBytes = 123
				record.FirstByteAt = time.Now()
				record.LastOutputAt = record.FirstByteAt
			case "finish":
				record.Status = "success"
				record.FinishedAt = time.Now()
			default:
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			h.activeRequests.update(record)
			w.WriteHeader(http.StatusNoContent)
		}))
		// Register immediately: setup of the other node can fail before StartTLS.
		t.Cleanup(server.Close)
		t.Cleanup(server.CloseClientConnections) // unblock any remaining SSE handlers first
		port := server.Listener.Addr().(*net.TCPAddr).Port
		entries[i].URL = fmt.Sprintf("https://%s.example:%d", strings.ToLower(entry.Name), port)
		servers = append(servers, server)
	}
	for _, server := range servers {
		// Chromium's initial untrusted certificate probe includes peer addresses.
		server.Config.ErrorLog = log.New(io.Discard, "", 0)
		server.StartTLS()
	}
	cmd := exec.CommandContext(t.Context(), os.Getenv("RELAYGAUGE_TEST_PYTHON"), "-B", "scripts/accept-service-nodes.py", entries[0].URL, entries[1].URL)
	cmd.Dir = "../.."
	cmd.Env = append(workbenchEnvironment(), "DEBUG=", "PWDEBUG=", "PYTHONOPTIMIZE=")
	cmd.Stdin = strings.NewReader(password)
	cmd.Stdout = os.Stdout // only sanitized summaries; never forward browser diagnostics
	if err := cmd.Run(); err != nil {
		t.Fatalf("service node browser: %v", err)
	}
}
