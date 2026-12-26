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

const backfillSources = `codex_relay_requests r
 JOIN codex_relay_request_details d ON d.request_id = r.id
 JOIN official_model_prices p ON p.model = CASE WHEN LOWER(TRIM(r.model)) LIKE 'openai/%'
 THEN SUBSTRING(LOWER(TRIM(r.model)), 8) ELSE LOWER(TRIM(r.model)) END
 LEFT JOIN codex_relay_request_usage u ON u.request_id = r.id
 LEFT JOIN codex_relay_request_costs fees ON fees.request_id = r.id`

const backfillEligibility = `r.status <> 'running' AND r.finished_at IS NOT NULL
 AND d.input_tokens >= 0 AND d.output_tokens >= 0
 AND COALESCE(u.input_status, 'valid') = 'valid'
 AND ` + missingOfficialPriceSQL + `
 AND JSON_EXTRACT(p.data, '$.active') IS NOT NULL AND JSON_TYPE(JSON_EXTRACT(p.data, '$.active')) <> 'NULL'`

// Return candidates processed, including any that changed before the locking
// read. Otherwise a full page can look short and stop the sweep prematurely.
func (s *store) backfillPrices(ctx context.Context, tx *sql.Tx) (int, error) {
	// Discover without locks: a locking scan can hold even already-priced
	// details while waiting for the request row held by the ranking worker.
	// LIMIT materializes the candidates. Lock request first, then recheck
	// eligibility and use only the current values from the locking read.
	rows, err := tx.QueryContext(ctx, `SELECT /*+ NO_BNL() NO_BKA() */ STRAIGHT_JOIN
 candidate.id, COALESCE(p.model,''), p.data, COALESCE(d.input_tokens,0), COALESCE(d.output_tokens,0),
 fees.request_id IS NOT NULL,fees.group_multiplier,d.cached_tokens,COALESCE(u.cached_status,'')
 FROM (SELECT r.id FROM `+backfillSources+` WHERE `+backfillEligibility+`
 ORDER BY r.id LIMIT 200) candidate
 LEFT JOIN (`+backfillSources+`) ON r.id=candidate.id AND `+backfillEligibility+` FOR UPDATE`)
	if err != nil {
		return 0, err
	}
	type candidate struct {
		id, model     string
		raw           []byte
		input, output int64
		hasCost       bool
		multiplier    sql.NullString
		cached        *int64
		cacheState    string
	}
	var candidates []candidate
	var processed int
	for rows.Next() {
		var item candidate
		if err := rows.Scan(&item.id, &item.model, &item.raw, &item.input, &item.output, &item.hasCost, &item.multiplier, &item.cached, &item.cacheState); err != nil {
			rows.Close()
			return 0, err
		}
		processed++
		if item.raw != nil {
			candidates = append(candidates, item)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if len(candidates) == 0 {
		return processed, nil
	}
	var batch estimateBatch
	var existing, missing, records []any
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
		row := []any{item.id, price.Version, snapshot.InputPricePerMillion, snapshot.OutputPricePerMillion, snapshot.LongContext, snapshot.LongContextThreshold,
			nullableCostString(snapshot.LongContextInputMultiplier), nullableCostString(snapshot.LongContextOutputMultiplier),
			optionalCostString(result.StandardAmount), optionalCostString(result.EstimateAmount), nullableCostString(result.Reason)}
		if item.hasCost {
			existing = append(existing, row...)
		} else {
			missing = append(missing, row...)
		}
		records = append(records, item.id, item.model, price.Version, price.Kind, price.ObservedAt, price.Active.Input, price.Active.Output)
	}
	// At READ COMMITTED a missing cost has no row lock. Never upsert it:
	// a concurrent insert must abort the batch, including its provenance and
	// ranking events. The scheduler will rediscover eligibility on retry.
	const insert = `INSERT INTO codex_relay_request_costs
   (request_id,currency,price_version,input_price_per_million,output_price_per_million,long_context,long_context_threshold,
    long_context_input_multiplier,long_context_output_multiplier,standard_amount,estimate_amount,estimate_reason,estimate_recorded)
   VALUES `
	const tuple = `(?, 'USD', ?, ?, ?, ?, NULLIF(?,0), ?, ?, ?, ?, ?, 1),`
	const update = ` ON DUPLICATE KEY UPDATE currency=VALUES(currency),price_version=VALUES(price_version),
    input_price_per_million=VALUES(input_price_per_million),output_price_per_million=VALUES(output_price_per_million),
    long_context=VALUES(long_context),long_context_threshold=VALUES(long_context_threshold),
    long_context_input_multiplier=VALUES(long_context_input_multiplier),long_context_output_multiplier=VALUES(long_context_output_multiplier),
    standard_amount=VALUES(standard_amount),estimate_amount=VALUES(estimate_amount),estimate_reason=VALUES(estimate_reason),estimate_recorded=1`
	write := func(costs []any, suffix string) error {
		if len(costs) == 0 {
			return nil
		}
		values := strings.TrimSuffix(strings.Repeat(tuple, len(costs)/strings.Count(tuple, "?")), ",")
		_, err := tx.ExecContext(ctx, insert+values+suffix, costs...)
		return err
	}
	if err := write(missing, ""); err != nil {
		return 0, err
	}
	if err := write(existing, update); err != nil {
		return 0, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO official_price_backfills(request_id,model,version,kind,at,observed_at,input_price,output_price) VALUES `+strings.TrimSuffix(strings.Repeat("(?,?,?,?,UTC_TIMESTAMP(6),?,?,?),", len(candidates)), ","), records...)
	if err != nil {
		return 0, err
	}
	return processed, s.saveRankingBackfill(ctx, tx, batch)
}
