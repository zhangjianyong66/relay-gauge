package testupstream

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
