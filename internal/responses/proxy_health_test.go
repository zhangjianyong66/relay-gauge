package responses_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"modelcheck/internal/responses"
)

func TestProxyReportsRouteHealthByFailureClass(t *testing.T) {
	for _, test := range []struct {
		name       string
		status     int
		content    string
		body       string
		transport  error
		wantKind   string
		wantStatus int
	}{
		{name: "rate limited", status: http.StatusTooManyRequests, content: "application/json", body: `{}`, wantKind: "http", wantStatus: http.StatusTooManyRequests},
		{name: "unauthorized excluded", status: http.StatusUnauthorized, content: "application/json", body: `{}`, wantKind: "http", wantStatus: http.StatusUnauthorized},
		{name: "bad request excluded", status: http.StatusBadRequest, content: "application/json", body: `{}`, wantKind: "http", wantStatus: http.StatusBadRequest},
		{name: "invalid format", status: http.StatusOK, content: "text/plain", body: `ok`, wantKind: "format"},
		{name: "connection failure", transport: errors.New("dial failed"), wantKind: "connect"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var got responses.HealthResult
			proxy := responses.NewProxy(func(string) error { return nil }, func(string, string) (responses.Upstream, error) {
				return responses.Upstream{BaseURL: "https://fixture.example/v1", Health: func(result responses.HealthResult) { got = result }}, nil
			}, roundTripperFunc(func(*http.Request) (*http.Response, error) {
				if test.transport != nil {
					return nil, test.transport
				}
				return &http.Response{StatusCode: test.status, Header: http.Header{"Content-Type": {test.content}}, Body: io.NopCloser(strings.NewReader(test.body))}, nil
			}))
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5"}`))
			req.Header.Set("Authorization", "Bearer client-key")
			proxy.ServeHTTP(httptest.NewRecorder(), req)
			if got.Outcome != "error" || got.Kind != test.wantKind || got.HTTPStatus != test.wantStatus {
				t.Fatalf("health result = %+v, want error/%q/%d", got, test.wantKind, test.wantStatus)
			}
		})
	}
}

func TestProxyDoesNotReportClientCancellationAsRouteFailure(t *testing.T) {
	var got responses.HealthResult
	proxy := responses.NewProxy(func(string) error { return nil }, func(string, string) (responses.Upstream, error) {
		return responses.Upstream{BaseURL: "https://fixture.example/v1", Health: func(result responses.HealthResult) { got = result }}, nil
	}, roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		<-request.Context().Done()
		return nil, request.Context().Err()
	}))
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5"}`))
	req.Header.Set("Authorization", "Bearer client-key")
	ctx, cancel := context.WithCancel(req.Context())
	request, err := http.NewRequestWithContext(ctx, req.Method, "https://fixture.example/v1/responses", req.Body)
	if err != nil {
		t.Fatal(err)
	}
	request.Header = req.Header.Clone()
	cancel()
	proxy.ServeHTTP(httptest.NewRecorder(), request)
	if got.Outcome != "" && got.Kind != "" {
		t.Fatalf("client cancellation reported as route failure: %+v", got)
	}
}
