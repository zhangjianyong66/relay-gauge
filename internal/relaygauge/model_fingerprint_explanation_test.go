package relaygauge

import (
	"errors"
	"strings"
	"testing"

	"relaygauge/internal/fingerprint"
)

func TestFingerprintResultScoringDecisions(t *testing.T) {
	for status, want := range map[string]string{"not_model": "数字序列形态与参考样本不符", "insufficient": "有效回答不足", "unscorable": "有效回答不足", "failed": "评分失败"} {
		result := testFingerprintResult()
		result.RequestedMatch, result.RequestedRank, result.Calibration = "exact", 1, "calibrated"
		task := fingerprintTask{Model: "two", Package: testFingerprintPackage()}
		err := result.applyScore(task.Package, fingerprint.Response{Status: status})
		if reason := result.finalize(task, err); !strings.Contains(reason, want) || result.RequestedRank != 0 || result.RequestedMatch != "" || len(result.Ranking) != 0 || result.Calibration != "" {
			t.Errorf("%s: expected only %s, got %q", status, want, reason)
		}
	}
}

func TestFingerprintResultMismatchKeepsFactsWithoutPartialRank(t *testing.T) {
	result := testFingerprintResult()
	result.Questions = result.Questions[:2]
	result.Questions[1].ReturnedModel = "other"
	result.Questions[1].Status = "response_model_mismatch"
	result.Questions[1].Completed = false
	task := fingerprintTask{Model: "two", Package: testFingerprintPackage()}
	reason := result.finalize(task, errors.New("private upstream failure"))
	if !strings.Contains(reason, "响应模型不一致") || strings.Contains(reason, "private") || len(result.Ranking) != 0 || result.RequestedMatch != "" || result.RequestedRank != 0 || result.Calibration != "" {
		t.Fatalf("unsafe or incomplete mismatch result: %q", reason)
	}
	if len(result.Questions) != 2 || result.Questions[1].ReturnedModel != "other" || result.Questions[0].MinimumCount != 163 {
		t.Fatal("missing saved question facts")
	}
}

func TestFingerprintResultPartialSampleCosts(t *testing.T) {
	multiplier := "2"
	price := fingerprintPrice{Rate: &priceRate{Input: "1", Output: "5"}, Multiplier: &multiplier}
	for status, want := range map[string]string{"empty_answer": "缺答", "insufficient_numbers": "数字不足", "timeout": "超时", "cancelled": "取消", "request_failed": "请求失败"} {
		result := testFingerprintResult()
		result.Questions = result.Questions[:2]
		result.Questions[0].CachedTokens = new(int64)
		last := &result.Questions[1]
		last.Status, last.Completed, last.Parsed, last.CostReason = status, false, 171, "cache_usage_missing"
		reason := result.finalize(fingerprintTask{Price: price, Package: testFingerprintPackage()}, errors.New("sampling stopped"))
		if !strings.Contains(reason, want) || result.EstimateUSD != nil || last.EstimateUSD != nil || last.CostReason != "cache_usage_missing" || result.Questions[0].EstimateUSD == nil || *result.Questions[0].EstimateUSD != "0.0005" {
			t.Errorf("%s: expected %s and unknown total, got %q", status, want, reason)
		}
	}
}
