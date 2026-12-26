package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
)

const priceBackfillDDL = `CREATE TABLE IF NOT EXISTS official_price_backfills (
 request_id VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY,
 model VARCHAR(191) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
 version VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 kind VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 at DATETIME(6) NOT NULL,
 observed_at VARCHAR(40) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 input_price VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 output_price VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 KEY official_backfill_model (model, version)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`

type priceBackfillView struct {
	Version    string `json:"version"`
	Kind       string `json:"kind"`
	At         string `json:"at"`
	ObservedAt string `json:"observed_at"`
	Input      string `json:"input"`
	Output     string `json:"output"`
}

// Price presence, rather than estimate_reason, identifies eligibility because usage
// errors take precedence over missing prices in older cost snapshots.
const missingOfficialPriceSQL = `(fees.request_id IS NULL OR (
 fees.price_version IS NULL AND fees.input_price_per_million IS NULL AND fees.output_price_per_million IS NULL
 AND fees.standard_amount IS NULL AND fees.estimate_amount IS NULL))`

func (s *store) backfillPrices(ctx context.Context, tx *sql.Tx) (int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT r.id, p.model, p.data, d.input_tokens, d.output_tokens, fees.group_multiplier,d.cached_tokens,COALESCE(u.cached_status,'')
 FROM codex_relay_requests r
 JOIN codex_relay_request_details d ON d.request_id = r.id
 JOIN official_model_prices p ON p.model = CASE WHEN LOWER(TRIM(r.model)) LIKE 'openai/%'
 THEN SUBSTRING(LOWER(TRIM(r.model)), 8) ELSE LOWER(TRIM(r.model)) END
 LEFT JOIN codex_relay_request_costs fees ON fees.request_id = r.id
 LEFT JOIN codex_relay_request_usage u ON u.request_id = r.id
 WHERE r.status <> 'running' AND r.finished_at IS NOT NULL
 AND d.input_tokens >= 0 AND d.output_tokens >= 0
 AND COALESCE(u.input_status, 'valid') = 'valid'
 AND `+missingOfficialPriceSQL+`
 AND JSON_EXTRACT(p.data, '$.active') IS NOT NULL AND JSON_TYPE(JSON_EXTRACT(p.data, '$.active')) <> 'NULL'
 ORDER BY r.id LIMIT 200 FOR UPDATE`)
	if err != nil {
		return 0, err
	}
	type candidate struct {
		id, model     string
		raw           []byte
		input, output int64
		multiplier    sql.NullString
		cached        *int64
		cacheState    string
	}
	var candidates []candidate
	for rows.Next() {
		var item candidate
		if err := rows.Scan(&item.id, &item.model, &item.raw, &item.input, &item.output, &item.multiplier, &item.cached, &item.cacheState); err != nil {
			rows.Close()
			return 0, err
		}
		candidates = append(candidates, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if len(candidates) == 0 {
		return 0, nil
	}
	var batch estimateBatch
	var costs, records []any
	for _, item := range candidates {
		var price modelPrice
		if err := json.Unmarshal(item.raw, &price); err != nil {
			return 0, err
		}
		if price.Active == nil || price.Version == "" {
			return 0, fmt.Errorf("invalid active official price for %s", item.model)
		}
		snapshot := price.Active.snapshot()
		snapshot.CachedTokens = item.cached
		snapshot.CacheInvalid = item.cacheState == "invalid"
		if item.multiplier.Valid {
			snapshot.GroupMultiplier = &item.multiplier.String
		}
		result := estimateCodexRequestCost(snapshot, &item.input, &item.output)
		if result.StandardAmount == nil {
			return 0, fmt.Errorf("invalid official price for %s", item.model)
		}
		if err := batch.add(item.id, result); err != nil {
			return 0, err
		}
		costs = append(costs, item.id, price.Version, snapshot.InputPricePerMillion, snapshot.OutputPricePerMillion, snapshot.LongContext, snapshot.LongContextThreshold,
			nullableCostString(snapshot.LongContextInputMultiplier), nullableCostString(snapshot.LongContextOutputMultiplier),
			optionalCostString(result.StandardAmount), optionalCostString(result.EstimateAmount), nullableCostString(result.Reason))
		records = append(records, item.id, item.model, price.Version, price.Kind, price.ObservedAt, price.Active.Input, price.Active.Output)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO codex_relay_request_costs
   (request_id,currency,price_version,input_price_per_million,output_price_per_million,long_context,long_context_threshold,
    long_context_input_multiplier,long_context_output_multiplier,standard_amount,estimate_amount,estimate_reason,estimate_recorded)
   VALUES `+strings.TrimSuffix(strings.Repeat(`(?, 'USD', ?, ?, ?, ?, NULLIF(?,0), ?, ?, ?, ?, ?, 1),`, len(candidates)), ",")+`
   ON DUPLICATE KEY UPDATE currency=VALUES(currency),price_version=VALUES(price_version),
    input_price_per_million=VALUES(input_price_per_million),output_price_per_million=VALUES(output_price_per_million),
    long_context=VALUES(long_context),long_context_threshold=VALUES(long_context_threshold),
    long_context_input_multiplier=VALUES(long_context_input_multiplier),long_context_output_multiplier=VALUES(long_context_output_multiplier),
    standard_amount=VALUES(standard_amount),estimate_amount=VALUES(estimate_amount),estimate_reason=VALUES(estimate_reason),estimate_recorded=1`,
		costs...)
	if err != nil {
		return 0, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO official_price_backfills(request_id,model,version,kind,at,observed_at,input_price,output_price) VALUES `+strings.TrimSuffix(strings.Repeat("(?,?,?,?,UTC_TIMESTAMP(6),?,?,?),", len(candidates)), ","), records...)
	if err != nil {
		return 0, err
	}
	return len(candidates), s.saveRankingBackfill(ctx, tx, batch)
}
