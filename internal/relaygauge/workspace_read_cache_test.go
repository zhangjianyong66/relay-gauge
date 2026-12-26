package relaygauge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const latencyReadPath = "/api/codex/overview/latency?kind=duration&minutes=15"

func TestWorkspaceReadCacheMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	s, db := openRelayTestStore(t)
	h := newHandler(s, false)
	admin := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	peer := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	read := func(path string, cookie *http.Cookie, want int64) {
		t.Helper()
		w := callWeb(h, httptest.NewRequest(http.MethodGet, path, nil), cookie)
		var result struct {
			Requests json.RawMessage   `json:"requests"`
			Samples  int64             `json:"samples"`
			Summary  codexCacheMetrics `json:"summary"`
		}
		if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Type") != "application/json; charset=utf-8" || json.Unmarshal(w.Body.Bytes(), &result) != nil {
			t.Fatalf("invalid overview response: %d", w.Code)
		}
		got := result.Samples
		switch path {
		case "/api/codex/overview/period?period=24h":
			var counts codexRequestSummary
			if err := json.Unmarshal(result.Requests, &counts); err != nil {
				t.Fatal(err)
			}
			got = counts.Total
		case "/api/codex/overview/cache":
			got = result.Summary.Requests
		}
		if got != want {
			t.Errorf("%s: got %d requests, want %d", path, got, want)
		}
	}
	paths := []string{latencyReadPath, "/api/codex/overview/period?period=24h", "/api/codex/overview/cache"}
	for _, path := range paths {
		read(path, admin, 0)
	}
	record := func(n int) {
		t.Helper()
		now := time.Now().UTC()
		codexOverviewFixture(t, s, fmt.Sprintf("sample-%d", n), now.Add(-2*time.Second), now.Add(-time.Second), "success", nil)
	}
	record(1)
	for _, path := range paths {
		if w := callWeb(h, httptest.NewRequest(http.MethodGet, path, nil), nil); w.Code != http.StatusUnauthorized {
			t.Errorf("anonymous read returned %d", w.Code)
		}
		read(path, peer, 0)
	}
	read(latencyReadPath+"&scope=current", peer, 1)
	read("/api/codex/overview/latency?minutes=15&kind=duration", peer, 0)
	if w := callWeb(h, newWebJSON("/api/logout", `{}`), peer); w.Code != http.StatusOK {
		t.Fatalf("logout: %d", w.Code)
	}
	if w := callWeb(h, httptest.NewRequest(http.MethodGet, latencyReadPath, nil), peer); w.Code != http.StatusUnauthorized {
		t.Fatalf("logged-out read: %d", w.Code)
	}
	peer = &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	read(latencyReadPath, peer, 0)
	group := saveCodexFixtureGroup(t, s, "read-cache", "gpt-5")
	run := saveCodexRouteTestWork(t, db, group, "gpt-5", "2026-12-07T00:00:00Z")
	for i, post := range []*http.Request{
		newWebJSON("/api/model-settings", `{"default_model":"gpt-5"}`),
		newWebJSON(fmt.Sprintf("/api/runs/%d/judgment", run), `{"judgment":"pass"}`),
		newWebJSON("/api/codex/quality", `{"policy":"strict"}`),
		newWebJSON("/api/notifications/reminder", `{"enabled":true,"interval_minutes":30}`),
	} {
		if i > 0 {
			record(i + 1)
		}
		if w := callWeb(h, post, admin); w.Code != http.StatusOK {
			t.Fatalf("%s: %d", post.URL.Path, w.Code)
		}
		for _, path := range paths {
			read(path, peer, int64(i+1))
		}
	}
}

// Exercise the post-auth HTTP boundary with a controllable JSON endpoint.
func overviewRead(cache *workspaceReadCache, req *http.Request, next http.HandlerFunc) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	cache.serve(w, req, next)
	return w
}

func overviewSample(n int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]int{"samples": n})
	}
}

func requireSample(t *testing.T, w *httptest.ResponseRecorder, want int) {
	t.Helper()
	var data struct {
		Samples int `json:"samples"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &data) != nil || data.Samples != want {
		t.Fatalf("HTTP %d, samples=%d, want 200 and %d", w.Code, data.Samples, want)
	}
}

func TestWorkspaceReadManualRefresh(t *testing.T) {
	var cache workspaceReadCache
	read := func(n int, manual bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, latencyReadPath, nil)
		if manual {
			r.Header.Add("Cache-Control", "private")
			r.Header.Add("Cache-Control", "max-age=0, No-Cache")
		}
		return overviewRead(&cache, r, overviewSample(n))
	}
	requireSample(t, read(1, false), 1)
	requireSample(t, read(2, true), 2)
	requireSample(t, read(3, false), 2)
}

func pendingOverviewRead(cache *workspaceReadCache, r *http.Request, next http.HandlerFunc) <-chan *httptest.ResponseRecorder {
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() { result <- overviewRead(cache, r, next) }()
	synctest.Wait()
	return result
}

func TestWorkspaceReadSharedDespiteFirstCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cache workspaceReadCache
		r := httptest.NewRequest(http.MethodGet, latencyReadPath, nil)
		ctx, cancel := context.WithCancel(r.Context())
		release := make(chan struct{})
		first := pendingOverviewRead(&cache, r.WithContext(ctx), func(w http.ResponseWriter, req *http.Request) {
			select {
			case <-req.Context().Done():
				writeError(w, http.StatusServiceUnavailable, "canceled")
			case <-release:
				overviewSample(1)(w, req)
			}
		})
		second := pendingOverviewRead(&cache, r, overviewSample(2))
		cancel()
		synctest.Wait()
		select {
		case <-first:
		default:
			t.Error("canceled caller still waiting")
		}
		close(release)
		requireSample(t, <-second, 1)
		requireSample(t, overviewRead(&cache, r, overviewSample(3)), 1)
	})
}

func TestWorkspaceReadRefreshSupersedesPendingRead(t *testing.T) {
	for _, kind := range []string{"manual", "configuration"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHandler(nil, false)
				h.store = &stubHTTPStore{}
				cache := &h.readCache
				r := httptest.NewRequest(http.MethodGet, latencyReadPath, nil)
				release := make(chan struct{})
				old := pendingOverviewRead(cache, r, func(w http.ResponseWriter, r *http.Request) { <-release; overviewSample(1)(w, r) })
				refresh := r.Clone(r.Context())
				if kind == "manual" {
					refresh.Header.Set("Cache-Control", "no-cache")
				} else {
					admin := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
					if res := callWeb(h, newWebJSON("/api/model-settings", `{"default_model":"gpt-5"}`), admin); res.Code != http.StatusOK {
						t.Errorf("save returned %d", res.Code)
					}
				}
				resume := make(chan struct{})
				fresh := pendingOverviewRead(cache, refresh, func(w http.ResponseWriter, r *http.Request) { <-resume; overviewSample(2)(w, r) })
				peer := pendingOverviewRead(cache, refresh, overviewSample(3))
				close(resume)
				synctest.Wait()
				close(release)
				<-old
				requireSample(t, <-fresh, 2)
				requireSample(t, <-peer, 2)
				requireSample(t, overviewRead(cache, r, overviewSample(4)), 2)
			})
		})
	}
}

func TestWorkspaceReadBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cache workspaceReadCache
		const item = 1 << 20
		payload := []byte(`"` + strings.Repeat("x", item-2) + `" `)
		put := func(path string, size int) {
			w := overviewRead(&cache, httptest.NewRequest(http.MethodGet, path, nil), func(w http.ResponseWriter, _ *http.Request) {
				writeBody(w, http.StatusOK, "application/json; charset=utf-8", payload[:size])
			})
			if w.Body.Len() != size {
				t.Fatal("large response was truncated")
			}
		}
		read := func(path string) *httptest.ResponseRecorder {
			return overviewRead(&cache, httptest.NewRequest(http.MethodGet, path, nil), overviewSample(2))
		}
		put(latencyReadPath, item+1)
		requireSample(t, read(latencyReadPath), 2)
		path := func(i int) string { return fmt.Sprintf("/api/codex/overview/cache?station_id=%d", i) }
		for i := 1; i <= 63; i++ {
			put(path(i), item)
		}
		if read(path(1)).Body.Len() != item {
			t.Fatal("1 MiB item not retained")
		}
		put("/api/codex/overview/period?period=today", item)
		put("/api/codex/overview/period?period=24h", item)
		if read(path(1)).Body.Len() != item {
			t.Fatal("recent item evicted before older one")
		}
		requireSample(t, read(path(2)), 2)
	})
}

func TestWorkspaceReadFreshness(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cache workspaceReadCache
		read := func(path string, n int) *httptest.ResponseRecorder {
			return overviewRead(&cache, httptest.NewRequest(http.MethodGet, path, nil), overviewSample(n))
		}
		const period = "/api/codex/overview/period?period=today"
		const analysis = "/api/codex/overview/cache"
		for _, path := range []string{latencyReadPath, period, analysis} {
			requireSample(t, read(path, 1), 1)
		}
		pending := latencyReadPath + "&scope=current"
		release := make(chan struct{})
		slow := pendingOverviewRead(&cache, httptest.NewRequest(http.MethodGet, pending, nil), func(w http.ResponseWriter, r *http.Request) { <-release; overviewSample(1)(w, r) })
		time.Sleep(5 * time.Second)
		current := pendingOverviewRead(&cache, httptest.NewRequest(http.MethodGet, pending, nil), overviewSample(2))
		close(release)
		<-slow
		requireSample(t, <-current, 2)
		requireSample(t, read(latencyReadPath, 2), 2)
		for _, path := range []string{period, analysis} {
			requireSample(t, read(path, 2), 1)
		}
		time.Sleep(10 * time.Second)
		for _, path := range []string{period, analysis} {
			requireSample(t, read(path, 3), 3)
		}
	})
}

func TestWorkspaceReadOnlySuccessfulJSON(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		mime, body string
	}{
		{"unavailable", 503, "application/json; charset=utf-8", `{"error":"unavailable"}`},
		{"non-json", 200, "text/plain", "unavailable"},
		{"incomplete", 200, "application/json; charset=utf-8", `{"samples":`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cache workspaceReadCache
			r := httptest.NewRequest(http.MethodGet, latencyReadPath, nil)
			w := overviewRead(&cache, r, func(w http.ResponseWriter, _ *http.Request) { writeBody(w, tc.status, tc.mime, []byte(tc.body)) })
			if w.Code != tc.status || w.Body.String() != tc.body {
				t.Fatal("original response was changed")
			}
			requireSample(t, overviewRead(&cache, r, overviewSample(2)), 2)
		})
	}
}

func TestWorkspaceReadPanicStaysInHTTPBoundary(t *testing.T) {
	var cache workspaceReadCache
	r := httptest.NewRequest(http.MethodGet, latencyReadPath, nil)
	func() {
		defer func() {
			if recover() != http.ErrAbortHandler {
				t.Error("missing handler abort")
			}
		}()
		overviewRead(&cache, r, func(w http.ResponseWriter, r *http.Request) { overviewSample(1)(w, r); panic(http.ErrAbortHandler) })
	}()
	requireSample(t, overviewRead(&cache, r, overviewSample(2)), 2)
}

func TestWorkspaceReadAbandoned(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cache workspaceReadCache
		r := httptest.NewRequest(http.MethodGet, latencyReadPath, nil)
		ctx, cancel := context.WithCancel(r.Context())
		stopped := make(chan struct{})
		pending := pendingOverviewRead(&cache, r.WithContext(ctx), func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
			close(stopped)
			overviewSample(1)(w, r)
		})
		cancel()
		synctest.Wait()
		select {
		case <-stopped:
		default:
			t.Fatal("abandoned read still running")
		}
		if w := <-pending; w.Body.Len() != 0 {
			t.Error("wrote response to canceled caller")
		}
		requireSample(t, overviewRead(&cache, r, overviewSample(2)), 2)
	})
}

func TestWorkspaceReadBypass(t *testing.T) {
	var cache workspaceReadCache
	for _, path := range []string{
		"/api/state", "/api/runs/1/preview", "/api/codex/relay-settings", "/api/codex/routes", "/api/group-rankings",
		"/api/codex/requests", "/api/codex/channel-stats", "/api/codex/overview", "/api/codex/overview/cache/requests", "/api/codex/overview/period/requests",
	} {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		requireSample(t, overviewRead(&cache, r, overviewSample(1)), 1)
		requireSample(t, overviewRead(&cache, r, overviewSample(2)), 2)
	}
	r := httptest.NewRequest(http.MethodGet, latencyReadPath, nil)
	requireSample(t, overviewRead(&cache, r, overviewSample(1)), 1)
	requireSample(t, overviewRead(&cache, httptest.NewRequest(http.MethodHead, latencyReadPath, nil), overviewSample(2)), 2)
	requireSample(t, overviewRead(&cache, httptest.NewRequest(http.MethodGet, latencyReadPath+"&x=%FF%", nil), overviewSample(3)), 3)
	var other workspaceReadCache
	requireSample(t, overviewRead(&other, r, overviewSample(4)), 4)
}
