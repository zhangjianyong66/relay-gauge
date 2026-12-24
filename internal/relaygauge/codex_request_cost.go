package relaygauge

import (
	"math/big"
	"net/url"
	"strconv"
	"strings"
)

type codexRequestCostSnapshot struct {
	Model                                        string
	CachedPrice, LongCachedPrice, QuoteUpdatedAt string
	CachedTokens                                 *int64
	CacheInvalid                                 bool
	Currency                                     string
	InputPricePerMillion                         string
	OutputPricePerMillion                        string
	LongContext                                  bool
	LongContextThreshold                         int64
	LongContextInputMultiplier                   string
	LongContextOutputMultiplier                  string
	GroupMultiplier                              *string
}

type codexRequestCostEstimate struct {
	Basis          estimateBasis
	StandardAmount *string
	EstimateAmount *string
	Currency       string
	Reason         string
}

func estimateCodexRequestCost(snapshot codexRequestCostSnapshot, inputTokens, outputTokens *int64) codexRequestCostEstimate {
	result := codexRequestCostEstimate{Currency: snapshot.Currency, Basis: estimateBasis{Version: 2, Quote: snapshot.GroupMultiplier, QuoteUpdatedAt: snapshot.QuoteUpdatedAt, CachedPrice: snapshot.CachedPrice, LongCachedPrice: snapshot.LongCachedPrice}}
	if inputTokens == nil || outputTokens == nil || *inputTokens < 0 || *outputTokens < 0 {
		result.Reason = "usage_missing"
		return result
	}
	if snapshot.Currency == "" || snapshot.InputPricePerMillion == "" || snapshot.OutputPricePerMillion == "" {
		result.Reason = "official_price_missing"
		return result
	}

	inputPrice, inputOK := new(big.Rat).SetString(snapshot.InputPricePerMillion)
	outputPrice, outputOK := new(big.Rat).SetString(snapshot.OutputPricePerMillion)
	if !inputOK || !outputOK || inputPrice.Sign() < 0 || outputPrice.Sign() < 0 {
		result.Reason = "official_price_missing"
		return result
	}
	if snapshot.LongContext && *inputTokens > snapshot.LongContextThreshold {
		result.Basis.Long = true
		inputMultiplier, inputOK := new(big.Rat).SetString(snapshot.LongContextInputMultiplier)
		outputMultiplier, outputOK := new(big.Rat).SetString(snapshot.LongContextOutputMultiplier)
		if !inputOK || !outputOK || inputMultiplier.Sign() < 0 || outputMultiplier.Sign() < 0 {
			result.Reason = "official_price_missing"
			return result
		}
		inputPrice.Mul(inputPrice, inputMultiplier)
		outputPrice.Mul(outputPrice, outputMultiplier)
	}

	inputCost := new(big.Rat).Mul(inputPrice, new(big.Rat).SetInt64(*inputTokens))
	outputCost := new(big.Rat).Mul(outputPrice, new(big.Rat).SetInt64(*outputTokens))
	standard := new(big.Rat).Add(inputCost, outputCost)
	standard.Quo(standard, big.NewRat(1_000_000, 1))
	standardAmount := formatRequestCost(standard)
	result.StandardAmount = &standardAmount

	if snapshot.GroupMultiplier == nil {
		result.Reason = "group_quote_missing"
		return result
	}
	groupMultiplier, ok := new(big.Rat).SetString(*snapshot.GroupMultiplier)
	if !ok || groupMultiplier.Sign() < 0 {
		result.Reason = "group_quote_missing"
		return result
	}
	// The historical standard amount always uses the full input price.
	b := &result.Basis
	b.InputPrice, b.OutputPrice = formatRequestCost(inputPrice), formatRequestCost(outputPrice)
	cached := int64(0)
	if snapshot.CachedTokens != nil {
		cached = *snapshot.CachedTokens
	}
	if snapshot.CacheInvalid || cached < 0 || cached > *inputTokens {
		result.Reason = "cache_usage_invalid"
		return result
	}
	b.Uncached = *inputTokens - cached
	b.CachePrice = snapshot.CachedPrice
	if b.Long {
		b.CachePrice = snapshot.LongCachedPrice
	}
	cachePrice, ok := new(big.Rat).SetString(b.CachePrice)
	if !ok || cachePrice.Sign() < 0 {
		cachePrice = inputPrice
		b.CachePrice = ""
		if cached > 0 {
			b.Warning = "cache_price_missing"
		}
	}
	if snapshot.CachedTokens == nil {
		b.Warning = "cache_usage_missing"
	}
	part := func(price *big.Rat, tokens int64) *big.Rat {
		return new(big.Rat).Mul(new(big.Rat).Mul(price, groupMultiplier), big.NewRat(tokens, 1_000_000))
	}
	in, hit, out := part(inputPrice, b.Uncached), part(cachePrice, cached), part(outputPrice, *outputTokens)
	b.InputAmount, b.CacheAmount, b.OutputAmount = formatRequestCost(in), formatRequestCost(hit), formatRequestCost(out)
	estimate := new(big.Rat).Add(in, hit)
	estimate.Add(estimate, out)
	estimateAmount := formatRequestCost(estimate)
	result.EstimateAmount = &estimateAmount
	return result
}

func formatRequestCost(amount *big.Rat) string {
	value := amount.FloatString(30)
	value = strings.TrimRight(strings.TrimRight(value, "0"), ".")
	if value == "" || value == "-0" {
		return "0"
	}
	return value
}

func formatPrice(price float64) string {
	return strconv.FormatFloat(price, 'f', -1, 64)
}

func relayOrigin(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || parsed.User != nil ||
		parsed.Scheme != "https" && parsed.Scheme != "http" {
		return ""
	}
	return parsed.Scheme + "://" + parsed.Host
}
