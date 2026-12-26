package relaygauge

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"
)

type codexTokenSummary struct {
	KnownSum   *string `json:"known_sum"`
	KnownCount int64   `json:"known_count"`
	Missing    int64   `json:"missing_count"`
}

type codexRequestSummary struct {
	Total        int64 `json:"total"`
	Success      int64 `json:"success"`
	Error        int64 `json:"error"`
	Disconnected int64 `json:"disconnected"`
	Interrupted  int64 `json:"interrupted"`
	Running      int64 `json:"running"`
}

type codexPeriodEstimate struct {
	Currency string `json:"currency"`
	Amount   string `json:"amount"`
	Requests int64  `json:"requests"`
}

type codexPeriodReason struct {
	Snapshot string  `json:"snapshot"`
	Code     string  `json:"code"`
	Requests int64   `json:"requests"`
	Ratio    float64 `json:"ratio"`
}

type codexPeriodTrendBucket struct {
	Snapshot string    `json:"snapshot"`
	From     time.Time `json:"from"`
	To       time.Time `json:"to"`
	Requests int64     `json:"requests"`
}

type codexPeriodResult struct {
	AsOf        time.Time                `json:"as_of"`
	Period      string                   `json:"period"`
	From        *time.Time               `json:"from"`
	To          *time.Time               `json:"to"`
	Requests    codexRequestSummary      `json:"requests"`
	Input       codexTokenSummary        `json:"input_tokens"`
	Output      codexTokenSummary        `json:"output_tokens"`
	Total       codexTokenSummary        `json:"total_tokens"`
	Estimates   []codexPeriodEstimate    `json:"estimates"`
	Estimated   int64                    `json:"estimated_requests"`
	Unestimated int64                    `json:"unestimated_requests"`
	Reasons     []codexPeriodReason      `json:"estimate_reasons"`
	Granularity string                   `json:"granularity"`
	Trend       []codexPeriodTrendBucket `json:"trend"`
}

func codexPeriodBounds(period string, now time.Time, fromValue, toValue string) (codexPeriodResult, error) {
	result := codexPeriodResult{Period: period}
	now = now.UTC().Truncate(time.Microsecond)
	result.AsOf = now
	location, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return result, err
	}
	switch period {
	case "today":
		localNow := now.In(location)
		start := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, location).UTC()
		result.From, result.To = &start, &now
	case "24h":
		start, end := now.Add(-24*time.Hour), now
		result.From, result.To = &start, &end
	case "7d":
		start, end := now.Add(-7*24*time.Hour), now
		result.From, result.To = &start, &end
	case "all":
		return result, nil
	case "custom":
		from, fromErr := time.Parse(time.RFC3339Nano, fromValue)
		to, toErr := time.Parse(time.RFC3339Nano, toValue)
		if fromErr != nil || toErr != nil || from.Second() != 0 || from.Nanosecond() != 0 ||
			to.Second() != 0 || to.Nanosecond() != 0 || !to.After(from) {
			return result, errors.New("自定义时间必须是有效的分钟范围，结束时间晚于开始时间。")
		}
		from, to = from.UTC(), to.UTC()
		result.From, result.To = &from, &to
	default:
		return result, errors.New("无效的统计时间范围。")
	}
	return result, nil
}

func (s *store) codexPeriod(ctx context.Context, node, period, granularity, from, to string, now time.Time) (codexPeriodResult, error) {
	result, err := codexPeriodBounds(period, now, from, to)
	if err != nil {
		return codexPeriodResult{}, err
	}
	return pooledRead(ctx, s, bulkRead, func(ctx context.Context, conn *sql.Conn) (codexPeriodResult, error) {
		return queryCodexPeriod(ctx, conn, result, node, period, granularity)
	})
}

func queryCodexPeriod(ctx context.Context, conn *sql.Conn, result codexPeriodResult, node, period, granularity string) (codexPeriodResult, error) {
	result.Estimates = []codexPeriodEstimate{}
	result.Reasons = []codexPeriodReason{}
	result.Trend = []codexPeriodTrendBucket{}
	for _, reason := range periodReasons {
		result.Reasons = append(result.Reasons, codexPeriodReason{Code: reason.code})
	}
	if period != "all" {
		err := readCodexPeriod(ctx, conn, &result, node, granularity)
		return result, err
	}
	// Only the unbounded range needs a separate bounds read in the same snapshot.
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return codexPeriodResult{}, err
	}
	defer tx.Rollback()
	// Equality on the leading (status, started_at) key lets MySQL seek
	// both endpoints. A single IN predicate scans the entire terminal index.
	query := `SELECT MIN(lo),MAX(hi) FROM (
 SELECT MIN(started_at) lo, MAX(started_at) hi FROM codex_relay_requests WHERE status='success'
 UNION ALL SELECT MIN(started_at),MAX(started_at) FROM codex_relay_requests WHERE status='error'
 UNION ALL SELECT MIN(started_at),MAX(started_at) FROM codex_relay_requests WHERE status='disconnected') bounds`
	args := []any{}
	if node != "" {
		query = "SELECT MIN(r.started_at), MAX(r.started_at) FROM codex_relay_requests r WHERE " + codexTerminalSQL + " AND " + codexNodeScopeSQL
		args = append(args, node)
	}
	var first, last sql.NullTime
	if err := tx.QueryRowContext(ctx, query, args...).Scan(&first, &last); err != nil {
		return codexPeriodResult{}, err
	}
	if first.Valid && last.Valid {
		from, to := first.Time.UTC(), last.Time.UTC().Add(time.Microsecond)
		result.From, result.To = &from, &to
	}
	if err := readCodexPeriod(ctx, tx, &result, node, granularity); err != nil {
		return codexPeriodResult{}, err
	}
	return result, tx.Commit()
}

func codexPeriodWhere(result codexPeriodResult, node string) (string, []any) {
	conditions := []string{codexTerminalSQL}
	args := []any{}
	if result.From != nil {
		conditions = append(conditions, "r.started_at >= ?")
		args = append(args, *result.From)
	}
	if result.To != nil {
		conditions = append(conditions, "r.started_at < ?")
		args = append(args, *result.To)
	}
	if node != "" {
		conditions = append(conditions, codexNodeScopeSQL)
		args = append(args, node)
	}
	return " WHERE " + strings.Join(conditions, " AND "), args
}

var periodReasons = []struct{ code, predicate string }{
	{"usage_missing", "(d.input_tokens IS NULL OR d.output_tokens IS NULL OR d.input_tokens < 0 OR d.output_tokens < 0)"},
	{"official_price_missing", "(fees.price_version IS NULL OR COALESCE(fees.currency,'') = '' OR fees.input_price_per_million IS NULL OR fees.output_price_per_million IS NULL)"},
	{"group_quote_missing", "fees.group_multiplier IS NULL"},
	{"cache_usage_invalid", "(COALESCE(request_usage.input_status, CASE WHEN d.input_tokens IS NULL THEN 'missing' WHEN d.input_tokens < 0 THEN 'invalid' ELSE 'valid' END) = 'invalid' OR COALESCE(request_usage.cached_status, CASE WHEN d.cached_tokens IS NULL THEN 'missing' WHEN d.cached_tokens < 0 THEN 'invalid' ELSE 'valid' END) = 'invalid' OR (d.cached_tokens > d.input_tokens AND d.input_tokens IS NOT NULL))"},
}

func readCodexPeriod(ctx context.Context, db codexRequestQueryer, result *codexPeriodResult, node, requested string) error {
	if result.From == nil || result.To == nil {
		return nil
	}
	location, _ := time.LoadLocation("Asia/Shanghai")
	from, to := result.From.In(location), result.To.In(location)
	span := to.Sub(from)
	unit, step := "minute", 15
	if requested != "" && requested != "auto" {
		parts := map[string][2]string{
			"1m": {"minute", "1"}, "5m": {"minute", "5"}, "15m": {"minute", "15"},
			"1h": {"hour", "1"}, "1d": {"day", "1"}, "1w": {"week", "1"}, "1mo": {"month", "1"},
		}
		choice, ok := parts[requested]
		if !ok {
			return errors.New("趋势粒度无效。")
		}
		unit = choice[0]
		step, _ = strconv.Atoi(choice[1])
	} else {
		switch result.Period {
		case "today", "24h":
			unit, step = "minute", 15
		case "7d":
			unit, step = "hour", 1
		default:
			if span <= 2*time.Hour {
				unit, step = "minute", 1
			} else if span <= 24*time.Hour {
				unit, step = "minute", 15
			} else if span <= 14*24*time.Hour {
				unit, step = "hour", 1
			} else if span <= 180*24*time.Hour {
				unit, step = "day", 1
			} else if span <= 5*365*24*time.Hour {
				unit, step = "week", 1
			} else {
				unit, step = "month", 1
			}
		}
	}
	if requested == "" || requested == "auto" {
		// Preset windows have a fixed default granularity. In particular, the
		// rolling seven-day window can span 169 partial hourly buckets because
		// its endpoints follow the current minute; keep the specified 1-hour
		// display instead of silently changing it to daily buckets.
		fixedPreset := result.Period == "today" || result.Period == "24h" || result.Period == "7d"
		for !fixedPreset && periodBucketCount(from, to, unit, step) > 168 {
			if unit == "minute" {
				unit, step = "hour", 1
			} else if unit == "hour" {
				unit, step = "day", 1
			} else if unit == "day" {
				unit, step = "week", 1
			} else if unit == "week" {
				unit, step = "month", 1
			} else {
				step++
				if step > 120 {
					return errors.New("所选范围无法生成可读趋势粒度。")
				}
			}
		}
	} else if periodBucketCount(from, to, unit, step) > 5000 {
		return errors.New("当前范围过长，请选择更大的趋势粒度。")
	}
	result.Granularity = unit
	if step != 1 {
		result.Granularity = strconv.Itoa(step) + unit
	}
	first := periodBucketFloor(from, unit, step, location)
	buckets := []codexPeriodTrendBucket{}
	for cursor := first; cursor.Before(to); cursor = periodBucketNext(cursor, unit, step) {
		bucketEnd := periodBucketNext(cursor, unit, step)
		start, end := cursor, bucketEnd
		if start.Before(from) {
			start = from
		}
		if end.After(to) {
			end = to
		}
		buckets = append(buckets, codexPeriodTrendBucket{From: start.UTC(), To: end.UTC()})
	}
	if len(buckets) == 0 {
		result.Trend = buckets
		return nil
	}
	result.Trend = buckets
	// Fixed UTC+8 calendar boundaries, including partial first/last buckets.
	bucket := "TIMESTAMPDIFF(SECOND, ?, r.started_at) DIV ?"
	width := int(periodBucketDuration(unit, step) / time.Second)
	if unit == "month" {
		bucket = "TIMESTAMPDIFF(MONTH, ?, DATE_ADD(r.started_at, INTERVAL 8 HOUR)) DIV ?"
		first = first.UTC().Add(8 * time.Hour)
		width = step
	}
	where, args := codexPeriodWhere(*result, node)
	args = append([]any{first.UTC(), width}, args...)
	return aggregateCodexPeriod(ctx, db, result, node, bucket, where, args)
}

const periodJoins = ` FROM codex_relay_requests r` + codexRequestDetailsJoin + codexInterruptionJoin + historyCostsSQL +
	` LEFT JOIN codex_relay_request_usage request_usage ON request_usage.request_id=r.id`

// Like channelRowSQL, but also bind the inputs to token totals and coverage
// predicates. One digest per group covers all overlapping reasons, including
// their common denominator, without four additional conditional checksums.
const periodRowSQL = `UNHEX(SHA2(JSON_ARRAY(r.id,r.started_at,` + codexRequestStatus + `,
    fees.currency,` + historyAmountSQL + `,fees.estimate_reason,fees.price_version,ce.calculated_at,
    fees.input_price_per_million,fees.output_price_per_million,fees.group_multiplier,
    d.input_tokens,d.output_tokens,d.total_tokens,d.cached_tokens,request_usage.input_status,request_usage.cached_status),256))`

// XOR composes across currency and exceptional-amount groups without fetching
// IDs or issuing another query. The drill checks the entire set before LIMIT.
type periodDigest [sha256.Size]byte

func (d *periodDigest) Scan(src any) error {
	stamp, ok := src.([]byte)
	if !ok || len(stamp) != sha256.Size {
		return errors.New("时段快照无效。")
	}
	*d = periodDigest(stamp)
	return nil
}

func (d *periodDigest) merge(part periodDigest) {
	for i, b := range part {
		d[i] ^= b
	}
}

func (d periodDigest) snapshot(node string, from, to time.Time, reason string, total int64) string {
	return historySnapshot(to, "period", node, from.UTC(), to.UTC(), reason, total, d[:])
}

// Reduce one statement snapshot by bucket and currency. Amounts are persisted
// as text with up to 30 fractional digits. Reserve 20 integer digits for SUM's
// growth; keep exceptional values separate rather than rounding or saturating.
func aggregateCodexPeriod(ctx context.Context, db codexRequestQueryer, result *codexPeriodResult, node, bucket, where string, args []any) error {
	var flags, counts string
	for _, reason := range periodReasons {
		flags += ", (" + reason.predicate + ") AS " + reason.code
		counts += ", COUNT(IF(" + reason.code + ",1,NULL))"
	}
	query := `WITH facts AS (
        SELECT ` + bucket + ` AS slot, ` + codexRequestStatus + ` AS state,
          d.input_tokens, d.output_tokens, d.total_tokens, CAST(COALESCE(fees.currency,'') AS BINARY) AS currency,
          ` + historyAmountSQL + ` AS amount, ` + periodRowSQL + ` AS stamp` + flags + periodJoins + where + `
    ), priced AS (
        SELECT facts.*, IF(amount REGEXP '^[0-9]{1,15}([.][0-9]{1,30})?$',NULL,CAST(amount AS BINARY)) AS exceptional
        FROM facts
    ) SELECT slot,currency,exceptional,BIT_XOR(stamp),COUNT(amount),
        SUM(IF(exceptional IS NULL,CAST(amount AS DECIMAL(65,30)),NULL)),
        COUNT(*),SUM(state='success'),SUM(state='error'),SUM(state='disconnected'),SUM(state='interrupted'),
        SUM(IF(input_tokens>=0,input_tokens,0)),COUNT(IF(input_tokens>=0,1,NULL)),
        SUM(IF(output_tokens>=0,output_tokens,0)),COUNT(IF(output_tokens>=0,1,NULL)),
        SUM(IF(total_tokens>=0,total_tokens,0)),COUNT(IF(total_tokens>=0,1,NULL))` + counts + `
        FROM priced GROUP BY slot,currency,exceptional`
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	tokens := []*codexTokenSummary{&result.Input, &result.Output, &result.Total}
	sums := make([]big.Int, len(tokens))
	amounts := map[string]*big.Rat{}
	samples := map[string]int64{}
	buckets := make([]periodDigest, len(result.Trend))
	var coverage periodDigest
	for rows.Next() {
		var index int
		var currency string
		var exceptional, amount sql.NullString
		var estimated int64
		var n codexRequestSummary
		var stamp periodDigest
		dest := []any{&index, &currency, &exceptional, &stamp, &estimated, &amount, &n.Total, &n.Success, &n.Error, &n.Disconnected, &n.Interrupted}
		var parts [3]string
		var known [3]int64
		for i := range tokens {
			dest = append(dest, &parts[i], &known[i])
		}
		reasons := make([]int64, len(periodReasons))
		for i := range reasons {
			dest = append(dest, &reasons[i])
		}
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		if index < 0 || index >= len(result.Trend) {
			return errors.New("请求趋势与时段范围不一致。")
		}
		buckets[index].merge(stamp)
		result.Trend[index].Requests += n.Total
		result.Requests.Total += n.Total
		result.Requests.Success += n.Success
		result.Requests.Error += n.Error
		result.Requests.Disconnected += n.Disconnected
		result.Requests.Interrupted += n.Interrupted
		for i, t := range tokens {
			part, ok := new(big.Int).SetString(parts[i], 10)
			if !ok {
				return errors.New("Token 汇总无效。")
			}
			sums[i].Add(&sums[i], part)
			t.KnownCount += known[i]
			t.Missing += n.Total - known[i]
		}
		for i, count := range reasons {
			result.Reasons[i].Requests += count
		}
		if currency == "" || estimated == 0 {
			continue
		}
		if exceptional.Valid {
			amount = exceptional
		}
		value, ok := new(big.Rat).SetString(amount.String)
		if !ok || value.Sign() < 0 {
			continue
		}
		if exceptional.Valid {
			value.Mul(value, new(big.Rat).SetInt64(estimated))
		}
		if amounts[currency] == nil {
			amounts[currency] = new(big.Rat)
		}
		amounts[currency].Add(amounts[currency], value)
		samples[currency] += estimated
		result.Estimated += estimated
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i, digest := range buckets {
		coverage.merge(digest)
		point := &result.Trend[i]
		point.Snapshot = digest.snapshot(node, point.From, point.To, "", point.Requests)
	}
	for i, t := range tokens {
		if t.KnownCount > 0 {
			value := sums[i].String()
			t.KnownSum = &value
		}
	}
	if result.Requests.Total > 0 {
		for i := range result.Reasons {
			reason := &result.Reasons[i]
			reason.Snapshot = coverage.snapshot(node, *result.From, *result.To, reason.Code, reason.Requests)
			reason.Ratio = float64(reason.Requests) / float64(result.Requests.Total)
		}
	}
	result.Unestimated = result.Requests.Total - result.Estimated
	for currency, amount := range amounts {
		result.Estimates = append(result.Estimates, codexPeriodEstimate{Currency: currency, Amount: formatRequestCost(amount), Requests: samples[currency]})
	}
	sort.Slice(result.Estimates, func(i, j int) bool { return result.Estimates[i].Currency < result.Estimates[j].Currency })
	return nil
}

func periodBucketCount(from, to time.Time, unit string, step int) int {
	if unit == "month" {
		start := periodBucketFloor(from, unit, step, from.Location())
		months := (to.Year()-start.Year())*12 + int(to.Month()-start.Month())
		return months/step + 1
	}
	return int(float64(to.Sub(periodBucketFloor(from, unit, step, from.Location())).Seconds())/float64(periodBucketDuration(unit, step).Seconds())) + 1
}

func periodBucketDuration(unit string, step int) time.Duration {
	switch unit {
	case "minute":
		return time.Duration(step) * time.Minute
	case "hour":
		return time.Duration(step) * time.Hour
	case "day":
		return time.Duration(step) * 24 * time.Hour
	case "week":
		return time.Duration(step) * 7 * 24 * time.Hour
	default:
		return 30 * 24 * time.Hour
	}
}

func periodBucketFloor(value time.Time, unit string, step int, location *time.Location) time.Time {
	value = value.In(location)
	switch unit {
	case "minute":
		return time.Date(value.Year(), value.Month(), value.Day(), value.Hour(), (value.Minute()/step)*step, 0, 0, location)
	case "hour":
		return time.Date(value.Year(), value.Month(), value.Day(), value.Hour(), 0, 0, 0, location)
	case "day":
		return time.Date(value.Year(), value.Month(), value.Day(), 0, 0, 0, 0, location)
	case "week":
		day := time.Date(value.Year(), value.Month(), value.Day(), 0, 0, 0, 0, location)
		return day.AddDate(0, 0, -((int(day.Weekday()) + 6) % 7))
	default:
		monthIndex := (value.Year()-1970)*12 + int(value.Month()) - 1
		monthIndex = (monthIndex / step) * step
		year := 1970 + monthIndex/12
		month := time.Month(monthIndex%12 + 1)
		return time.Date(year, month, 1, 0, 0, 0, 0, location)
	}
}

func periodBucketNext(value time.Time, unit string, step int) time.Time {
	switch unit {
	case "minute":
		return value.Add(time.Duration(step) * time.Minute)
	case "hour":
		return value.Add(time.Duration(step) * time.Hour)
	case "day":
		return value.AddDate(0, 0, step)
	case "week":
		return value.AddDate(0, 0, 7*step)
	default:
		return value.AddDate(0, step, 0)
	}
}

func (s *store) codexPeriodRequestsPage(ctx context.Context, node, period, from, to, reason, snapshot string, page, pageSize, offset int, now time.Time) (codexRequestListResult, error) {
	return pooledRead(ctx, s, bulkRead, func(ctx context.Context, conn *sql.Conn) (codexRequestListResult, error) {
		return queryCodexPeriodRequestsPage(ctx, conn, node, period, from, to, reason, snapshot, page, pageSize, offset, now)
	})
}

func queryCodexPeriodRequestsPage(ctx context.Context, conn *sql.Conn, node, period, from, to, reason, snapshot string, page, pageSize, offset int, now time.Time) (codexRequestListResult, error) {
	var bounds codexPeriodResult
	var err error
	if period == "bucket" {
		start, startErr := time.Parse(time.RFC3339Nano, from)
		end, endErr := time.Parse(time.RFC3339Nano, to)
		if startErr != nil || endErr != nil || !end.After(start) {
			return codexRequestListResult{}, errors.New("请求明细时间桶无效。")
		}
		if snapshot != "" {
			boundary, err := historyBoundary(snapshot)
			if err != nil {
				return codexRequestListResult{}, err
			}
			if !boundary.Equal(end) {
				return codexRequestListResult{}, errHistoryChanged
			}
		}
		bounds = codexPeriodResult{From: &start, To: &end}
	} else {
		bounds, err = codexPeriodBounds(period, now, from, to)
		if err != nil {
			return codexRequestListResult{}, err
		}
	}
	where, args := codexPeriodWhere(bounds, node)
	predicate := ""
	if reason != "" {
		for _, item := range periodReasons {
			if item.code == reason {
				predicate = item.predicate
				break
			}
		}
		if predicate == "" {
			return codexRequestListResult{}, errors.New("费用缺项原因无效。")
		}
	}
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return codexRequestListResult{}, err
	}
	defer tx.Rollback()
	result := codexRequestListResult{Requests: []codexRelayRequestView{}, Page: page, PageSize: pageSize}
	count := "COUNT(*)"
	if predicate != "" {
		count = "COUNT(IF(" + predicate + ",1,NULL))"
	}
	if snapshot != "" {
		// MySQL's empty BIT_XOR need not have the width of a non-empty group.
		var digest periodDigest
		query := `SELECT ` + count + `,IF(COUNT(*)=0,UNHEX(REPEAT('00',32)),BIT_XOR(` + periodRowSQL + `))` + periodJoins + where
		if err := tx.QueryRowContext(ctx, query, args...).Scan(&result.Total, &digest); err != nil {
			return codexRequestListResult{}, err
		}
		if bounds.From == nil || bounds.To == nil || snapshot != digest.snapshot(node, *bounds.From, *bounds.To, reason, result.Total) {
			return codexRequestListResult{}, errHistoryChanged
		}
	} else if err := tx.QueryRowContext(ctx, `SELECT `+count+periodJoins+where, args...).Scan(&result.Total); err != nil {
		return codexRequestListResult{}, err
	}
	if predicate != "" {
		where += " AND " + predicate
	}
	items, err := queryCodexRequests(ctx, tx, where+codexRequestOrder+` LIMIT ? OFFSET ?`, append(args, pageSize, offset)...)
	if err != nil {
		return codexRequestListResult{}, err
	}
	result.Requests = items
	return result, tx.Commit()
}
