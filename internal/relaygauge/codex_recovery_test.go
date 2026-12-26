package relaygauge

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"relaygauge/internal/responses"
)

func TestCodexShutdownMySQL(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			s, _ := openRelayTestStore(t)
			ready := make(chan struct{})
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "data: first\n\n")
					w.(http.Flusher).Flush()
				}
				close(ready)
				<-r.Context().Done()
			}))
			defer up.Close()
			h := newHandler(s, false)
			h.responses = responses.NewProxy(func(string) error { return nil }, func(string, string) (responses.Upstream, error) {
				return responses.Upstream{BaseURL: up.URL + "/v1", APIKey: "test"}, nil
			}, http.DefaultTransport)
			h.responses.SetRecorder(func(record responses.RequestRecord) error {
				if record.Status != "running" {
					time.Sleep(30 * time.Millisecond)
				}
				return s.recordCodexRequest(record)
			})
			base, stop := context.WithCancelCause(t.Context())
			defer stop(nil)
			server := httptest.NewUnstartedServer(h)
			server.Config.BaseContext = func(net.Listener) context.Context { return base }
			server.Start()
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, "POST", server.URL+"/v1/responses", strings.NewReader(fmt.Sprintf(`{"model":"gpt-5","input":"x","stream":%t}`, stream)))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer test")
			req.Header.Set("Content-Type", "application/json")
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				res, err := server.Client().Do(req)
				if err == nil {
					io.Copy(io.Discard, res.Body)
					res.Body.Close()
				}
			}()
			select {
			case <-ready:
			case <-finished:
				t.Fatal("relay returned before upstream")
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if err := h.relays.shutdown(server.Config, stop, 20*time.Millisecond); err != nil {
				t.Fatal(err)
			}
			if h.relays.enter() {
				t.Fatal("accepted after shutdown")
			}
			items, err := s.listCodexRequests()
			if err != nil || len(items) != 1 || items[0].Status != "interrupted" || items[0].FinishedAt == nil || items[0].Error != responses.ErrServiceStopping.Error() {
				t.Fatalf("shutdown %+v %v", items, err)
			}
			<-finished
		})
	}
}

func TestCodexRecoveryMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := bytes.Repeat([]byte{73}, 32)
	target := enrollTestDatabase(t, db, key)
	open := func() *store {
		s, err := startTestStore(t, db, target, key)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.close)
		return s
	}
	a, b := open(), open()
	rec := responses.RequestRecord{StartedAt: time.Now().UTC().Add(-time.Hour), Model: "gpt-5", Status: "running", Protocol: "responses"}
	write := func(s *store, id, status string) {
		t.Helper()
		r := rec
		r.ID = id
		r.Status = status
		if status != "running" {
			r.FinishedAt = r.StartedAt.Add(time.Second)
		}
		if err := s.recordCodexRequest(r); err != nil {
			t.Fatal(err)
		}
	}
	write(a, "active", "running")
	write(a, "ok", "success")
	write(a, "client", "disconnected")
	write(a, "failed", "error")
	write(b, "lost", "running")
	write(b, "late", "running")
	write(a, "rollback", "running")
	bad := rec
	bad.ID = "rollback"
	bad.Status = "success"
	bad.Protocol = strings.Repeat("x", 33)
	bad.FinishedAt = time.Now().UTC()
	if err := a.recordCodexRequest(bad); err == nil {
		t.Fatal("expected terminal rollback")
	}
	b.close()
	waitForRequestUnlock(t, db, "lost")
	scan := func(prev map[string]time.Time) map[string]time.Time {
		t.Helper()
		next, n, err := a.recoverCodexBatch(t.Context(), prev)
		if err != nil || n != 0 {
			t.Fatalf("premature recovery %v %d", err, n)
		}
		return next
	}
	seen := scan(scan(nil))
	if len(seen) != 3 || seen["lost"].IsZero() || seen["rollback"].IsZero() || seen["late"].IsZero() {
		t.Fatalf("unexpected candidates %v", seen)
	}
	write(a, "late", "success")
	for id := range seen {
		seen[id] = time.Now().Add(-time.Minute)
	}
	seen["active"] = time.Now().Add(-time.Minute)
	type result struct {
		n   int64
		err error
	}
	results := make(chan result, 2)
	for _, s := range []*store{a, open()} {
		go func() { _, n, err := s.recoverCodexBatch(t.Context(), seen); results <- result{n, err} }()
	}
	x, y := <-results, <-results
	if x.err != nil || y.err != nil || x.n+y.n != 2 {
		t.Fatalf("concurrent recovery %d %d %v %v", x.n, y.n, x.err, y.err)
	}
	if len(scan(seen)) != 0 {
		t.Fatal("recovered twice")
	}
	items, err := a.listCodexRequests()
	if err != nil || len(items) != 7 {
		t.Fatalf("list %v %v", items, err)
	}
	for _, item := range items {
		if item.ID == "lost" || item.ID == "rollback" {
			if item.Status != "interrupted" || item.FinishedAt != nil || item.DurationMS != nil || item.Billing.Status == "in_progress" {
				t.Fatalf("lost %+v", item)
			}
		}
	}
	stats, err := a.listCodexChannelStats(t.Context(), codexChannelFilter{})
	if err != nil || len(stats.Channels) != 1 {
		t.Fatalf("stats %+v %v", stats, err)
	}
	c := stats.Channels[0]
	if c.Interrupted != 2 || c.Canceled != 1 || c.Running != 0 || c.Success != 2 || c.Failed != 1 || c.SuccessRate == nil || *c.SuccessRate != 2.0/3 {
		t.Fatalf("counts %+v", c)
	}
	write(a, "lost", "disconnected")
	stats, err = a.listCodexChannelStats(t.Context(), codexChannelFilter{})
	if err != nil || stats.Channels[0].Interrupted != 1 || stats.Channels[0].Canceled != 2 {
		t.Fatalf("late result %+v %v", stats, err)
	}
}
