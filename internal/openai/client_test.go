package openai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"
)

func TestChatEndpoint(t *testing.T) {
	valid := map[string]string{
		"https://api.example.com":                        "https://api.example.com/v1/chat/completions",
		"https://api.example.com///":                     "https://api.example.com/v1/chat/completions",
		"https://api.example.com/v1/":                    "https://api.example.com/v1/chat/completions",
		"https://api.example.com/api":                    "https://api.example.com/api/chat/completions",
		"https://api.example.com/v1/chat/completions/":   "https://api.example.com/v1/chat/completions",
		"https://api.example.com/tenant%2Fproject///":    "https://api.example.com/tenant%2Fproject/chat/completions",
		"http://[::1]:8769/chat/completions":             "http://[::1]:8769/chat/completions",
		"http://[fe80::1%25eth0]:8769/chat/completions/": "http://[fe80::1%25eth0]:8769/chat/completions",
	}
	for input, want := range valid {
		got, err := ChatEndpoint(input)
		if got != want || err != nil {
			t.Errorf("ChatEndpoint(%q) = %q, %v; want %q", input, got, err, want)
		}
	}
	invalid := []string{
		"ftp://api.example.com", "api.example.com", "https:///api.example.com",
		"https://user:secret@api.example.com", "https://api.example.com?", "https://api.example.com#",
		"https://api.example.com\\prefix", "https://api.example.com/含空格 ",
		"https://api.example.com:0", "https://api.example.com:000", "https://api.example.com:65536",
	}
	for _, input := range invalid {
		if got, err := ChatEndpoint(input); got != "" || err == nil {
			t.Errorf("ChatEndpoint(%q) = %q, %v; want an error", input, got, err)
		}
	}
}

func TestModelsEndpoint(t *testing.T) {
	valid := map[string]string{
		"https://api.example.com":                                   "https://api.example.com/v1/models",
		"https://api.example.com/v1/":                               "https://api.example.com/v1/models",
		"https://api.example.com/v1/chat/completions/":              "https://api.example.com/v1/models",
		"https://api.example.com/tenant/":                           "https://api.example.com/tenant/models",
		"https://api.example.com/tenant%2Fproject/chat/completions": "https://api.example.com/tenant%2Fproject/models",
	}
	for input, want := range valid {
		got, err := ModelsEndpoint(input)
		if got != want || err != nil {
			t.Errorf("ModelsEndpoint(%q) = %q, %v; want %q", input, got, err, want)
		}
	}
}

func TestFetchModelsRequestAndDeduplication(t *testing.T) {
	paths := []struct {
		basePath string
		wantPath string
	}{
		{"", "/v1/models"},
		{"/v1", "/v1/models"},
		{"/v1/chat/completions", "/v1/models"},
		{"/tenant", "/tenant/models"},
	}
	for _, test := range paths {
		t.Run(test.basePath, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Method != http.MethodGet || req.URL.Path != test.wantPath {
					t.Errorf("API request = %s %s; want GET %s", req.Method, req.URL.Path, test.wantPath)
				}
				if req.Header.Get("Authorization") != "Bearer sample-secret" {
					t.Error("API request is missing authorization")
				}
				_, _ = io.WriteString(w, `{"data":[{"id":"gpt-5-mini"},{"id":"claude-sonnet-4"},{"id":"openai/gpt-6.2-astra"},{"id":"gpt-5-mini"}]}`)
			}))
			defer upstream.Close()

			got, err := FetchModels(context.Background(), upstream.URL+test.basePath, "sample-secret", http.DefaultTransport)
			want := []string{"gpt-5-mini", "openai/gpt-6.2-astra"}
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("FetchModels() = %#v, %v; want %#v", got, err, want)
			}
		})
	}
}

func TestFetchModelsEmptyList(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.WriteString(w, `{"data":[]}`)
	}))
	defer upstream.Close()

	got, err := FetchModels(context.Background(), upstream.URL, "sample-secret", http.DefaultTransport)
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("FetchModels() = %#v, %v; want a valid empty list", got, err)
	}
}

func TestFetchModelsResponseErrors(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"http error", http.StatusUnauthorized, "upstream-secret", "API 请求失败（HTTP 401）。"},
		{"too large", http.StatusOK, strings.Repeat("x", MaxResponseBytes+1), "API 响应超出大小限制。"},
		{"malformed json", http.StatusOK, `{"data":[`, "API 模型列表响应无效。"},
		{"missing data", http.StatusOK, `{"object":"list"}`, "API 模型列表响应无效。"},
		{"null data", http.StatusOK, `{"data":null}`, "API 模型列表响应无效。"},
		{"invalid entry", http.StatusOK, `{"data":[{"id":"ok"},{"name":"missing-id"}]}`, "API 模型列表响应无效。"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.WriteHeader(test.status)
				_, _ = io.WriteString(w, test.body)
			}))
			defer upstream.Close()

			if got, err := FetchModels(context.Background(), upstream.URL, "sample-secret", http.DefaultTransport); got != nil || err == nil || err.Error() != test.want {
				t.Fatalf("FetchModels() = %#v, %v; want error %q", got, err, test.want)
			}
		})
	}
}

func TestFetchModelsRedirect(t *testing.T) {
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests.Add(1)
		w.Header().Set("Location", "/redirect?private=upstream-secret")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer upstream.Close()

	got, err := FetchModels(context.Background(), upstream.URL, "sample-secret", http.DefaultTransport)
	if got != nil || err == nil || !strings.Contains(err.Error(), "HTTP 307") || strings.Contains(err.Error(), "upstream-secret") {
		t.Fatalf("FetchModels() = %#v, %v; want a safe redirect error", got, err)
	}
	if count := requests.Load(); count != 1 {
		t.Fatalf("upstream received %d requests; want 1", count)
	}
}

func TestFetchModelsRespectsContextDeadline(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-req.Context().Done()
	}))
	defer upstream.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if got, err := FetchModels(ctx, upstream.URL, "sample-secret", http.DefaultTransport); got != nil || err != errAPITimeout {
		t.Fatalf("FetchModels() = %#v, %v; want %v", got, err, errAPITimeout)
	}
}

func TestGenerateRedirect(t *testing.T) {
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests.Add(1)
		if req.URL.Path == "/v1/responses" {
			w.Header().Set("Location", "/redirect?private=upstream-secret")
			w.WriteHeader(http.StatusTemporaryRedirect)
		}
	}))
	defer upstream.Close()

	const want = "API 返回重定向（HTTP 307），请检查 Base URL。"
	if got, err := Complete(context.Background(), upstream.URL, "gpt-5", "sample-secret", "prompt", http.DefaultTransport); got.Text != "" || got.Metrics.FailureKind != "http" || got.Metrics.DurationMS == nil || err == nil || err.Error() != want {
		t.Fatalf("Complete() = %#v, %v; want %q", got, err, want)
	}
	if count := requests.Load(); count != 1 {
		t.Fatalf("upstream received %d requests; want 1", count)
	}
}

func TestGenerateRespectsContextDeadline(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-req.Context().Done()
	}))
	defer upstream.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if got, err := Complete(ctx, upstream.URL, "gpt-5", "sample-secret", "prompt", http.DefaultTransport); got.Text != "" || got.Metrics.FailureKind != "timeout" || got.Metrics.DurationMS == nil || !IsTimeout(err) || err.Error() != "等待 API 响应超时。" {
		t.Fatalf("Complete() = %#v, %v; want timeout", got, err)
	}
}

func TestLegacyCompletionTimeoutMessages(t *testing.T) {
	for _, message := range []string{
		"等待 API 响应超时。",
		"连接 API 超时。",
		"API 请求失败（HTTP 408）。",
		"API 请求失败（HTTP 504）。",
	} {
		if !IsLegacyTimeoutMessage(message) {
			t.Errorf("did not recognize legacy timeout %q", message)
		}
	}
	for _, message := range []string{"连接 API 超时", "API 请求失败（HTTP 502）。", "执行实例已停止"} {
		if IsLegacyTimeoutMessage(message) {
			t.Errorf("mistook %q for a legacy timeout", message)
		}
	}
}

func TestResponsesEndpoint(t *testing.T) {
	for input, want := range map[string]string{
		"https://api.example.com":                                   "https://api.example.com/v1/responses",
		"https://api.example.com/v1/responses/":                     "https://api.example.com/v1/responses",
		"https://api.example.com/tenant/v1":                         "https://api.example.com/tenant/v1/responses",
		"https://api.example.com/tenant%2Fproject/chat/completions": "https://api.example.com/tenant%2Fproject/responses",
	} {
		if got, err := responsesEndpoint(input); got != want || err != nil {
			t.Errorf("responsesEndpoint(%q) = %q, %v; want %q", input, got, err, want)
		}
	}
}

type testRoundTripper func(*http.Request) (*http.Response, error)

func (f testRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestStreamWithOptionsUsesFingerprintRequestShape(t *testing.T) {
	const prompt = "frozen challenge"
	transport := testRoundTripper(func(request *http.Request) (*http.Response, error) {
		var payload map[string]json.RawMessage
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		if len(payload) != 6 {
			t.Fatalf("request has %d fields, want only model, input, stream, store, reasoning and max_output_tokens", len(payload))
		}
		var reasoning map[string]string
		if err := json.Unmarshal(payload["reasoning"], &reasoning); err != nil || reasoning["effort"] != "low" || len(reasoning) != 1 {
			t.Fatalf("reasoning = %s, %v", payload["reasoning"], err)
		}
		var outputLimit int
		if err := json.Unmarshal(payload["max_output_tokens"], &outputLimit); err != nil || outputLimit != 4096 {
			t.Fatalf("max_output_tokens = %s, %v", payload["max_output_tokens"], err)
		}
		if _, ok := payload["tools"]; ok {
			t.Fatal("fingerprint request must not include tools")
		}
		var envelope []struct {
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal(payload["input"], &envelope); err != nil || len(envelope) != 1 || envelope[0].Role != "user" || len(envelope[0].Content) != 1 || envelope[0].Content[0].Text != prompt {
			t.Fatalf("input = %s, %v", payload["input"], err)
		}
		body := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"1,2,3\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"model\":\"fixture-response-model\",\"usage\":{\"input_tokens\":4,\"output_tokens\":3}}}\n\n"
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
	})
	completion, err := StreamWithOptions(t.Context(), "https://api.example.test/v1", "fixture-request-model", "fixture-key", prompt, transport, RequestOptions{ReasoningEffort: "low", MaxOutputTokens: 4096, MaxResponseBytes: 128 << 10, DisableTools: true})
	if err != nil || completion.Text != "1,2,3" || completion.ResponseModel != "fixture-response-model" {
		t.Fatalf("StreamWithOptions() = %+v, %v", completion, err)
	}
}

func TestStreamRequestAndProgress(t *testing.T) {
	const whitespace = "data: {\"type\":\"response.output_text.delta\",\"delta\":\" \u3000\"}\r\n\r\n"
	const withContent = "event: response.output_text.delta\rdata: {\rdata: \"delta\":\"鹈鹕🦤\"}\r\r"
	const complete = "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":10,\"input_tokens_details\":{\"cached_tokens\":6},\"output_tokens\":4,\"total_tokens\":14},\"output\":[{\"text\":\"duplicate\"}]}}\n\n"
	var updates []Metrics
	transport := testRoundTripper(func(req *http.Request) (*http.Response, error) {
		if len(updates) != 1 || req.Method != http.MethodPost || req.URL.EscapedPath() != "/tenant%2Fproject/responses" || req.GetBody != nil {
			t.Errorf("request = %s %s, progress count %d", req.Method, req.URL, len(updates))
		}
		if req.Header.Get("Authorization") != "Bearer sample-secret" || req.Header.Get("Content-Type") != "application/json" || req.Header.Get("Accept") != "text/event-stream" {
			t.Errorf("request headers = %v", req.Header)
		}
		var payload map[string]any
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		if payload["model"] != "gpt-5" || payload["stream"] != true || payload["store"] != false ||
			payload["tool_choice"] != "auto" || payload["parallel_tool_calls"] != true {
			t.Errorf("payload = %#v", payload)
		}
		input, ok := payload["input"].([]any)
		if !ok || len(input) != 1 {
			t.Fatalf("input = %#v", payload["input"])
		}
		message, ok := input[0].(map[string]any)
		if !ok || message["type"] != "message" || message["role"] != "user" {
			t.Fatalf("input message = %#v", input[0])
		}
		content, ok := message["content"].([]any)
		if !ok || len(content) != 1 {
			t.Fatalf("input content = %#v", message["content"])
		}
		text, ok := content[0].(map[string]any)
		if !ok || text["type"] != "input_text" || text["text"] != "固定题目" {
			t.Errorf("input text = %#v", content[0])
		}
		tools, ok := payload["tools"].([]any)
		if !ok || len(tools) != 0 {
			t.Errorf("tools = %#v, want an empty array", payload["tools"])
		}
		reasoning, ok := payload["reasoning"].(map[string]any)
		if !ok || reasoning["summary"] != "auto" {
			t.Errorf("reasoning = %#v", payload["reasoning"])
		}
		for _, field := range []string{"instructions", "client_metadata", "prompt_cache_key"} {
			if _, exists := payload[field]; exists {
				t.Errorf("pelican request unexpectedly contains Codex context field %q", field)
			}
		}
		if req.Header.Get("Originator") != "relaygauge_pelican" || req.Header.Get("X-Client-Request-Id") == "" {
			t.Errorf("request lost its independent pelican identity: %v", req.Header)
		}
		body := "\xef\xbb\xbf: keepalive\n\n" +
			"data: {\"type\":\"response.created\"}\n\n" + whitespace +
			"data: {\"type\":\"response.reasoning_summary_text.delta\",\"delta\":\"hidden\"}\n\n" + withContent +
			"data: {\"type\":\"response.output_text.delta\",\"delta\":\"\"}\n\n" + complete
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream; charset=utf-8"}}, Body: io.NopCloser(iotest.OneByteReader(strings.NewReader(body)))}, nil
	})
	got, err := Stream(t.Context(), "https://api.example.com/tenant%2Fproject/chat/completions/", "gpt-5", "sample-secret", "固定题目", transport, func(m Metrics) {
		updates = append(updates, m)
	})
	if err != nil || got.Text != " \u3000鹈鹕🦤" || got.Truncated || got.Metrics.OutputTokens == nil || *got.Metrics.OutputTokens != 4 || got.Metrics.InputTokens == nil || *got.Metrics.InputTokens != 10 || got.Metrics.CachedTokens == nil || *got.Metrics.CachedTokens != 6 || got.Metrics.TotalTokens == nil || *got.Metrics.TotalTokens != 14 || got.Metrics.DurationMS == nil || got.Metrics.FailureKind != "" {
		t.Fatalf("Stream() = %+v, %v", got, err)
	}
	if len(updates) != 3 {
		t.Fatalf("updates = %+v", updates)
	}
	if initial := updates[0]; initial.StartedAtMS <= 0 || initial.Characters != 0 || initial.FirstTextMS != nil || initial.LastOutputAtMS != nil || initial.DurationMS != nil {
		t.Fatalf("initial metrics = %+v", initial)
	}
	if whitespaceOnly := updates[1]; whitespaceOnly.Characters != 2 || whitespaceOnly.FirstTextMS != nil || whitespaceOnly.LastOutputAtMS == nil || whitespaceOnly.DurationMS != nil {
		t.Fatalf("whitespace metrics = %+v", whitespaceOnly)
	}
	if text := updates[2]; text.Characters != 5 || text.FirstTextMS == nil || text.LastOutputAtMS == nil || text.DurationMS != nil || *text.FirstTextMS > *got.Metrics.DurationMS || *updates[1].LastOutputAtMS > *text.LastOutputAtMS || !reflect.DeepEqual(got.Metrics.FirstTextMS, text.FirstTextMS) {
		t.Fatalf("text metrics = %+v, final = %+v", text, got.Metrics)
	}
}

func TestStreamTerminalOutcomes(t *testing.T) {
	const delta = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"鹈鹕\"}\n\n"
	const complete = "data: {\"type\":\"response.completed\"}\n\n"
	for _, test := range []struct {
		name, contentType, body, failure string
		truncated                        bool
		characters                       int64
		outputTokens                     *int64
	}{
		{name: "non-SSE", contentType: "application/json", body: delta + complete, failure: "not_sse"},
		{name: "empty", body: complete, failure: "empty_output"},
		{name: "whitespace", body: "data: {\"type\":\"response.output_text.delta\",\"delta\":\" \"}\n\n" + complete, failure: "empty_output", characters: 1},
		{name: "completed without usage", body: delta + complete, characters: 2},
		{name: "completed with zero usage", body: delta + "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"output_tokens\":0}}}\n\n", characters: 2, outputTokens: new(int64)},
		{name: "interrupted", body: delta, failure: "interrupted", characters: 2},
		{name: "done marker", body: delta + "data: [DONE]\n\n", failure: "interrupted", characters: 2},
		{name: "nonterminal done", body: delta + "data: {\"type\":\"response.done\"}\n\n", failure: "interrupted", characters: 2},
		{name: "unfinished frame", body: delta + strings.TrimSuffix(complete, "\n"), failure: "interrupted", characters: 2},
		{name: "bad data", body: delta + "data: secret fixture\n\n" + complete, failure: "invalid_stream", characters: 2},
		{name: "invalid delta", body: delta + "data: {\"type\":\"response.output_text.delta\",\"delta\":null}\n\n", failure: "invalid_stream", characters: 2},
		{name: "invalid completion", body: delta + "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"queued\"}}\n\n", failure: "invalid_stream", characters: 2},
		{name: "failed", body: delta + "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"message\":\"secret fixture\"}}}\n\n", failure: "failed", characters: 2},
		{name: "error", body: delta + "event: error\ndata: {\"message\":\"secret fixture\"}\n\n", failure: "failed", characters: 2},
		{name: "cancelled", body: delta + "data: {\"type\":\"response.cancelled\"}\n\n", failure: "cancelled", characters: 2},
		{name: "incomplete", body: delta + "data: {\"type\":\"response.incomplete\"}\n\n", failure: "incomplete", characters: 2},
		{name: "truncated", body: delta + "data: {\"type\":\"response.incomplete\",\"response\":{\"incomplete_details\":{\"reason\":\"max_output_tokens\"},\"usage\":{\"output_tokens\":5}}}\n\n", failure: "incomplete", truncated: true, characters: 2, outputTokens: func() *int64 { n := int64(5); return &n }()},
		{name: "oversized", body: delta + strings.Repeat("x", MaxResponseBytes), failure: "too_large", characters: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			contentType := test.contentType
			if contentType == "" {
				contentType = "text/event-stream"
			}
			transport := testRoundTripper(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(test.body))}, nil
			})
			got, err := Complete(t.Context(), "https://api.example.com", "gpt-5", "sample-secret", "prompt", transport)
			m := got.Metrics
			if m.DurationMS == nil || m.StartedAtMS <= 0 || m.Characters != test.characters || m.FailureKind != test.failure || got.Truncated != test.truncated || !reflect.DeepEqual(m.OutputTokens, test.outputTokens) {
				t.Fatalf("Complete() = %+v, %v", got, err)
			}
			if test.failure == "" {
				if err != nil || got.Text != "鹈鹕" {
					t.Fatalf("Complete() = %+v, %v", got, err)
				}
			} else if err == nil || got.Text != "" || strings.Contains(err.Error(), "secret fixture") {
				t.Fatalf("Complete() = %+v, %v", got, err)
			}
		})
	}
}

func TestStreamIdleTimeout(t *testing.T) {
	for _, tc := range []struct {
		name, prefix string
		header       bool
	}{
		{name: "before headers"},
		{name: "after headers", header: true},
		{name: "after text", header: true, prefix: "data: {\"type\":\"response.output_text.delta\",\"delta\":\"鹈鹕\"}\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if tc.header {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, tc.prefix)
					w.(http.Flusher).Flush()
				}
				select {
				case <-req.Context().Done():
				case <-time.After(time.Second):
				}
			}))
			defer upstream.Close()
			got, err := stream(t.Context(), upstream.URL, "gpt-5", "sample-secret", "prompt", http.DefaultTransport, nil, time.Second, 75*time.Millisecond)
			if err != errIdleTimeout || !IsTimeout(err) || got.Metrics.FailureKind != "idle_timeout" || (got.Metrics.FirstTextMS != nil) != (tc.prefix != "") {
				t.Fatalf("stream() = %+v, %v", got, err)
			}
		})
	}
}

func TestStreamHeartbeatsDoNotExtendTotalTimeout(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-req.Context().Done():
				return
			case <-ticker.C:
				_, _ = io.WriteString(w, ": heartbeat\n\n")
				w.(http.Flusher).Flush()
			}
		}
	}))
	defer upstream.Close()
	got, err := stream(t.Context(), upstream.URL, "gpt-5", "sample-secret", "prompt", http.DefaultTransport, nil, 175*time.Millisecond, 75*time.Millisecond)
	if err != errAPITimeout || got.Metrics.FailureKind != "timeout" || got.Metrics.Characters != 0 || got.Metrics.LastOutputAtMS != nil || got.Metrics.FirstTextMS != nil {
		t.Fatalf("stream() = %+v, %v", got, err)
	}
}

func TestStreamCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"鹈鹕\"}\n\n")
		w.(http.Flusher).Flush()
		<-req.Context().Done()
	}))
	defer upstream.Close()
	got, err := Stream(ctx, upstream.URL, "gpt-5", "sample-secret", "prompt", http.DefaultTransport, func(m Metrics) {
		if m.FirstTextMS != nil {
			cancel()
		}
	})
	if err != errCancelled || got.Metrics.FailureKind != "cancelled" || got.Metrics.Characters != 2 || got.Metrics.DurationMS == nil {
		t.Fatalf("Stream() = %+v, %v", got, err)
	}
}
