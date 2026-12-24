package responses

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"relaygauge/internal/openai"
	"relaygauge/internal/sse"
)

const chatProtocol = "chat_completions"

type observedResponseBody struct {
	io.Reader
	record          *RequestRecord
	publish         func(RequestRecord)
	publishEachRead bool
}

func (body *observedResponseBody) Read(p []byte) (int, error) {
	n, err := body.Reader.Read(p)
	if n > 0 {
		now := time.Now().UTC()
		if body.record.FirstByteAt.IsZero() {
			body.record.FirstByteAt = now
		}
		body.record.ReceivedBytes += int64(n)
		body.record.LastOutputAt = now
		if body.publishEachRead && body.publish != nil {
			body.publish(*body.record)
		}
	}
	return n, err
}

func readErrorResponse(writer *http.ResponseController, reader io.Reader, cancel context.CancelFunc, contentType string, record *RequestRecord) {
	// Deliver the relay error before sampling the upstream body. Upstream error
	// responses can be slow or unbounded, so the sampling has its own limits.
	_ = writer.Flush()
	timer := time.AfterFunc(errorBodyTimeout, cancel)
	defer timer.Stop()
	body, _ := io.ReadAll(io.LimitReader(reader, maxErrorBodyBytes))
	if contentType == "text/event-stream" {
		var events responseEvents
		events.read(body, record, true)
		return
	}
	recordUsage(jsonObject(body)["usage"], record)
}

func writeRelayJSON(w http.ResponseWriter, httpStatus int, reader io.Reader, ctx context.Context, record *RequestRecord) (string, string) {
	body, err := io.ReadAll(io.LimitReader(reader, openai.MaxResponseBytes+1))
	var response map[string]json.RawMessage
	validBody := err == nil && len(body) <= openai.MaxResponseBytes
	if validBody {
		response = jsonObject(body)
		recordUsage(response["usage"], record)
	}
	if ctx.Err() != nil {
		return "disconnected", "客户端在接收上游响应时断开。"
	}
	status, reason := "success", ""
	if record.Protocol == chatProtocol {
		if !validBody || response == nil && !json.Valid(body) {
			const reason = "上游未返回完整有效的 Chat Completions JSON 响应。"
			relayError(w, http.StatusBadGateway, "upstream_error", reason)
			return "error", reason
		}
		if failure := chatFailure(response); failure != "" {
			status, reason = "error", failure
		} else if choices := response["choices"]; len(choices) == 0 || choices[0] != '[' {
			status, reason = "error", "上游未返回 Chat Completions choices。"
		}
	} else {
		upstreamStatus := jsonString(response["status"])
		status, reason = responseResult(upstreamStatus, response)
		output := response["output"]
		if response == nil || status == "success" && upstreamStatus == "" && (len(output) == 0 || output[0] != '[') {
			const reason = "上游未返回完整有效的 Responses JSON 响应。"
			relayError(w, http.StatusBadGateway, "upstream_error", reason)
			return "error", reason
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(httpStatus)
	if _, err := w.Write(body); err != nil {
		return "disconnected", "客户端在接收上游响应时断开。"
	}
	return status, reason
}

// responseEvents observes SSE frame boundaries independently of upstream reads
// and downstream writes.
type responseEvents struct {
	decoder   sse.Decoder
	chatError string
}

func (events *responseEvents) read(chunk []byte, record *RequestRecord, ended bool) (string, string) {
	chat := record.Protocol == chatProtocol
	// Responses can stop on its terminal event, so wait for the optional LF
	// before confirming a trailing CR. Chat continues forwarding after [DONE].
	events.decoder.DelayCR = !chat
	if chat {
		events.decoder.MaxFrameBytes = openai.MaxResponseBytes
	}
	var status, reason string
	events.decoder.Decode(chunk, ended, func(frame []byte) bool {
		status, reason = events.readFrame(frame, record)
		return status != ""
	})
	return status, reason
}

func (events *responseEvents) readFrame(frame []byte, record *RequestRecord) (string, string) {
	name, data := sse.Fields(frame)
	if record.Protocol == chatProtocol {
		if bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]")) {
			return "success", ""
		}
		event := jsonObject(data)
		recordUsage(event["usage"], record)
		if failure := chatFailure(event); failure != "" {
			events.chatError = failure
		} else if name == "error" {
			events.chatError = "上游 Chat Completions 返回错误事件。"
		}
		return "", ""
	}
	event := jsonObject(data)
	if event == nil {
		return "", ""
	}
	if kind := jsonString(event["type"]); kind != "" {
		name = kind
	}
	response := jsonObject(event["response"])
	recordUsage(event["usage"], record)
	recordUsage(response["usage"], record)
	var status string
	switch name {
	case "response.completed":
		status = "completed"
	case "response.done":
		status = jsonString(response["status"])
		if status == "" {
			status = "completed"
		}
	case "response.failed":
		status = "failed"
	case "response.incomplete":
		status = "incomplete"
	case "response.cancelled":
		status = "cancelled"
	case "error":
		return "error", responseReason(jsonString(event["code"]), "上游 Responses 返回失败终态。")
	default:
		return "", ""
	}
	return responseResult(status, response)
}

func chatFailure(response map[string]json.RawMessage) string {
	if raw := response["error"]; len(raw) != 0 && string(raw) != "null" {
		return responseReason(jsonString(jsonObject(raw)["code"]), "上游 Chat Completions 返回错误。")
	}
	return ""
}

func responseResult(status string, response map[string]json.RawMessage) (string, string) {
	upstreamError := jsonObject(response["error"])
	if status == "failed" || len(upstreamError) != 0 || jsonString(response["error"]) != "" {
		return "error", responseReason(jsonString(upstreamError["code"]), "上游 Responses 返回失败终态。")
	}
	switch status {
	case "incomplete":
		reason := jsonString(jsonObject(response["incomplete_details"])["reason"])
		return "error", responseReason(reason, "上游 Responses 返回不完整终态。")
	case "cancelled":
		return "error", "上游取消 Responses 请求。"
	case "", "completed":
		return "success", ""
	default:
		return "error", "上游 Responses 未返回完成状态。"
	}
}

func responseReason(reason, fallback string) string {
	if reason != "" && len(reason) <= 65535 {
		return reason
	}
	return fallback
}

func recordUsage(raw json.RawMessage, record *RequestRecord) {
	if len(raw) == 0 {
		return
	}
	usage := jsonObject(raw)
	if usage == nil {
		return
	}
	input, output, details := "input_tokens", "output_tokens", "input_tokens_details"
	if record.Protocol == chatProtocol {
		input, output, details = "prompt_tokens", "completion_tokens", "prompt_tokens_details"
	}
	if rawValue, exists := usage[input]; exists {
		inputValue, inputStatus := tokenCountState(rawValue)
		record.InputUsageStatus = &inputStatus
		record.InputTokens = inputValue
	}
	if value := tokenCount(usage[output]); value != nil {
		record.OutputTokens = value
	}
	if value := tokenCount(usage["total_tokens"]); value != nil {
		record.TotalTokens = value
	}
	cacheDetails := jsonObject(usage[details])
	if cacheRaw, exists := cacheDetails["cached_tokens"]; exists {
		cacheValue, cacheStatus := tokenCountState(cacheRaw)
		record.CachedUsageStatus = &cacheStatus
		record.CachedTokens = cacheValue
	}
	if cost := usage["cost"]; len(cost) > 0 && len(cost) <= 65535 && (cost[0] == '-' || cost[0] >= '0' && cost[0] <= '9') {
		amount := string(cost)
		record.CostAmount = &amount
		record.CostUnit = ""
		unit := strings.TrimSpace(jsonString(usage["cost_unit"]))
		if unit == "" {
			unit = strings.TrimSpace(jsonString(usage["currency"]))
		}
		if len(unit) <= 65535 {
			record.CostUnit = unit
		}
	}
}

func tokenCountState(raw json.RawMessage) (*int64, string) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return nil, "missing"
	}
	negative := raw[0] == '-'
	if negative {
		raw = raw[1:]
	}
	exponentText := "0"
	if index := bytes.IndexAny(raw, "eE"); index >= 0 {
		exponentText = string(raw[index+1:])
		raw = raw[:index]
	}
	var digits strings.Builder
	var fractionDigits, trailingZeros int64
	leading, fraction := true, false
	for _, digit := range raw {
		if digit == '.' {
			fraction = true
			continue
		}
		if digit < '0' || digit > '9' {
			return nil, "invalid"
		}
		if fraction {
			fractionDigits++
		}
		if leading && digit == '0' {
			continue
		}
		leading = false
		if digit == '0' {
			trailingZeros++
			continue
		}
		if int64(digits.Len())+trailingZeros+1 > 19 {
			return nil, "invalid"
		}
		for ; trailingZeros > 0; trailingZeros-- {
			digits.WriteByte('0')
		}
		digits.WriteByte(digit)
		if digits.Len() > 19 {
			return nil, "invalid"
		}
	}
	if leading {
		value := int64(0)
		return &value, "valid"
	}
	if negative {
		return nil, "invalid"
	}
	exponent, err := strconv.ParseInt(exponentText, 10, 64)
	if err != nil || exponent < fractionDigits-trailingZeros || exponent-fractionDigits > 19 {
		return nil, "invalid"
	}
	power := exponent - fractionDigits + trailingZeros
	if power < 0 || int64(digits.Len())+power > 19 {
		return nil, "invalid"
	}
	value, err := strconv.ParseInt(digits.String()+strings.Repeat("0", int(power)), 10, 64)
	if err != nil || value < 0 {
		return nil, "invalid"
	}
	return &value, "valid"
}

func tokenCount(raw json.RawMessage) *int64 {
	value, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil || value < 0 {
		return nil
	}
	return &value
}

func jsonObject(raw []byte) map[string]json.RawMessage {
	var value map[string]json.RawMessage
	if json.Unmarshal(raw, &value) != nil {
		return nil
	}
	return value
}

func jsonString(raw json.RawMessage) string {
	var value string
	_ = json.Unmarshal(raw, &value)
	return value
}
