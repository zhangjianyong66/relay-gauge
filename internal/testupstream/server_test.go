package testupstream

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func fixtureConfig() Config {
	return Config{
		APIKeys: []string{"fixture-key"}, DefaultScenario: "text",
		Models: []ModelRoute{{ID: "fixture-model", Scenario: "text"}, {ID: "tool-model", Scenario: "tool"}, {ID: "failure-model", Scenario: "failure"}},
		Scenarios: map[string]Scenario{
			"text":    {Chunks: []string{"hello", " world"}, Usage: Usage{InputTokens: 2, OutputTokens: 2, TotalTokens: 4}},
			"tool":    {Text: "done", Tool: &ToolCall{Name: "exec_command", CallID: "call-1", Arguments: `{"cmd":"printf test"}`}},
			"failure": {ErrorStatus: http.StatusTooManyRequests, ErrorMessage: "fixture error"},
		},
	}
}

func TestConfigValidationRejectsUnknownMappings(t *testing.T) {
	cfg := fixtureConfig()
	cfg.Models[0].Scenario = "missing"
	if err := cfg.validate(); err == nil {
		t.Fatal("accepted a model mapped to an unknown scenario")
	}
}

func TestListenLoopback(t *testing.T) {
	for _, address := range []string{"127.0.0.1:0", "localhost:0"} {
		listener, err := ListenLoopback(address)
		if err != nil {
			t.Fatal(err)
		}
		addr := listener.Addr().(*net.TCPAddr)
		listener.Close()
		if !addr.IP.IsLoopback() || addr.Port == 0 {
			t.Errorf("expected a bound loopback address for %s", address)
		}
	}
	for _, address := range []string{":0", "0.0.0.0:0", "[::]:0", "192.0.2.1:0", "example.test:0"} {
		if listener, err := ListenLoopback(address); err == nil {
			listener.Close()
			t.Errorf("accepted non-loopback listener %s", address)
		}
	}
}

func sampleHandler(t *testing.T) (http.Handler, string) {
	t.Helper()
	cfg, err := Load("../../testdata/test-upstream.json")
	if err != nil {
		t.Fatal(err)
	}
	handler, err := NewHandler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.APIKeys) != 1 {
		t.Fatal("expected one synthetic key in the sample config")
	}
	return handler, cfg.APIKeys[0]
}

func TestHTTPProxyModelRequestIDs(t *testing.T) {
	handler, key := sampleHandler(t)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	proxy, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy)}}
	t.Cleanup(client.CloseIdleConnections)
	var ids []string
	for _, tc := range []struct {
		target, body string
		status       int
	}{
		{"http://generation.workbench.test/v1/responses", `{"model":"gpt-5.4-test","stream":true}`, http.StatusOK},
		{"http://relay.workbench.test/v1/chat/completions", `{"model":"gpt-5.4-test"}`, http.StatusOK},
		{"http://relay.workbench.test/v1/responses", `{"model":"gpt-5.4-unavailable-test"}`, http.StatusServiceUnavailable},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, tc.target, strings.NewReader(tc.body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		id := resp.Header.Get("X-Request-Id")
		if err != nil || resp.StatusCode != tc.status || id == "" {
			t.Fatalf("%s: HTTP %d, id present: %t, error: %v", tc.target, resp.StatusCode, id != "", err)
		}
		if tc.status == http.StatusOK && !strings.Contains(string(data), `"id":"`+id+`"`) {
			t.Fatalf("%s: response ID does not match header", tc.target)
		}
		ids = append(ids, id)
	}
	resp, err := server.Client().Get(server.URL + "/__test/requests")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var log struct{ Requests []RequestSummary }
	if err := json.NewDecoder(resp.Body).Decode(&log); err != nil || len(log.Requests) != len(ids) {
		t.Fatalf("request count = %d, error: %v", len(log.Requests), err)
	}
	seen := make(map[string]bool)
	for i, summary := range log.Requests {
		if summary.ID != ids[i] || seen[summary.ID] {
			t.Fatalf("request %d: mismatched or duplicate ID", i)
		}
		seen[summary.ID] = true
	}
}

func TestProxyRejectsOtherTargetsAndControlEndpoints(t *testing.T) {
	handler, _ := sampleHandler(t)
	for _, tc := range []struct{ method, target string }{
		{http.MethodGet, "http://other.test/v1/models"},
		{http.MethodGet, "http://relay.workbench.test:8080/v1/models"},
		{http.MethodGet, "http://user@relay.workbench.test/v1/models"},
		{http.MethodGet, "https://relay.workbench.test/v1/models"},
		{http.MethodConnect, "relay.workbench.test:443"},
		{http.MethodGet, "http://generation.workbench.test/healthz"},
		{http.MethodDelete, "http://relay.workbench.test/__test/requests"},
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.target, nil))
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s %s: HTTP %d, want 403", tc.method, tc.target, rec.Code)
		}
	}
}

func TestSampleTimeoutDelaysHeadersAndHonorsCancellation(t *testing.T) {
	handler, key := sampleHandler(t)
	synctest.Test(t, func(t *testing.T) {
		for _, body := range []string{`{"model":"gpt-5.4-timeout-test"}`, `{"model":"gpt-5.4-timeout-test","stream":true}`} {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+key)
			rec := httptest.NewRecorder()
			start := time.Now()
			handler.ServeHTTP(rec, req)
			cancel()
			if time.Since(start) != time.Second || rec.Body.Len() != 0 || rec.Flushed || len(rec.Header()) != 0 {
				t.Fatal("expected cancellation before the first response headers or body")
			}
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/__test/requests", nil))
		var log struct{ Requests []RequestSummary }
		if err := json.NewDecoder(rec.Body).Decode(&log); err != nil || len(log.Requests) != 2 {
			t.Fatal("canceled requests should still be recorded")
		}
	})
}

func TestResponsesAndChatStreamsExposeOnlyRedactedRequestSummaries(t *testing.T) {
	handler, err := NewHandler(fixtureConfig())
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	for _, tc := range []struct{ path, model string }{{"/v1/responses", "fixture-model"}, {"/v1/chat/completions", "fixture-model"}} {
		body := `{"model":"` + tc.model + `","stream":true,"input":"private prompt","messages":[{"role":"user","content":"private prompt"}]}`
		request, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+tc.path, strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer fixture-key")
		request.Header.Set("Accept", "text/event-stream")
		response, err := server.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil || response.StatusCode != http.StatusOK || !strings.Contains(string(data), "hello") {
			t.Fatalf("%s stream = %d %q, error %v", tc.path, response.StatusCode, data, err)
		}
	}
	response, err := server.Client().Get(server.URL + "/__test/requests")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var result struct {
		Requests []RequestSummary `json:"requests"`
	}
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil || len(result.Requests) != 2 {
		t.Fatalf("request summaries = %+v, error %v", result, err)
	}
	serialized, _ := json.Marshal(result)
	if strings.Contains(string(serialized), "private prompt") || strings.Contains(string(serialized), "fixture-key") {
		t.Fatalf("request summary exposed sensitive content: %s", serialized)
	}
}

func TestScenarioHeaderAndToolRoundTrip(t *testing.T) {
	handler, err := NewHandler(fixtureConfig())
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	call := func(body string) string {
		t.Helper()
		request, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, server.URL+"/v1/responses", strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer fixture-key")
		request.Header.Set("Accept", "text/event-stream")
		response, err := server.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		data, err := io.ReadAll(response.Body)
		if err != nil || response.StatusCode != http.StatusOK {
			t.Fatalf("response = %d %q, error %v", response.StatusCode, data, err)
		}
		return string(data)
	}
	first := call(`{"model":"tool-model","stream":true,"input":[]}`)
	if !strings.Contains(first, `"call_id":"call-1"`) || strings.Contains(first, `"delta"`) {
		t.Fatalf("tool response = %s", first)
	}
	second := call(`{"model":"tool-model","stream":true,"input":[{"type":"function_call_output","call_id":"call-1","output":"fixture result"}]}`)
	if !strings.Contains(second, `"delta":"done"`) {
		t.Fatalf("tool follow-up response = %s", second)
	}
	if strings.Contains(second, `"type":"function_call"`) {
		t.Fatalf("tool follow-up did not return a normal text completion: %s", second)
	}
}

func TestChatToolCallUsesToolCallsFinishReason(t *testing.T) {
	handler, err := NewHandler(fixtureConfig())
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	request, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/v1/chat/completions", strings.NewReader(`{"model":"tool-model","stream":true,"messages":[]}`))
	request.Header.Set("Authorization", "Bearer fixture-key")
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil || !strings.Contains(string(body), `"finish_reason":"tool_calls"`) {
		t.Fatalf("Chat tool stream = %q, error %v", body, err)
	}
}

func TestLoopbackTransportRewritesVirtualHTTPSAndRejectsHTTPInput(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "virtual.example" || r.URL.Path != "/v1/responses" {
			t.Errorf("rewritten request = host %q path %q", r.Host, r.URL.Path)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	transport, err := NewLoopbackTransport(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "https://virtual.example/v1/responses", nil)
	response, err := transport.RoundTrip(request)
	if err != nil || response.StatusCode != http.StatusNoContent {
		t.Fatalf("RoundTrip = %v, %v", response, err)
	}
	response.Body.Close()
	if _, err := transport.RoundTrip(httptest.NewRequest(http.MethodGet, "http://virtual.example/v1/models", nil)); err == nil {
		t.Fatal("test transport accepted a non-HTTPS virtual upstream")
	}
	if _, err := NewLoopbackTransport("http://example.com"); err == nil {
		t.Fatal("test transport accepted a non-loopback target")
	}
}
