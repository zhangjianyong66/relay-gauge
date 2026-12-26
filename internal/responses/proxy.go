package responses

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"relaygauge/internal/gptmodel"
	"relaygauge/internal/logging"
	"relaygauge/internal/openai"
	"relaygauge/internal/relaytransport"
	"relaygauge/internal/validation"
)

const (
	responsesTimeout    = 30 * time.Minute
	upstreamIdleTimeout = 3 * time.Minute
	maxRequestBytes     = 16 << 20
	errorBodyTimeout    = 100 * time.Millisecond
	maxErrorBodyBytes   = 64 << 10
)

var (
	ErrServiceStopping    = errors.New("中转服务停止，请求已中断。")
	ErrUnauthorized       = errors.New("RelayGauge 客户端 Key 无效。")
	ErrUnavailable        = errors.New("当前中转分组不可用或不支持该模型。")
	ErrQualityUnavailable = errors.New("无过关渠道，严格模式已暂停转发。请联系管理员在「模型与接入」复测、修改路由或临时放行。")
	ErrUnconfigured       = errors.New("模型未配置中转分组。")
)

type Upstream struct {
	Observe         func(RequestRecord, bool) `json:"-"`
	Health          func(HealthResult)        `json:"-"`
	BaseURL         string
	APIKey          string
	Models          []string
	StationID       int64
	StationName     string
	GroupID         int64
	GroupName       string
	RoutePosition   int
	RouteSwitched   bool
	RouteReason     string
	EgressMode      string
	ProxyNodeID     string
	ProxyName       string
	RequestIDHeader string
	CostSnapshot    CostSnapshot
	Transport       http.RoundTripper `json:"-"`
	NotificationErr error             `json:"-"`
}

// HealthResult is emitted after a request has finished using one selected
// channel. It deliberately excludes client cancellation from channel health.
type HealthResult struct {
	Outcome    string
	Kind       string
	HTTPStatus int
	Reason     string
}

// CostSnapshot freezes the non-sensitive routing and pricing inputs for one request.
type CostSnapshot struct {
	StationID                                    int64
	StationName                                  string
	ConnectionID                                 int64
	Provider                                     string
	PanelURL                                     string
	BaseURL                                      string
	AccountIDHash                                string
	RemoteGroupID                                string
	RemoteKeyID                                  string
	GroupMultiplier                              *string
	CachedPrice, LongCachedPrice, QuoteUpdatedAt string
	QuoteCapturedAt                              time.Time
	Currency                                     string
	PriceVersion                                 string
	InputPricePerMillion                         string
	OutputPricePerMillion                        string
	LongContext                                  bool
	LongContextThreshold                         int64
	LongContextInputMultiplier                   string
	LongContextOutputMultiplier                  string
}

// QuoteEvidence is only for a protocol adapter that authenticated the billing
// identity and the meaning of a response multiplier. Neither ordinary New API
// nor Sub2API responses currently qualify. Never infer this from usage.cost.
type QuoteEvidence struct {
	Verified                               bool
	StationID, ConnectionID                int64
	Provider, AccountIDHash, RemoteGroupID string
	Basis, Multiplier                      string
}

// AccountGroupRate is the account override (otherwise the base group rate),
// excluding transient surcharges and model-specific price adjustments.
const AccountGroupRate = "account_group_rate"

type RequestRecord struct {
	CodexCLI          bool
	ID                string
	HTTPRequestID     string
	Protocol          string
	Model             string
	ReasoningEffort   *string
	ReasoningCaptured bool
	ReceivedBytes     int64
	LastOutputAt      time.Time
	StationID         int64
	StationName       string
	GroupID           int64
	GroupName         string
	RoutePosition     int
	RouteSwitched     bool
	RouteReason       string
	EgressMode        string
	ProxyNodeID       string
	ProxyName         string
	StartedAt         time.Time
	FirstByteAt       time.Time
	FinishedAt        time.Time
	Status            string
	Error             string
	FailureKind       string
	RetryGroup        string
	RetryAttempt      int
	ToolCallCount     int
	ToolResultCount   int
	ContinuityStatus  string
	InputTokens       *int64
	InputUsageStatus  *string
	OutputTokens      *int64
	TotalTokens       *int64
	CachedTokens      *int64
	CachedUsageStatus *string
	CostAmount        *string
	CostUnit          string
	UpstreamRequest   UpstreamRequest
	CostSnapshot      CostSnapshot
	QuoteEvidence     *QuoteEvidence `json:"-"`

	snapshotID string
	writeStep  RequestWriteStep
}

// RequestWriteStep identifies proxy writes with a known starting state.
// Only a successful, synchronous recorder call acknowledges a prior commit.
// Standalone records (including copies with a new ID) must be self-contained.
type RequestWriteStep uint8

const (
	StandaloneSnapshot RequestWriteStep = iota
	AcceptRequest
	RouteAfterAcceptance
	FinishAfterRoute
)

func (record RequestRecord) WriteStep() RequestWriteStep {
	if record.snapshotID == "" || record.snapshotID != record.ID {
		return StandaloneSnapshot
	}
	return record.writeStep
}

type Proxy struct {
	authorize         func(string) error
	lookup            func(string, string) (Upstream, error)
	transport         http.RoundTripper
	transportOverride http.RoundTripper
	record            func(RequestRecord) error
	liveObserver      func(RequestRecord)
	capabilityProfile capabilityProfile
	idleTimeout       time.Duration
	totalTimeout      time.Duration
}

// NewProxy accepts a lookup that checks the client key and uses an empty model for the catalog.
func NewProxy(authorize func(clientKey string) error, lookup func(clientKey, model string) (Upstream, error), transport http.RoundTripper) *Proxy {
	return &Proxy{authorize: authorize, lookup: lookup, transport: transport, idleTimeout: upstreamIdleTimeout, totalTimeout: responsesTimeout}
}

func (p *Proxy) SetRecorder(record func(RequestRecord) error) { p.record = record }

// SetCapabilityProfile selects the model metadata exposed to Codex clients.
// Unknown values use the stable profile.
func (p *Proxy) SetCapabilityProfile(profile string) {
	switch capabilityProfile(profile) {
	case profileExperimental, profileCompatible:
		p.capabilityProfile = capabilityProfile(profile)
	default:
		p.capabilityProfile = profileStable
	}
}

// SetLiveObserver registers a process-local observer for in-flight request snapshots.
func (p *Proxy) SetLiveObserver(observer func(RequestRecord)) { p.liveObserver = observer }

// SetTransportOverride is intended for local integration tests. It routes all
// selected upstreams through the supplied transport while leaving production
// station-specific transport selection unchanged.
func (p *Proxy) SetTransportOverride(transport http.RoundTripper) {
	p.transportOverride = transport
}

func relayError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}

func copyRequestHeaders(destination, source http.Header) {
	hopByHop := map[string]bool{
		"Connection": true, "Keep-Alive": true, "Proxy-Authenticate": true, "Proxy-Authorization": true,
		"Proxy-Connection": true, "Te": true, "Trailer": true, "Transfer-Encoding": true, "Upgrade": true,
	}
	for _, value := range source.Values("Connection") {
		for _, name := range strings.Split(value, ",") {
			hopByHop[http.CanonicalHeaderKey(strings.TrimSpace(name))] = true
		}
	}
	for name, values := range source {
		canonical := http.CanonicalHeaderKey(name)
		lower := strings.ToLower(canonical)
		if canonical == "Authorization" || canonical == "Proxy-Authorization" || canonical == "X-Api-Key" || canonical == "Api-Key" ||
			canonical == "X-Auth-Token" || canonical == "X-Access-Token" || canonical == "Cookie" ||
			canonical == "Host" || canonical == "Content-Length" || canonical == "Content-Type" || canonical == "Accept" ||
			hopByHop[canonical] ||
			strings.HasPrefix(lower, "x-forwarded-") || lower == "forwarded" {
			continue
		}
		destination[canonical] = append([]string(nil), values...)
	}
}

// The CLI supplies both headers. They classify usage and grant no permissions.
func isCodexCLI(r *http.Request) bool {
	origin := r.Header.Get("Originator")
	switch origin {
	case "codex-tui", "codex_exec", "codex_cli_rs":
		return strings.HasPrefix(r.UserAgent(), origin+"/")
	}
	return false
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	startedAt := time.Now().UTC()
	path := r.URL.EscapedPath()
	catalog := path == "/v1/models"
	method := http.MethodPost
	if catalog {
		method = http.MethodGet
	}
	if r.Method != method {
		w.Header().Set("Allow", method)
		relayError(w, http.StatusMethodNotAllowed, "method_not_allowed", "请使用 "+method+"。")
		return
	}
	if p == nil {
		relayError(w, http.StatusServiceUnavailable, "relay_unavailable", "Codex 中转尚未启用。")
		return
	}
	scheme, key, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || len(r.Header.Values("Authorization")) != 1 || key == "" || !validation.APIKey(key) {
		rejectResponsesKey(w)
		return
	}
	if catalog {
		upstream, err := p.lookup(key, "")
		if err != nil {
			writeRelayLookupError(w, err, "")
			return
		}
		var version string
		if versions := r.URL.Query()["client_version"]; len(versions) == 1 {
			version = versions[0]
		}
		writeResponsesModels(w, upstream.Models, version, p.capabilityProfile)
		return
	}
	if err := p.authorize(key); err != nil {
		writeRelayLookupError(w, err, "")
		return
	}
	chat := path == "/v1/chat/completions"
	protocol := "responses"
	if chat {
		protocol = chatProtocol
	}
	entry := RequestRecord{Protocol: protocol, CodexCLI: !chat && isCodexCLI(r), StartedAt: startedAt, Status: "running", EgressMode: "pending",
		HTTPRequestID: logging.RequestID(r.Context())}
	result, reason := "error", "中转请求处理失败。"
	healthKind, healthStatus := "", 0
	track := p.record != nil
	terminalStep := StandaloneSnapshot
	if track {
		entry.ID = rand.Text()
		entry.UpstreamRequest = UpstreamRequest{Forwarding: "not_forwarded", IDStatus: "not_observed"}
		if err := p.record(entry.forWrite(AcceptRequest)); err != nil {
			logRequestRecordWriteFailure(entry, "accepted", err)
			relayError(w, http.StatusServiceUnavailable, "relay_unavailable", "无法记录中转请求。")
			return
		}
		p.publishLive(entry)
		defer func() {
			if entry.EgressMode == "pending" {
				entry.EgressMode = "unselected"
				terminalStep = StandaloneSnapshot // The egress snapshot is still changing.
			}
			if result == "disconnected" && errors.Is(context.Cause(r.Context()), ErrServiceStopping) {
				result, reason = "interrupted", ErrServiceStopping.Error()
			}
			entry.Status, entry.Error, entry.FinishedAt = result, reason, time.Now().UTC()
			entry.FailureKind = RequestFailureKind(result, healthKind, reason)
			p.publishRecord(entry, terminalStep)
			attrs := []any{"event", "codex.request_completed", "request_id", entry.ID,
				"protocol", entry.Protocol, "model", entry.Model, "status", entry.Status,
				"duration_ms", float64(entry.FinishedAt.Sub(entry.StartedAt)) / float64(time.Millisecond)}
			if entry.HTTPRequestID != "" {
				attrs = append(attrs, "http_request_id", entry.HTTPRequestID)
			}
			slog.Info("codex.request_completed", attrs...)
		}()
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	if r.Context().Err() != nil {
		result, reason = "disconnected", "客户端在发送请求时断开。"
		return
	}
	if err != nil {
		var limitErr *http.MaxBytesError
		if errors.As(err, &limitErr) {
			reason = "请求体超过大小限制。"
			relayError(w, http.StatusRequestEntityTooLarge, "request_too_large", reason)
		} else {
			reason = "读取请求体失败。"
			relayError(w, http.StatusBadRequest, "invalid_request", reason)
		}
		return
	}
	entry.ReasoningCaptured = true
	var input struct {
		Model     string `json:"model"`
		Stream    bool   `json:"stream"`
		Reasoning struct {
			Effort *string `json:"effort"`
		} `json:"reasoning"`
		ReasoningEffort *string         `json:"reasoning_effort"`
		Text            json.RawMessage `json:"text"`
		Tools           json.RawMessage `json:"tools"`
		MaxOutputTokens json.RawMessage `json:"max_output_tokens"`
	}
	decodeErr := json.Unmarshal(body, &input)
	if chat {
		entry.ReasoningEffort = input.ReasoningEffort
	} else {
		entry.ReasoningEffort = input.Reasoning.Effort
	}
	if decodeErr != nil || strings.TrimSpace(input.Model) == "" {
		reason = "请指定有效的 model。"
		relayError(w, http.StatusBadRequest, "invalid_request", reason)
		return
	}
	if err := validation.GroupText("模型", input.Model); err != nil {
		reason = err.Error()
		relayError(w, http.StatusBadRequest, "invalid_request", reason)
		return
	}

	textSettings := map[string]json.RawMessage{}
	if len(input.Text) > 0 {
		_ = json.Unmarshal(input.Text, &textSettings)
	}
	capabilityRequested := input.Reasoning.Effort != nil && *input.Reasoning.Effort != ""
	if rawVerbosity := textSettings["verbosity"]; len(rawVerbosity) > 0 && string(rawVerbosity) != "null" {
		capabilityRequested = true
	}
	if chat {
		capabilityRequested = input.ReasoningEffort != nil
	}
	entry.Model = input.Model
	entry.RetryGroup = requestRetryGroup(key, r.Header.Get("Idempotency-Key"), body)
	upstream, err := p.lookup(key, input.Model)
	if upstream.NotificationErr != nil {
		entry.WarnStorageFailure("codex.quality_notification_failed", "notify_quality_paused", upstream.NotificationErr)
	}
	entry.StationID, entry.StationName = upstream.StationID, upstream.StationName
	entry.GroupID, entry.GroupName = upstream.GroupID, upstream.GroupName
	entry.RoutePosition, entry.RouteSwitched, entry.RouteReason = upstream.RoutePosition, upstream.RouteSwitched, upstream.RouteReason
	entry.EgressMode, entry.ProxyNodeID, entry.ProxyName = upstream.EgressMode, upstream.ProxyNodeID, upstream.ProxyName
	if entry.EgressMode == "" {
		entry.EgressMode = "unselected"
	}
	entry.CostSnapshot = upstream.CostSnapshot
	if r.Context().Err() != nil {
		result, reason = "disconnected", "客户端在上游响应前断开。"
		return
	}
	if err != nil {
		reason = relayFailureReason(err)
		writeRelayLookupError(w, err, input.Model)
		return
	}
	continuity := inspectToolContinuity(body)
	entry.ToolCallCount = continuity.Calls
	entry.ToolResultCount = continuity.Results
	entry.ContinuityStatus = continuity.Status
	if upstream.Health != nil {
		defer func() {
			upstream.Health(HealthResult{Outcome: result, Kind: healthKind, HTTPStatus: healthStatus, Reason: reason})
		}()
	}
	if track && p.publishRecord(entry, RouteAfterAcceptance) == nil {
		terminalStep = FinishAfterRoute
	}
	endpoint, err := openai.ChatEndpoint(upstream.BaseURL)
	if err != nil {
		reason = "上游地址无效。"
		relayError(w, http.StatusServiceUnavailable, "relay_unavailable", "上游分组地址无效。")
		return
	}
	if !chat {
		endpoint = strings.TrimSuffix(endpoint, "/chat/completions") + "/responses"
	}
	ctx, cancel := context.WithTimeout(r.Context(), p.totalTimeout)
	defer cancel()
	requestCtx, cancelRequest := context.WithCancelCause(ctx)
	defer cancelRequest(nil)
	idleWatch := newUpstreamIdleWatch(p.idleTimeout, cancelRequest)
	defer idleWatch.stop()
	request, err := http.NewRequestWithContext(requestCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		reason = "无法建立上游请求。"
		relayError(w, http.StatusServiceUnavailable, "relay_unavailable", "上游分组地址无效。")
		return
	}
	request.Header.Set("Authorization", "Bearer "+upstream.APIKey)
	copyRequestHeaders(request.Header, r.Header)
	request.Header.Set("Authorization", "Bearer "+upstream.APIKey)
	accept := "application/json"
	if input.Stream {
		accept = "text/event-stream"
	}
	request.Header.Set("Accept", accept)
	request.Header.Set("Content-Type", "application/json")
	request.URL.RawQuery = r.URL.RawQuery
	// The workbench has a shorter write deadline. Bound the entire relay request separately.
	writer := http.NewResponseController(w)
	deadline, _ := ctx.Deadline()
	// Leave time to write a 504 after the upstream deadline fires.
	if err := writer.SetWriteDeadline(deadline.Add(time.Second)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		reason = "无法建立中转响应。"
		relayError(w, http.StatusServiceUnavailable, "relay_unavailable", reason)
		return
	}
	transport := p.transportOverride
	if transport == nil {
		transport = upstream.Transport
		if transport == nil {
			transport = p.transport
		}
	}
	if p.idleTimeout < p.totalTimeout {
		idleWatch.start()
	}
	entry.RetryAttempt = 1 // RelayGauge sends at most one upstream attempt per inbound request.
	response, err := transport.RoundTrip(request)
	if upstream.Observe != nil {
		defer func() {
			if result != "disconnected" {
				entry.Status = result
				upstream.Observe(entry, input.Stream)
			}
		}()
	}
	if err != nil {
		if track {
			switch {
			case errors.Is(err, relaytransport.ErrAddress), errors.Is(err, relaytransport.ErrProxyAddress), errors.Is(err, relaytransport.ErrProxyNotConfigured):
			default:
				entry.UpstreamRequest.Forwarding = "unknown"
			}
		}
		if r.Context().Err() != nil {
			result, reason = "disconnected", "客户端在上游响应前断开。"
			return
		}
		if requestCtx.Err() != nil {
			healthKind, reason = p.timeoutFailure(requestCtx)
			relayError(w, http.StatusGatewayTimeout, healthKind, reason)
			return
		}
		if errors.Is(err, relaytransport.ErrProxyUnavailable) || errors.Is(err, relaytransport.ErrProxyAddress) || errors.Is(err, relaytransport.ErrProxyNotConfigured) {
			healthKind = "proxy"
			reason = "上游代理连接阶段失败。"
			relayError(w, http.StatusBadGateway, "upstream_proxy_error", "上游代理连接失败或拒绝请求。")
			return
		}
		var networkError net.Error
		if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &networkError) && networkError.Timeout() {
			healthKind = "timeout"
			reason = "等待上游响应超时。"
			relayError(w, http.StatusGatewayTimeout, "upstream_timeout", reason)
			return
		}
		reason = "无法连接上游服务。"
		healthKind = "connect"
		relayError(w, http.StatusBadGateway, "upstream_error", "无法读取上游响应。")
		return
	}
	defer response.Body.Close()
	bodyReader := io.Reader(&upstreamActivityReader{Reader: response.Body, activity: idleWatch.reset})
	var observedBody *observedResponseBody
	if track {
		entry.UpstreamRequest = captureUpstreamRequest(response, upstream.RequestIDHeader, key, upstream.APIKey)
		observedBody = &observedResponseBody{Reader: bodyReader, record: &entry, publishEachRead: input.Stream}
		bodyReader = observedBody
	}
	contentType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		healthKind, healthStatus = "http", response.StatusCode
		status := response.StatusCode
		code, message := "upstream_error", "上游请求失败。"
		if status < 400 || status > 599 {
			status = http.StatusBadGateway
		}
		if capabilityRequested && (status == http.StatusBadRequest || status == http.StatusUnprocessableEntity) {
			code, message = "upstream_capability_rejected", "上游拒绝了请求中的模型能力字段。请核对该渠道支持的推理强度、verbosity、上下文和工具能力。"
		}
		relayError(w, status, code, message)
		if track {
			readErrorResponse(writer, bodyReader, cancel, contentType, &entry)
		}
		reason = fmt.Sprintf("上游返回 HTTP %d。", response.StatusCode)
		return
	}
	if contentType != accept {
		healthKind = "format"
		relayError(w, http.StatusBadGateway, "upstream_error", "上游响应格式与请求不符。")
		if track {
			readErrorResponse(writer, bodyReader, cancel, contentType, &entry)
		}
		reason = "上游响应格式与请求不符。"
		return
	}
	if track {
		observedBody.publish = p.publishLive
	}
	if !input.Stream {
		result, reason = writeRelayJSON(w, response.StatusCode, bodyReader, requestCtx, &entry)
		if result == "error" && healthKind == "" {
			if strings.Contains(reason, "完整有效") {
				healthKind = "format"
			} else {
				healthKind = "business"
			}
		}
		if result == "disconnected" && r.Context().Err() == nil && requestCtx.Err() != nil {
			result = "error"
			healthKind, reason = p.timeoutFailure(requestCtx)
			relayError(w, http.StatusGatewayTimeout, healthKind, reason)
		}
		if track {
			p.publishLive(entry)
		}
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	if !chat && len(input.Tools) > 0 {
		w.Header().Set("X-Should-Retry", "false")
	}
	if !chat && len(input.Tools) > 0 {
		// Do not expose a tool call until the upstream confirms the complete
		// Responses turn. Some clients retry an incomplete stream and would
		// otherwise execute a tool item from both the failed and retried turn.
		var payload bytes.Buffer
		var toolEvents responseEvents
		var terminal, terminalReason string
		var readErr error
		var buf [32 << 10]byte
		for {
			n, err := bodyReader.Read(buf[:])
			if n > 0 {
				if payload.Len()+n > openai.MaxResponseBytes {
					readErr = fmt.Errorf("tool response exceeds size limit")
					break
				}
				_, _ = payload.Write(buf[:n])
				terminal, terminalReason = toolEvents.read(buf[:n], &entry, false)
				if terminal != "" {
					break
				}
			}
			if err != nil {
				readErr = err
				break
			}
		}
		if readErr == nil && payload.Len() <= openai.MaxResponseBytes {
			if terminal == "success" {
				if _, writeErr := w.Write(payload.Bytes()); writeErr == nil {
					writeErr = writer.Flush()
					if writeErr == nil {
						result, reason = "success", ""
						if track {
							p.publishLive(entry)
						}
						return
					}
				}
			}
			if terminalReason != "" {
				healthKind = "business"
				reason = terminalReason
			} else if r.Context().Err() != nil {
				result, reason = "disconnected", "客户端在接收事件流时断开。"
				return
			} else if requestCtx.Err() != nil {
				healthKind, reason = p.timeoutFailure(requestCtx)
			} else {
				healthKind, reason = "stream", "上游在成功终态前结束事件流。"
			}
		} else if readErr != nil {
			if r.Context().Err() != nil {
				result, reason = "disconnected", "客户端在接收事件流时断开。"
				return
			}
			if requestCtx.Err() != nil {
				healthKind, reason = p.timeoutFailure(requestCtx)
			} else {
				healthKind, reason = "stream", "读取上游工具响应失败。"
			}
		} else {
			healthKind, reason = "format", "上游工具响应超过大小限制。"
		}
		result = "error"
		if err := writer.Flush(); err != nil {
			result, reason = "disconnected", "客户端在接收事件流时断开。"
			return
		}
		if healthKind == "upstream_idle_timeout" || healthKind == "upstream_timeout" {
			writeSSEError(w, healthKind, reason)
		} else {
			writeSSEFailure(w, "upstream_stream_error", reason)
		}
		return
	}
	if err := writer.Flush(); err != nil {
		result, reason = "disconnected", "客户端在接收事件流时断开。"
		return
	}
	// Forward the original bytes. Responses ends at its terminal event, while
	// Chat Completions continues forwarding through the end of the upstream body.
	var buf [32 << 10]byte
	var events responseEvents
	var terminal, terminalReason string
	for {
		n, readErr := bodyReader.Read(buf[:])
		var observedTerminal, observedReason string
		if terminal == "" && (track || !chat) {
			observedTerminal, observedReason = events.read(buf[:n], &entry, readErr != nil)
		}
		if n > 0 {
			_, writeErr := w.Write(buf[:n])
			if writeErr == nil {
				writeErr = writer.Flush()
			}
			if writeErr != nil {
				if terminal == "" {
					terminal, terminalReason = "disconnected", "客户端在接收事件流时断开。"
				}
				break
			}
		}
		if observedTerminal != "" {
			// Only acknowledge a terminal event once its bytes have been flushed.
			terminal, terminalReason = observedTerminal, observedReason
			events = responseEvents{chatError: events.chatError}
		}
		if readErr != nil || !chat && terminal != "" {
			if terminal == "" {
				if r.Context().Err() != nil {
					terminal, terminalReason = "disconnected", "客户端在成功终态前断开。"
				} else if requestCtx.Err() != nil {
					terminal = "error"
					healthKind, terminalReason = p.timeoutFailure(requestCtx)
				} else {
					healthKind = "stream"
					terminal, terminalReason = "error", "上游在成功终态前结束事件流。"
				}
			}
			break
		}
	}
	result, reason = terminal, terminalReason
	if events.chatError != "" {
		healthKind = "business"
		result, reason = "error", events.chatError
	}
	if !chat && result == "error" && (healthKind == "upstream_idle_timeout" || healthKind == "upstream_timeout") && r.Context().Err() == nil {
		writeSSEError(w, healthKind, reason)
	}
}

// requestRetryGroup correlates explicit idempotency keys and exact replayed
// Codex requests. Codex keeps turn_id stable across a turn's stream retry, so
// combining it with model and input separates retries from later model steps
// whose history now contains tool results. The digest is keyed with the client
// credential and never stores request content or the raw turn identifier.
func requestRetryGroup(clientKey, idempotencyKey string, body []byte) string {
	if value := strings.TrimSpace(idempotencyKey); value != "" && len(value) <= 256 {
		digest := sha256.Sum256([]byte(clientKey + "\x00idempotency\x00" + value))
		return fmt.Sprintf("sha256:%x", digest[:])
	}
	var request struct {
		Model          string            `json:"model"`
		Input          json.RawMessage   `json:"input"`
		ClientMetadata map[string]string `json:"client_metadata"`
	}
	if json.Unmarshal(body, &request) != nil || len(request.Input) == 0 {
		return ""
	}
	var turnMetadata struct {
		TurnID string `json:"turn_id"`
	}
	if json.Unmarshal([]byte(request.ClientMetadata["x-codex-turn-metadata"]), &turnMetadata) != nil || turnMetadata.TurnID == "" {
		return ""
	}
	hash := sha256.New()
	_, _ = hash.Write([]byte(clientKey))
	_, _ = hash.Write([]byte("\x00codex-turn-input\x00"))
	_, _ = hash.Write([]byte(turnMetadata.TurnID))
	_, _ = hash.Write([]byte("\x00"))
	_, _ = hash.Write([]byte(request.Model))
	_, _ = hash.Write([]byte("\x00"))
	_, _ = hash.Write(request.Input)
	return fmt.Sprintf("sha256:%x", hash.Sum(nil))
}

func RequestFailureKind(result, healthKind, reason string) string {
	if result == "success" {
		return "success"
	}
	if result == "interrupted" || result == "disconnected" && strings.Contains(reason, "服务停止") {
		return "service_interruption"
	}
	if result == "disconnected" {
		return "client_cancel"
	}
	switch healthKind {
	case "business":
		return "upstream_business"
	case "http":
		return "upstream_http"
	case "connect":
		return "network_retryable"
	case "timeout":
		return "network_timeout"
	case "proxy":
		return "proxy_failure"
	case "stream":
		return "stream_interrupted"
	case "upstream_idle_timeout", "upstream_timeout":
		return healthKind
	case "format":
		return "invalid_upstream_response"
	}
	if strings.Contains(reason, "路由") || strings.Contains(reason, "分组") || strings.Contains(reason, "中转") {
		return "routing_or_configuration"
	}
	return "invalid_request"
}

func writeSSEError(w http.ResponseWriter, code, message string) {
	payload, err := json.Marshal(map[string]any{"error": map[string]string{"code": code, "message": message}})
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(w, "event: error\ndata: %s\n\n", payload)
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

func writeSSEFailure(w http.ResponseWriter, code, message string) {
	payload, err := json.Marshal(map[string]any{
		"type":     "response.failed",
		"response": map[string]any{"status": "failed", "error": map[string]string{"code": code, "message": message}},
	})
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(w, "event: response.failed\ndata: %s\n\n", payload)
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (record RequestRecord) forWrite(step RequestWriteStep) RequestRecord {
	record.snapshotID, record.writeStep = record.ID, step
	return record
}

func (p *Proxy) publishRecord(record RequestRecord, step RequestWriteStep) error {
	p.publishLive(record)
	if err := p.record(record.forWrite(step)); err != nil {
		logRequestRecordWriteFailure(record, codexRecordPhase(record), err)
		return err
	}
	return nil
}

func (p *Proxy) publishLive(record RequestRecord) {
	if p.liveObserver != nil {
		p.liveObserver(record)
	}
}

func (record RequestRecord) WarnStorageFailure(event, phase string, err error) {
	attrs := []any{"event", event, "request_id", record.ID, "storage_phase", phase}
	if record.HTTPRequestID != "" {
		attrs = append(attrs, "http_request_id", record.HTTPRequestID)
	}
	slog.Warn(event, append(attrs, logging.ErrorMetadata(err)...)...)
}

func logRequestRecordWriteFailure(record RequestRecord, phase string, err error) {
	attrs := []any{"event", "codex.request_record_write_failed", "request_id", record.ID,
		"phase", phase, "status", record.Status}
	if record.HTTPRequestID != "" {
		attrs = append(attrs, "http_request_id", record.HTTPRequestID)
	}
	if marker := "phase="; strings.Contains(err.Error(), marker) {
		phaseIndex := strings.LastIndex(err.Error(), marker)
		value := err.Error()[phaseIndex+len(marker):]
		if separator := strings.IndexByte(value, ':'); separator >= 0 {
			attrs = append(attrs, "storage_phase", value[:separator])
		}
	}
	attrs = append(attrs, logging.ErrorAttrs(err)...)
	slog.Error("codex.request_record_write_failed", attrs...)
}

func codexRecordPhase(record RequestRecord) string {
	if record.Status != "running" {
		return "terminal"
	}
	if !record.FirstByteAt.IsZero() {
		return "live_metrics"
	}
	if record.Model != "" {
		return "route_snapshot"
	}
	return "accepted"
}

func relayFailureReason(err error) string {
	switch {
	case errors.Is(err, relaytransport.ErrNoRoute):
		return relaytransport.ErrNoRoute.Error()
	case errors.Is(err, relaytransport.ErrProxyUnavailable):
		return relaytransport.ErrProxyUnavailable.Error()
	case errors.Is(err, ErrUnauthorized):
		return ErrUnauthorized.Error()
	case errors.Is(err, ErrUnconfigured):
		return "模型未配置中转分组。"
	case errors.Is(err, ErrQualityUnavailable):
		return ErrQualityUnavailable.Error()
	case errors.Is(err, ErrUnavailable):
		return "配置的中转分组不可用或不支持该模型。"
	default:
		return "读取中转分组失败。"
	}
}

func writeRelayLookupError(w http.ResponseWriter, err error, model string) {
	switch {
	case errors.Is(err, relaytransport.ErrNoRoute), errors.Is(err, relaytransport.ErrProxyUnavailable):
		code := "egress_unavailable"
		if errors.Is(err, ErrUnavailable) {
			code = "relay_unavailable"
		}
		relayError(w, http.StatusServiceUnavailable, code, relayFailureReason(err))
	case errors.Is(err, ErrUnavailable):
		relayError(w, http.StatusServiceUnavailable, "relay_unavailable", "模型 "+model+" 配置的中转分组不可用或不支持该模型。")
	case errors.Is(err, ErrUnauthorized):
		rejectResponsesKey(w)
	case errors.Is(err, ErrUnconfigured):
		relayError(w, http.StatusServiceUnavailable, "model_not_configured", "模型 "+model+" 尚未配置上游渠道和分组。")
	case errors.Is(err, ErrQualityUnavailable):
		relayError(w, http.StatusServiceUnavailable, "relay_quality_unavailable", "模型 "+model+" "+ErrQualityUnavailable.Error())
	default:
		relayError(w, http.StatusServiceUnavailable, "relay_unavailable", "读取中转分组失败。")
	}
}

func rejectResponsesKey(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="relaygauge"`)
	relayError(w, http.StatusUnauthorized, "invalid_api_key", ErrUnauthorized.Error())
}

func writeResponsesModels(w http.ResponseWriter, models []string, version string, profile capabilityProfile) {
	catalog := make([]map[string]any, 0, len(models))
	for _, model := range models {
		if !gptmodel.IsText(model) {
			continue
		}
		entry, ok := modelCatalogEntry(model, len(catalog), version, profile)
		if diagnostic, exists := contextCapabilityFor(model); exists {
			slog.Info("responses.context_capabilities", "event", "responses.context_capabilities", "model", model,
				"working_window_tokens", diagnostic.workingWindowTokens, "maximum_window_tokens", diagnostic.maximumWindowTokens,
				"auto_compact_default_tokens", diagnostic.autoCompactDefaultTokens,
				"auto_compact_default_percent", diagnostic.autoCompactDefaultPercent,
				"auto_compact_value_is_client_side", diagnostic.autoCompactValueIsClientSide,
				"tool_output_truncation_limit_tokens", toolOutputTruncationLimit(model, version, profile))
		}
		if !ok {
			relayError(w, http.StatusServiceUnavailable, "model_catalog_metadata_missing",
				"模型 "+model+" 没有匹配的 Codex CLI 目录元数据，请更新模型目录映射后重试。")
			return
		}
		catalog = append(catalog, entry)
	}
	writeJSON(w, http.StatusOK, map[string]any{"models": catalog})
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	body, err := json.Marshal(data)
	if err != nil {
		status = http.StatusInternalServerError
		body = []byte(`{"error":"响应暂时无法生成。"}`)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
