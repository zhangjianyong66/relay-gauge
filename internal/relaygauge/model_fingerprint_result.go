package relaygauge

import (
	"cmp"
	"context"
	"errors"
	"math"
	"math/big"

	"relaygauge/internal/fingerprint"
)

type fingerprintPrice struct {
	Version        string     `json:"version"`
	Rate           *priceRate `json:"rate"`
	Multiplier     *string    `json:"multiplier"`
	QuoteUpdatedAt string     `json:"quote_updated_at"`
}

type fingerprintQuestion struct {
	Number               int     `json:"number"`
	ExpectedCount        int     `json:"expected_count"`
	MinimumCount         int     `json:"minimum_count"`
	Sent                 bool    `json:"sent"`
	Completed            bool    `json:"completed"`
	Status               string  `json:"status,omitempty"`
	ReturnedModel        string  `json:"returned_model"`
	ResponseModelMissing bool    `json:"response_model_missing,omitempty"`
	ResponseModelDiffers bool    `json:"response_model_differs,omitempty"`
	Parsed               int     `json:"parsed"`
	Scoring              int     `json:"scoring"`
	DurationMS           int64   `json:"duration_ms"`
	InputTokens          *int64  `json:"input_tokens"`
	CachedTokens         *int64  `json:"cached_tokens"`
	TotalTokens          *int64  `json:"total_tokens"`
	OutputTokens         *int64  `json:"output_tokens"`
	EstimateUSD          *string `json:"estimate_usd"`
	Currency             string  `json:"currency,omitempty"`
	CostReason           string  `json:"cost_reason,omitempty"`
	FailureKind          string  `json:"failure_kind,omitempty"`
	Error                string  `json:"error,omitempty"`
}

func (question *fingerprintQuestion) mergeUsage(incoming fingerprintQuestion) {
	question.InputTokens = cmp.Or(question.InputTokens, incoming.InputTokens)
	question.CachedTokens = cmp.Or(question.CachedTokens, incoming.CachedTokens)
	question.OutputTokens = cmp.Or(question.OutputTokens, incoming.OutputTokens)
	question.TotalTokens = cmp.Or(question.TotalTokens, incoming.TotalTokens)
}

type fingerprintCandidate struct {
	ID          string   `json:"id"`
	DisplayName string   `json:"display_name,omitempty"`
	Family      string   `json:"family,omitempty"`
	FamilyName  string   `json:"family_name,omitempty"`
	Score       float64  `json:"score"`
	Rank        int      `json:"rank"`
	Probability *float64 `json:"probability,omitempty"`
}

type fingerprintResult struct {
	SendUnknown    bool                   `json:"send_unknown,omitempty"`
	Questions      []fingerprintQuestion  `json:"questions"`
	EstimateUSD    *string                `json:"estimate_usd"`
	Ranking        []fingerprintCandidate `json:"ranking,omitempty"`
	Calibration    string                 `json:"calibration,omitempty"`
	CandidateCount int                    `json:"candidate_count"`
	RequestedRank  int                    `json:"requested_rank,omitempty"`
	RequestedMatch string                 `json:"requested_match,omitempty"`
	PackageVersion string                 `json:"package_version"`
}

var (
	errFingerprintShape        = errors.New("数字序列形态与参考样本不符。")
	errFingerprintInsufficient = errors.New("有效回答不足，无法评分。")
	errFingerprintScore        = errors.New("模型指纹评分失败。")
)

func (result *fingerprintResult) applyScore(pack fingerprintPackage, scored fingerprint.Response) error {
	switch scored.Status {
	case "not_model":
		return errFingerprintShape
	case "insufficient", "unscorable":
		return errFingerprintInsufficient
	case "scored":
	default:
		return errFingerprintScore
	}
	metadata := make(map[string]fingerprintCandidateMetadata, len(pack.Metadata))
	for _, candidate := range pack.Metadata {
		metadata[candidate.ID] = candidate
	}
	result.Ranking = make([]fingerprintCandidate, len(scored.Candidates))
	for index, candidate := range scored.Candidates {
		item := metadata[candidate.Model]
		result.Ranking[index] = fingerprintCandidate{
			ID: candidate.Model, DisplayName: item.DisplayName, Family: item.Family, FamilyName: item.FamilyName,
			Rank: index + 1, Score: candidate.Score, Probability: candidate.Probability,
		}
	}
	return nil
}

const fingerprintInterrupted = "受理实例已停止，请求是否已发出未知；不会重放。"

func (result *fingerprintResult) interrupt() {
	result.SendUnknown = true
	result.EstimateUSD = nil
	for index := range result.Questions {
		if result.Questions[index].Status == "in_flight" {
			result.Questions[index].Status = "send_unknown"
		}
	}
}

func (result *fingerprintResult) estimate(price fingerprintPrice) {
	snapshot := fingerprintCostSnapshot(price)
	total := new(big.Rat)
	known := false
	result.EstimateUSD = nil
	for index := range result.Questions {
		question := &result.Questions[index]
		question.Number = index + 1
		if !question.Sent {
			question.EstimateUSD, question.CostReason = nil, ""
			continue
		}
		if question.EstimateUSD == nil {
			cost := estimateFingerprintCost(snapshot, question.InputTokens, question.CachedTokens, question.OutputTokens)
			question.EstimateUSD, question.Currency, question.CostReason = cost.EstimateAmount, cost.Currency, cost.Reason
		}
		if question.EstimateUSD == nil {
			total = nil
		} else if total != nil {
			amount, ok := new(big.Rat).SetString(*question.EstimateUSD)
			if !ok || amount.Sign() < 0 {
				total = nil
				continue
			}
			total.Add(total, amount)
			known = true
		}
	}
	if total != nil && known && !result.SendUnknown {
		amount := formatRequestCost(total)
		result.EstimateUSD = &amount
	}
}

func (result fingerprintResult) validRanking(pack fingerprintPackage) bool {
	if len(result.Ranking) != len(pack.Candidates) || len(pack.Candidates) == 0 {
		return false
	}
	remaining := make(map[string]bool, len(pack.Candidates))
	for _, id := range pack.Candidates {
		remaining[id] = true
	}
	previous, sum := math.Inf(1), 0.0
	for _, candidate := range result.Ranking {
		if !remaining[candidate.ID] || math.IsNaN(candidate.Score) || math.IsInf(candidate.Score, 0) || candidate.Score > previous {
			return false
		}
		previous = candidate.Score
		delete(remaining, candidate.ID)
		if pack.Calibrated != (candidate.Probability != nil) {
			return false
		}
		if candidate.Probability != nil {
			probability := *candidate.Probability
			if probability < 0 || probability > 1 || math.IsNaN(probability) {
				return false
			}
			sum += probability
		}
	}
	return !pack.Calibrated || math.Abs(sum-1) <= 1e-9
}

func (result *fingerprintResult) finalize(task fingerprintTask, runErr error) string {
	if result.CandidateCount == 0 {
		result.CandidateCount = len(task.Package.Candidates)
	}
	if result.PackageVersion == "" {
		result.PackageVersion = task.Package.Version
	}
	result.estimate(task.Price)
	for index := range result.Questions {
		if index < len(fingerprintChallenges) {
			question := &result.Questions[index]
			question.ExpectedCount = fingerprintChallenges[index].ExpectedCount
			question.MinimumCount = minimumFingerprintNumbers(question.ExpectedCount)
		}
	}
	if reason := result.failure(task.Package, runErr); reason != "" {
		result.Ranking = nil
		result.RequestedRank, result.RequestedMatch, result.Calibration = 0, "", ""
		return reason
	}
	result.RequestedRank = -1
	result.RequestedMatch = "not_in_reference"
	for index, candidate := range result.Ranking {
		if candidate.ID == task.Model {
			result.RequestedRank = index + 1
			result.RequestedMatch = "exact"
			break
		}
	}
	if task.Package.Calibrated {
		result.Calibration = "calibrated"
	} else {
		result.Calibration = "unavailable"
	}
	return ""
}

func (result fingerprintResult) failure(pack fingerprintPackage, runErr error) string {
	switch {
	case errors.Is(runErr, context.DeadlineExceeded):
		return "模型指纹运行超时。"
	case errors.Is(runErr, context.Canceled):
		return "模型指纹运行中断。"
	case runErr == errFingerprintShape, runErr == errFingerprintInsufficient, runErr == errFingerprintScore:
		return runErr.Error()
	}
	var model string
	for _, question := range result.Questions {
		if question.ReturnedModel != "" {
			if model != "" && question.ReturnedModel != model {
				return "响应模型不一致。"
			}
			model = question.ReturnedModel
		}
		switch question.Status {
		case "response_model_mismatch":
			return "响应模型不一致。"
		case "empty_answer":
			return "缺答或没有有效整数。"
		case "insufficient_numbers":
			return "有效数字不足。"
		case "target_invalid":
			return "冻结采样目标失效。"
		case "refused", "timeout", "cancelled", "response_incomplete", "invalid_response", "unsupported_protocol", "response_too_large", "request_failed":
			if question.FailureKind == "idle_timeout" || question.FailureKind == "timeout" {
				return "Responses 请求超时。"
			}
			return safeFingerprintError(question.Status, question.FailureKind)
		}
	}
	if runErr != nil {
		return "模型指纹执行器失败。"
	}
	if len(result.Questions) != len(fingerprintChallenges) {
		return "模型指纹题目未完成。"
	}
	for _, question := range result.Questions {
		if !question.Sent || !question.Completed || question.Parsed < question.MinimumCount {
			return "模型指纹回答未达到评分要求。"
		}
	}
	if !result.validRanking(pack) {
		return "模型指纹排名或校准结果无效。"
	}
	return ""
}
