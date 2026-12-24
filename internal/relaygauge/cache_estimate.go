package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"math/big"
	"strings"
)

const estimateDDL = `CREATE TABLE IF NOT EXISTS codex_cache_estimates (
 request_id VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
 basis TEXT NOT NULL, calculated_at DATETIME(6) NOT NULL
) ENGINE=InnoDB`

type estimateBasis struct {
	Version         int     `json:"version"`
	Quote           *string `json:"quote"`
	QuoteUpdatedAt  string  `json:"quote_updated_at,omitempty"`
	CachedPrice     string  `json:"cached_price,omitempty"`
	LongCachedPrice string  `json:"long_cached_price,omitempty"`
	InputPrice      string  `json:"input_price,omitempty"`
	CachePrice      string  `json:"cache_price,omitempty"`
	OutputPrice     string  `json:"output_price,omitempty"`
	Long            bool    `json:"long"`
	Uncached        int64   `json:"uncached"`
	InputAmount     string  `json:"input_amount,omitempty"`
	CacheAmount     string  `json:"cache_amount,omitempty"`
	OutputAmount    string  `json:"output_amount,omitempty"`
	Amount          *string `json:"amount,omitempty"`
	Original        *string `json:"original,omitempty"`
	Warning         string  `json:"warning,omitempty"`
	CalculatedAt    string  `json:"calculated_at,omitempty"`
	Difference      string  `json:"difference,omitempty"`
	Percent         string  `json:"percent,omitempty"`
	CheckQuote      bool    `json:"check_quote,omitempty"`
}

func (b *estimateBasis) compare(bill codexRequestBilling, currency string) {
	if bill.Status != "matched" || (bill.Reason != nil && *bill.Reason != "") {
		return
	}
	if bill.Amount == nil || bill.Currency == nil || currency == "" || !strings.EqualFold(*bill.Currency, currency) || b.Amount == nil {
		return
	}
	a, ok := new(big.Rat).SetString(*bill.Amount)
	if !ok || a.Sign() < 0 {
		return
	}
	e, ok := new(big.Rat).SetString(*b.Amount)
	if !ok || e.Sign() < 0 {
		return
	}
	diff := new(big.Rat).Sub(e, a)
	b.Difference = formatRequestCost(diff)
	if a.Sign() == 0 {
		return
	}
	percent := new(big.Rat).Quo(diff, a)
	percent.Mul(percent, big.NewRat(100, 1))
	b.Percent = percent.FloatString(2)
	b.CheckQuote = percent.Abs(percent).Cmp(big.NewRat(5, 1)) > 0 && diff.Abs(diff).Cmp(big.NewRat(1, 100000)) > 0
}

type estimateBatch []any

func (batch *estimateBatch) add(id string, result codexRequestCostEstimate) error {
	result.Basis.Amount = result.EstimateAmount
	raw, err := json.Marshal(result.Basis)
	if err == nil {
		*batch = append(*batch, id, string(raw))
	}
	return err
}
func (batch estimateBatch) save(ctx context.Context, tx *sql.Tx) error {
	if len(batch) == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO codex_cache_estimates(request_id,basis,calculated_at) VALUES `+
		strings.TrimSuffix(strings.Repeat("(?,?,UTC_TIMESTAMP(6)),", len(batch)/2), ",")+
		` ON DUPLICATE KEY UPDATE request_id=VALUES(request_id)`, batch...)
	return err
}

// Only activated versions can supply historical cache prices. The current
// version may also carry metadata added to a seed after initial installation.
func estimatePrices(ctx context.Context, tx *sql.Tx) (map[[2]string]priceRate, error) {
	rates := map[[2]string]priceRate{}
	rows, err := tx.QueryContext(ctx, "SELECT model,data FROM official_model_price_history ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var model string
		var raw []byte
		var c priceChange
		if err := rows.Scan(&model, &raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &c); err != nil {
			return nil, err
		}
		if c.Price != nil && (c.Event == "seed" || c.Event == "enabled" || c.Event == "confirmed") {
			rates[[2]string{model, c.Version}] = *c.Price
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	prices, err := readPrices(ctx, tx)
	if err != nil {
		return nil, err
	}
	for model, p := range prices {
		if p.Active != nil {
			rates[[2]string{model, p.Version}] = *p.Active
		}
	}
	return rates, nil
}

// Caller holds the shared price scheduler lock. Keep legacy estimates intact.
func backfillCacheEstimates(ctx context.Context, tx *sql.Tx) (int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT r.id,r.model,COALESCE(f.price_version,''),f.group_multiplier,f.estimate_amount,
 d.input_tokens,d.output_tokens,d.cached_tokens,COALESCE(u.cached_status,''),COALESCE(u.input_status,''),
 f.standard_amount,f.currency,f.input_price_per_million,f.output_price_per_million
 FROM codex_relay_request_costs f JOIN codex_relay_requests r ON r.id=f.request_id
 LEFT JOIN codex_cache_estimates e ON e.request_id=f.request_id
 LEFT JOIN codex_relay_request_details d ON d.request_id=r.id
 LEFT JOIN codex_relay_request_usage u ON u.request_id=r.id
 WHERE e.request_id IS NULL AND f.estimate_amount IS NOT NULL AND r.finished_at IS NOT NULL
 ORDER BY f.request_id LIMIT 200`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	type old struct {
		id, model, version, original, cacheState, inputState string
		quote, standard, currency, inPrice, outPrice         *string
		input, output, cached                                *int64
	}
	var items []old
	for rows.Next() {
		var t old
		if err := rows.Scan(&t.id, &t.model, &t.version, &t.quote, &t.original, &t.input, &t.output, &t.cached, &t.cacheState, &t.inputState, &t.standard, &t.currency, &t.inPrice, &t.outPrice); err != nil {
			return 0, err
		}
		items = append(items, t)
	}
	if err := rows.Err(); err != nil || len(items) == 0 {
		return 0, err
	}
	rates, err := estimatePrices(ctx, tx)
	if err != nil {
		return 0, err
	}
	var batch estimateBatch
	for _, t := range items {
		rate, found := rates[[2]string{priceModel(t.model), t.version}]
		snap := rate.snapshot()
		snap.GroupMultiplier = t.quote
		snap.CachedTokens = t.cached
		snap.CacheInvalid = t.cacheState == "invalid"
		result := estimateCodexRequestCost(snap, t.input, t.output)
		priceMatches := found && t.version != "" && t.currency != nil && *t.currency == "USD" &&
			samePrice(t.inPrice, rate.Input) && samePrice(t.outPrice, rate.Output) &&
			result.StandardAmount != nil && samePrice(t.standard, *result.StandardAmount)
		if !priceMatches || result.EstimateAmount == nil || result.Basis.Warning != "" ||
			t.inputState == "invalid" || t.cacheState == "missing" {
			result = codexRequestCostEstimate{Basis: estimateBasis{Version: 1, Quote: t.quote, Warning: "historical_basis_missing"}, EstimateAmount: &t.original}
		} else {
			result.Basis.Original = &t.original
		}
		if err := batch.add(t.id, result); err != nil {
			return 0, err
		}
	}
	return len(items), batch.save(ctx, tx)
}
func samePrice(raw *string, value string) bool {
	if raw == nil {
		return false
	}
	a, ok := new(big.Rat).SetString(*raw)
	b, valid := new(big.Rat).SetString(value)
	return ok && valid && a.Cmp(b) == 0
}
