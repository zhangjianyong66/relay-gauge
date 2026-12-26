package relaygauge

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"relaygauge/internal/logging"
)

// One handler per service node. All active workspace sessions currently have
// the same administrator permissions; never use a session token as a key.
type workspaceReadCache struct {
	mu        sync.Mutex
	entries   map[workspaceReadKey]*list.Element
	lru       list.List
	used      int
	nextSweep time.Time
	flights   map[workspaceReadKey]*workspaceReadFlight
}

type workspaceReadKey [sha256.Size]byte

type workspaceReadEntry struct {
	key     workspaceReadKey
	body    []byte
	expires time.Time
}

const (
	workspaceReadBudget  = 64 << 20
	workspaceReadMaxItem = 1 << 20
	// Reserve space for a fixed-size key, map slot, list node and entry.
	workspaceReadOverhead = 256
)

func (c *workspaceReadCache) remove(element *list.Element) {
	entry := c.lru.Remove(element).(*workspaceReadEntry)
	delete(c.entries, entry.key)
	c.used -= cap(entry.body) + workspaceReadOverhead
}

func (c *workspaceReadCache) invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = nil
	c.lru.Init()
	c.used = 0
	c.flights = nil
}

func (c *workspaceReadCache) lookup(key workspaceReadKey, refresh bool, now time.Time) []byte {
	// Sweep on demand, never schedule background work. Every hit also
	// checks its own deadline, regardless of the sweep interval.
	if !now.Before(c.nextSweep) {
		for _, element := range c.entries {
			if !now.Before(element.Value.(*workspaceReadEntry).expires) {
				c.remove(element)
			}
		}
		c.nextSweep = now.Add(time.Second)
	}
	if element := c.entries[key]; element != nil {
		entry := element.Value.(*workspaceReadEntry)
		if !refresh && now.Before(entry.expires) {
			c.lru.MoveToFront(element)
			return entry.body
		}
		c.remove(element)
	}
	return nil
}

func workspaceReadTTL(path string) time.Duration {
	switch path {
	case "/api/codex/requests", "/api/codex/overview/live", "/api/codex/overview/latency":
		return 5 * time.Second
	case "/api/codex/channel-stats", "/api/codex/overview/trend", "/api/codex/overview/period", "/api/codex/overview/cache":
		return 15 * time.Second
	}
	return 0
}

const workspaceJSON = "application/json; charset=utf-8"

func workspaceRefresh(r *http.Request) bool {
	for _, line := range r.Header.Values("Cache-Control") {
		for directive := range strings.SplitSeq(line, ",") {
			if strings.EqualFold(strings.TrimSpace(directive), "no-cache") {
				return true
			}
		}
	}
	return false
}

// Allow only non-streaming writeJSON handlers whose result depends solely
// on this node, the shared admin permission and the full parsed query.
// Do not opt in credentials, work bodies, routing decisions or details.
func (c *workspaceReadCache) serve(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
	path := r.URL.EscapedPath()
	ttl := workspaceReadTTL(path)
	if r.Method != http.MethodGet || ttl == 0 {
		next(w, r)
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || query.Has("snapshot") ||
		path == "/api/codex/requests" && (query.Get("summary") != "1" || query.Has("id")) ||
		path == "/api/codex/channel-stats" && !query.Has("page") && !query.Has("page_size") && !query.Has("minutes") {
		next(w, r)
		return
	}
	if r.Context().Err() != nil {
		return
	}
	key := workspaceReadKey(sha256.Sum256([]byte(path + "?" + query.Encode())))
	refresh := workspaceRefresh(r)
	c.mu.Lock()
	now := time.Now()
	if body := c.lookup(key, refresh, now); body != nil {
		c.mu.Unlock()
		writeBody(w, http.StatusOK, workspaceJSON, body)
		return
	}
	flight := c.flights[key]
	// A manual refresh can join another refresh, not an older ordinary read.
	if flight == nil || !now.Before(flight.expires) || refresh && !flight.refresh {
		if c.flights == nil {
			c.flights = make(map[workspaceReadKey]*workspaceReadFlight)
		}
		// Each caller observes its own deadline. Only the last cancellation
		// stops the shared query; the store still enforces its own timeout.
		ctx, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
		flight = &workspaceReadFlight{
			done: make(chan struct{}), cancel: cancel, refresh: refresh, expires: now.Add(ttl),
			result: workspaceReadResponse{header: make(http.Header), requestID: logging.RequestIDFromWriter(w)},
		}
		c.flights[key] = flight
		// The shared reader doesn't need the first caller's cookies or body.
		read := (&http.Request{Method: http.MethodGet, URL: r.URL}).Clone(ctx)
		go c.load(key, flight, read, next)
	}
	flight.waiters++
	c.mu.Unlock()
	c.wait(w, r.Context(), key, flight)
}

func (c *workspaceReadCache) wait(w http.ResponseWriter, ctx context.Context, key workspaceReadKey, flight *workspaceReadFlight) {
	select {
	case <-ctx.Done():
		c.mu.Lock()
		flight.waiters--
		last := flight.waiters == 0
		if last && c.flights[key] == flight {
			delete(c.flights, key)
		}
		c.mu.Unlock()
		if last {
			flight.cancel()
		}
	case <-flight.done:
		if ctx.Err() != nil {
			return
		}
		if flight.panicValue != nil {
			panic(flight.panicValue)
		}
		result := &flight.result
		writeBody(w, result.status, result.header.Get("Content-Type"), result.body)
	}
}

type workspaceReadFlight struct {
	refresh    bool
	expires    time.Time
	done       chan struct{}
	cancel     context.CancelFunc
	waiters    int
	result     workspaceReadResponse
	panicValue any
}

// Preserve net/http's panic handling even though the read runs separately.
func (f *workspaceReadFlight) run(r *http.Request, next http.HandlerFunc) {
	defer func() { f.panicValue = recover() }()
	next(&f.result, r)
}

func (c *workspaceReadCache) load(key workspaceReadKey, flight *workspaceReadFlight, r *http.Request, next http.HandlerFunc) {
	defer flight.cancel()
	defer close(flight.done)
	result := &flight.result
	flight.run(r, next)
	cacheable := flight.panicValue == nil && result.status == http.StatusOK && result.header.Get("Content-Type") == workspaceJSON &&
		len(result.body) <= workspaceReadMaxItem && json.Valid(result.body)
	c.mu.Lock()
	defer c.mu.Unlock()
	// Detached reads still answer their original callers, but can never
	// replace a newer snapshot after refresh, mutation or cancellation.
	if c.flights[key] != flight {
		return
	}
	delete(c.flights, key)
	if cacheable && time.Now().Before(flight.expires) {
		if c.entries == nil {
			c.entries = make(map[workspaceReadKey]*list.Element)
		}
		c.used += cap(result.body) + workspaceReadOverhead
		for c.used > workspaceReadBudget {
			c.remove(c.lru.Back())
		}
		c.entries[key] = c.lru.PushFront(&workspaceReadEntry{key: key, body: result.body, expires: flight.expires})
	}
}

type workspaceReadResponse struct {
	header    http.Header
	requestID string
	status    int
	body      []byte
}

func (r *workspaceReadResponse) Header() http.Header      { return r.header }
func (r *workspaceReadResponse) LoggingRequestID() string { return r.requestID }
func (r *workspaceReadResponse) WriteHeader(status int)   { r.status = status }
func (r *workspaceReadResponse) Write(p []byte) (int, error) {
	r.body = append(r.body, p...)
	return len(p), nil
}

func workspaceMutation(r *http.Request) bool {
	if r.Method != http.MethodPost && r.Method != http.MethodDelete {
		return false
	}
	path := r.URL.EscapedPath()
	switch path {
	case "/api/login", "/api/logout", "/api/models", "/api/codex/key/reveal",
		"/api/relay/sync/browser/claim", "/api/relay/quotes/browser/claim",
		"/api/notifications/read-all", "/api/notifications/feishu/test":
		return false
	}
	return strings.HasPrefix(path, "/api/") && !(strings.HasPrefix(path, "/api/notifications/") && strings.HasSuffix(path, "/read"))
}

type workspaceMutationWriter struct {
	http.ResponseWriter
	cache *workspaceReadCache
}

func (w *workspaceMutationWriter) LoggingRequestID() string {
	return logging.RequestIDFromWriter(w.ResponseWriter)
}

func (w *workspaceMutationWriter) WriteHeader(status int) {
	// Invalidate before the client can observe a successful write and reload.
	if status >= 200 && status < 300 {
		w.cache.invalidate()
	}
	w.ResponseWriter.WriteHeader(status)
}
