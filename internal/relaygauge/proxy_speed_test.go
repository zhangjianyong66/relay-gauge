package relaygauge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

type speedTransport func(*http.Request) (*http.Response, error)

func (f speedTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestProxySpeedTest(t *testing.T) {
	calls := 0
	var callsMu sync.Mutex
	var body *strings.Reader
	transport := speedTransport(func(r *http.Request) (*http.Response, error) {
		callsMu.Lock()
		calls++
		call := calls
		callsMu.Unlock()
		if r.URL.Host != "speed.cloudflare.com" || r.URL.Scheme != "https" || !r.Close || r.Header.Get("Authorization") != "" {
			t.Fatal("unexpected probe")
		}
		code := 200
		if call == 1 {
			code = 302
		}
		return &http.Response{StatusCode: code, Body: io.NopCloser(body), Header: http.Header{"Location": {"https://other.example"}}}, nil
	})
	body = strings.NewReader("")
	lat := runSpeedTest(t.Context(), transport, "latency")
	callsMu.Lock()
	if calls != 3 || lat.Successes != 2 || lat.Error != "" {
		callsMu.Unlock()
		t.Fatal(lat)
	}
	callsMu.Unlock()
	body = strings.NewReader(strings.Repeat("a", speedDownloadBytes+100))
	down := runSpeedTest(t.Context(), transport, "download")
	callsMu.Lock()
	if calls != 4 || down.Successes != 1 || down.Bytes != speedDownloadBytes || body.Len() != 100 || down.BytesPerSecond <= 0 {
		callsMu.Unlock()
		t.Fatal(down)
	}
	callsMu.Unlock()
	if short := runSpeedTest(t.Context(), transport, "download"); short.Successes != 0 || short.Error != "下载中断" || short.BytesPerSecond != 0 {
		t.Fatal(short)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	runSpeedTest(ctx, transport, "latency")
	callsMu.Lock()
	defer callsMu.Unlock()
	if calls != 5 {
		t.Fatal("unexpected dispatch")
	}
}

func TestProxyLatencySamplesRunInParallel(t *testing.T) {
	var mu sync.Mutex
	allStarted := make(chan struct{})
	active, peak := 0, 0
	transport := speedTransport(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		active++
		if active > peak {
			peak = active
		}
		if active == 3 {
			close(allStarted)
		}
		mu.Unlock()
		// Release the samples only once all three requests overlap.
		select {
		case <-allStarted:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
		mu.Lock()
		active--
		mu.Unlock()
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	result := runSpeedTest(ctx, transport, "latency")
	if elapsed := time.Since(started); elapsed >= 100*time.Millisecond {
		t.Fatalf("three latency samples took %s, expected parallel execution", elapsed)
	}
	if peak != 3 || result.Samples != 3 || result.Successes != 3 {
		t.Fatalf("peak concurrency = %d, result = %+v", peak, result)
	}
}

func TestProxySpeedConcurrencyLimit(t *testing.T) {
	jobs := make(map[string]string, speedLatencyConcurrency)
	for i := 0; i < speedLatencyConcurrency-1; i++ {
		jobs[fmt.Sprintf("node-%d", i)] = "latency"
	}
	if speedTestBusy(jobs, "new-node", "latency") {
		t.Fatal("latency batch rejected before reaching its concurrency limit")
	}
	jobs["last-node"] = "latency"
	if !speedTestBusy(jobs, "new-node", "latency") {
		t.Fatal("latency batch accepted beyond its concurrency limit")
	}
	if !speedTestBusy(jobs, "node-0", "latency") {
		t.Fatal("duplicate node test was accepted")
	}
	if !speedTestBusy(jobs, "new-node", "download") {
		t.Fatal("download test overlapped with latency tests")
	}
}

func TestProxySpeedSubscriptionMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := []byte("01234567890123456789012345678901")
	target := enrollTestDatabase(t, db, key)
	s, err := startTestStore(t, db, target, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	const original = "https://subscription.example/private"
	s.proxySubscriptionFetcher = func(ctx context.Context, url string) ([]byte, error) {
		if url != original {
			return nil, errors.New("fetch failed")
		}
		return []byte("http://127.0.0.1:1"), nil
	}
	view, err := s.createProxySubscription(t.Context(), proxySubscriptionInput{Name: "first", URL: original})
	if err != nil || len(view.Nodes) != 1 {
		t.Fatalf("create failed: %v", err)
	}
	id := view.Subscriptions[0].ID
	node := view.Nodes[0]
	if node.SubscriptionID == nil || *node.SubscriptionID != id {
		t.Fatal("missing subscription")
	}
	_, err = s.updateProxySubscription(t.Context(), id, proxySubscriptionInput{Name: "new", AutoRefreshHours: 12})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.refreshProxySubscription(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if _, err = s.measureSpeed(t.Context(), node.ID, "latency"); err != nil {
		t.Fatal(err)
	}
	view, err = s.updateProxySubscription(t.Context(), id, proxySubscriptionInput{Name: "new", URL: "https://other.example/private"})
	if err != nil || view.Subscriptions[0].Status != "error" || len(view.Nodes) != 1 || view.Nodes[0].Latency == nil || view.Nodes[0].Latency.Samples != 3 || view.Nodes[0].Download != nil {
		t.Fatalf("refresh or speed persistence failed: %v", err)
	}
	if err = s.deleteProxySubscription(id); err != nil {
		t.Fatal(err)
	}
	var count int
	if err = db.QueryRow("SELECT COUNT(*) FROM proxy_speed_results").Scan(&count); err != nil || count != 0 {
		t.Fatal("stale speed result", err)
	}
}
