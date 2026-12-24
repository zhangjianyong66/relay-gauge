// Package testupstream provides a small, deterministic OpenAI-compatible
// upstream for local integration tests.
package testupstream

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ScenarioHeader selects a configured scenario for one request. It is meant
// for clients that call this test service directly. RelayGauge integration
// tests select scenarios through the model mapping instead.
const ScenarioHeader = "X-Test-Scenario"

// Config is the JSON configuration consumed by the test-upstream command.
// Empty APIKeys means that the service accepts any bearer token. This is
// useful for protocol-only tests and should not be used as a production
// authentication mechanism.
type Config struct {
	APIKeys         []string            `json:"api_keys,omitempty"`
	Models          []ModelRoute        `json:"models"`
	DefaultScenario string              `json:"default_scenario"`
	Scenarios       map[string]Scenario `json:"scenarios"`
}

// ModelRoute maps a model name to a named response scenario.
type ModelRoute struct {
	ID       string `json:"id"`
	Scenario string `json:"scenario"`
}

// Scenario describes both Responses and Chat Completions behavior. The same
// scenario is intentionally usable from both protocols so a test can compare
// their routing and termination behavior without duplicating fixtures.
type Scenario struct {
	Text                string    `json:"text,omitempty"`
	Chunks              []string  `json:"chunks,omitempty"`
	InitialDelayMS      int       `json:"initial_delay_ms,omitempty"`
	DelayMS             int       `json:"delay_ms,omitempty"`
	ErrorStatus         int       `json:"error_status,omitempty"`
	ErrorMessage        string    `json:"error_message,omitempty"`
	ResponsesTerminal   string    `json:"responses_terminal,omitempty"`
	CloseBeforeComplete bool      `json:"close_before_complete,omitempty"`
	Tool                *ToolCall `json:"tool,omitempty"`
	Usage               Usage     `json:"usage,omitempty"`
}

// ToolCall is emitted on the first request that does not contain a tool
// result. The next request receives the normal text response.
type ToolCall struct {
	Name      string `json:"name"`
	CallID    string `json:"call_id"`
	Arguments string `json:"arguments"`
}

// Usage is returned in successful responses. Zero values are valid and are
// retained to exercise clients that distinguish zero from missing usage.
type Usage struct {
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
	TotalTokens  int64 `json:"total_tokens"`
}

// RequestSummary is the redacted request record exposed by the test service.
// It deliberately contains no request body, response body, authorization
// value, or tool arguments.
type RequestSummary struct {
	ID                 string `json:"id"`
	Path               string `json:"path"`
	Model              string `json:"model,omitempty"`
	Scenario           string `json:"scenario,omitempty"`
	Stream             bool   `json:"stream"`
	ToolResult         bool   `json:"tool_result"`
	AuthorizationValid bool   `json:"authorization_valid"`
	ReceivedAt         string `json:"received_at"`
}

// ListenLoopback binds only a local TCP address, without relying on DNS.
func ListenLoopback(address string) (net.Listener, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(host, "localhost") {
		host = "127.0.0.1"
	}
	ip := net.ParseIP(host)
	if !ip.IsLoopback() {
		return nil, errors.New("测试上游只能监听本机回环地址")
	}
	return net.Listen("tcp", net.JoinHostPort(ip.String(), port))
}

// NewHandler validates cfg and returns an HTTP handler. It does not open a
// listener, which makes it convenient for httptest and external clients.
func NewHandler(cfg Config) (http.Handler, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	state := &handlerState{config: cfg}
	return http.HandlerFunc(state.serveHTTP), nil
}

// Load reads and validates a JSON configuration file.
func Load(filename string) (Config, error) {
	data, err := os.ReadFile(filename)
	if err != nil {
		return Config{}, err
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("读取测试上游配置失败: %w", err)
	}
	if err := cfg.validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// NewLoopbackTransport rewrites virtual HTTPS upstream requests to target,
// which must be an HTTP(S) URL served by the local test service. The original
// Host header is retained so fixtures can assert the selected virtual host.
func NewLoopbackTransport(target string) (http.RoundTripper, error) {
	endpoint, err := url.Parse(strings.TrimSpace(target))
	if err != nil || endpoint.Scheme != "http" || endpoint.Hostname() == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" {
		return nil, errors.New("测试上游地址必须是无认证的 HTTP 地址")
	}
	host := strings.TrimSuffix(strings.ToLower(endpoint.Hostname()), ".")
	if ip := net.ParseIP(host); (ip == nil && host != "localhost") || (ip != nil && !ip.IsLoopback()) {
		return nil, errors.New("测试上游地址必须指向本机回环地址")
	}
	return &loopbackTransport{endpoint: endpoint, transport: http.DefaultTransport}, nil
}

type loopbackTransport struct {
	endpoint  *url.URL
	transport http.RoundTripper
}

func (t *loopbackTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Scheme != "https" || request.URL.Host == "" {
		return nil, errors.New("测试传输只接受虚拟 HTTPS 上游地址")
	}
	out := request.Clone(request.Context())
	out.URL.Scheme = t.endpoint.Scheme
	out.URL.Host = t.endpoint.Host
	out.URL.Path = joinURLPath(t.endpoint.Path, request.URL.Path)
	out.URL.RawPath = ""
	out.URL.RawQuery = request.URL.RawQuery
	out.Host = request.Host
	return t.transport.RoundTrip(out)
}

func (t *loopbackTransport) CloseIdleConnections() {
	if closer, ok := t.transport.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func joinURLPath(prefix, requestPath string) string {
	if prefix == "" || prefix == "/" {
		return requestPath
	}
	return path.Join(prefix, requestPath)
}

type handlerState struct {
	config Config
	serial atomic.Uint64
	mu     sync.Mutex
	logs   []RequestSummary
}

type requestInput struct {
	Model    string          `json:"model"`
	Stream   bool            `json:"stream"`
	Input    json.RawMessage `json:"input"`
	Messages json.RawMessage `json:"messages"`
}

func (s *handlerState) serveHTTP(w http.ResponseWriter, r *http.Request) {
	// Handle proxy requests locally, before dispatching any control endpoints.
	if r.Method == http.MethodConnect || (r.URL.IsAbs() && !allowedProxyTarget(r.URL)) {
		writeAPIError(w, http.StatusForbidden, "proxy_target_forbidden")
		return
	}
	if r.URL.Path == "/__test/requests" {
		s.serveRequestLog(w, r)
		return
	}
	if r.URL.Path == "/healthz" {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		return
	}
	if r.URL.Path == "/v1/models" && r.Method == http.MethodGet {
		if !s.authorized(r) {
			writeAPIError(w, http.StatusUnauthorized, "invalid_api_key")
			return
		}
		requestID := s.nextID("models")
		w.Header().Set("X-Request-Id", requestID)
		s.record(RequestSummary{ID: requestID, Path: r.URL.Path, Stream: false,
			AuthorizationValid: true, ReceivedAt: time.Now().UTC().Format(time.RFC3339Nano)})
		models := make([]map[string]any, 0, len(s.config.Models))
		for _, model := range s.config.Models {
			models = append(models, map[string]any{"id": model.ID, "object": "model", "owned_by": "test-upstream"})
		}
		writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": models})
		return
	}
	if r.Method != http.MethodPost || (r.URL.Path != "/v1/responses" && r.URL.Path != "/v1/chat/completions") {
		writeAPIError(w, http.StatusNotFound, "not_found")
		return
	}
	if !s.authorized(r) {
		writeAPIError(w, http.StatusUnauthorized, "invalid_api_key")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 16<<20+1))
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if len(body) > 16<<20 {
		writeAPIError(w, http.StatusRequestEntityTooLarge, "request_too_large")
		return
	}
	var input requestInput
	if err := json.Unmarshal(body, &input); err != nil || input.Model == "" {
		writeAPIError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	scenarioName := r.Header.Get(ScenarioHeader)
	if scenarioName == "" {
		for _, model := range s.config.Models {
			if model.ID == input.Model {
				scenarioName = model.Scenario
				break
			}
		}
	}
	if scenarioName == "" {
		scenarioName = s.config.DefaultScenario
	}
	scenario, ok := s.config.Scenarios[scenarioName]
	if !ok {
		writeAPIError(w, http.StatusBadRequest, "unknown_scenario")
		return
	}
	requestID := s.nextID(input.Model)
	toolResult := hasToolResult(body)
	s.record(RequestSummary{ID: requestID, Path: r.URL.Path, Model: input.Model, Scenario: scenarioName,
		Stream: input.Stream || r.Header.Get("Accept") == "text/event-stream", ToolResult: toolResult,
		AuthorizationValid: true, ReceivedAt: time.Now().UTC().Format(time.RFC3339Nano)})
	if scenario.InitialDelayMS > 0 && !wait(r.Context(), time.Duration(scenario.InitialDelayMS)*time.Millisecond) {
		return
	}
	w.Header().Set("X-Request-Id", requestID)
	if scenario.ErrorStatus != 0 {
		writeAPIErrorMessage(w, scenario.ErrorStatus, "upstream_error", scenario.ErrorMessage)
		return
	}
	if input.Stream || r.Header.Get("Accept") == "text/event-stream" {
		s.serveStream(w, r.Context(), r.URL.Path == "/v1/chat/completions", requestID, scenario, toolResult)
		return
	}
	s.serveJSON(w, r.URL.Path == "/v1/chat/completions", requestID, scenario, toolResult)
}

func allowedProxyTarget(target *url.URL) bool {
	return target.Scheme == "http" && target.User == nil && strings.HasPrefix(target.EscapedPath(), "/v1/") &&
		(target.Host == "generation.workbench.test" || target.Host == "relay.workbench.test")
}

func (s *handlerState) serveJSON(w http.ResponseWriter, chat bool, requestID string, scenario Scenario, toolResult bool) {
	text := scenarioText(scenario)
	if chat {
		if scenario.Tool != nil && !toolResult {
			writeJSON(w, http.StatusOK, map[string]any{"id": requestID, "object": "chat.completion", "choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": scenario.Tool.CallID, "type": "function", "function": map[string]string{"name": scenario.Tool.Name, "arguments": scenario.Tool.Arguments}}}}, "finish_reason": "tool_calls"}}, "usage": chatUsage(scenario.Usage)})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": requestID, "object": "chat.completion", "choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": text}, "finish_reason": "stop"}}, "usage": chatUsage(scenario.Usage)})
		return
	}
	status := "completed"
	if scenario.ResponsesTerminal != "" {
		status = scenario.ResponsesTerminal
	}
	output := []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": text}}}}
	if scenario.Tool != nil && !toolResult {
		output = []any{map[string]any{"type": "function_call", "name": scenario.Tool.Name, "call_id": scenario.Tool.CallID, "arguments": scenario.Tool.Arguments}}
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": requestID, "object": "response", "status": status, "output": output, "usage": responsesUsage(scenario.Usage)})
}

func (s *handlerState) serveStream(w http.ResponseWriter, ctx context.Context, chat bool, requestID string, scenario Scenario, toolResult bool) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeAPIError(w, http.StatusInternalServerError, "stream_unsupported")
		return
	}
	emit := func(value any) bool {
		data, err := json.Marshal(value)
		if err != nil {
			return false
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
			return false
		}
		flusher.Flush()
		return wait(ctx, time.Duration(scenario.DelayMS)*time.Millisecond)
	}
	text := scenarioText(scenario)
	chunks := scenario.Chunks
	if len(chunks) == 0 {
		chunks = []string{text}
	}
	if !chat {
		if !emit(map[string]any{"type": "response.created", "response": map[string]any{"id": requestID, "status": "in_progress"}}) {
			return
		}
		if scenario.Tool != nil && !toolResult {
			if !emit(map[string]any{"type": "response.output_item.done", "item": map[string]any{"type": "function_call", "name": scenario.Tool.Name, "call_id": scenario.Tool.CallID, "arguments": scenario.Tool.Arguments}}) {
				return
			}
		} else {
			for _, chunk := range chunks {
				if !emit(map[string]any{"type": "response.output_text.delta", "delta": chunk}) {
					return
				}
			}
			if !emit(map[string]any{"type": "response.output_item.done", "item": map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": text}}}}) {
				return
			}
		}
		if scenario.CloseBeforeComplete {
			return
		}
		if scenario.ResponsesTerminal == "failed" || scenario.ResponsesTerminal == "incomplete" {
			emit(map[string]any{"type": "response." + scenario.ResponsesTerminal, "response": map[string]any{"id": requestID, "status": scenario.ResponsesTerminal}})
			return
		}
		emit(map[string]any{"type": "response.completed", "response": map[string]any{"id": requestID, "status": "completed", "usage": responsesUsage(scenario.Usage)}})
		return
	}
	toolCall := scenario.Tool != nil && !toolResult
	if toolCall {
		if !emit(map[string]any{"id": requestID, "object": "chat.completion.chunk", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": scenario.Tool.CallID, "type": "function", "function": map[string]string{"name": scenario.Tool.Name, "arguments": scenario.Tool.Arguments}}}}}}}) {
			return
		}
		if !emit(map[string]any{"id": requestID, "object": "chat.completion.chunk", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}}}) {
			return
		}
	} else {
		for _, chunk := range chunks {
			if !emit(map[string]any{"id": requestID, "object": "chat.completion.chunk", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": chunk}}}}) {
				return
			}
		}
	}
	finishReason := "stop"
	if toolCall {
		finishReason = "tool_calls"
	}
	if !emit(map[string]any{"id": requestID, "object": "chat.completion.chunk", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": finishReason}}, "usage": chatUsage(scenario.Usage)}) {
		return
	}
	if !scenario.CloseBeforeComplete {
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		flusher.Flush()
	}
}

func (s *handlerState) authorized(r *http.Request) bool {
	if len(s.config.APIKeys) == 0 {
		return true
	}
	scheme, token, ok := strings.Cut(strings.TrimSpace(r.Header.Get("Authorization")), " ")
	return ok && strings.EqualFold(scheme, "Bearer") && token != "" && !strings.ContainsAny(token, " \t") && slices.Contains(s.config.APIKeys, token)
}

func (s *handlerState) record(summary RequestSummary) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logs = append(s.logs, summary)
}

func (s *handlerState) serveRequestLog(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.mu.Lock()
		logs := slices.Clone(s.logs)
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"requests": logs})
	case http.MethodDelete:
		s.mu.Lock()
		s.logs = nil
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]string{"status": "cleared"})
	default:
		writeAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed")
	}
}

func (s *handlerState) nextID(model string) string {
	n := s.serial.Add(1)
	hash := sha256.Sum256([]byte(model))
	return "test-" + hex.EncodeToString(hash[:4]) + "-" + strconv.FormatUint(n, 10)
}

func (c Config) validate() error {
	if len(c.Scenarios) == 0 {
		return errors.New("测试上游至少需要一个场景")
	}
	if c.DefaultScenario == "" {
		return errors.New("测试上游必须设置 default_scenario")
	}
	if _, ok := c.Scenarios[c.DefaultScenario]; !ok {
		return fmt.Errorf("默认场景不存在: %s", c.DefaultScenario)
	}
	seen := make(map[string]struct{}, len(c.Models))
	for _, model := range c.Models {
		if model.ID == "" || model.Scenario == "" {
			return errors.New("测试上游模型映射缺少 id 或 scenario")
		}
		if _, ok := seen[model.ID]; ok {
			return fmt.Errorf("测试上游模型重复: %s", model.ID)
		}
		seen[model.ID] = struct{}{}
		if _, ok := c.Scenarios[model.Scenario]; !ok {
			return fmt.Errorf("模型场景不存在: %s", model.Scenario)
		}
	}
	for name, scenario := range c.Scenarios {
		if scenario.InitialDelayMS < 0 || scenario.InitialDelayMS > 60000 {
			return fmt.Errorf("场景 %s 的 initial_delay_ms 超出范围", name)
		}
		if scenario.DelayMS < 0 || scenario.DelayMS > 60000 {
			return fmt.Errorf("场景 %s 的 delay_ms 超出范围", name)
		}
		if scenario.ErrorStatus != 0 && (scenario.ErrorStatus < 400 || scenario.ErrorStatus > 599) {
			return fmt.Errorf("场景 %s 的 error_status 无效", name)
		}
		if scenario.ResponsesTerminal != "" && scenario.ResponsesTerminal != "failed" && scenario.ResponsesTerminal != "incomplete" {
			return fmt.Errorf("场景 %s 的 responses_terminal 无效", name)
		}
	}
	return nil
}

func wait(ctx context.Context, duration time.Duration) bool {
	if duration <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func hasToolResult(body []byte) bool {
	var value any
	if json.Unmarshal(body, &value) != nil {
		return false
	}
	var visit func(any) bool
	visit = func(value any) bool {
		switch item := value.(type) {
		case map[string]any:
			if item["type"] == "function_call_output" || item["role"] == "tool" {
				return true
			}
			for _, child := range item {
				if visit(child) {
					return true
				}
			}
		case []any:
			for _, child := range item {
				if visit(child) {
					return true
				}
			}
		}
		return false
	}
	return visit(value)
}

func scenarioText(scenario Scenario) string {
	if scenario.Text != "" {
		return scenario.Text
	}
	return strings.Join(scenario.Chunks, "")
}

func chatUsage(usage Usage) map[string]int64 {
	return map[string]int64{"prompt_tokens": usage.InputTokens, "completion_tokens": usage.OutputTokens, "total_tokens": usage.TotalTokens}
}

func responsesUsage(usage Usage) map[string]int64 {
	return map[string]int64{"input_tokens": usage.InputTokens, "output_tokens": usage.OutputTokens, "total_tokens": usage.TotalTokens}
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeAPIError(w http.ResponseWriter, status int, code string) {
	writeAPIErrorMessage(w, status, code, code)
}

func writeAPIErrorMessage(w http.ResponseWriter, status int, code, message string) {
	if message == "" {
		message = code
	}
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": message, "type": "test_upstream_error"}})
}
