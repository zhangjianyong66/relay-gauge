package modelcheck

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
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
	Code     string  `json:"code"`
	Requests int64   `json:"requests"`
	Ratio    float64 `json:"ratio"`
}

type codexPeriodTrendBucket struct {
	From     time.Time `json:"from"`
	To       time.Time `json:"to"`
	Requests int64     `json:"requests"`
}

type codexPeriodResult struct {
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
	result.Estimates = []codexPeriodEstimate{}
	result.Reasons = []codexPeriodReason{}
	result.Trend = []codexPeriodTrendBucket{}
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return codexPeriodResult{}, err
	}
	defer tx.Rollback()
	if period == "all" {
		query := "SELECT MIN(r.started_at), MAX(r.started_at) FROM codex_relay_requests r" + codexRequestDetailsJoin
		args := []any{}
		if node != "" {
			query += " WHERE " + codexNodeScopeSQL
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
	}
	query := `SELECT COUNT(*),
		COALESCE(SUM((` + codexRequestStatus + `) = 'success'),0), COALESCE(SUM((` + codexRequestStatus + `) = 'error'),0),
		COALESCE(SUM((` + codexRequestStatus + `) = 'disconnected'),0), COALESCE(SUM((` + codexRequestStatus + `) = 'interrupted'),0),
		COALESCE(SUM((` + codexRequestStatus + `) = 'running'),0),
		COALESCE(SUM(CASE WHEN d.input_tokens >= 0 THEN d.input_tokens ELSE 0 END), 0),
		COUNT(CASE WHEN d.input_tokens >= 0 THEN 1 END),
		COALESCE(SUM(CASE WHEN d.output_tokens >= 0 THEN d.output_tokens ELSE 0 END), 0),
		COUNT(CASE WHEN d.output_tokens >= 0 THEN 1 END),
		COALESCE(SUM(CASE WHEN d.total_tokens >= 0 THEN d.total_tokens ELSE 0 END), 0),
		COUNT(CASE WHEN d.total_tokens >= 0 THEN 1 END)
		FROM codex_relay_requests r` + codexRequestDetailsJoin + codexInterruptionJoin
	args := []any{}
	conditions := []string{}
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
	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}
	var inputSum, outputSum, totalSum json.Number
	if err := tx.QueryRowContext(ctx, query, args...).Scan(&result.Requests.Total, &result.Requests.Success, &result.Requests.Error,
		&result.Requests.Disconnected, &result.Requests.Interrupted, &result.Requests.Running, &inputSum, &result.Input.KnownCount,
		&outputSum, &result.Output.KnownCount, &totalSum, &result.Total.KnownCount); err != nil {
		return codexPeriodResult{}, err
	}
	if result.Input.KnownCount > 0 {
		value := string(inputSum)
		result.Input.KnownSum = &value
	}
	if result.Output.KnownCount > 0 {
		value := string(outputSum)
		result.Output.KnownSum = &value
	}
	if result.Total.KnownCount > 0 {
		value := string(totalSum)
		result.Total.KnownSum = &value
	}
	result.Input.Missing = result.Requests.Total - result.Input.KnownCount
	result.Output.Missing = result.Requests.Total - result.Output.KnownCount
	result.Total.Missing = result.Requests.Total - result.Total.KnownCount
	if err := readCodexPeriodEstimates(ctx, tx, &result, node); err != nil {
		return codexPeriodResult{}, err
	}
	if err := readCodexPeriodTrend(ctx, tx, &result, node, granularity); err != nil {
		return codexPeriodResult{}, err
	}
	return result, tx.Commit()
}

func codexPeriodWhere(result codexPeriodResult, node string) (string, []any) {
	conditions := []string{}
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
	if len(conditions) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(conditions, " AND "), args
}

func readCodexPeriodEstimates(ctx context.Context, tx *sql.Tx, result *codexPeriodResult, node string) error {
	where, args := codexPeriodWhere(*result, node)
	filter := where
	if filter == "" {
		filter = " WHERE f.estimate_amount IS NOT NULL"
	} else {
		filter += " AND f.estimate_amount IS NOT NULL"
	}
	query := `SELECT COALESCE(f.currency,''), f.estimate_amount FROM codex_relay_requests r` + codexRequestDetailsJoin + `
		LEFT JOIN codex_relay_request_costs f ON f.request_id=r.id
		LEFT JOIN codex_relay_request_usage request_usage ON request_usage.request_id=r.id` + filter
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	totals := map[string]*big.Rat{}
	counts := map[string]int64{}
	for rows.Next() {
		var currency string
		var raw sql.NullString
		if err := rows.Scan(&currency, &raw); err != nil {
			return err
		}
		if !raw.Valid {
			result.Unestimated++
			continue
		}
		amount, ok := new(big.Rat).SetString(raw.String)
		if !ok {
			result.Unestimated++
			continue
		}
		if totals[currency] == nil {
			totals[currency] = new(big.Rat)
		}
		totals[currency].Add(totals[currency], amount)
		counts[currency]++
		result.Estimated++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	result.Unestimated = result.Requests.Total - result.Estimated
	currencies := make([]string, 0, len(totals))
	for currency := range totals {
		currencies = append(currencies, currency)
	}
	sort.Strings(currencies)
	for _, currency := range currencies {
		result.Estimates = append(result.Estimates, codexPeriodEstimate{Currency: currency, Amount: formatRequestCost(totals[currency]), Requests: counts[currency]})
	}
	conditions := []struct{ code, predicate string }{
		{"usage_missing", "(d.input_tokens IS NULL OR d.output_tokens IS NULL OR d.input_tokens < 0 OR d.output_tokens < 0)"},
		{"official_price_missing", "(f.price_version IS NULL OR COALESCE(f.currency,'') = '' OR f.input_price_per_million IS NULL OR f.output_price_per_million IS NULL)"},
		{"group_quote_missing", "f.group_multiplier IS NULL"},
		{"cache_usage_invalid", "(COALESCE(request_usage.input_status, CASE WHEN d.input_tokens IS NULL THEN 'missing' WHEN d.input_tokens < 0 THEN 'invalid' ELSE 'valid' END) = 'invalid' OR COALESCE(request_usage.cached_status, CASE WHEN d.cached_tokens IS NULL THEN 'missing' WHEN d.cached_tokens < 0 THEN 'invalid' ELSE 'valid' END) = 'invalid' OR (d.cached_tokens > d.input_tokens AND d.input_tokens IS NOT NULL))"},
	}
	for _, item := range conditions {
		filter := where
		if filter == "" {
			filter = " WHERE " + item.predicate
		} else {
			filter += " AND " + item.predicate
		}
		var count int64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM codex_relay_requests r`+codexRequestDetailsJoin+` LEFT JOIN codex_relay_request_costs f ON f.request_id=r.id LEFT JOIN codex_relay_request_usage request_usage ON request_usage.request_id=r.id`+filter, args...).Scan(&count); err != nil {
			return err
		}
		ratio := 0.0
		if result.Requests.Total > 0 {
			ratio = float64(count) / float64(result.Requests.Total)
		}
		result.Reasons = append(result.Reasons, codexPeriodReason{Code: item.code, Requests: count, Ratio: ratio})
	}
	return nil
}

func readCodexPeriodTrend(ctx context.Context, tx *sql.Tx, result *codexPeriodResult, node, requested string) error {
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
	where, args := codexPeriodWhere(*result, node)
	localExpr := "DATE_ADD(r.started_at, INTERVAL 8 HOUR)"
	var bucketExpr string
	switch unit {
	case "minute":
		bucketExpr = "DATE_FORMAT(" + localExpr + " - INTERVAL (MINUTE(" + localExpr + ") MOD " + strconv.Itoa(step) + ") MINUTE, '%Y-%m-%d %H:%i')"
	case "hour":
		bucketExpr = "DATE_FORMAT(" + localExpr + ", '%Y-%m-%d %H:00')"
	case "day":
		bucketExpr = "DATE_FORMAT(" + localExpr + ", '%Y-%m-%d')"
	case "week":
		bucketExpr = "DATE_FORMAT(" + localExpr + ", '%x-%v')"
	default:
		monthIndex := "((YEAR(" + localExpr + ") - 1970) * 12 + MONTH(" + localExpr + ") - 1)"
		bucketExpr = "FLOOR(" + monthIndex + " / " + strconv.Itoa(step) + ")"
	}
	query := `SELECT ` + bucketExpr + `, COUNT(*) FROM codex_relay_requests r` + codexRequestDetailsJoin + where + ` GROUP BY 1`
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	indexes := make(map[string]int, len(buckets))
	for index, bucket := range buckets {
		local := periodBucketFloor(bucket.From.In(location), unit, step, location)
		key := ""
		switch unit {
		case "minute":
			key = local.Format("2006-01-02 15:04")
		case "hour":
			key = local.Format("2006-01-02 15:00")
		case "day":
			key = local.Format("2006-01-02")
		case "week":
			key = ""
		default:
			monthIndex := (local.Year()-1970)*12 + int(local.Month()) - 1
			key = strconv.Itoa(monthIndex / step)
		}
		if unit == "week" {
			year, week := local.ISOWeek()
			key = fmt.Sprintf("%04d-%02d", year, week)
		}
		indexes[key] = index
	}
	for rows.Next() {
		var key string
		var count int64
		if err := rows.Scan(&key, &count); err != nil {
			return err
		}
		if index, ok := indexes[key]; ok {
			buckets[index].Requests = count
		}
	}
	result.Trend = buckets
	return rows.Err()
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

func (s *store) codexPeriodRequestsPage(ctx context.Context, node, period, from, to, reason string, page, pageSize, offset int, now time.Time) (codexRequestListResult, error) {
	var bounds codexPeriodResult
	var err error
	if period == "bucket" {
		start, startErr := time.Parse(time.RFC3339Nano, from)
		end, endErr := time.Parse(time.RFC3339Nano, to)
		if startErr != nil || endErr != nil || !end.After(start) {
			return codexRequestListResult{}, errors.New("请求明细时间桶无效。")
		}
		bounds = codexPeriodResult{From: &start, To: &end}
	} else {
		bounds, err = codexPeriodBounds(period, now, from, to)
		if err != nil {
			return codexRequestListResult{}, err
		}
	}
	where, args := codexPeriodWhere(bounds, node)
	predicates := map[string]string{
		"usage_missing":          "(d.input_tokens IS NULL OR d.output_tokens IS NULL OR d.input_tokens < 0 OR d.output_tokens < 0)",
		"official_price_missing": "(f.price_version IS NULL OR COALESCE(f.currency,'') = '' OR f.input_price_per_million IS NULL OR f.output_price_per_million IS NULL)",
		"group_quote_missing":    "f.group_multiplier IS NULL",
		"cache_usage_invalid":    "(COALESCE(request_usage.input_status, CASE WHEN d.input_tokens IS NULL THEN 'missing' WHEN d.input_tokens < 0 THEN 'invalid' ELSE 'valid' END) = 'invalid' OR COALESCE(request_usage.cached_status, CASE WHEN d.cached_tokens IS NULL THEN 'missing' WHEN d.cached_tokens < 0 THEN 'invalid' ELSE 'valid' END) = 'invalid' OR (d.cached_tokens > d.input_tokens AND d.input_tokens IS NOT NULL))",
	}
	if reason != "" {
		predicate, ok := predicates[reason]
		if !ok {
			return codexRequestListResult{}, errors.New("费用缺项原因无效。")
		}
		if where == "" {
			where = " WHERE " + predicate
		} else {
			where += " AND " + predicate
		}
	}
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return codexRequestListResult{}, err
	}
	defer tx.Rollback()
	countQuery := `SELECT COUNT(*) FROM codex_relay_requests r` + codexRequestDetailsJoin + ` LEFT JOIN codex_relay_request_costs f ON f.request_id=r.id LEFT JOIN codex_relay_request_usage request_usage ON request_usage.request_id=r.id` + where
	result := codexRequestListResult{Requests: []codexRelayRequestView{}, Page: page, PageSize: pageSize}
	if err := tx.QueryRowContext(ctx, countQuery, args...).Scan(&result.Total); err != nil {
		return codexRequestListResult{}, err
	}
	items, err := queryCodexRequests(ctx, tx, where+codexRequestOrder+` LIMIT ? OFFSET ?`, append(args, pageSize, offset)...)
	if err != nil {
		return codexRequestListResult{}, err
	}
	result.Requests = items
	return result, tx.Commit()
}
