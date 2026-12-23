package modelcheck

import "testing"

func TestCodexRequestBillingComparison(t *testing.T) {
	var input, output int64 = 100, 10
	standardAmount, usd := "0.4", "USD"
	standard := &codexRequestMoney{Amount: &standardAmount, Currency: &usd}
	zero := "0"
	positive := "0.24"
	cny := "CNY"
	negative := "-0.01"
	zeroStandardAmount := "0"
	zeroStandard := &codexRequestMoney{Amount: &zeroStandardAmount, Currency: &usd}

	for _, tc := range []struct {
		name           string
		status         string
		amount         *string
		currency       *string
		standard       *codexRequestMoney
		input, output  *int64
		wantComparable bool
		wantReason     string
	}{
		{name: "pending bill", status: "pending", amount: &positive, currency: &usd, standard: standard, input: &input, output: &output, wantReason: "billing_not_matched"},
		{name: "missing bill amount", status: "matched", currency: &usd, standard: standard, input: &input, output: &output, wantReason: "amount_unavailable"},
		{name: "explicit zero is valid", status: "matched", amount: &zero, currency: &usd, standard: standard, input: &input, output: &output, wantComparable: true},
		{name: "negative bill amount", status: "matched", amount: &negative, currency: &usd, standard: standard, input: &input, output: &output, wantReason: "amount_unavailable"},
		{name: "missing usage", status: "matched", amount: &positive, currency: &usd, standard: standard, output: &output, wantReason: "usage_missing"},
		{name: "missing standard price", status: "matched", amount: &positive, currency: &usd, input: &input, output: &output, wantReason: "official_price_missing"},
		{name: "currency mismatch", status: "matched", amount: &positive, currency: &cny, standard: standard, input: &input, output: &output, wantReason: "currency_mismatch"},
		{name: "nonpositive standard cost", status: "matched", amount: &positive, currency: &usd, standard: zeroStandard, input: &input, output: &output, wantReason: "standard_cost_nonpositive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			comparable, reason := codexRequestBillingComparison(tc.status, tc.amount, tc.currency, tc.standard, tc.input, tc.output)
			if comparable != tc.wantComparable || reason != tc.wantReason {
				t.Fatalf("comparison = %t, %q, want %t, %q", comparable, reason, tc.wantComparable, tc.wantReason)
			}
		})
	}
}
