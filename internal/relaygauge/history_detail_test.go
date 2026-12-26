package relaygauge

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// Signal when the HTTP reader starts watching for cancellation, without
// sleeping or inspecting the server's in-flight reads.
type detailReadContext struct {
	context.Context
	waiting func()
}

func (c detailReadContext) Done() <-chan struct{} {
	c.waiting()
	return c.Context.Done()
}

func TestHistoryDetailConcurrentMySQL(t *testing.T) {
	b := newReadBenchmark(t, 200)
	h, stop := b.handler(t, "node-b")
	defer stop()
	path := b.path("detail", 0)

	// Hold the only connection besides the node lease to force overlap.
	b.main.SetMaxOpenConns(2)
	hold := func() func() {
		t.Helper()
		conn, err := b.main.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		release := func() { conn.Close() }
		t.Cleanup(release)
		return release
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	start := func(ctx context.Context, url string, refresh bool) <-chan *httptest.ResponseRecorder {
		t.Helper()
		waiting := make(chan struct{})
		watch := detailReadContext{ctx, sync.OnceFunc(func() { close(waiting) })}
		r := httptest.NewRequestWithContext(watch, http.MethodGet, url, nil)
		if refresh {
			r.Header.Set("Cache-Control", "no-cache")
		}
		admin := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- callWeb(h, r, admin) }()
		select {
		case <-waiting:
		case <-ctx.Done():
			t.Fatal("detail reader did not start")
		}
		return done
	}
	check := func(w *httptest.ResponseRecorder, want int) {
		t.Helper()
		if w.Code != want {
			t.Fatalf("detail HTTP %d, want %d", w.Code, want)
		}
		if want == 200 && (!b.matches("detail", 0, w.Body.Bytes()) || w.Header().Get("Cache-Control") != "no-store") {
			t.Fatal("incorrect or cacheable detail")
		}
	}

	release := hold()
	b.config.meter.Drain()
	firstCtx, drop := context.WithCancel(ctx)
	defer drop()
	first := start(firstCtx, path, false)
	peer := start(ctx, path, false)
	other := start(ctx, path, false)
	check(callWeb(h, httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil), nil), 401)
	drop()
	check(<-first, 503)
	release()
	check(<-peer, 200)
	check(<-other, 200)
	shared := b.config.meter.Drain().Total.SQL
	check(<-start(ctx, path, false), 200)
	single := b.config.meter.Drain().Total.SQL
	if single == 0 || shared != single {
		t.Fatalf("overlapping detail reads used %d SQL, subsequent read used %d", shared, single)
	}

	// A refresh must start a new read, but two refreshes can share it.
	release = hold()
	old := start(ctx, path, false)
	fresh := start(ctx, path, true)
	again := start(ctx, path, true)
	release()
	check(<-old, 200)
	check(<-fresh, 200)
	check(<-again, 200)
	if got := b.config.meter.Drain().Total.SQL; got != 2*single {
		t.Fatalf("ordinary and refreshed details used %d SQL, want %d", got, 2*single)
	}

	// The fixture request succeeded on node-a. Neither filter matches it.
	release = hold()
	all := start(ctx, path, false)
	local := start(ctx, path+"&scope=current", false)
	failed := start(ctx, path+"&status=error", false)
	missing := start(ctx, "/api/codex/requests?id=missing", false)
	release()
	check(<-all, 200)
	check(<-local, 404)
	check(<-failed, 404)
	check(<-missing, 404)
}
