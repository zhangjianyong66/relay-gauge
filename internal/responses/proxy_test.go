package responses_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"modelcheck/internal/responses"
)

func TestResponsesAuthorization(t *testing.T) {
	h := responses.NewProxy(func(key string) error {
		if key == "cli-key" {
			t.Fatal("rejected request accepted the client key")
		}
		return responses.ErrUnauthorized
	}, nil, nil)
	h.SetRecorder(func(responses.RequestRecord) error {
		t.Fatal("rejected key produced a request record")
		return nil
	})
	for _, auth := range []string{"", "Bearer wrong", "Bearer workspace-password"} {
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5","stream":true}`))
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if got := w.Code; got != http.StatusUnauthorized {
			t.Fatalf("expected HTTP 401, got %d", got)
		}
	}
}

func TestResponsesStreaming(t *testing.T) {
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" || r.URL.Query().Get("api-version") != "2026-01-01" ||
			r.Header.Get("Authorization") != "Bearer group-key" || r.Header.Get("Cookie") != "" ||
			r.Header.Get("X-Api-Key") != "" || r.Header.Get("X-Hop-Test") != "" ||
			r.Header.Get("Originator") != "codex_exec" || r.Header.Get("X-Codex-Test") != "preserved" {
			t.Error("unexpected upstream destination or headers")
		}
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"custom_parameter":{"x":1}`) {
			t.Errorf("custom request field was not forwarded: %s", body)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer up.Close()
	h := responses.NewProxy(
		func(string) error { return nil },
		func(key, model string) (responses.Upstream, error) {
			if key != "cli-key" || model != "gpt-5" {
				return responses.Upstream{}, responses.ErrUnauthorized
			}
			return responses.Upstream{BaseURL: up.URL + "/v1/chat/completions", APIKey: "group-key", Models: []string{"gpt-5"}}, nil
		},
		http.DefaultTransport,
	)
	proxy := httptest.NewServer(h)
	defer proxy.Close()
	defer close(release)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", proxy.URL+"/v1/responses?api-version=2026-01-01", strings.NewReader(`{"model":"gpt-5","stream":true,"custom_parameter":{"x":1}}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer cli-key")
	req.Header.Set("Cookie", "secret=fixture")
	req.Header.Set("Originator", "codex_exec")
	req.Header.Set("X-Codex-Test", "preserved")
	req.Header.Set("X-Api-Key", "client-secret")
	req.Header.Set("Connection", "X-Hop-Test")
	req.Header.Set("X-Hop-Test", "must-not-forward")
	resp, err := proxy.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	// The upstream cannot finish until after this read.
	if line, err := bufio.NewReader(resp.Body).ReadString('\n'); err != nil || line != "data: first\n" {
		t.Fatalf("first event: %q, %v", line, err)
	}
}

func TestResponsesStreamingOverridesShortHTTPWriteTimeout(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("synthetic upstream does not support streaming")
			return
		}
		_, _ = io.WriteString(w, "data: first\n\n")
		flusher.Flush()
		select {
		case <-time.After(120 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\"}\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	proxyHandler := responses.NewProxy(
		func(string) error { return nil },
		func(string, string) (responses.Upstream, error) {
			return responses.Upstream{BaseURL: upstream.URL + "/v1", APIKey: "fixture-key"}, nil
		},
		http.DefaultTransport,
	)
	proxyHandler.SetTimeouts(300*time.Millisecond, time.Second)
	proxy := httptest.NewUnstartedServer(proxyHandler)
	proxy.Config.WriteTimeout = 40 * time.Millisecond
	proxy.Start()
	defer proxy.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, proxy.URL+"/v1/responses",
		strings.NewReader(`{"model":"gpt-6.3-astra","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer cli-key")
	response, err := proxy.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK ||
		!strings.Contains(string(body), "data: first\n\n") ||
		!strings.Contains(string(body), `response.completed`) {
		t.Fatalf("stream failed across HTTP WriteTimeout: status %d, read error %v, body %q", response.StatusCode, err, body)
	}
}

func TestResponsesCapabilityProfileHTTPSelectionAndFallback(t *testing.T) {
	for _, tc := range []struct {
		name, profile, version string
		wantReasoning          bool
		wantToolMode           bool
	}{
		{name: "default stable", version: "0.180.0", wantReasoning: true},
		{name: "unknown falls back to stable", profile: "unrecognized", version: "0.180.0", wantReasoning: true},
		{name: "experimental audited version", profile: "experimental", version: "0.180.0", wantReasoning: true, wantToolMode: true},
		{name: "experimental unaudited version", profile: "experimental", version: "0.181.0", wantReasoning: true},
		{name: "compatible hides Astra request capabilities", profile: "compatible", version: "0.180.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy := responses.NewProxy(func(string) error { return nil }, func(string, string) (responses.Upstream, error) {
				return responses.Upstream{Models: []string{"gpt-6.3-astra"}}, nil
			}, nil)
			if tc.profile != "" {
				proxy.SetCapabilityProfile(tc.profile)
			}
			request := httptest.NewRequest(http.MethodGet, "/v1/models?client_version="+tc.version, nil)
			request.Header.Set("Authorization", "Bearer cli-key")
			response := httptest.NewRecorder()
			proxy.ServeHTTP(response, request)
			if response.Code != http.StatusOK {
				t.Fatalf("catalog status %d: %s", response.Code, response.Body.String())
			}
			var catalog struct {
				Models []map[string]any `json:"models"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &catalog); err != nil || len(catalog.Models) != 1 {
				t.Fatalf("invalid model catalog: %v, %s", err, response.Body.String())
			}
			entry := catalog.Models[0]
			_, hasReasoning := entry["default_reasoning_level"]
			_, hasToolMode := entry["tool_mode"]
			if hasReasoning != tc.wantReasoning || hasToolMode != tc.wantToolMode {
				t.Fatalf("profile %q version %q metadata: reasoning=%v tool_mode=%v", tc.profile, tc.version, hasReasoning, hasToolMode)
			}
			if tc.wantReasoning && (entry["default_reasoning_level"] != "high" || entry["default_verbosity"] != "medium") {
				t.Fatalf("stable request defaults = %#v", entry)
			}
		})
	}
}

func TestResponsesCapabilityFieldsReachSyntheticUpstreamUnchanged(t *testing.T) {
	type observedFields struct {
		Effort    string `json:"effort"`
		Verbosity string `json:"verbosity"`
	}
	var observed struct {
		Model     string         `json:"model"`
		Reasoning observedFields `json:"reasoning"`
		Text      observedFields `json:"text"`
	}
	proxy := responses.NewProxy(func(string) error { return nil }, func(string, string) (responses.Upstream, error) {
		return responses.Upstream{BaseURL: "https://upstream.example/v1"}, nil
	}, roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		if err := json.NewDecoder(request.Body).Decode(&observed); err != nil {
			t.Errorf("decode forwarded request: %v", err)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}},
			Body: io.NopCloser(strings.NewReader("data: {\"type\":\"response.completed\"}\n\n"))}, nil
	}))
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(
		`{"model":"gpt-6.3-astra","stream":true,"reasoning":{"effort":"high"},"text":{"verbosity":"medium"}}`))
	request.Header.Set("Authorization", "Bearer cli-key")
	response := httptest.NewRecorder()
	proxy.ServeHTTP(response, request)
	if response.Code != http.StatusOK || observed.Model != "gpt-6.3-astra" ||
		observed.Reasoning.Effort != "high" || observed.Text.Verbosity != "medium" {
		t.Fatalf("status %d; upstream observed model=%q effort=%q verbosity=%q", response.Code,
			observed.Model, observed.Reasoning.Effort, observed.Text.Verbosity)
	}
}

func TestProxyToolRequestRecordsOneUpstreamAttemptAndContinuity(t *testing.T) {
	var upstreamCalls int
	var records []responses.RequestRecord
	proxy := responses.NewProxy(func(string) error { return nil }, func(string, string) (responses.Upstream, error) {
		return responses.Upstream{BaseURL: "https://upstream.example/v1"}, nil
	}, roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		upstreamCalls++
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}},
			Body: io.NopCloser(strings.NewReader("data: {\"type\":\"response.completed\"}\n\n"))}, nil
	}))
	proxy.SetRecorder(func(record responses.RequestRecord) error {
		records = append(records, record)
		return nil
	})
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.3-astra","stream":true,"tools":[{"type":"function","name":"write_file"}],"input":[{"type":"function_call","call_id":"call-1","name":"write_file"},{"type":"function_call_output","call_id":"call-1","output":"written"}]}`))
	request.Header.Set("Authorization", "Bearer client-key")
	request.Header.Set("Idempotency-Key", "operation-fixture")
	response := httptest.NewRecorder()
	proxy.ServeHTTP(response, request)
	if response.Code != http.StatusOK || upstreamCalls != 1 || len(records) < 2 {
		t.Fatalf("response=%d upstream calls=%d records=%d", response.Code, upstreamCalls, len(records))
	}
	final := records[len(records)-1]
	if final.RetryAttempt != 1 || final.RetryGroup == "" || final.ToolCallCount != 1 || final.ToolResultCount != 1 || final.ContinuityStatus != "complete" || final.FailureKind != "success" {
		t.Fatalf("continuity audit = %+v", final)
	}
	if strings.Contains(final.RetryGroup, "operation-fixture") {
		t.Fatal("audit record stored the raw idempotency key")
	}
}

func TestProxyToolStreamReturnsAtCompletedWithoutWaitingForEOF(t *testing.T) {
	proxy := responses.NewProxy(func(string) error { return nil }, func(string, string) (responses.Upstream, error) {
		return responses.Upstream{BaseURL: "https://upstream.example/v1"}, nil
	}, roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}},
			Body: &terminalThenBlockBody{ctx: request.Context()}}, nil
	}))
	proxy.SetTimeouts(time.Second, 2*time.Second)
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.3-astra","stream":true,"tools":[{"type":"function","name":"write_file"}]}`))
	request.Header.Set("Authorization", "Bearer client-key")
	response := httptest.NewRecorder()
	proxy.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "response.completed") {
		t.Fatalf("status=%d response=%q", response.Code, response.Body.String())
	}
}

type terminalThenBlockBody struct {
	ctx  context.Context
	done bool
}

func (body *terminalThenBlockBody) Read(destination []byte) (int, error) {
	if !body.done {
		body.done = true
		return copy(destination, "data: {\"type\":\"response.completed\"}\n\n"), nil
	}
	<-body.ctx.Done()
	return 0, body.ctx.Err()
}

func (*terminalThenBlockBody) Close() error { return nil }

func TestRequestFailureKindsRemainDistinct(t *testing.T) {
	for _, test := range []struct{ result, health, reason, want string }{
		{"disconnected", "", "客户端取消", "client_cancel"},
		{"error", "business", "上游业务拒绝", "upstream_business"},
		{"error", "http", "上游返回 HTTP 503", "upstream_http"},
		{"error", "connect", "无法连接上游", "network_retryable"},
		{"error", "timeout", "等待上游超时", "network_timeout"},
		{"error", "stream", "流提前结束", "stream_interrupted"},
		{"interrupted", "", "中转服务停止", "service_interruption"},
	} {
		if got := responses.RequestFailureKind(test.result, test.health, test.reason); got != test.want {
			t.Errorf("failure kind for %q/%q = %q, want %q", test.result, test.health, got, test.want)
		}
	}
}

func TestRequestRetryGroupUsesCodexTurnAndExactInput(t *testing.T) {
	var records []responses.RequestRecord
	proxy := responses.NewProxy(func(string) error { return nil }, func(string, string) (responses.Upstream, error) {
		return responses.Upstream{BaseURL: "https://upstream.example/v1"}, nil
	}, roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: {\"type\":\"response.completed\"}\n\n"))}, nil
	}))
	proxy.SetRecorder(func(record responses.RequestRecord) error {
		if !record.FinishedAt.IsZero() {
			records = append(records, record)
		}
		return nil
	})
	run := func(input, turnID string, idempotencyKey string) {
		t.Helper()
		metadata, err := json.Marshal(map[string]string{"turn_id": turnID})
		if err != nil {
			t.Fatal(err)
		}
		clientMetadata, err := json.Marshal(map[string]string{"x-codex-turn-metadata": string(metadata)})
		if err != nil {
			t.Fatal(err)
		}
		body, err := json.Marshal(map[string]any{"model": "gpt-6.3-astra", "input": json.RawMessage(input), "client_metadata": json.RawMessage(clientMetadata)})
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
		request.Header.Set("Authorization", "Bearer client-key")
		if idempotencyKey != "" {
			request.Header.Set("Idempotency-Key", idempotencyKey)
		}
		proxy.ServeHTTP(httptest.NewRecorder(), request)
	}
	run(`"same prompt"`, "turn-fixture", "")
	run(`"same prompt"`, "turn-fixture", "")
	run(`["same prompt",{"type":"function_call_output","call_id":"call-1","output":"done"}]`, "turn-fixture", "")
	run(`"same prompt"`, "other-turn", "")
	run(`"same prompt"`, "turn-fixture", "explicit")
	if len(records) != 5 {
		t.Fatalf("recorded requests = %d, want 5", len(records))
	}
	first, retry, followUp, otherTurn, explicit := records[0].RetryGroup, records[1].RetryGroup, records[2].RetryGroup, records[3].RetryGroup, records[4].RetryGroup
	if first == "" || first != retry {
		t.Fatalf("same Codex turn input retry groups differ or are empty: %q / %q", first, retry)
	}
	if first == followUp || first == otherTurn {
		t.Fatal("different request step or turn was grouped with a stream retry")
	}
	if explicit == first || explicit == "" {
		t.Fatalf("explicit idempotency key group = %q, want distinct non-empty group", explicit)
	}
}

func TestProxyToolContinuityMarksRepeatedHistoryWithoutReplaying(t *testing.T) {
	var upstreamCalls int
	var record responses.RequestRecord
	proxy := responses.NewProxy(func(string) error { return nil }, func(string, string) (responses.Upstream, error) {
		return responses.Upstream{BaseURL: "https://upstream.example/v1"}, nil
	}, roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		upstreamCalls++
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}},
			Body: io.NopCloser(strings.NewReader("data: {\"type\":\"response.completed\"}\n\n"))}, nil
	}))
	proxy.SetRecorder(func(next responses.RequestRecord) error { record = next; return nil })
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.3-astra","stream":true,"input":[{"type":"function_call","call_id":"call-1"},{"type":"function_call","call_id":"call-1"},{"type":"function_call_output","call_id":"call-1"},{"type":"function_call_output","call_id":"call-1"}]}`))
	request.Header.Set("Authorization", "Bearer client-key")
	response := httptest.NewRecorder()
	proxy.ServeHTTP(response, request)
	if response.Code != http.StatusOK || upstreamCalls != 1 || record.ContinuityStatus != "replayed_tool_history" || record.ToolCallCount != 2 || record.ToolResultCount != 2 {
		t.Fatalf("status=%d upstream calls=%d record=%+v", response.Code, upstreamCalls, record)
	}
}

func TestResponsesUsesStationTransportSnapshot(t *testing.T) {
	stationTransportUsed := false
	h := responses.NewProxy(
		func(string) error { return nil },
		func(string, string) (responses.Upstream, error) {
			return responses.Upstream{
				BaseURL: "https://upstream.example/v1/chat/completions", APIKey: "group-key",
				Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
					stationTransportUsed = true
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}},
						Body: io.NopCloser(strings.NewReader("data: {\"type\":\"response.completed\"}\n\n"))}, nil
				}),
			}, nil
		},
		roundTripperFunc(func(*http.Request) (*http.Response, error) {
			t.Fatal("fallback transport was used instead of the station snapshot")
			return nil, nil
		}),
	)
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5","stream":true}`))
	request.Header.Set("Authorization", "Bearer cli-key")
	response := httptest.NewRecorder()
	h.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !stationTransportUsed {
		t.Fatalf("response status = %d, station transport used = %v, body = %s", response.Code, stationTransportUsed, response.Body.String())
	}
}

func TestResponsesRecordingTerminalStatus(t *testing.T) {
	for _, tc := range []struct {
		name, stream, status, reason, effort string
	}{
		{name: "completed", stream: "data: {\"type\":\"response.completed\"}\n\n", status: "success"},
		{name: "completed with CR", stream: "data: {\"type\":\"response.completed\"}\r\r", status: "success", effort: "medium"},
		{name: "failed", stream: "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"invalid_prompt\",\"message\":\"private upstream detail\"}}}\n\n", status: "error", reason: "invalid_prompt", effort: "medium"},
		{name: "incomplete", stream: "event: response.incomplete\r\ndata: {\"response\": {\r\ndata: \"incomplete_details\": {\"reason\":\"content_filter\"}}}\r\n\r\n", status: "error", reason: "content_filter", effort: "medium"},
		{name: "cut", stream: "data: {\"type\":\"response.created\"}\n\n", status: "error", reason: "上游在成功终态前结束事件流。", effort: "medium"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var records []responses.RequestRecord
			var liveRecords []responses.RequestRecord
			h := responses.NewProxy(
				func(string) error { return nil },
				func(string, string) (responses.Upstream, error) {
					return responses.Upstream{
						BaseURL: "https://upstream.example/v1/chat/completions", APIKey: "group-key",
						StationID: 2, StationName: "station", GroupID: 7, GroupName: "selected",
						EgressMode: "proxy", ProxyNodeID: "proxy-fixture", ProxyName: "我的代理",
					}, nil
				},
				roundTripperFunc(func(*http.Request) (*http.Response, error) {
					body := iotest.OneByteReader(strings.NewReader(tc.stream))
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(body)}, nil
				}),
			)
			h.SetRecorder(func(record responses.RequestRecord) error {
				records = append(records, record)
				return nil
			})
			h.SetLiveObserver(func(record responses.RequestRecord) { liveRecords = append(liveRecords, record) })
			requestBody := `{"model":"gpt-5","stream":true}`
			if tc.effort != "" {
				requestBody = fmt.Sprintf(`{"model":"gpt-5","stream":true,"reasoning":{"effort":%q}}`, tc.effort)
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(requestBody))
			req.Header.Set("Authorization", "Bearer cli-key")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if len(records) != 3 {
				t.Fatalf("database record count = %d, want start, route and finish", len(records))
			}
			if len(liveRecords) < 4 || liveRecords[2].FirstByteAt.IsZero() {
				t.Fatalf("live notifications did not include first byte: %+v", liveRecords)
			}
			if w.Body.String() != tc.stream {
				t.Fatalf("relayed stream = %q, want %q", w.Body.String(), tc.stream)
			}
			got := records[len(records)-1]
			if got.Status != tc.status || got.Error != tc.reason || !got.ReasoningCaptured ||
				got.StationID != 2 || got.StationName != "station" ||
				got.GroupID != 7 || got.GroupName != "selected" || got.Model != "gpt-5" || got.Protocol != "responses" ||
				got.EgressMode != "proxy" || got.ProxyNodeID != "proxy-fixture" || got.ProxyName != "我的代理" ||
				records[0].EgressMode != "pending" || records[1].EgressMode != "proxy" ||
				got.ID == "" || got.ID != records[0].ID || got.ID != records[1].ID ||
				got.StartedAt.IsZero() || got.FirstByteAt.IsZero() || got.FinishedAt.IsZero() ||
				got.StartedAt.After(got.FirstByteAt) || got.FirstByteAt.After(got.FinishedAt) ||
				records[0].Model != "" || records[0].ReasoningCaptured || !records[0].FirstByteAt.IsZero() || records[1].GroupID != got.GroupID ||
				!records[1].FirstByteAt.IsZero() || !records[2].FinishedAt.Equal(got.FinishedAt) {
				t.Fatalf("record = %+v", got)
			}
			if tc.effort == "" && got.ReasoningEffort != nil || tc.effort != "" && (got.ReasoningEffort == nil || *got.ReasoningEffort != tc.effort) {
				t.Fatalf("reasoning effort = %v, want %q", got.ReasoningEffort, tc.effort)
			}
		})
	}
}

func TestChatCompletionsRecording(t *testing.T) {
	const finish = `data: {"choices":[{"finish_reason":"stop"}],"usage":null}` + "\r\n\r\n"
	const usage = `data: {"choices":[],"usage":{"prompt_tokens":6,"completion_tokens":0,"total_tokens":6,"prompt_tokens_details":{"cached_tokens":0},"cost":0.00010,"currency":"USD"}}` + "\r\n\r\n"
	const done = "data: [DONE]\r\n\r\n"
	const failure = `data: {"error":{"message":"private error"}}` + "\n\n"
	const crUsage = `data: {"usage":` + "\r" + `data: {"total_tokens":7}}` + "\r\r"

	for _, tc := range []struct {
		name, contentType, body, status          string
		input, output, total, cached, cost, unit string
	}{
		{name: "json", contentType: "application/json", body: `{"choices":[{"message":{"role":"assistant"}}],"usage":{"prompt_tokens":0,"completion_tokens":4,"cost":0}}`, status: "success", input: "0", output: "4", cost: "0"},
		{name: "error in HTTP 200 JSON", contentType: "application/json", body: `{"error":{"message":"private error"},"usage":{"prompt_tokens":2}}`, status: "error", input: "2"},
		{name: "last usage frame", contentType: "text/event-stream", body: finish + usage + done, status: "success", input: "6", output: "0", total: "6", cached: "0", cost: "0.00010", unit: "USD"},
		{
			name: "carriage return delimiters", contentType: "text/event-stream", status: "success",
			body:  strings.ReplaceAll(usage+done, "\r\n", "\r"),
			input: "6", output: "0", total: "6", cached: "0", cost: "0.00010", unit: "USD",
		},
		{
			name: "last amount has no currency", contentType: "text/event-stream", status: "success",
			body:  usage + `data: {"usage":{"cost":0}}` + "\n\n" + done,
			input: "6", output: "0", total: "6", cached: "0", cost: "0",
		},
		{
			name: "currency without an amount", contentType: "text/event-stream", status: "success",
			body:  usage + `data: {"usage":{"currency":"CNY"}}` + "\n\n" + done,
			input: "6", output: "0", total: "6", cached: "0", cost: "0.00010", unit: "USD",
		},
		{name: "CR frames at EOF", contentType: "text/event-stream", body: crUsage + "data: [DONE]\r\r", status: "success", total: "7"},
		{name: "mixed line endings and bytes after done", contentType: "text/event-stream", body: crUsage + "data: [DONE]\n\r\n: trailing comment\r\n\n", status: "success", total: "7"},
		{name: "upstream trailer after done", contentType: "text/event-stream", body: done + ": trailing comment\n\n", status: "success"},
		{name: "unterminated done frame", contentType: "text/event-stream", body: "data: [DONE]\r", status: "error"},
		{name: "missing stream usage", contentType: "text/event-stream", body: finish + done, status: "success"},
		{name: "lost stream after finish reason", contentType: "text/event-stream", body: finish, status: "error"},
		{name: "upstream stream error before done", contentType: "text/event-stream", body: failure + done, status: "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := captureProxy(roundTripperFunc(func(*http.Request) (*http.Response, error) {
				body := iotest.OneByteReader(strings.NewReader(tc.body))
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {tc.contentType}}, Body: io.NopCloser(body)}, nil
			}))
			var records []responses.RequestRecord
			var liveRecords []responses.RequestRecord
			h.SetRecorder(func(record responses.RequestRecord) error {
				records = append(records, record)
				return nil
			})
			h.SetLiveObserver(func(record responses.RequestRecord) { liveRecords = append(liveRecords, record) })
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(fmt.Sprintf(`{"model":"gpt-5","stream":%t,"reasoning_effort":"xhigh"}`, tc.contentType == "text/event-stream")))
			req.Header.Set("Authorization", "Bearer cli-key")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != http.StatusOK || w.Body.String() != tc.body {
				t.Fatalf("HTTP %d, body %q", w.Code, w.Body)
			}
			if len(records) != 3 {
				t.Fatalf("database record updates = %d, want start, route and finish", len(records))
			}
			last := records[2]
			if len(liveRecords) < 4 || liveRecords[2].FirstByteAt.IsZero() {
				t.Fatalf("live notifications did not include first byte: %+v", liveRecords)
			}
			if records[0].ID == "" || records[0].ID != last.ID || records[1].ID != last.ID ||
				last.Protocol != "chat_completions" || last.Status != tc.status ||
				last.ReasoningEffort == nil || *last.ReasoningEffort != "xhigh" ||
				last.FirstByteAt.IsZero() || last.FinishedAt.IsZero() || last.CostUnit != tc.unit || strings.Contains(last.Error, "private error") {
				t.Fatalf("unexpected records: %+v", records)
			}
			assertUsageValue(t, "input", last.InputTokens, tc.input)
			assertUsageValue(t, "output", last.OutputTokens, tc.output)
			assertUsageValue(t, "total", last.TotalTokens, tc.total)
			assertUsageValue(t, "cached", last.CachedTokens, tc.cached)
			assertUsageValue(t, "cost", last.CostAmount, tc.cost)
		})
	}
}

func TestProxyConcurrentRequestsShareNoStreamState(t *testing.T) {
	const requestCount = 4
	release := make(chan struct{})
	closeRelease := sync.OnceFunc(func() { close(release) })
	arrived := make(chan string, requestCount)
	var upstreamCalls atomic.Int32

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" || r.Header.Get("Authorization") != "Bearer group-key" {
			t.Errorf("request used an unexpected upstream target or credential: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var input struct {
			Input string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Errorf("decode request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		arrived <- input.Input
		if input.Input == "rate-limit" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"private upstream detail"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: %s\n\n", input.Input)
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_, _ = fmt.Fprintf(w, "data: completed-%s\n\n", input.Input)
	}))
	defer upstream.Close()

	proxy := httptest.NewServer(responses.NewProxy(
		func(string) error { return nil },
		func(_, model string) (responses.Upstream, error) {
			if model != "gpt-5" {
				return responses.Upstream{}, responses.ErrUnconfigured
			}
			return responses.Upstream{BaseURL: upstream.URL + "/v1/chat/completions", APIKey: "group-key"}, nil
		},
		http.DefaultTransport,
	))
	defer proxy.Close()
	client := &http.Client{Timeout: 10 * time.Second}

	type result struct {
		input string
		resp  *http.Response
		err   error
	}
	results := make(chan result, requestCount)
	inputs := []string{"held-a", "rate-limit", "held-b", "held-c"}
	var requests sync.WaitGroup
	for _, input := range inputs {
		requests.Add(1)
		go func(input string) {
			defer requests.Done()
			body := `{"model":"gpt-5","stream":true,"input":` + strconv.Quote(input) + `}`
			req, err := http.NewRequest(http.MethodPost, proxy.URL+"/v1/responses", strings.NewReader(body))
			if err != nil {
				results <- result{input: input, err: err}
				return
			}
			req.Header.Set("Authorization", "Bearer client-key")
			resp, err := client.Do(req)
			results <- result{input: input, resp: resp, err: err}
		}(input)
	}
	defer func() {
		closeRelease()
		requests.Wait()
	}()

	seen := make(map[string]bool, requestCount)
	for range requestCount {
		select {
		case input := <-arrived:
			seen[input] = true
		case <-time.After(5 * time.Second):
			t.Fatal("a concurrent request did not reach the selected upstream while other streams were open")
		}
	}
	if upstreamCalls.Load() != requestCount || !seen["held-a"] || !seen["rate-limit"] || !seen["held-b"] || !seen["held-c"] {
		t.Fatalf("upstream calls = %d, inputs = %v", upstreamCalls.Load(), seen)
	}
	closeRelease()

	completed := make(map[string]bool, requestCount)
	for range requestCount {
		select {
		case got := <-results:
			if got.err != nil {
				t.Fatalf("request %q failed: %v", got.input, got.err)
			}
			if got.input == "rate-limit" {
				body, err := io.ReadAll(got.resp.Body)
				got.resp.Body.Close()
				if err != nil || got.resp.StatusCode != http.StatusTooManyRequests || strings.Contains(string(body), "private upstream detail") {
					t.Errorf("rate limited caller got HTTP %d and body %q, read error %v", got.resp.StatusCode, body, err)
				}
				completed[got.input] = true
				continue
			}
			if got.resp.StatusCode != http.StatusOK {
				got.resp.Body.Close()
				t.Errorf("request %q got HTTP %d", got.input, got.resp.StatusCode)
				continue
			}
			body, err := io.ReadAll(got.resp.Body)
			got.resp.Body.Close()
			if err != nil || string(body) != "data: "+got.input+"\n\ndata: completed-"+got.input+"\n\n" {
				t.Errorf("request %q received another caller's stream: %q, error %v", got.input, body, err)
			}
			completed[got.input] = true
		case <-time.After(5 * time.Second):
			t.Fatal("a concurrent downstream response did not finish")
		}
	}
	if len(completed) != requestCount || upstreamCalls.Load() != requestCount {
		t.Fatalf("completed callers = %v, upstream calls = %d", completed, upstreamCalls.Load())
	}
}

func TestProxyPreservesUpstreamFailureStatus(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var calls atomic.Int32
			transport := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				return &http.Response{
					StatusCode: status,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":"private"}`)),
					Request:    r,
				}, nil
			})
			proxy := responses.NewProxy(func(string) error { return nil }, func(_, _ string) (responses.Upstream, error) {
				return responses.Upstream{BaseURL: "https://fixture.example/v1/chat/completions", APIKey: "group-key"}, nil
			}, transport)
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-5"}`))
			req.Header.Set("Authorization", "Bearer client-key")
			w := httptest.NewRecorder()
			proxy.ServeHTTP(w, req)
			if w.Code != status || calls.Load() != 1 || strings.Contains(w.Body.String(), "private") {
				t.Fatalf("status %d, calls %d, body %q", w.Code, calls.Load(), w.Body.String())
			}
		})
	}
}

func TestCaptureUpstreamRequestKeepsBillingIDSeparateFromDiagnosticIDs(t *testing.T) {
	for _, test := range []struct {
		name, expected                 string
		header                         http.Header
		wantID, wantSource, wantStatus string
	}{
		{name: "New API billing identifier", expected: responses.NewAPIRequestIDHeader,
			header: http.Header{responses.NewAPIRequestIDHeader: {"202612140635518389582428268d9d6Gg8K3mWW"}},
			wantID: "202612140635518389582428268d9d6Gg8K3mWW", wantSource: responses.NewAPIRequestIDHeader, wantStatus: "protocol"},
		{name: "common identifier is diagnostic", expected: responses.NewAPIRequestIDHeader,
			header: http.Header{"X-Request-Id": {"inner-gateway"}}, wantID: "inner-gateway", wantSource: "X-Request-Id", wantStatus: "diagnostic"},
		{name: "multiple billing identifiers are ambiguous", expected: responses.NewAPIRequestIDHeader,
			header: http.Header{responses.NewAPIRequestIDHeader: {"one", "two"}}, wantSource: responses.NewAPIRequestIDHeader, wantStatus: "ambiguous"},
		{name: "malformed billing identifier is rejected", expected: responses.NewAPIRequestIDHeader,
			header: http.Header{responses.NewAPIRequestIDHeader: {"bad value"}}, wantSource: responses.NewAPIRequestIDHeader, wantStatus: "invalid"},
		{name: "gateway key is never recorded as an identifier", expected: responses.NewAPIRequestIDHeader,
			header: http.Header{responses.NewAPIRequestIDHeader: {"sk-live-secret"}}, wantSource: responses.NewAPIRequestIDHeader, wantStatus: "invalid"},
		{name: "another protocol identifier stays diagnostic", expected: responses.NewAPIRequestIDHeader,
			header: http.Header{responses.Sub2APIRequestIDHeader: {"sub2api-id"}}, wantID: "sub2api-id", wantSource: responses.Sub2APIRequestIDHeader, wantStatus: "diagnostic"},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := &http.Response{StatusCode: http.StatusOK, Header: test.header}
			got := responses.CaptureUpstreamRequest(response, test.expected, "client-secret", "group-secret")
			if got.ID != test.wantID || got.Source != test.wantSource || got.IDStatus != test.wantStatus ||
				got.Forwarding != "forwarded" || got.HTTPStatus != http.StatusOK {
				t.Fatalf("capture = %+v", got)
			}
		})
	}
}

func TestProxyRecordsProtocolRequestIDsForBothProtocolsAndFormats(t *testing.T) {
	for _, test := range []struct {
		name, path, body, responseBody, contentType, requestIDHeader, requestID string
	}{
		{name: "Responses JSON", path: "/v1/responses", body: `{"model":"gpt-5"}`,
			responseBody: `{"status":"completed"}`, contentType: "application/json",
			requestIDHeader: responses.NewAPIRequestIDHeader, requestID: "responses-json-193"},
		{name: "Responses SSE", path: "/v1/responses", body: `{"model":"gpt-5","stream":true}`,
			responseBody: "data: {\"type\":\"response.completed\"}\n\n", contentType: "text/event-stream",
			requestIDHeader: responses.NewAPIRequestIDHeader, requestID: "responses-sse-193"},
		{name: "Chat Completions JSON", path: "/v1/chat/completions", body: `{"model":"gpt-5"}`,
			responseBody: `{"choices":[{"message":{"content":"ok"}}]}`, contentType: "application/json",
			requestIDHeader: responses.Sub2APIRequestIDHeader, requestID: "chat-json-193"},
		{name: "Chat Completions SSE", path: "/v1/chat/completions", body: `{"model":"gpt-5","stream":true}`,
			responseBody: "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n", contentType: "text/event-stream",
			requestIDHeader: responses.Sub2APIRequestIDHeader, requestID: "chat-sse-193"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var latest responses.RequestRecord
			proxy := responses.NewProxy(func(string) error { return nil }, func(string, string) (responses.Upstream, error) {
				return responses.Upstream{BaseURL: "https://fixture.example/v1", RequestIDHeader: test.requestIDHeader}, nil
			}, roundTripperFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK,
					Header: http.Header{"Content-Type": {test.contentType}, test.requestIDHeader: {test.requestID}},
					Body:   io.NopCloser(strings.NewReader(test.responseBody))}, nil
			}))
			proxy.SetRecorder(func(record responses.RequestRecord) error { latest = record; return nil })
			request := httptest.NewRequest(http.MethodPost, test.path, strings.NewReader(test.body))
			request.Header.Set("Authorization", "Bearer client-key")
			response := httptest.NewRecorder()
			proxy.ServeHTTP(response, request)
			if response.Code != http.StatusOK || latest.UpstreamRequest.ID != test.requestID ||
				latest.UpstreamRequest.Source != test.requestIDHeader || latest.UpstreamRequest.IDStatus != "protocol" ||
				latest.UpstreamRequest.Forwarding != "forwarded" || latest.UpstreamRequest.HTTPStatus != http.StatusOK {
				t.Fatalf("response status %d, record %+v", response.Code, latest.UpstreamRequest)
			}
		})
	}
}

func TestProxyMapsUpstreamTimeoutToFailure(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer group-key" {
			t.Errorf("request used an unexpected upstream target or credential: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case <-time.After(200 * time.Millisecond):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"choices":[]}`)
		case <-r.Context().Done():
		}
	}))
	defer upstream.Close()
	transport := &http.Transport{ResponseHeaderTimeout: 50 * time.Millisecond}
	defer transport.CloseIdleConnections()
	proxy := responses.NewProxy(func(string) error { return nil }, func(_, _ string) (responses.Upstream, error) {
		return responses.Upstream{BaseURL: upstream.URL + "/v1/chat/completions", APIKey: "group-key"}, nil
	}, transport)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-5"}`))
	req.Header.Set("Authorization", "Bearer client-key")
	w := httptest.NewRecorder()
	proxy.ServeHTTP(w, req)
	if w.Code != http.StatusGatewayTimeout || calls.Load() != 1 || !strings.Contains(w.Body.String(), "upstream_timeout") {
		t.Fatalf("status %d, calls %d, body %q", w.Code, calls.Load(), w.Body.String())
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestProxyIdentifiesCapabilityRejectionWithoutMislabelingOtherBadRequests(t *testing.T) {
	for _, tc := range []struct {
		name, path, body, wantCode string
	}{
		{name: "Responses capability fields rejected", path: "/v1/responses", body: `{"model":"gpt-6.3-astra","reasoning":{"effort":"high"},"text":{"verbosity":"medium"}}`, wantCode: "upstream_capability_rejected"},
		{name: "Chat capability field rejected", path: "/v1/chat/completions", body: `{"model":"gpt-6.3-astra","reasoning_effort":"high"}`, wantCode: "upstream_capability_rejected"},
		{name: "null verbosity is not a capability request", path: "/v1/responses", body: `{"model":"gpt-5","input":"synthetic","text":{"verbosity":null}}`, wantCode: "upstream_error"},
		{name: "ordinary request rejected", path: "/v1/responses", body: `{"model":"gpt-5","input":"synthetic"}`, wantCode: "upstream_error"},
		{name: "common tool request rejected", path: "/v1/responses", body: `{"model":"gpt-5","input":"synthetic","tools":[{"type":"function","name":"lookup"}],"max_output_tokens":500}`, wantCode: "upstream_error"},
		{name: "text format request without verbosity rejected", path: "/v1/responses", body: `{"model":"gpt-5","input":"synthetic","text":{"format":{"type":"text"}}}`, wantCode: "upstream_error"},
		{name: "Responses rejects Chat-only field", path: "/v1/responses", body: `{"model":"gpt-5","input":"synthetic","reasoning_effort":"high"}`, wantCode: "upstream_error"},
		{name: "Chat rejects Responses-only field", path: "/v1/chat/completions", body: `{"model":"gpt-5","messages":[],"reasoning":{"effort":"high"}}`, wantCode: "upstream_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy := responses.NewProxy(func(string) error { return nil }, func(_, _ string) (responses.Upstream, error) {
				return responses.Upstream{BaseURL: "https://upstream.example/v1", APIKey: "group-key"}, nil
			}, roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusUnprocessableEntity, Header: http.Header{"Content-Type": {"application/json"}},
					Body: io.NopCloser(strings.NewReader(`{"error":{"code":"synthetic_rejection"}}`))}, nil
			}))
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer client-key")
			w := httptest.NewRecorder()
			proxy.ServeHTTP(w, req)
			if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), tc.wantCode) {
				t.Fatalf("HTTP %d body %q, want code %q", w.Code, w.Body.String(), tc.wantCode)
			}
		})
	}
}
