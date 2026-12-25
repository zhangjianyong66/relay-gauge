package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"relaygauge/internal/sse"
)

var (
	errInvalidEvent = errors.New("API 返回了无效的 Responses 事件。")
	errFailed       = errors.New("API 返回 Responses 生成失败事件。")
	errIncomplete   = errors.New("API 返回 Responses 生成未完成事件。")
	errTruncated    = errors.New("模型达到输出长度限制，生成未完成。")
	errEmptyOutput  = errors.New("模型返回的正文为空。")
)

func (completion *Completion) readStream(ctx context.Context, body io.Reader, started time.Time, idle *streamIdleTimer, progress func(Metrics), maxResponseBytes int) error {
	var output strings.Builder
	var decoder sse.Decoder
	var buf [32 << 10]byte
	var eventErr error
	firstFrame := true
	remaining := maxResponseBytes
	if remaining <= 0 || remaining > MaxResponseBytes {
		remaining = MaxResponseBytes
	}
	for {
		readSize := min(len(buf), remaining+1)
		n, readErr := body.Read(buf[:readSize])
		receivedAt := time.Now()
		if n > 0 {
			idle.received(receivedAt)
		}
		if ctx.Err() != nil {
			return completion.requestError(ctx, ctx.Err(), true)
		}
		withinLimit := min(n, remaining)
		finished := decoder.Decode(buf[:withinLimit], readErr != nil, func(frame []byte) bool {
			if firstFrame {
				firstFrame = false
				frame = bytes.TrimPrefix(frame, []byte("\xef\xbb\xbf"))
			}
			kind, delta, err := completion.readEvent(frame, &output)
			eventErr = err
			if delta != "" {
				completion.Metrics.Characters += int64(utf8.RuneCountInString(delta))
				lastOutput := receivedAt.UnixMilli()
				completion.Metrics.LastOutputAtMS = &lastOutput
				if completion.Metrics.FirstTextMS == nil && strings.TrimSpace(delta) != "" {
					firstText := receivedAt.Sub(started).Milliseconds()
					completion.Metrics.FirstTextMS = &firstText
				}
				if progress != nil {
					progress(completion.Metrics)
				}
			}
			return kind == "response.completed" || err != nil || ctx.Err() != nil
		})
		if ctx.Err() != nil {
			return completion.requestError(ctx, ctx.Err(), true)
		}
		if finished {
			if eventErr != nil {
				return eventErr
			}
			if completion.Metrics.FirstTextMS == nil {
				return completion.fail("empty_output", errEmptyOutput)
			}
			completion.Text = output.String()
			return nil
		}
		if n > remaining {
			return completion.fail("too_large", errResponseLimit)
		}
		remaining -= n
		if readErr != nil {
			return completion.requestError(ctx, readErr, true)
		}
	}
}

type responsePart struct {
	Type string `json:"type"`
}

type responseItem struct {
	Type    string         `json:"type"`
	Content []responsePart `json:"content"`
}

func (item responseItem) refused() bool {
	for _, part := range item.Content {
		if part.Type == "refusal" {
			return true
		}
	}
	return item.Type == "refusal"
}

func (completion *Completion) readEvent(frame []byte, output *strings.Builder) (kind, delta string, err error) {
	name, data := sse.Fields(frame)
	data = bytes.TrimSpace(data)
	if len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) {
		return "", "", nil
	}
	switch name {
	case "ping", "heartbeat", "keepalive":
		return "", "", nil
	}
	var event *struct {
		Type     string          `json:"type"`
		Delta    *string         `json:"delta"`
		Usage    json.RawMessage `json:"usage"`
		Response json.RawMessage `json:"response"`
		Part     json.RawMessage `json:"part"`
		Item     json.RawMessage `json:"item"`
	}
	if !utf8.Valid(data) || json.Unmarshal(data, &event) != nil || event == nil {
		return "", "", completion.fail("invalid_stream", errInvalidEvent)
	}
	if event.Type != "" {
		name = event.Type
	}
	if name == "response.output_text.delta" {
		if event.Delta == nil {
			return "", "", completion.fail("invalid_stream", errInvalidEvent)
		}
		output.WriteString(*event.Delta)
		return name, *event.Delta, nil
	}
	completion.recordOutputTokens(event.Usage)
	var item responseItem
	var part responsePart
	if name == "response.refusal.delta" || name == "response.refusal.done" ||
		(len(event.Part) > 0 && json.Unmarshal(event.Part, &part) == nil && part.Type == "refusal") ||
		(len(event.Item) > 0 && json.Unmarshal(event.Item, &item) == nil && item.refused()) {
		completion.Refused = true
	}
	switch name {
	case "response.completed", "response.failed", "response.incomplete", "response.cancelled", "response.canceled", "error":
		return name, "", completion.terminalEvent(name, event.Response)
	default:
		return name, "", nil
	}
}

func (completion *Completion) terminalEvent(name string, raw json.RawMessage) error {
	var response struct {
		Status            string          `json:"status"`
		Model             string          `json:"model"`
		Error             json.RawMessage `json:"error"`
		Usage             json.RawMessage `json:"usage"`
		Output            json.RawMessage `json:"output"`
		IncompleteDetails struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
	}
	if len(raw) > 0 && json.Unmarshal(raw, &response) != nil {
		return completion.fail("invalid_stream", errInvalidEvent)
	}
	completion.ResponseModel = response.Model
	completion.recordOutputTokens(response.Usage)
	var items []responseItem
	if len(response.Output) > 0 {
		_ = json.Unmarshal(response.Output, &items)
		for _, item := range items {
			completion.Refused = completion.Refused || item.refused()
		}
	}
	switch {
	case name == "response.failed" || name == "error" || response.Status == "failed":
		return completion.fail("failed", errFailed)
	case name == "response.cancelled" || name == "response.canceled" || response.Status == "cancelled" || response.Status == "canceled":
		return completion.fail("cancelled", errCancelled)
	case name == "response.incomplete" || response.Status == "incomplete":
		if response.IncompleteDetails.Reason == "max_output_tokens" {
			completion.Truncated = true
			return completion.fail("incomplete", errTruncated)
		}
		return completion.fail("incomplete", errIncomplete)
	case len(response.Error) > 0 && !bytes.Equal(response.Error, []byte("null")):
		return completion.fail("failed", errFailed)
	case response.Status != "" && response.Status != "completed":
		return completion.fail("invalid_stream", errInvalidEvent)
	default:
		return nil
	}
}

func (completion *Completion) recordOutputTokens(raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var usage struct {
		InputTokens  json.RawMessage `json:"input_tokens"`
		OutputTokens json.RawMessage `json:"output_tokens"`
		TotalTokens  json.RawMessage `json:"total_tokens"`
		InputDetails struct {
			CachedTokens json.RawMessage `json:"cached_tokens"`
		} `json:"input_tokens_details"`
	}
	if json.Unmarshal(raw, &usage) == nil {
		set := func(raw json.RawMessage) *int64 {
			count, err := strconv.ParseInt(string(raw), 10, 64)
			if err != nil || count < 0 {
				return nil
			}
			return &count
		}
		if n := set(usage.InputTokens); n != nil {
			completion.Metrics.InputTokens = n
		}
		if n := set(usage.InputDetails.CachedTokens); n != nil {
			completion.Metrics.CachedTokens = n
		}
		if n := set(usage.TotalTokens); n != nil {
			completion.Metrics.TotalTokens = n
		}
		if n := set(usage.OutputTokens); n != nil {
			completion.Metrics.OutputTokens = n
		}
	}
}
