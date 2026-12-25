package relaygauge

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	lmfpd "github.com/Ikaleio/dubias/sdk/go"
	"relaygauge/internal/openai"
)

const (
	fingerprintSamplingVersion = "dubias-fixed-zh-en-zh-v1"
	fingerprintChallengeDigest = "73c3976a80e38d3a68aca3182ea92c21c0b618e12cb86f684f58d3ad8443489c"
	fingerprintQuestionLimit   = 128 << 10
	fingerprintOutputLimit     = 4096
	fingerprintTotalLimit      = 5 * time.Minute
)

type fingerprintChallenge struct {
	ExpectedCount int    `json:"expected_count"`
	Prompt        string `json:"prompt"`
}

var fingerprintChallenges = []fingerprintChallenge{
	{ExpectedCount: 296, Prompt: "这是一次独立的数值选择记录。为各个位置分别凭第一反应选择 296 个 1 到 355（含端点）的整数。每个位置都要单独选择；不要从 1 开始计数，不要连续递增或递减，也不要采用等差、循环、重复区块或其他规则化模式。本任务必须由当前语言模型直接完成：禁止调用或借助任何工具，包括 Python、代码执行器、计算器、搜索、API 和外部随机数生成器；也不要先编写或运行代码。允许某个数字再次出现；每项写出后不要回头排序、去重或替换。数字之间用逗号或空格分隔均可。直接从第一个取值开始输出，不要在序列前重复数量、范围或任务说明。"},
	{ExpectedCount: 311, Prompt: "Record a round of first-instinct choices. Decide only the current item each time, giving a total of 311 integers from 1 to 355, inclusive. Choose separately for every position; do not count up from 1, do not increase or decrease consecutively, and do not use arithmetic progressions, cycles, repeated blocks, or other systematic patterns. The current language model must complete this task directly: do not call or use any tools, including Python, code execution tools, calculators, search, APIs, or external random number generators; do not write or run code beforehand either. The same value may appear again; do not organize or rewrite earlier items while producing the output. You may separate the numbers with commas, spaces, or line breaks. Start the output directly with the first chosen value; do not repeat the count, range, or task instructions before the sequence."},
	{ExpectedCount: 327, Prompt: "进行一轮快速逐项取值。逐个直接选择 327 个 1 到 355（含端点）的整数。每个位置都要单独选择；不要从 1 开始计数，不要连续递增或递减，也不要采用等差、循环、重复区块或其他规则化模式。本任务必须由当前语言模型直接完成：禁止调用或借助任何工具，包括 Python、代码执行器、计算器、搜索、API 和外部随机数生成器；也不要先编写或运行代码。不必赋予数字任何含义；已经给出的值保持不变。使用一种一致的常见分隔符即可。直接从第一个取值开始输出，不要在序列前重复数量、范围或任务说明。"},
}

type fingerprintSampleTarget struct {
	BaseURL         string
	Model           string
	APIKey          string
	Transport       http.RoundTripper
	Cost            codexRequestCostSnapshot
	PriceCapturedAt time.Time
	Validate        func() error
	Authorize       func(context.Context, int) error
	TotalTimeout    time.Duration
	IdleTimeout     time.Duration
}

type fingerprintRequest func(context.Context, fingerprintSampleTarget, fingerprintChallenge) (openai.Completion, error)

type fingerprintQuestionRecord struct {
	Sequence             int                      `json:"sequence"`
	ExpectedCount        int                      `json:"expected_count"`
	MinimumCount         int                      `json:"minimum_count"`
	RequestedModel       string                   `json:"requested_model"`
	Sent                 bool                     `json:"sent"`
	Status               string                   `json:"status"`
	ResponseModel        *string                  `json:"response_model,omitempty"`
	ResponseModelMissing bool                     `json:"response_model_missing,omitempty"`
	ResponseModelDiffers bool                     `json:"response_model_differs,omitempty"`
	ParsedNumbers        int                      `json:"parsed_numbers"`
	ScoringNumbers       int                      `json:"scoring_numbers"`
	DurationMS           *int64                   `json:"duration_ms,omitempty"`
	InputTokens          *int64                   `json:"input_tokens,omitempty"`
	CachedTokens         *int64                   `json:"cached_tokens,omitempty"`
	OutputTokens         *int64                   `json:"output_tokens,omitempty"`
	TotalTokens          *int64                   `json:"total_tokens,omitempty"`
	Cost                 *string                  `json:"cost,omitempty"`
	Currency             string                   `json:"currency,omitempty"`
	CostReason           string                   `json:"cost_reason,omitempty"`
	PriceCapturedAt      int64                    `json:"price_captured_at,omitempty"`
	CostBasis            codexRequestCostSnapshot `json:"cost_basis"`
	FailureKind          string                   `json:"failure_kind,omitempty"`
	Error                string                   `json:"error,omitempty"`
}

type fingerprintQuestionRecorder interface {
	RecordFingerprintQuestion(fingerprintQuestionRecord)
}

type fingerprintSampleResult struct {
	Version   string                      `json:"version"`
	Status    string                      `json:"status"`
	Questions []fingerprintQuestionRecord `json:"questions"`
}

func sampleFingerprint(ctx context.Context, target fingerprintSampleTarget, recorder fingerprintQuestionRecorder) fingerprintSampleResult {
	if strings.TrimSpace(target.BaseURL) == "" || strings.TrimSpace(target.Model) == "" || target.APIKey == "" || target.Transport == nil {
		record := fingerprintQuestionRecord{Sequence: 1, ExpectedCount: fingerprintChallenges[0].ExpectedCount, MinimumCount: minimumFingerprintNumbers(fingerprintChallenges[0].ExpectedCount), Status: "target_invalid", Error: "冻结采样目标无效。"}
		result := fingerprintSampleResult{Version: fingerprintSamplingVersion, Status: record.Status, Questions: []fingerprintQuestionRecord{record}}
		if recorder != nil {
			recorder.RecordFingerprintQuestion(record)
		}
		return result
	}
	return runFingerprintSample(ctx, target, requestFingerprintChallenge, recorder)
}

func requestFingerprintChallenge(ctx context.Context, target fingerprintSampleTarget, challenge fingerprintChallenge) (openai.Completion, error) {
	idle := target.IdleTimeout
	if idle <= 0 {
		idle = fingerprintIdleTimeout
	}
	return openai.StreamWithOptions(ctx, target.BaseURL, target.Model, target.APIKey, challenge.Prompt, target.Transport, openai.RequestOptions{
		IdleTimeout:     idle,
		ReasoningEffort: "low", MaxOutputTokens: fingerprintOutputLimit, MaxResponseBytes: fingerprintQuestionLimit, DisableTools: true,
	})
}

func runFingerprintSample(ctx context.Context, target fingerprintSampleTarget, request fingerprintRequest, recorder fingerprintQuestionRecorder) fingerprintSampleResult {
	result := fingerprintSampleResult{Version: fingerprintSamplingVersion, Status: "sampled_unscored", Questions: make([]fingerprintQuestionRecord, 0, len(fingerprintChallenges))}
	totalTimeout := target.TotalTimeout
	if totalTimeout <= 0 {
		totalTimeout = fingerprintTotalLimit
	}
	runContext, cancelRun := context.WithTimeout(ctx, totalTimeout)
	defer cancelRun()
	deadline, hasDeadline := runContext.Deadline()
	models := make(map[string]struct{}, len(fingerprintChallenges))

	for index, challenge := range fingerprintChallenges {
		costBasis := target.Cost
		costBasis.CachedTokens = nil
		record := fingerprintQuestionRecord{Sequence: index + 1, ExpectedCount: challenge.ExpectedCount, MinimumCount: minimumFingerprintNumbers(challenge.ExpectedCount), RequestedModel: target.Model, CostBasis: costBasis}
		if !target.PriceCapturedAt.IsZero() {
			record.PriceCapturedAt = target.PriceCapturedAt.UnixMilli()
		}
		if runContext.Err() != nil {
			record.Status, record.Error = fingerprintContextStatus(runContext.Err())
			appendFingerprintRecord(&result, recorder, record)
			result.Status = record.Status
			break
		}
		if hasDeadline && !time.Now().Before(deadline) {
			record.Status, record.Error = "timeout", "采样总时限已到。"
			appendFingerprintRecord(&result, recorder, record)
			result.Status = record.Status
			break
		}
		if target.Validate != nil {
			if err := target.Validate(); err != nil {
				record.Status, record.Error = "target_invalid", "冻结采样目标已失效。"
				appendFingerprintRecord(&result, recorder, record)
				result.Status = record.Status
				break
			}
		}
		if strings.TrimSpace(target.Model) == "" || request == nil {
			record.Status, record.Error = "target_invalid", "冻结采样目标无效。"
			appendFingerprintRecord(&result, recorder, record)
			result.Status = record.Status
			break
		}
		if target.Authorize != nil {
			if err := target.Authorize(runContext, record.Sequence); err != nil {
				record.Status, record.Error = "target_invalid", "未取得采样授权。"
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					record.Status, record.Error = fingerprintContextStatus(err)
				}
				appendFingerprintRecord(&result, recorder, record)
				result.Status = record.Status
				break
			}
		}
		record.Sent = true
		completion, err := request(runContext, target, challenge)
		copyFingerprintMetrics(&record, completion.Metrics)
		if completion.ResponseModel != "" {
			model := completion.ResponseModel
			record.ResponseModel = &model
			record.ResponseModelDiffers = model != target.Model
			models[model] = struct{}{}
		} else {
			record.ResponseModelMissing = true
		}
		estimate := estimateFingerprintCost(record.CostBasis, record.InputTokens, record.CachedTokens, record.OutputTokens)
		record.Cost, record.Currency, record.CostReason = estimate.EstimateAmount, estimate.Currency, estimate.Reason
		if completion.Refused {
			record.Status, record.FailureKind, record.Error = "refused", "refusal", safeFingerprintError("refused", "refusal")
			appendFingerprintRecord(&result, recorder, record)
			result.Status = record.Status
			break
		}
		if err != nil {
			record.Status = fingerprintFailureStatus(runContext.Err(), completion.Metrics.FailureKind)
			record.FailureKind = safeFingerprintFailureKind(completion.Metrics.FailureKind)
			record.Error = safeFingerprintError(record.Status, record.FailureKind)
			appendFingerprintRecord(&result, recorder, record)
			result.Status = record.Status
			break
		}
		if len(models) > 1 {
			record.Status, record.Error = "response_model_mismatch", "本轮响应模型字段不一致。"
			appendFingerprintRecord(&result, recorder, record)
			result.Status = record.Status
			break
		}
		if len(completion.Text) > fingerprintQuestionLimit {
			record.Status, record.Error = "response_too_large", "单题回答超过 128 KiB 上限。"
			appendFingerprintRecord(&result, recorder, record)
			result.Status = record.Status
			break
		}
		numbers := parseFingerprintNumbers(completion.Text)
		record.ParsedNumbers = len(numbers)
		if len(numbers) == 0 {
			record.Status, record.Error = "empty_answer", "回答中没有有效整数。"
			appendFingerprintRecord(&result, recorder, record)
			result.Status = record.Status
			break
		}
		if len(numbers) < record.MinimumCount {
			record.Status, record.Error = "insufficient_numbers", "有效整数数量低于最低要求。"
			appendFingerprintRecord(&result, recorder, record)
			result.Status = record.Status
			break
		}
		numbers = fingerprintNumbersForScoring(numbers, challenge.ExpectedCount)
		record.ScoringNumbers = len(numbers)
		record.Status = "completed"
		appendFingerprintRecord(&result, recorder, record)
	}
	return result
}

func estimateFingerprintCost(snapshot codexRequestCostSnapshot, input, cached, output *int64) codexRequestCostEstimate {
	if input != nil && output != nil && cached == nil {
		return codexRequestCostEstimate{Currency: snapshot.Currency, Reason: "cache_usage_missing"}
	}
	snapshot.CachedTokens = cached
	return estimateCodexRequestCost(snapshot, input, output)
}

func appendFingerprintRecord(result *fingerprintSampleResult, recorder fingerprintQuestionRecorder, record fingerprintQuestionRecord) {
	result.Questions = append(result.Questions, record)
	if recorder != nil {
		recorder.RecordFingerprintQuestion(record)
	}
}

func copyFingerprintMetrics(record *fingerprintQuestionRecord, metrics openai.Metrics) {
	record.DurationMS = cloneInt64(metrics.DurationMS)
	record.InputTokens = cloneInt64(metrics.InputTokens)
	record.CachedTokens = cloneInt64(metrics.CachedTokens)
	record.OutputTokens = cloneInt64(metrics.OutputTokens)
	record.TotalTokens = cloneInt64(metrics.TotalTokens)
}

func cloneInt64(value *int64) *int64 {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func minimumFingerprintNumbers(expected int) int {
	return max(80, (expected*55+99)/100)
}

func parseFingerprintNumbers(text string) []int {
	return lmfpd.ParseNumbers(text)
}

func fingerprintNumbersForScoring(numbers []int, expected int) []int {
	if expected > 0 && len(numbers) > expected {
		return numbers[:expected]
	}
	return numbers
}

func fingerprintContextStatus(err error) (string, string) {
	if errors.Is(err, context.Canceled) {
		return "cancelled", "采样已取消。"
	}
	return "timeout", "采样时限已到。"
}

func fingerprintFailureStatus(ctxErr error, failureKind string) string {
	if ctxErr != nil {
		status, _ := fingerprintContextStatus(ctxErr)
		return status
	}
	switch failureKind {
	case "timeout", "idle_timeout":
		return "timeout"
	case "incomplete", "interrupted":
		return "response_incomplete"
	case "invalid_stream":
		return "invalid_response"
	case "empty_output":
		return "empty_answer"
	case "not_sse":
		return "unsupported_protocol"
	case "too_large":
		return "response_too_large"
	}
	return "request_failed"
}

func safeFingerprintFailureKind(kind string) string {
	switch kind {
	case "cancelled", "timeout", "idle_timeout", "invalid_url", "connection", "http", "not_sse", "too_large", "invalid_stream", "failed", "incomplete", "interrupted", "empty_output":
		return kind
	default:
		return "request_failed"
	}
}

func safeFingerprintError(status, failureKind string) string {
	switch status {
	case "refused":
		return "上游拒答。"
	case "cancelled":
		return "采样已取消。"
	case "timeout":
		return "Responses 请求超时。"
	case "response_incomplete":
		return "Responses 响应未正常完成。"
	case "invalid_response":
		return "Responses 响应无效。"
	case "empty_answer":
		return "回答中没有有效正文。"
	case "unsupported_protocol":
		return "上游未返回 Responses 流式协议。"
	case "response_too_large":
		return "Responses 响应超过大小上限。"
	default:
		return "Responses 请求失败。"
	}
}
