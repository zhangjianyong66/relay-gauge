package relaygauge

import (
	"context"
	"errors"
	"math"
	"math/big"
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
	Questions      []fingerprintQuestion  `json:"questions"`
	EstimateUSD    *string                `json:"estimate_usd"`
	Ranking        []fingerprintCandidate `json:"ranking,omitempty"`
	Calibration    string                 `json:"calibration,omitempty"`
	CandidateCount int                    `json:"candidate_count"`
	RequestedRank  int                    `json:"requested_rank,omitempty"`
	RequestedMatch string                 `json:"requested_match,omitempty"`
	PackageVersion string                 `json:"package_version"`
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
		if question.EstimateUSD == nil && question.CostReason == "" {
			snapshot.CachedTokens = question.CachedTokens
			cost := estimateCodexRequestCost(snapshot, question.InputTokens, question.OutputTokens)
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
	if total != nil && known {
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
	result.RequestedRank = -1
	result.RequestedMatch = "not_in_reference"
	for index, candidate := range result.Ranking {
		if candidate.ID == task.Model {
			result.RequestedRank = index + 1
			result.RequestedMatch = "exact"
			break
		}
	}
	result.Calibration = ""
	reason := result.failure(task.Package, runErr)
	if reason != "" {
		result.Ranking = nil
	} else if task.Package.Calibrated {
		result.Calibration = "calibrated"
	} else {
		result.Calibration = "unavailable"
	}
	return reason
}

func (result fingerprintResult) failure(pack fingerprintPackage, runErr error) string {
	switch {
	case errors.Is(runErr, context.DeadlineExceeded):
		return "模型指纹运行超时。"
	case errors.Is(runErr, context.Canceled):
		return "模型指纹运行中断。"
	case runErr != nil:
		return "模型指纹执行器失败。"
	}
	if len(result.Questions) != len(fingerprintChallenges) {
		return "模型指纹题目未完成。"
	}
	var model string
	for index, question := range result.Questions {
		minimum := question.MinimumCount
		if minimum <= 0 {
			minimum = minimumFingerprintNumbers(fingerprintChallenges[index].ExpectedCount)
		}
		if !question.Sent || !question.Completed || question.Parsed < minimum {
			return "模型指纹回答未达到评分要求。"
		}
		if question.ReturnedModel != "" {
			if model != "" && question.ReturnedModel != model {
				return "响应模型不一致。"
			}
			model = question.ReturnedModel
		}
	}
	if !result.validRanking(pack) {
		return "模型指纹排名或校准结果无效。"
	}
	return ""
}
