package relaygauge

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

func requestDecimal(value *string) (*big.Rat, bool) {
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
