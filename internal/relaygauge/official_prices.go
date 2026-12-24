package relaygauge

import (
	"math/big"
	"strings"
)

const officialPriceVersion = "2026-12-11"

// Standard USD per million text tokens, checked 2026-12-11 against
// https://developers.openai.com/api/docs/pricing and the individual model pages.
// List verified snapshots explicitly: older releases in a family can cost more.
type officialTokenPrice struct {
	input, output float64
	longContext   bool
}

func modelStandardPrice(model string) (officialTokenPrice, bool) {
	switch strings.TrimPrefix(strings.ToLower(strings.TrimSpace(model)), "openai/") {
	case "gpt-6.2-astra":
		return officialTokenPrice{8, 40, true}, true
	case "gpt-6-astra":
		return officialTokenPrice{10, 50, true}, true
	case "gpt-6.2-sol", "gpt-6.1-sol", "gpt-6-sol":
		return officialTokenPrice{2, 10, true}, true
	case "gpt-6.1-terra":
		return officialTokenPrice{1, 5, true}, true
	case "gpt-6-luna":
		return officialTokenPrice{0.10, 0.50, true}, true
	case "gpt-5.6-sol", "gpt-5.5", "gpt-5.5-2026-04-23":
		return officialTokenPrice{5, 30, true}, true
	case "gpt-5.6-terra":
		return officialTokenPrice{2, 12, true}, true
	case "gpt-5.6-luna":
		return officialTokenPrice{0.20, 1.20, true}, true
	case "gpt-5.5-pro", "gpt-5.5-pro-2026-04-23", "gpt-5.4-pro", "gpt-5.4-pro-2026-03-05":
		return officialTokenPrice{30, 180, true}, true
	case "gpt-5.4", "gpt-5.4-2026-03-05":
		return officialTokenPrice{2.50, 15, true}, true
	case "gpt-5.4-mini", "gpt-5.4-mini-2026-03-17":
		return officialTokenPrice{0.75, 4.50, false}, true
	case "gpt-5.4-nano", "gpt-5.4-nano-2026-03-17":
		return officialTokenPrice{0.20, 1.25, false}, true
	case "gpt-5.3-codex", "gpt-5.2-codex", "gpt-5.2", "gpt-5.2-2025-12-11":
		return officialTokenPrice{1.75, 14, false}, true
	case "gpt-5.2-pro", "gpt-5.2-pro-2025-12-11":
		return officialTokenPrice{21, 168, false}, true
	case "gpt-5.1-codex-max", "gpt-5.1-codex", "gpt-5.1", "gpt-5.1-2025-11-13", "gpt-5-codex", "gpt-5", "gpt-5-2025-08-07":
		return officialTokenPrice{1.25, 10, false}, true
	case "gpt-5.1-codex-mini", "gpt-5-mini", "gpt-5-mini-2025-08-07":
		return officialTokenPrice{0.25, 2, false}, true
	case "gpt-5-nano", "gpt-5-nano-2025-08-07":
		return officialTokenPrice{0.05, 0.40, false}, true
	case "gpt-4.1", "gpt-4.1-2025-04-14":
		return officialTokenPrice{2, 8, false}, true
	case "gpt-4.1-mini", "gpt-4.1-mini-2025-04-14":
		return officialTokenPrice{0.40, 1.60, false}, true
	case "gpt-4.1-nano", "gpt-4.1-nano-2025-04-14":
		return officialTokenPrice{0.10, 0.40, false}, true
	case "gpt-4o", "gpt-4o-2024-08-06":
		return officialTokenPrice{2.50, 10, false}, true
	case "gpt-4o-mini", "gpt-4o-mini-2024-07-18":
		return officialTokenPrice{0.15, 0.60, false}, true
	default:
		return officialTokenPrice{}, false
	}
}

func officialStandardCost(model string, input, output int64) (float64, bool) {
	price, ok := modelStandardPrice(model)
	if !ok || input < 0 || output < 0 {
		return 0, false
	}
	if price.longContext && input > 272_000 {
		price.input *= 2
		price.output *= 1.5
	}
	cost := (float64(input)*price.input + float64(output)*price.output) / 1_000_000
	return cost, cost > 0
}

func seedPrices() map[string]priceRate {
	prices := make(map[string]priceRate)
	for _, model := range []string{
		"gpt-6.2-astra",
		"gpt-6-astra",
		"gpt-6.2-sol",
		"gpt-6.1-sol",
		"gpt-6-sol",
		"gpt-6.1-terra",
		"gpt-6-luna",
		"gpt-5.6-sol",
		"gpt-5.5",
		"gpt-5.5-2026-04-23",
		"gpt-5.6-terra",
		"gpt-5.6-luna",
		"gpt-5.5-pro",
		"gpt-5.5-pro-2026-04-23",
		"gpt-5.4-pro",
		"gpt-5.4-pro-2026-03-05",
		"gpt-5.4",
		"gpt-5.4-2026-03-05",
		"gpt-5.4-mini",
		"gpt-5.4-mini-2026-03-17",
		"gpt-5.4-nano",
		"gpt-5.4-nano-2026-03-17",
		"gpt-5.3-codex",
		"gpt-5.2-codex",
		"gpt-5.2",
		"gpt-5.2-2025-12-11",
		"gpt-5.2-pro",
		"gpt-5.2-pro-2025-12-11",
		"gpt-5.1-codex-max",
		"gpt-5.1-codex",
		"gpt-5.1",
		"gpt-5.1-2025-11-13",
		"gpt-5-codex",
		"gpt-5",
		"gpt-5-2025-08-07",
		"gpt-5.1-codex-mini",
		"gpt-5-mini",
		"gpt-5-mini-2025-08-07",
		"gpt-5-nano",
		"gpt-5-nano-2025-08-07",
		"gpt-4.1",
		"gpt-4.1-2025-04-14",
		"gpt-4.1-mini",
		"gpt-4.1-mini-2025-04-14",
		"gpt-4.1-nano",
		"gpt-4.1-nano-2025-04-14",
		"gpt-4o",
		"gpt-4o-2024-08-06",
		"gpt-4o-mini",
		"gpt-4o-mini-2024-07-18",
	} {
		legacy, _ := modelStandardPrice(model)
		price := priceRate{Input: formatPrice(legacy.input), Output: formatPrice(legacy.output)}
		if legacy.longContext {
			input, _ := new(big.Rat).SetString(price.Input)
			output, _ := new(big.Rat).SetString(price.Output)
			price.LongInput = formatRequestCost(input.Mul(input, big.NewRat(2, 1)))
			price.LongOutput = formatRequestCost(output.Mul(output, big.NewRat(3, 2)))
			price.Threshold = 272000
		}
		prices[model] = price
	}
	return prices
}
