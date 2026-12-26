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
	"net/url"
	"slices"
	"strings"
	"time"

	"relaygauge/internal/dbtraffic"
)

const groupRankingScopeSQL = codexStationGroupSQL + `
	JOIN relay_connections c ON c.station_id = s.id
 LEFT JOIN relay_group_bindings b ON b.group_id = g.id`

// Legacy requests without a station snapshot still have a globally unique group ID.
const groupRankingRequestBase = groupRankingScopeSQL + `
	JOIN codex_relay_requests r ON r.group_id = g.id
	LEFT JOIN codex_relay_request_stations rs ON rs.request_id = r.id
	LEFT JOIN codex_relay_request_details d ON d.request_id = r.id`
const groupRankingMembership = ` WHERE g.active = 1 AND COALESCE(b.unavailable,0)=0 AND COALESCE(rs.station_id, d.station_id, g.station_id) = g.station_id`
const rankingUsageJoin = ` LEFT JOIN codex_relay_request_usage u ON u.request_id = r.id`
const groupRankingCostsSQL = groupRankingRequestBase + `
 LEFT JOIN codex_cache_estimates cache ON cache.request_id=r.id
 LEFT JOIN codex_relay_request_costs fees ON fees.request_id = r.id` + rankingUsageJoin

type groupRanking struct {
	DirectoryOnly      bool     `json:"directory_only,omitempty"`
	Snapshot           string   `json:"snapshot,omitempty"`
	To                 string   `json:"to,omitempty"`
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
	*HistoryPage
	To     string         `json:"to,omitempty"`
	Groups []groupRanking `json:"groups"`
	Models []string       `json:"models"`
	From   string         `json:"from,omitempty"`
}

func (h *benchmarkHandler) getGroupRankings(w http.ResponseWriter, r *http.Request) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "排名筛选参数有误。")
		return
	}
	var since time.Time
	var page *HistoryPage
	now, err := historyBoundary(query.Get("snapshot"))
	if err != nil {
		writeStoreResult(w, http.StatusOK, nil, err)
		return
	}
	if query.Has("page") || query.Has("page_size") || query.Has("snapshot") {
		n, size, _, err := parseListPage(query)
		if err != nil {
			writeStoreResult(w, http.StatusOK, nil, err)
			return
		}
		page = &HistoryPage{Page: n, PageSize: size, Snapshot: query.Get("snapshot"), AsOf: now.Format(time.RFC3339Nano)}
	}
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
	filter := rankingFilter{codexChannelFilter: codexChannelFilter{from: since, model: model, passedOnly: passedOnly, excludeFailed: excludeFailed, inferStationFromGroup: true, page: page}}
	if page != nil {
		filter.to = now
		if err := filter.selectGroups(query); err != nil {
			writeStoreResult(w, http.StatusOK, nil, err)
			return
		}
	}
	result, err := h.workspace.shareWorkbenchRead(r, func(ctx context.Context, _ uint64) (any, error) {
		return h.workspace.rankings(ctx, filter)
	})
	writeStoreResult(w, http.StatusOK, result, err)
}

func (s *store) listGroupRankings(parent context.Context, since time.Time, model string, passedOnly bool) (groupRankings, error) {
	return s.listGroupRankingsFiltered(parent, since, model, passedOnly, false)
}

func (s *store) listGroupRankingsFiltered(parent context.Context, since time.Time, model string, passedOnly, excludeFailed bool) (groupRankings, error) {
	return s.rankings(parent, rankingFilter{codexChannelFilter: codexChannelFilter{from: since, model: model, passedOnly: passedOnly, excludeFailed: excludeFailed}})
}

func (s *store) rankings(parent context.Context, filter rankingFilter) (groupRankings, error) {
	return pooledRead(parent, s, rankingRead, func(parent context.Context, db *sql.Conn) (groupRankings, error) {
		if s.rankingSummary && !s.summaryReadDisabled {
			result, err := queryRankings(parent, db, filter, true)
			if err == nil || errors.Is(err, errHistoryChanged) || disconnected(err) || parent.Err() != nil {
				return result, err
			}
			parent = dbtraffic.SummaryFallback.Context(parent)
			if !errors.Is(err, errRankingPending) {
				slog.Warn("ranking.summary_fallback", "error_type", fmt.Sprintf("%T", err))
			}
		}
		return queryRankings(parent, db, filter, false)
	})
}

func queryGroupRankings(parent context.Context, db *sql.DB, since time.Time, model string, passedOnly, fast bool) (groupRankings, error) {
	return queryGroupRankingsFiltered(parent, db, since, model, passedOnly, false, fast)
}

func queryGroupRankingsFiltered(parent context.Context, db *sql.DB, since time.Time, model string, passedOnly, excludeFailed, fast bool) (groupRankings, error) {
	return queryRankings(parent, db, rankingFilter{codexChannelFilter: codexChannelFilter{from: since, model: model, passedOnly: passedOnly, excludeFailed: excludeFailed}}, fast)
}

func queryRankings(parent context.Context, db interface {
	BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
}, filter rankingFilter, fast bool) (groupRankings, error) {
	ctx, cancel := context.WithTimeout(dbtraffic.Ranking.Context(parent), storeTimeout)
	defer cancel()
	// The read can scan years of history. Use a pooled connection so it cannot block request recording.
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return groupRankings{}, err
	}
	defer tx.Rollback()
	result, err := readRankingTxFiltered(ctx, tx, filter, fast, false)
	if err != nil {
		return result, err
	}
	return result, tx.Commit()
}

func readRankingTx(ctx context.Context, tx *sql.Tx, since time.Time, model string, passedOnly, fast, shadow bool) (groupRankings, error) {
	return readRankingTxFiltered(ctx, tx, rankingFilter{codexChannelFilter: codexChannelFilter{from: since, model: model, passedOnly: passedOnly}}, fast, shadow)
}

func readRankingTxFiltered(ctx context.Context, tx *sql.Tx, filter rankingFilter, fast, shadow bool) (groupRankings, error) {
	since, model, passedOnly, excludeFailed := filter.from, filter.model, filter.passedOnly, filter.excludeFailed
	result := groupRankings{Groups: []groupRanking{}, Models: []string{}}
	if !since.IsZero() {
		result.From = since.Format(time.RFC3339Nano)
	}
	models := map[string]struct{}{}
	groups, err := loadGroupRankingCatalog(ctx, tx, models)
	if err != nil {
		return result, err
	}
	if len(groups) == 0 && filter.page == nil {
		return result, nil
	}
	var judgedTargets []detectionTarget
	catalog := groups
	scope, args := groupRankingHistoryScope(since, model)
	if filter.page != nil {
		scope += " AND " + codexTerminalSQL + " AND r.started_at<?"
		args = append(args, filter.to)
	}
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
		judgedTargets, err = loadFailedDetectionTargets(ctx, tx, detectionTarget{Model: model})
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
		if err := loadRankingSummaryFiltered(ctx, tx, groups, catalog, models, since, filter.to, model, judgedTargets, passedOnly, excludeFailed, shadow); err != nil {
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
		if err := rankingModels(ctx, tx, models); err != nil {
			return result, err
		}
	}
	if filter.page != nil && !passedOnly {
		extras, err := unrankedDirectory(ctx, tx, model)
		if err != nil {
			return result, err
		}
		groups = append(groups, extras...)
	}
	if filter.selection != nil {
		groups = slices.DeleteFunc(groups, func(g groupRanking) bool { return !filter.selection[g.GroupID] })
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
	// Include unpriced directory entries in the same stable ordering.
	slices.SortFunc(result.Groups, func(a, b groupRanking) int {
		return cmp.Or(cmp.Compare(a.sortRate(), b.sortRate()), cmp.Compare(a.StationID, b.StationID), cmp.Compare(a.GroupID, b.GroupID))
	})
	if filter.page != nil {
		err := result.paginate(ctx, tx, filter, scope, args)
		return result, err
	}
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

// latestFailedGroupSQL applies the group filter to the newest manually
// judged successful work across all models. Newer unjudged work does not replace
// the latest judgment.
const latestFailedGroupSQL = ` FROM (
  SELECT r.station_id,rg.group_id,d.judgment,ROW_NUMBER() OVER (PARTITION BY g.id ORDER BY ` + workTimeSQL + ` DESC,r.id DESC) AS position_in_group
  ` + workScopeSQL + `WHERE r.status='success' AND d.judgment IS NOT NULL) verdict WHERE position_in_group=1 AND judgment='fail'`

func loadLatestFailedGroupJudgments(ctx context.Context, tx *sql.Tx) (map[detectionTarget]bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT station_id,group_id`+latestFailedGroupSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	failed := make(map[detectionTarget]bool)
	for rows.Next() {
		var target detectionTarget
		if err := rows.Scan(&target.StationID, &target.GroupID); err != nil {
			return nil, err
		}
		failed[target] = true
	}
	return failed, rows.Err()
}

func loadGroupRankingCatalog(ctx context.Context, tx *sql.Tx, models map[string]struct{}) ([]groupRanking, error) {
	rows, err := tx.QueryContext(ctx, `SELECT s.id, s.name, g.id, g.name, g.model, COALESCE(m.models_json, '[]'),
		q.multiplier,DATE_FORMAT(qt.updated_at,'%Y-%m-%dT%H:%i:%s.%fZ') `+groupRankingScopeSQL+`
		LEFT JOIN relay_group_quotes q ON q.group_id = b.group_id AND b.connection_id = c.id LEFT JOIN relay_quote_times qt ON qt.group_id=q.group_id AND qt.multiplier=q.multiplier
		LEFT JOIN station_group_models m ON m.group_id = g.id AND BINARY m.base_url = BINARY s.base_url
		WHERE g.active = 1 AND COALESCE(b.unavailable,0)=0 ORDER BY s.id, g.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	groups := []groupRanking{}
	for rows.Next() {
		var group groupRanking
		var model string
		var cachedModels []byte
		if err := rows.Scan(&group.StationID, &group.StationName, &group.GroupID, &group.GroupName, &model, &cachedModels, &group.quote, &group.QuoteUpdatedAt); err != nil {
			return nil, err
		}
		group.Source = "unknown"
		if quote, ok := requestDecimal(group.quote); ok && quote.Sign() >= 0 {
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
		for _, name := range groupModels {
			models[name] = struct{}{}
		}
		groups = append(groups, group)
	}
	return groups, rows.Err()
}

func groupRankingHistoryScope(since time.Time, model string) (string, []any) {
	scope := groupRankingMembership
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
		`+groupRankingRequestBase+rankingUsageJoin+scope+`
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
	// Group only identical pricing inputs. Validate the single-request amount
	// before applying multiplicity; never price a batch as one long prompt.
	query := `WITH prices AS (
 SELECT r.group_id, BINARY fees.standard_amount AS standard_cost, d.input_tokens, d.output_tokens, d.cached_tokens,
 BINARY r.model AS model_key, BINARY COALESCE(fees.price_version,'') AS version_key,
 fees.input_price_per_million, fees.output_price_per_million, fees.long_context,
 COALESCE(fees.long_context_threshold,0) AS threshold_tokens,
 COALESCE(fees.long_context_input_multiplier,'') AS long_input, COALESCE(fees.long_context_output_multiplier,'') AS long_output,
 IF(JSON_VALID(cache.basis), BINARY JSON_OBJECT('version',JSON_EXTRACT(cache.basis,'$.version'),
 'cached_price',JSON_EXTRACT(cache.basis,'$.cached_price'),'long_cached_price',JSON_EXTRACT(cache.basis,'$.long_cached_price')),NULL) AS cache_prices ` +
		groupRankingCostsSQL + scope + ` AND r.status='success' AND fees.standard_amount IS NOT NULL AND BINARY fees.currency='USD'
 AND fees.input_price_per_million IS NOT NULL AND fees.output_price_per_million IS NOT NULL
 AND d.cached_tokens IS NOT NULL AND d.input_tokens IS NOT NULL AND d.output_tokens IS NOT NULL
 AND COALESCE(u.input_status,'valid')='valid' AND COALESCE(u.cached_status,'valid')='valid')
 SELECT group_id,standard_cost,input_tokens,output_tokens,cached_tokens,model_key,version_key,
 input_price_per_million,output_price_per_million,long_context,threshold_tokens,long_input,long_output,cache_prices,COUNT(*)
 FROM prices GROUP BY group_id,standard_cost,input_tokens,output_tokens,cached_tokens,model_key,version_key,
 input_price_per_million,output_price_per_million,long_context,threshold_tokens,long_input,long_output,cache_prices`
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()

	indexes := make(map[int64]int, len(groups))
	costs := make([]rankingPricing, len(groups))
	for index, group := range groups {
		indexes[group.GroupID] = index
	}
	for rows.Next() {
		var groupID, input, output, cached, count int64
		var standard, version string
		var basis []byte
		snap := codexRequestCostSnapshot{Currency: "USD", CachedTokens: &cached}
		if err := rows.Scan(&groupID, &standard, &input, &output, &cached, &snap.Model, &version,
			&snap.InputPricePerMillion, &snap.OutputPricePerMillion, &snap.LongContext, &snap.LongContextThreshold,
			&snap.LongContextInputMultiplier, &snap.LongContextOutputMultiplier, &basis, &count); err != nil {
			return err
		}
		index, exists := indexes[groupID]
		if !exists || groups[index].DeclaredMultiplier == nil {
			continue
		}
		rate := prices[[2]string{priceModel(snap.Model), version}]
		costs[index].recordN(snap, &input, &output, &standard, basis, rate, count)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for index := range groups {
		costs[index].apply(&groups[index])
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
	p.recordN(snap, input, output, standard, raw, rate, 1)
}

func (p *rankingPricing) recordN(snap codexRequestCostSnapshot, input, output *int64, standard *string, raw []byte, rate priceRate, count int64) {
	base, ok := requestDecimal(standard)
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
		v.Mul(v, big.NewRat(tokens, 1))
		if count > 1 {
			v.Mul(v, big.NewRat(count, 1))
		}
		sum.Add(sum, v)
	}
	add(&p.FullInput, b.InputPrice, *input)
	add(&p.CachedInput, b.CachePrice, *input)
	add(&p.Output, b.OutputPrice, *output)
	p.Count += count
	p.Input += *input * count
	p.Hits += *snap.CachedTokens * count
}

func (p *rankingPricing) apply(g *groupRanking) {
	if g.DeclaredMultiplier == nil || p.Count == 0 {
		return
	}
	quote, ok := requestDecimal(g.quote)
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
