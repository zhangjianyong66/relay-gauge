package responses

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type idleTimeoutRoundTripper func(*http.Request) (*http.Response, error)

func (roundTrip idleTimeoutRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return roundTrip(request)
}

type idleTimeoutBody struct {
	ctx  context.Context
	sent bool
}

func (body *idleTimeoutBody) Read(buffer []byte) (int, error) {
	if !body.sent {
		body.sent = true
		return copy(buffer, "data: started\n\n"), nil
	}
	<-body.ctx.Done()
	return 0, body.ctx.Err()
}

func (*idleTimeoutBody) Close() error { return nil }

func TestProxyCancelsUpstreamAfterIdleTimeout(t *testing.T) {
	for _, test := range []struct {
		name        string
		requestBody string
		response    func(*http.Request) (*http.Response, error)
		wantStatus  int
		wantMessage string
	}{
		{
			name:        "waiting for response headers",
			requestBody: `{"model":"gpt-5","stream":true}`,
			response: func(request *http.Request) (*http.Response, error) {
				<-request.Context().Done()
				return nil, request.Context().Err()
			},
			wantStatus: http.StatusGatewayTimeout, wantMessage: upstreamIdleTimeoutMessage,
		},
		{
			name:        "waiting for response body",
			requestBody: `{"model":"gpt-5","stream":true}`,
			response: func(request *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK,
					Header: http.Header{"Content-Type": {"text/event-stream"}},
					Body:   &idleTimeoutBody{ctx: request.Context()}}, nil
			},
			wantStatus: http.StatusOK, wantMessage: upstreamIdleTimeoutMessage,
		},
		{
			name:        "waiting for JSON response body",
			requestBody: `{"model":"gpt-5"}`,
			response: func(request *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK,
					Header: http.Header{"Content-Type": {"application/json"}},
					Body:   &idleTimeoutBody{ctx: request.Context()}}, nil
			},
			wantStatus: http.StatusGatewayTimeout, wantMessage: upstreamIdleTimeoutMessage,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			proxy := NewProxy(func(string) error { return nil }, func(string, string) (Upstream, error) {
				return Upstream{BaseURL: "https://upstream.example/v1"}, nil
			}, nil)
			proxy.idleTimeout = 25 * time.Millisecond
			proxy.transportOverride = idleTimeoutRoundTripper(test.response)
			var latest RequestRecord
			proxy.SetRecorder(func(record RequestRecord) error {
				latest = record
				return nil
			})
			request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(test.requestBody))
			request.Header.Set("Authorization", "Bearer client-key")
			response := httptest.NewRecorder()
			proxy.ServeHTTP(response, request)

			if response.Code != test.wantStatus || latest.Status != "error" || latest.Error != test.wantMessage ||
				!strings.Contains(response.Body.String(), test.wantMessage) && test.wantStatus == http.StatusGatewayTimeout {
				t.Fatalf("response status %d, record status %q error %q, body %q",
					response.Code, latest.Status, latest.Error, response.Body.String())
			}
		})
	}
}

func TestUpstreamIdleWatchResetsForReceivedData(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	watch := newUpstreamIdleWatch(80*time.Millisecond, cancel)
	watch.start()
	reader := &upstreamActivityReader{Reader: strings.NewReader("firstsecond"), activity: watch.reset}
	buffer := make([]byte, 5)
	if _, err := io.ReadFull(reader, buffer); err != nil {
		t.Fatal(err)
	}
	time.Sleep(45 * time.Millisecond)
	if _, err := io.ReadFull(reader, buffer); err != nil {
		t.Fatal(err)
	}
	time.Sleep(45 * time.Millisecond)
	if watch.expiredState() || ctx.Err() != nil {
		t.Fatal("upstream data did not reset the idle timeout")
	}
	watch.stop()
}
