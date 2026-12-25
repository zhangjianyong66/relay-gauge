package openai

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/http"
	"sync"
	"time"

	"relaygauge/internal/relaytransport"
)

const (
	apiTimeout       = 10 * time.Minute
	streamIdleLimit  = 2 * time.Minute
	ModelsTimeout    = 10 * time.Second
	MaxResponseBytes = 8 * 1024 * 1024
	errAPITimeout    = timeoutError("等待 API 响应超时。")
	errDialTimeout   = timeoutError("连接 API 超时。")
	errIdleTimeout   = timeoutError("API 事件流长时间未返回数据，生成已超时。")
)

var (
	errAPIConnection = errors.New("无法连接 API，请检查 Base URL 和网络连接。")
	errCancelled     = errors.New("生成请求已取消。")
	errInterrupted   = errors.New("API 事件流在完成前中断。")
	errResponseLimit = errors.New("API 响应超出大小限制。")
)

type timeoutError string

func (e timeoutError) Error() string { return string(e) }

// IsTimeout reports whether the upstream generation request timed out.
func IsTimeout(err error) bool {
	var timeout timeoutError
	return errors.As(err, &timeout)
}

// IsLegacyTimeoutMessage recognizes records written by earlier versions without a timeout flag.
func IsLegacyTimeoutMessage(message string) bool {
	switch message {
	case string(errAPITimeout), string(errDialTimeout),
		requestFailureMessage(http.StatusRequestTimeout), requestFailureMessage(http.StatusGatewayTimeout):
		return true
	default:
		return false
	}
}

func requestFailureMessage(status int) string {
	return fmt.Sprintf("API 请求失败（HTTP %d）。", status)
}

type Metrics struct {
	StartedAtMS       int64  `json:"started_at_ms"`
	LastOutputAtMS    *int64 `json:"last_output_at_ms"`
	FirstTextMS       *int64 `json:"first_text_ms"`
	DurationMS        *int64 `json:"duration_ms"`
	Characters        int64  `json:"characters"`
	InputTokens       *int64 `json:"input_tokens"`
	CachedTokens      *int64 `json:"cached_tokens"`
	TotalTokens       *int64 `json:"total_tokens"`
	OutputTokens      *int64 `json:"output_tokens"`
	FailureKind       string `json:"failure_kind"`
	UpstreamRequestID string `json:"upstream_request_id,omitempty"`
}

type Completion struct {
	Text          string
	ResponseModel string
	Refused       bool
	Truncated     bool
	Metrics       Metrics
}

type RequestOptions struct {
	IdleTimeout      time.Duration
	ReasoningEffort  string
	MaxOutputTokens  int64
	MaxResponseBytes int
	DisableTools     bool
}

func Complete(ctx context.Context, baseURL, model, apiKey, prompt string, transport http.RoundTripper) (Completion, error) {
	return Stream(ctx, baseURL, model, apiKey, prompt, transport, nil)
}

// Stream generates one response and reports snapshots when it starts and when
// it receives text. The returned completion includes the final metrics.
func Stream(ctx context.Context, baseURL, model, apiKey, prompt string, transport http.RoundTripper, progress func(Metrics)) (Completion, error) {
	return stream(ctx, baseURL, model, apiKey, prompt, transport, progress, apiTimeout, streamIdleLimit)
}

// StreamWithLimits generates one response with caller supplied total and idle limits.
func StreamWithLimits(ctx context.Context, baseURL, model, apiKey, prompt string, transport http.RoundTripper, progress func(Metrics), totalLimit, idleLimit time.Duration) (Completion, error) {
	return streamWithOptions(ctx, baseURL, model, apiKey, prompt, transport, progress, totalLimit, idleLimit, RequestOptions{})
}

func StreamWithOptions(ctx context.Context, baseURL, model, apiKey, prompt string, transport http.RoundTripper, options RequestOptions) (Completion, error) {
	idleLimit := options.IdleTimeout
	if idleLimit <= 0 {
		idleLimit = streamIdleLimit
	}
	return streamWithOptions(ctx, baseURL, model, apiKey, prompt, transport, nil, apiTimeout, idleLimit, options)
}

func stream(ctx context.Context, baseURL, model, apiKey, prompt string, transport http.RoundTripper, progress func(Metrics), totalLimit, idleLimit time.Duration) (Completion, error) {
	return streamWithOptions(ctx, baseURL, model, apiKey, prompt, transport, progress, totalLimit, idleLimit, RequestOptions{})
}

func streamWithOptions(ctx context.Context, baseURL, model, apiKey, prompt string, transport http.RoundTripper, progress func(Metrics), totalLimit, idleLimit time.Duration, options RequestOptions) (Completion, error) {
	started := time.Now()
	completion := Completion{Metrics: Metrics{StartedAtMS: started.UnixMilli()}}
	if progress != nil {
		progress(completion.Metrics)
	}
	ctx, cancel := context.WithDeadline(ctx, started.Add(totalLimit))
	defer cancel()
	ctx, cancelIdle := context.WithCancelCause(ctx)
	defer cancelIdle(nil)
	idle := newStreamIdleTimer(started, idleLimit, cancelIdle)
	defer idle.stop()
	err := completion.request(ctx, baseURL, model, apiKey, prompt, transport, started, idle, progress, options)
	duration := time.Since(started).Milliseconds()
	completion.Metrics.DurationMS = &duration
	return completion, err
}

func (completion *Completion) request(ctx context.Context, baseURL, model, apiKey, prompt string, transport http.RoundTripper, started time.Time, idle *streamIdleTimer, progress func(Metrics), options RequestOptions) error {
	endpoint, err := responsesEndpoint(baseURL)
	if err != nil {
		return completion.fail("invalid_url", err)
	}
	requestID := randomRequestID()
	input := map[string]any{
		"model":  model,
		"input":  []any{map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": prompt}}}},
		"stream": true, "store": false,
	}
	if !options.DisableTools {
		input["tools"] = []any{}
		input["tool_choice"] = "auto"
		input["parallel_tool_calls"] = true
	}
	if options.ReasoningEffort != "" {
		input["reasoning"] = map[string]any{"effort": options.ReasoningEffort}
	} else if !options.DisableTools {
		input["reasoning"] = map[string]any{"summary": "auto"}
	}
	if options.MaxOutputTokens > 0 {
		input["max_output_tokens"] = options.MaxOutputTokens
	}
	payload, err := json.Marshal(input)
	if err != nil {
		return completion.fail("connection", errors.New("生成失败，请检查 API 站点和模型配置。"))
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return completion.fail("connection", errAPIConnection)
	}
	request.Header.Set("Authorization", "Bearer "+apiKey)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "text/event-stream")
	request.Header.Set("Originator", "relaygauge_pelican")
	request.Header.Set("User-Agent", "relaygauge-pelican/1")
	request.Header.Set("X-Client-Request-Id", requestID)
	request.Header.Set("Session-Id", requestID)
	request.Header.Set("Thread-Id", requestID)
	request.Header.Set("X-Codex-Exclude", "truncation")
	request.Header.Set("X-Codex-Exclude-Stream-Fields", "reasoning.encrypted_content")
	// RoundTrip skips redirects. Omit GetBody so the transport cannot replay the POST.
	request.GetBody = nil
	if ctx.Err() != nil {
		return completion.requestError(ctx, ctx.Err(), false)
	}
	response, err := transport.RoundTrip(request)
	if err != nil {
		return completion.requestError(ctx, err, false)
	}
	defer response.Body.Close()
	if ctx.Err() != nil {
		return completion.requestError(ctx, ctx.Err(), false)
	}
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		return completion.fail("http", fmt.Errorf("API 返回重定向（HTTP %d），请检查 Base URL。", response.StatusCode))
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		message := requestFailureMessage(response.StatusCode)
		if response.StatusCode == http.StatusRequestTimeout || response.StatusCode == http.StatusGatewayTimeout {
			return completion.fail("timeout", timeoutError(message))
		}
		return completion.fail("http", errors.New(message))
	}
	contentType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if contentType != "text/event-stream" {
		return completion.fail("not_sse", errors.New("API 未返回 Responses 事件流。"))
	}
	return completion.readStream(ctx, response.Body, started, idle, progress, options.MaxResponseBytes)
}

func randomRequestID() string {
	var value [16]byte
	if _, err := rand.Read(value[:]); err == nil {
		return hex.EncodeToString(value[:])
	}
	return fmt.Sprintf("%x", time.Now().UnixNano())
}

func (completion *Completion) fail(kind string, err error) error {
	completion.Metrics.FailureKind = kind
	return err
}

func (completion *Completion) requestError(ctx context.Context, err error, readingStream bool) error {
	switch context.Cause(ctx) {
	case errIdleTimeout:
		return completion.fail("idle_timeout", errIdleTimeout)
	case context.DeadlineExceeded:
		return completion.fail("timeout", errAPITimeout)
	case context.Canceled:
		return completion.fail("cancelled", errCancelled)
	}
	if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
		return completion.fail("cancelled", errCancelled)
	}
	var opErr *net.OpError
	if !readingStream && errors.As(err, &opErr) && opErr.Op == "dial" && opErr.Timeout() {
		return completion.fail("timeout", errDialTimeout)
	}
	safeErr := apiReadError(err)
	if IsTimeout(safeErr) {
		return completion.fail("timeout", safeErr)
	}
	if readingStream {
		return completion.fail("interrupted", errInterrupted)
	}
	return completion.fail("connection", safeErr)
}

func apiReadError(err error) error {
	if errors.Is(err, relaytransport.ErrAddress) {
		return relaytransport.ErrAddress
	}
	var networkError net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &networkError) && networkError.Timeout() {
		return errAPITimeout
	}
	return errAPIConnection
}

// streamIdleTimer keeps a deadline based on the last received bytes. The
// callback checks that deadline again in case a read advanced it.
type streamIdleTimer struct {
	mu       sync.Mutex
	timer    *time.Timer
	deadline time.Time
	limit    time.Duration
	cancel   context.CancelCauseFunc
}

func newStreamIdleTimer(started time.Time, limit time.Duration, cancel context.CancelCauseFunc) *streamIdleTimer {
	idle := &streamIdleTimer{deadline: started.Add(limit), limit: limit, cancel: cancel}
	idle.mu.Lock()
	idle.timer = time.AfterFunc(time.Until(idle.deadline), idle.expire)
	idle.mu.Unlock()
	return idle
}

func (idle *streamIdleTimer) received(at time.Time) {
	idle.mu.Lock()
	defer idle.mu.Unlock()
	if !at.Before(idle.deadline) {
		idle.cancel(errIdleTimeout)
		return
	}
	idle.deadline = at.Add(idle.limit)
}

func (idle *streamIdleTimer) expire() {
	idle.mu.Lock()
	defer idle.mu.Unlock()
	if idle.timer == nil {
		return
	}
	if delay := time.Until(idle.deadline); delay > 0 {
		idle.timer.Reset(delay)
		return
	}
	idle.cancel(errIdleTimeout)
}

func (idle *streamIdleTimer) stop() {
	idle.mu.Lock()
	defer idle.mu.Unlock()
	idle.timer.Stop()
	idle.timer = nil
}
