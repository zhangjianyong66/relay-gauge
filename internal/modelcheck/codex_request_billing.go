package modelcheck

import (
	"math/big"
	"strings"
)

type codexRequestBilling struct {
	Source       *string `json:"source"`
	Provider     *string `json:"provider"`
	Status       string  `json:"status"`
	Reason       *string `json:"reason"`
	RequestID    *string `json:"request_id"`
	DetailID     *string `json:"detail_id"`
	RawAmount    *string `json:"raw_amount"`
	RawUnit      *string `json:"raw_unit"`
	Quota        *string `json:"quota"`
	QuotaPerUnit *string `json:"quota_per_unit"`
	Amount       *string `json:"amount"`
	Currency     *string `json:"currency"`
	BillingType  *string `json:"billing_type"`
	ObtainedAt   *string `json:"obtained_at"`
}

func codexRequestBillingComparison(status string, amount, currency *string, standard *codexRequestMoney,
	inputTokens, outputTokens *int64) (bool, string) {
	if status != "matched" {
		return false, "billing_not_matched"
	}
	billAmount, ok := requestBillingDecimal(amount)
	if !ok || billAmount.Sign() < 0 {
		return false, "amount_unavailable"
	}
	if inputTokens == nil || outputTokens == nil || *inputTokens < 0 || *outputTokens < 0 {
		return false, "usage_missing"
	}
	if standard == nil || standard.Amount == nil || standard.Currency == nil {
		return false, "official_price_missing"
	}
	if currency == nil || !strings.EqualFold(strings.TrimSpace(*currency), strings.TrimSpace(*standard.Currency)) {
		return false, "currency_mismatch"
	}
	standardAmount, ok := requestBillingDecimal(standard.Amount)
	if !ok || standardAmount.Sign() <= 0 {
		return false, "standard_cost_nonpositive"
	}
	return true, ""
}

func requestBillingDecimal(value *string) (*big.Rat, bool) {
	if value == nil || strings.TrimSpace(*value) == "" {
		return nil, false
	}
	amount, ok := new(big.Rat).SetString(strings.TrimSpace(*value))
	return amount, ok
}

func billingReason(reason string) *string {
	if reason == "" {
		return nil
	}
	return &reason
}
