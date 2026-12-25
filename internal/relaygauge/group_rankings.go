package relaygauge

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"time"

	"relaygauge/internal/dbtraffic"
)

const groupRankingScopeSQL = codexStationGroupSQL + `
	JOIN relay_connections c ON c.station_id = s.id
 LEFT JOIN relay_group_bindings b ON b.group_id = g.id`

// Legacy requests without a station snapshot still have a globally unique group ID.
const groupRankingRequestsSQL = groupRankingScopeSQL + `
	JOIN codex_relay_requests r ON r.group_id = g.id
	LEFT JOIN codex_relay_request_stations rs ON rs.request_id = r.id
	LEFT JOIN codex_relay_request_details d ON d.request_id = r.id
	LEFT JOIN codex_cache_estimates cache ON cache.request_id=r.id
 LEFT JOIN codex_relay_request_costs fees ON fees.request_id = r.id
	LEFT JOIN codex_relay_billing bill ON bill.request_id = r.id
	LEFT JOIN codex_relay_request_usage u ON u.request_id = r.id
	WHERE g.active = 1 AND COALESCE(b.unavailable,0)=0 AND COALESCE(rs.station_id, d.station_id, g.station_id) = g.station_id`

type groupRanking struct {
	StationID          int64    `json:"station_id"`
	StationName        string   `json:"station_name"`
	GroupID            int64    `json:"group_id"`
	GroupName          string   `json:"group_name"`
	Multiplier         *float64 `json:"multiplier"`
	RankingCacheRate   *float64 `json:"ranking_cache_rate"`
	SortSource         string   `json:"sort_source"`
	EstimatedCount     int64    `json:"estimated_count"`
	quote              *string
	ActualMultiplier   *float64 `json:"actual_multiplier"`
	QuoteUpdatedAt     *string  `json:"quote_updated_at,omitempty"`
	DeclaredMultiplier *float64 `json:"declared_multiplier"`
	Source             string   `json:"source"`
	Total              int64    `json:"total"`
	Matched            int64    `json:"matched"`
	Comparable         int64    `json:"comparable"`
	codexRequestMetrics
}

type groupRankings struct {
	Groups []groupRanking `json:"groups"`
	Models []string       `json:"models"`
	From   string         `json:"from,omitempty"`
}

func (h *benchmarkHandler) getGroupRankings(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	var since time.Time
	now := time.Now().UTC().Truncate(time.Microsecond)
	switch query.Get("period") {
	case "", "7d":
		since = now.AddDate(0, 0, -7)
	case "30d":
		since = now.AddDate(0, 0, -30)
	case "all":
	default:
		writeError(w, http.StatusBadRequest, "请选择有效的排名时段。")
		return
	}
	model := strings.TrimSpace(query.Get("model"))
	if model != "" {
		if err := validateGroupText("模型", model); err != nil {
			writeStoreResult(w, http.StatusOK, nil, err)
			return
		}
	}
	passedOnly, err := parsePassedOnly(query.Get("passed_only"))
	if err != nil {
		writeStoreResult(w, http.StatusOK, nil, err)
		return
	}
	excludeFailed, err := parsePassedOnly(query.Get("exclude_failed"))
	if err != nil || passedOnly && excludeFailed {
		writeStoreResult(w, http.StatusOK, nil, validationError("请选择有效的分组判断筛选。"))
		return
	}
	if h.workspace == nil {
		writeError(w, http.StatusServiceUnavailable, "全部分组的倍率排名暂不可用。")
		return
	}
	result, err := h.workspace.listGroupRankingsFiltered(r.Context(), since, model, passedOnly, excludeFailed)
	writeStoreResult(w, http.StatusOK, result, err)
}

func (s *store) listGroupRankings(parent context.Context, since time.Time, model string, passedOnly bool) (groupRankings, error) {
	return s.listGroupRankingsFiltered(parent, since, model, passedOnly, false)
}

func (s *store) listGroupRankingsFiltered(parent context.Context, since time.Time, model string, passedOnly, excludeFailed bool) (groupRankings, error) {
	parent, cancel := context.WithTimeout(parent, storeTimeout)
	defer cancel()
	db := s.db
	if s.rankingDB != nil {
		db = s.rankingDB
	}
	if s.rankingSummary {
		result, err := queryGroupRankingsFiltered(parent, s.rankingDB, since, model, passedOnly, excludeFailed, true)
		if err == nil || parent.Err() != nil {
			return result, err
		}
		if !errors.Is(err, errRankingPending) {
			slog.Warn("ranking.summary_fallback", "error_type", fmt.Sprintf("%T", err))
		}
	}
	return queryGroupRankingsFiltered(parent, db, since, model, passedOnly, excludeFailed, false)
}

func queryGroupRankings(parent context.Context, db *sql.DB, since time.Time, model string, passedOnly, fast bool) (groupRankings, error) {
	return queryGroupRankingsFiltered(parent, db, since, model, passedOnly, false, fast)
}

func queryGroupRankingsFiltered(parent context.Context, db *sql.DB, since time.Time, model string, passedOnly, excludeFailed, fast bool) (groupRankings, error) {
	ctx, cancel := context.WithTimeout(dbtraffic.Ranking.Context(parent), storeTimeout)
	defer cancel()
	// The read can scan years of history. Use a pooled connection so it cannot block request recording.
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return groupRankings{}, err
	}
	defer tx.Rollback()
	result, err := readRankingTxFiltered(ctx, tx, since, model, passedOnly, excludeFailed, fast, false)
	if err != nil {
		return result, err
	}
	return result, tx.Commit()
}

func readRankingTx(ctx context.Context, tx *sql.Tx, since time.Time, model string, passedOnly, fast, shadow bool) (groupRankings, error) {
	return readRankingTxFiltered(ctx, tx, since, model, passedOnly, false, fast, shadow)
}

func readRankingTxFiltered(ctx context.Context, tx *sql.Tx, since time.Time, model string, passedOnly, excludeFailed, fast, shadow bool) (groupRankings, error) {
	result := groupRankings{Groups: []groupRanking{}, Models: []string{}}
	if !since.IsZero() {
		result.From = since.Format(time.RFC3339Nano)
	}
	models := map[string]struct{}{}
	var candidates map[int64][]string
	if excludeFailed && model == "" {
		candidates = make(map[int64][]string)
	}
	groups, err := loadGroupRankingCatalog(ctx, tx, models, candidates)
	if err != nil {
		return result, err
	}
	if len(groups) == 0 {
		return result, nil
	}
	var judgedTargets []detectionTarget
	catalog := groups
	scope, args := groupRankingHistoryScope(since, model)
	if passedOnly {
		judgedTargets, err = loadPassedDetectionTargets(ctx, tx, detectionTarget{Model: model})
		if err != nil {
			return result, err
		}
		groupIDs := make(map[int64]bool, len(judgedTargets))
		for _, target := range judgedTargets {
			groupIDs[target.GroupID] = true
		}
		groups = slices.DeleteFunc(slices.Clone(groups), func(group groupRanking) bool { return !groupIDs[group.GroupID] })
		data, err := encodeDetectionTargets(judgedTargets)
		if err != nil {
			return result, err
		}
		scope += " AND " + passedDetectionRequestSQL
		args = append(args, data)
	} else if excludeFailed {
		judgedTargets, err = loadDetectionTargets(ctx, tx, detectionTarget{Model: model}, "fail", candidates)
		if err != nil {
			return result, err
		}
		data, err := encodeDetectionTargets(judgedTargets)
		if err != nil {
			return result, err
		}
		scope += " AND " + failedDetectionRequestSQL
		args = append(args, data)
	}
	if fast {
		if err := loadRankingSummaryFiltered(ctx, tx, groups, catalog, models, since, model, judgedTargets, passedOnly, excludeFailed, shadow); err != nil {
			return result, err
		}
	} else {
		if len(groups) > 0 {
			if err := loadGroupRankingMetrics(ctx, tx, groups, scope, args); err != nil {
				return result, err
			}
			if err := loadGroupRankingCosts(ctx, tx, groups, scope, args); err != nil {
				return result, err
			}
		}
		// Keep previously observed model IDs selectable across time and model filters.
		rows, err := tx.QueryContext(ctx, "SELECT DISTINCT BINARY r.model "+groupRankingRequestsSQL)
		if err != nil {
			return result, err
		}
		defer rows.Close()
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				return result, err
			}
			if name != "" {
				models[name] = struct{}{}
			}
		}
		if err := rows.Err(); err != nil {
			return result, err
		}
	}
	if excludeFailed {
		latestFailedGroups, err := loadLatestFailedGroupJudgments(ctx, tx)
		if err != nil {
			return result, err
		}
		groups = slices.DeleteFunc(groups, func(g groupRanking) bool {
			return latestFailedGroups[detectionTarget{StationID: g.StationID, GroupID: g.GroupID}]
		})
	}
	for name := range models {
		result.Models = append(result.Models, name)
	}
	result.Groups = groups
	slices.Sort(result.Models)
	for i := range result.Groups {
		g := &result.Groups[i]
		switch {
		case g.Multiplier != nil:
			g.SortSource = "estimated"
		case g.DeclaredMultiplier != nil:
			g.SortSource = "declared"
		default:
			g.SortSource = "unknown"
		}
	}
	// Catalog order (station ID, group ID) breaks ties, including unpriced groups.
	slices.SortStableFunc(result.Groups, func(a, b groupRanking) int {
		return cmp.Compare(a.sortRate(), b.sortRate())
	})
	return result, nil
}

func (g groupRanking) sortRate() float64 {
	if g.Multiplier != nil {
		return *g.Multiplier
	}
	if g.DeclaredMultiplier != nil {
		return *g.DeclaredMultiplier
	}
	return math.Inf(1)
}

// loadLatestFailedGroupJudgments applies the group filter to the newest manually
// judged successful work across all models. Newer unjudged work does not replace
// the latest judgment.
func loadLatestFailedGroupJudgments(ctx context.Context, tx *sql.Tx) (map[detectionTarget]bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT r.station_id, g.id, d.judgment
		FROM runs r JOIN run_groups rg ON rg.run_id = r.id
		JOIN station_groups g ON g.id = rg.group_id AND g.station_id = r.station_id
		JOIN run_detection d ON d.run_id = r.id AND d.judgment IS NOT NULL
		WHERE r.status = 'success'
		ORDER BY r.station_id, g.id, r.created_at DESC, r.id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	failed := make(map[detectionTarget]bool)
	seen := make(map[detectionTarget]bool)
	for rows.Next() {
		var target detectionTarget
		var judgment string
		if err := rows.Scan(&target.StationID, &target.GroupID, &judgment); err != nil {
			return nil, err
		}
		key := detectionTarget{StationID: target.StationID, GroupID: target.GroupID}
		if seen[key] {
			continue
		}
		seen[key] = true
		failed[key] = judgment == "fail"
	}
	return failed, rows.Err()
}

func loadGroupRankingCatalog(ctx context.Context, tx *sql.Tx, models map[string]struct{}, candidates map[int64][]string) ([]groupRanking, error) {
	rows, err := tx.QueryContext(ctx, `SELECT s.id, s.name, g.id, g.name, g.model, COALESCE(m.models_json, '[]'),
		q.multiplier,DATE_FORMAT(qt.updated_at,'%Y-%m-%dT%H:%i:%s.%fZ') `+groupRankingScopeSQL+`
		LEFT JOIN relay_group_quotes q ON q.group_id = b.group_id AND b.connection_id = c.id LEFT JOIN relay_quote_times qt ON qt.group_id=q.group_id AND qt.multiplier=q.multiplier
		LEFT JOIN station_group_models m ON m.group_id = g.id AND BINARY m.base_url = BINARY s.base_url
		WHERE g.active = 1 AND COALESCE(b.unavailable,0)=0 ORDER BY s.id, g.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var groups []groupRanking
	for rows.Next() {
		var group groupRanking
		var model string
		var cachedModels []byte
		if err := rows.Scan(&group.StationID, &group.StationName, &group.GroupID, &group.GroupName, &model, &cachedModels, &group.quote, &group.QuoteUpdatedAt); err != nil {
			return nil, err
		}
		group.Source = "unknown"
		if quote, ok := requestBillingDecimal(group.quote); ok && quote.Sign() >= 0 {
			value, _ := quote.Float64()
			group.DeclaredMultiplier = &value
		}
		groupModels, err := codexGroupModels(cachedModels)
		if err != nil {
			return nil, err
		}
		if model != "" {
			groupModels = append(groupModels, model)
		}
		if candidates != nil {
			candidates[group.GroupID] = groupModels
		}
		for _, name := range groupModels {
			models[name] = struct{}{}
		}
		groups = append(groups, group)
	}
	return groups, rows.Err()
}

func groupRankingHistoryScope(since time.Time, model string) (string, []any) {
	scope := groupRankingRequestsSQL
	var args []any
	if !since.IsZero() {
		scope += " AND r.started_at >= ?"
		args = append(args, since)
	}
	if model != "" {
		scope += " AND BINARY r.model = ?"
		args = append(args, model)
	}
	return scope, args
}

func loadGroupRankingMetrics(ctx context.Context, tx *sql.Tx, groups []groupRanking, scope string, args []any) error {
	rows, err := tx.QueryContext(ctx, `WITH matching_requests AS (
		SELECT r.group_id, r.status, `+codexRequestDuration+` AS duration_us,
			`+codexRequestFirstByte+` AS first_byte_us, d.output_tokens, d.input_tokens, d.cached_tokens,
			COALESCE(u.input_status, CASE WHEN d.input_tokens IS NULL THEN 'missing' WHEN d.input_tokens < 0 THEN 'invalid' ELSE 'valid' END) AS input_status,
			COALESCE(u.cached_status, CASE WHEN d.cached_tokens IS NULL THEN 'missing' WHEN d.cached_tokens < 0 THEN 'invalid' ELSE 'valid' END) AS cached_status
		`+scope+`
	), samples AS (
		SELECT matching_requests.*, `+codexRequestMetricSamplesSQL+` FROM matching_requests
	)
	SELECT group_id, COUNT(*), `+codexRequestMetricsSQL+` FROM samples GROUP BY group_id`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	byID := make(map[int64]*groupRanking, len(groups))
	for i := range groups {
		byID[groups[i].GroupID] = &groups[i]
	}
	for rows.Next() {
		var groupID, total int64
		var metrics codexRequestMetrics
		if err := rows.Scan(&groupID, &total, &metrics.SuccessRate, &metrics.AvgDurationMS, &metrics.AvgFirstByteMS,
			&metrics.OutputTPS, &metrics.CacheRate, &metrics.CacheSamples); err != nil {
			return err
		}
		if group := byID[groupID]; group != nil {
			group.Total = total
			group.codexRequestMetrics = metrics
		}
	}
	return rows.Err()
}

func loadGroupRankingCosts(ctx context.Context, tx *sql.Tx, groups []groupRanking, scope string, args []any) error {
	prices, err := estimatePrices(ctx, tx)
	if err != nil {
		return err
	}
	query := `SELECT r.group_id, bill.status, bill.reason, bill.amount, bill.currency,
		fees.standard_amount, fees.currency, d.input_tokens, d.output_tokens,
        r.model, r.status='success' AND COALESCE(u.input_status,'valid')='valid' AND COALESCE(u.cached_status,'valid')='valid',
        d.cached_tokens, COALESCE(fees.price_version,''), COALESCE(fees.input_price_per_million,''), COALESCE(fees.output_price_per_million,''),
        COALESCE(fees.long_context,0), COALESCE(fees.long_context_threshold,0),
        COALESCE(fees.long_context_input_multiplier,''), COALESCE(fees.long_context_output_multiplier,''), cache.basis ` +
		scope
	rows, err := tx.QueryContext(ctx, query+" AND (r.status='success' OR bill.status='matched')", args...)
	if err != nil {
		return err
	}
	defer rows.Close()

	indexes := make(map[int64]int, len(groups))
	type costTotals struct {
		amount, standard big.Rat
		pricing          rankingPricing
	}
	costs := make([]costTotals, len(groups))
	for index, group := range groups {
		indexes[group.GroupID] = index
	}
	for rows.Next() {
		var groupID int64
		var status, reason, amount, currency, standardAmount, standardCurrency sql.NullString
		var input, output sql.NullInt64
		var eligible bool
		var version string
		var basis []byte
		var snap codexRequestCostSnapshot
		if err := rows.Scan(&groupID, &status, &reason, &amount, &currency, &standardAmount, &standardCurrency, &input, &output,
			&snap.Model, &eligible, &snap.CachedTokens, &version, &snap.InputPricePerMillion, &snap.OutputPricePerMillion,
			&snap.LongContext, &snap.LongContextThreshold, &snap.LongContextInputMultiplier, &snap.LongContextOutputMultiplier, &basis); err != nil {
			return err
		}
		index, exists := indexes[groupID]
		if !exists {
			continue
		}
		group := &groups[index]
		if status.Valid && status.String == "matched" && (!reason.Valid ||
			reason.String != "ownership_conflict" && reason.String != "amount_conflict" && reason.String != "settlement_anomaly") {
			group.Matched++
		}
		billAmount, billCurrency := nullableStringPointer(amount), nullableStringPointer(currency)
		standard := &codexRequestMoney{Amount: nullableStringPointer(standardAmount), Currency: nullableStringPointer(standardCurrency)}
		inputTokens, outputTokens := nullableInt64Pointer(input), nullableInt64Pointer(output)
		totals := &costs[index]
		if eligible && group.DeclaredMultiplier != nil && standardCurrency.String == "USD" {
			snap.Currency, snap.GroupMultiplier = standardCurrency.String, group.quote
			rate := prices[[2]string{priceModel(snap.Model), version}]
			totals.pricing.record(snap, inputTokens, outputTokens, standard.Amount, basis, rate)
		}
		comparable, _ := codexRequestBillingComparison(status.String, billAmount, billCurrency, standard, inputTokens, outputTokens)
		if !comparable {
			continue
		}
		billValue, _ := requestBillingDecimal(billAmount)
		standardValue, _ := requestBillingDecimal(standard.Amount)
		totals.amount.Add(&totals.amount, billValue)
		totals.standard.Add(&totals.standard, standardValue)
		group.Comparable++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for index := range groups {
		group, totals := &groups[index], &costs[index]
		group.ActualMultiplier = rankingRatio(&totals.amount, &totals.standard)
		totals.pricing.apply(group)
	}
	return nil
}

func rankingRatio(amount, standard *big.Rat) *float64 {
	if standard.Sign() <= 0 {
		return nil
	}
	value, _ := new(big.Rat).Quo(amount, standard).Float64()
	if math.IsInf(value, 0) || math.IsNaN(value) {
		return nil
	}
	return &value
}

// Only priceable requests contribute to this cache rate. The performance
// cache metric has a different sample population and cannot be substituted.
type rankingPricing struct {
	Count, Input, Hits             int64
	FullInput, CachedInput, Output big.Rat
}

func (p *rankingPricing) record(snap codexRequestCostSnapshot, input, output *int64, standard *string, raw []byte, rate priceRate) {
	base, ok := requestBillingDecimal(standard)
	if !ok || base.Sign() <= 0 || snap.CachedTokens == nil || (snap.LongContext && snap.LongContextThreshold <= 0) {
		return
	}
	var basis estimateBasis
	if json.Unmarshal(raw, &basis) == nil && basis.Version == 2 {
		snap.CachedPrice, snap.LongCachedPrice = basis.CachedPrice, basis.LongCachedPrice
	}
	// Even a zero-hit request needs the cache price for the 80% baseline.
	if samePrice(&snap.InputPricePerMillion, rate.Input) && samePrice(&snap.OutputPricePerMillion, rate.Output) {
		if snap.CachedPrice == "" {
			snap.CachedPrice = rate.Cached
		}
		if snap.LongCachedPrice == "" {
			snap.LongCachedPrice = rate.LongCached
		}
	}
	one := "1"
	snap.GroupMultiplier = &one
	result := estimateCodexRequestCost(snap, input, output)
	b := result.Basis
	if result.EstimateAmount == nil || b.Warning != "" || !samePrice(result.StandardAmount, *standard) || (*input > 0 && b.CachePrice == "") {
		return
	}
	// Keep unrounded price × tokens; the per-million scale cancels in the ratio.
	add := func(sum *big.Rat, price string, tokens int64) {
		if tokens == 0 {
			return
		}
		v, _ := new(big.Rat).SetString(price)
		sum.Add(sum, v.Mul(v, big.NewRat(tokens, 1)))
	}
	add(&p.FullInput, b.InputPrice, *input)
	add(&p.CachedInput, b.CachePrice, *input)
	add(&p.Output, b.OutputPrice, *output)
	p.Count++
	p.Input += *input
	p.Hits += *snap.CachedTokens
}

func (p *rankingPricing) apply(g *groupRanking) {
	if g.DeclaredMultiplier == nil || p.Count == 0 {
		return
	}
	quote, ok := requestBillingDecimal(g.quote)
	if !ok {
		return
	}
	baseline := big.NewRat(4, 5)
	rate := baseline
	if p.Input > 0 {
		rate = big.NewRat(p.Hits, p.Input)
		r, _ := rate.Float64()
		g.RankingCacheRate = &r
	}
	// Use the same aggregate hit rate across every model and price tier.
	cost := func(r *big.Rat) *big.Rat {
		delta := new(big.Rat).Sub(&p.CachedInput, &p.FullInput)
		return delta.Mul(delta, r).Add(delta, &p.FullInput).Add(delta, &p.Output)
	}
	g.Multiplier = rankingRatio(quote.Mul(quote, cost(rate)), cost(baseline))
	if g.Multiplier != nil {
		g.EstimatedCount = p.Count
		g.Source = "estimated"
	}
}

func nullableInt64Pointer(value sql.NullInt64) *int64 {
	if !value.Valid {
		return nil
	}
	result := value.Int64
	return &result
}
