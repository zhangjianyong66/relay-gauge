package responses

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type idleTimeoutRoundTripper func(*http.Request) (*http.Response, error)

func (roundTrip idleTimeoutRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return roundTrip(request)
}

// Each chunk arrives after one interval. After the last one the upstream
// stays silent until the proxy cancels, unless it explicitly ends the stream.
type timeoutBody struct {
	ctx      context.Context
	interval time.Duration
	chunks   []string
	end      bool
}

func (b *timeoutBody) Read(p []byte) (int, error) {
	if len(b.chunks) == 0 {
		if b.end {
			return 0, io.EOF
		}
		<-b.ctx.Done()
		return 0, b.ctx.Err()
	}
	select {
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	case <-time.After(b.interval):
		chunk := b.chunks[0]
		b.chunks = b.chunks[1:]
		return copy(p, chunk), nil
	}
}

func (*timeoutBody) Close() error { return nil }

type timeoutRecorder struct {
	*httptest.ResponseRecorder
	deadline time.Time
}

func (w *timeoutRecorder) SetWriteDeadline(deadline time.Time) error {
	w.deadline = deadline
	return nil
}

func TestProxyUpstreamTimeouts(t *testing.T) {
	if upstreamIdleTimeout != 3*time.Minute || responsesTimeout != 30*time.Minute {
		t.Fatalf("default timeouts = idle %s total %s", upstreamIdleTimeout, responsesTimeout)
	}
	const heartbeat = ": ping\n\n"
	const completed = "data: {\"type\":\"response.completed\"}\n\n"
	const done = "data: [DONE]\n\n"
	for _, tc := range []struct {
		name                    string
		idle, total             time.Duration
		chat, stream, noHeaders bool
		transportTimeout        bool
		interval, disconnect    time.Duration
		chunks                  []string
		end                     bool
		elapsed                 time.Duration
		status, kind, message   string
	}{
		{
			name: "default idle waiting for headers", noHeaders: true, stream: true,
			elapsed: 3 * time.Minute, status: "error", kind: "upstream_idle_timeout", message: "上游连续 3 分钟未返回响应数据。",
		},
		{
			name: "custom idle waiting for headers", idle: 25 * time.Millisecond, noHeaders: true,
			elapsed: 25 * time.Millisecond, status: "error", kind: "upstream_idle_timeout", message: "上游连续 25 毫秒未返回响应数据。",
		},
		{
			name: "silent JSON after bytes", chat: true, idle: 3 * time.Second, interval: 2 * time.Second, chunks: []string{"{"},
			elapsed: 5 * time.Second, status: "error", kind: "upstream_idle_timeout", message: "上游连续 3 秒未返回响应数据。",
		},
		{
			name: "silent SSE after heartbeats", stream: true, idle: 3 * time.Second, interval: 2 * time.Second, chunks: []string{heartbeat, heartbeat},
			elapsed: 7 * time.Second, status: "error", kind: "upstream_idle_timeout", message: "上游连续 3 秒未返回响应数据。",
		},
		{
			name: "continuous Responses SSE", stream: true, idle: 3 * time.Second, interval: 2 * time.Second, chunks: []string{heartbeat, heartbeat, completed},
			elapsed: 6 * time.Second, status: "success",
		},
		{
			name: "long inference gap below configured idle timeout", stream: true, idle: 3 * time.Minute,
			interval: 150 * time.Second, chunks: []string{heartbeat, completed},
			elapsed: 5 * time.Minute, status: "success",
		},
		{
			name: "continuous Chat SSE", chat: true, stream: true, idle: 3 * time.Second, interval: 2 * time.Second, chunks: []string{heartbeat, heartbeat, done}, end: true,
			elapsed: 6 * time.Second, status: "success",
		},
		{
			name: "client disconnect", stream: true, interval: time.Second, chunks: []string{heartbeat}, disconnect: 2 * time.Second,
			elapsed: 2 * time.Second, status: "disconnected", message: "客户端在成功终态前断开。",
		},
		{
			name: "upstream disconnect", stream: true, interval: time.Second, chunks: []string{heartbeat}, end: true,
			elapsed: time.Second, status: "error", kind: "stream", message: "上游在成功终态前结束事件流。",
		},
		{
			name: "upstream Chat error event is not replaced by later idle timeout", chat: true, stream: true,
			idle: 3 * time.Second, interval: time.Second, chunks: []string{"event: error\ndata: {\"error\":{\"code\":\"synthetic_failure\"}}\n\n"},
			elapsed: 4 * time.Second, status: "error", kind: "business", message: "synthetic_failure",
		},
		{
			name: "total before headers", total: 4 * time.Second, noHeaders: true,
			elapsed: 4 * time.Second, status: "error", kind: "upstream_timeout", message: "上游请求超过 4 秒总时限。",
		},
		{
			name: "default total during JSON", idle: 31 * time.Minute,
			elapsed: 30 * time.Minute, status: "error", kind: "upstream_timeout", message: "上游请求超过 30 分钟总时限。",
		},
		{
			name: "heartbeats cannot extend total", stream: true, chat: true, idle: 3 * time.Second, total: 5 * time.Second,
			interval: 2 * time.Second, chunks: []string{heartbeat, heartbeat},
			elapsed: 5 * time.Second, status: "error", kind: "upstream_timeout", message: "上游请求超过 5 秒总时限。",
		},
		{
			name: "transport timeout before total", noHeaders: true, transportTimeout: true,
			status: "error", kind: "timeout", message: "等待上游响应超时。",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var latest RequestRecord
				var health HealthResult
				proxy := NewProxy(func(string) error { return nil }, func(string, string) (Upstream, error) {
					return Upstream{BaseURL: "https://upstream.example/v1", Health: func(h HealthResult) { health = h }}, nil
				}, idleTimeoutRoundTripper(func(r *http.Request) (*http.Response, error) {
					if tc.transportTimeout {
						return nil, context.DeadlineExceeded
					}
					if tc.noHeaders {
						<-r.Context().Done()
						return nil, r.Context().Err()
					}
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {r.Header.Get("Accept")}},
						Body: &timeoutBody{ctx: r.Context(), interval: tc.interval, chunks: tc.chunks, end: tc.end}}, nil
				}))
				proxy.SetTimeouts(tc.idle, tc.total)
				proxy.SetRecorder(func(record RequestRecord) error { latest = record; return nil })
				path, body := "/v1/responses", `{"model":"gpt-5"}`
				if tc.chat {
					path = "/v1/chat/completions"
				}
				if tc.stream {
					body = `{"model":"gpt-5","stream":true}`
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if tc.disconnect > 0 {
					time.AfterFunc(tc.disconnect, cancel)
				}
				req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer client-key")
				w := &timeoutRecorder{ResponseRecorder: httptest.NewRecorder()}
				start := time.Now()
				proxy.ServeHTTP(w, req)
				if elapsed := time.Since(start); elapsed != tc.elapsed || latest.Status != tc.status || latest.Error != tc.message {
					t.Fatalf("elapsed %v, status %q, reason %q", elapsed, latest.Status, latest.Error)
				}
				if health.Outcome != tc.status || health.Kind != tc.kind || health.Reason != tc.message {
					t.Errorf("health = %+v", health)
				}
				if tc.stream && !tc.noHeaders {
					wantBody := strings.Join(tc.chunks, "")
					if !tc.chat && tc.status == "error" && (tc.kind == "upstream_idle_timeout" || tc.kind == "upstream_timeout") {
						wantBody += "event: error\ndata: {\"error\":{\"code\":\"" + tc.kind + "\",\"message\":\"" + tc.message + "\"}}\n\n"
					}
					if w.Code != http.StatusOK || w.Body.String() != wantBody {
						t.Errorf("unexpected SSE response, status %d, body %q", w.Code, w.Body.String())
					}
					return
				}
				var payload struct {
					Error struct{ Code, Message string }
				}
				code := tc.kind
				if code == "timeout" {
					code = "upstream_timeout"
				}
				if w.Code != http.StatusGatewayTimeout || !w.deadline.After(time.Now()) || json.Unmarshal(w.Body.Bytes(), &payload) != nil ||
					payload.Error.Code != code || payload.Error.Message != tc.message {
					t.Errorf("status %d, error %+v, write time left %v", w.Code, payload.Error, time.Until(w.deadline))
				}
			})
		})
	}
}
