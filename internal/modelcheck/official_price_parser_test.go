package modelcheck

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

const parserFixture = `For requests up to 272,000 input tokens.
Prices per 1M tokens.
Standard
### Standard pricing data
| Model | Short context input | Short context output | Short context cached input | Long context input | Long context output | Long context cached input |
| --- | --- | --- | --- | --- | --- | --- |
| gpt-6.3-astra | $8.00 | $40.00 | $0.40 | $16.00 | $60.00 | $0.80 |
| gpt-5.4 (<272K context length) | $2.50 | $15.00 | $0.25 | $5.00 | $22.50 | $0.50 |
| Model | Input | Output | Cached input |
| --- | --- | --- | --- |
| gpt-4.1 | $2.00 | $8.00 | $0.50 |
Fast
### Fast pricing data
| Model | Input | Output | Cached input |
| --- | --- | --- | --- |
| gpt-4.1 | $4.00 | $16.00 | $1.00 |
<a id="specialized-models"></a>
Standard
### Grouped Pricing Table data
| Category | Model | Input | Output | Cached input |
| --- | --- | --- | --- | --- |
| Codex | gpt-5.3-codex | $1.75 | $14.00 | $0.175 |
| Healthcare | gpt-6.3-astra-healthcare (short context) | $8.00 | $40.00 | $0.40 |
| Healthcare | gpt-6.3-astra-healthcare (long context) | $16.00 | $60.00 | $0.80 |
<a id="fine-tuning"></a>
Standard
### Pricing Table data
| Model | Training | Input | Output | Cached input |
| --- | --- | --- | --- | --- |
| gpt-4.1 | $25.00 | $4.00 | $16.00 | $1.00 |
`

func TestParseOfficialPrices(t *testing.T) {
	prices, err := parseOfficialPrices(parserFixture)
	if err != nil {
		t.Fatal(err)
	}
	if len(prices) != 5 {
		t.Fatalf("prices = %v", prices)
	}
	p := prices["gpt-6.3-astra"]
	if p.Input != "8" || p.Output != "40" || p.Cached != "0.4" || p.LongInput != "16" || p.LongOutput != "60" || p.Threshold != 272000 {
		t.Fatalf("price = %#v", p)
	}
	if prices["gpt-4.1"].Input != "2" || prices["gpt-5.3-codex"].Output != "14" || prices["gpt-6.3-astra-healthcare"].LongOutput != "60" {
		t.Fatalf("prices = %v", prices)
	}
	snapshot := p.snapshot()
	for _, test := range []struct {
		input int64
		want  string
	}{{272000, "2.576"}, {272001, "4.952016"}} {
		output := int64(10000)
		got := estimateCodexRequestCost(snapshot, &test.input, &output)
		if got.StandardAmount == nil || *got.StandardAmount != test.want {
			t.Fatalf("input %d cost = %#v", test.input, got)
		}
	}
}

func TestParseOfficialPricesRejectInvalid(t *testing.T) {
	for _, document := range []string{
		"no prices",
		strings.Replace(parserFixture, "1M", "1K", 1),
		strings.Replace(parserFixture, "$8.00 | $40.00", "unknown | $40.00", 1),
		strings.Replace(parserFixture, "$16.00 | $60.00 | $0.80", "- | $60.00 | $0.80", 1),
		strings.Replace(parserFixture, "up to 272,000 input tokens", "above a threshold", 1),
		strings.Replace(parserFixture, "$16.00 | $60.00 | $0.80", "$16.00 | $60.00", 1),
		strings.Replace(parserFixture, "| gpt-4.1 | $2.00 | $8.00 | $0.50 |", "| gpt-4.1 | $2.00 | $8.00 | $0.50 |\n| gpt-4.1 | $3.00 | $8.00 | $0.50 |", 1),
	} {
		if _, err := parseOfficialPrices(document); err == nil {
			t.Fatalf("accepted malformed document %s", document)
		}
	}
}

func TestFetchOfficialPricesLive(t *testing.T) {
	if os.Getenv("MODELCHECK_LIVE_PRICE_TEST") != "1" {
		t.Skip("live official pricing check is opt-in")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	prices, err := fetchPrices(ctx, http.DefaultTransport)
	if err != nil {
		t.Fatal(err)
	}
	if len(prices) < 10 {
		t.Fatalf("only %d models", len(prices))
	}
	t.Logf("verified %d Standard text model prices", len(prices))
}

func TestSeedPricesRetainLegacySnapshots(t *testing.T) {
	prices := seedPrices()
	if len(prices) < 30 || prices["gpt-5.4-2026-03-05"].Input != "2.5" || prices["gpt-6.2-astra"].LongOutput != "60" {
		t.Fatalf("seed prices = %v", prices)
	}
	if _, exists := prices["gpt-6.3-astra"]; exists {
		t.Fatal("new model must first be discovered by sync")
	}
}
