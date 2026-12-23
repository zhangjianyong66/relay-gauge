package modelcheck

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"modelcheck/internal/validation"
)

const codexCacheUsageJoin = ` LEFT JOIN codex_relay_request_usage u ON u.request_id = r.id`

const (
	codexCacheInputStatus = `COALESCE(u.input_status, CASE
		WHEN d.input_tokens IS NULL THEN 'missing'
		WHEN d.input_tokens < 0 THEN 'invalid'
		ELSE 'valid' END)`
	codexCacheCachedStatus = `COALESCE(u.cached_status, CASE
		WHEN d.cached_tokens IS NULL THEN 'missing'
		WHEN d.cached_tokens < 0 THEN 'invalid'
		ELSE 'valid' END)`
	codexCacheStationID   = `COALESCE(s.station_id, d.station_id, 0)`
	codexCacheStationName = `COALESCE(NULLIF(s.station_name, ''), NULLIF(d.station_name, ''), '')`
	cacheMetricsSQL       = `COUNT(*),
		COUNT(CASE WHEN cache_sample THEN 1 END),
		CAST(COALESCE(SUM(CASE WHEN cache_sample THEN IF(cached_status = 'valid', cached_tokens, 0) ELSE 0 END), 0) AS CHAR),
		CAST(COALESCE(SUM(CASE WHEN cache_sample THEN input_tokens ELSE 0 END), 0) AS CHAR),
		COUNT(CASE WHEN input_status = 'missing' THEN 1 END),
		COUNT(CASE WHEN cached_status = 'missing' THEN 1 END),
		COUNT(CASE WHEN cache_sample AND cached_status = 'missing' THEN 1 END),
		COUNT(CASE WHEN invalid_usage THEN 1 END),
		COUNT(CASE WHEN input_status = 'valid' AND cached_status = 'valid' AND cached_tokens > input_tokens THEN 1 END)`
)

type codexCacheFilter struct {
	node      string
	minutes   int
	model     string
	stationID *int64
	groupID   *int64
	protocol  string
	asOf      time.Time
	minute    *time.Time
	page      int
	pageSize  int
}

func parseCodexCacheFilter(query url.Values, details bool) (codexCacheFilter, error) {
	filter := codexCacheFilter{minutes: 15, page: 1, pageSize: 3}
	for _, name := range []string{"scope", "minutes", "model", "station_id", "group_id", "protocol", "as_of", "minute", "page", "page_size"} {
		if len(query[name]) > 1 {
			return filter, validationError("缓存统计筛选参数重复。")
		}
	}
	if query.Get("scope") != "" && query.Get("scope") != "all" && query.Get("scope") != "current" {
		return filter, validationError("请求范围必须是 all 或 current。")
	}
	if query.Get("scope") == "current" {
		filter.node = "current"
	}
	if raw := query.Get("minutes"); raw != "" {
		minutes, err := strconv.Atoi(raw)
		if err != nil || minutes != 5 && minutes != 15 && minutes != 30 && minutes != 60 {
			return filter, validationError("缓存统计时段必须是 5、15、30 或 60 分钟。")
		}
		filter.minutes = minutes
	}
	filter.model = query.Get("model")
	if filter.model != "" {
		if err := validation.GroupText("模型", filter.model); err != nil {
			return filter, err
		}
	}
	filter.protocol = query.Get("protocol")
	if filter.protocol != "" && filter.protocol != "responses" && filter.protocol != "chat_completions" {
		return filter, validationError("请选择支持的请求协议。")
	}
	for _, field := range []struct {
		key   string
		value **int64
	}{
		{"station_id", &filter.stationID}, {"group_id", &filter.groupID},
	} {
		if raw := query.Get(field.key); raw != "" {
			id, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || id < 0 {
				return filter, validationError("站点或分组编号无效。")
			}
			*field.value = &id
		}
	}
	if raw := query.Get("as_of"); raw != "" {
		asOf, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil || asOf.Year() < 1000 || asOf.Year() > 9999 {
			return filter, validationError("请选择有效的统计截止时间。")
		}
		filter.asOf = asOf.UTC().Truncate(time.Microsecond)
	} else if details {
		return filter, validationError("缓存明细需要提供统计截止时间。")
	} else {
		filter.asOf = time.Now().UTC().Truncate(time.Microsecond)
	}
	if raw := query.Get("minute"); raw != "" {
		minute, err := time.Parse(time.RFC3339Nano, raw)
		minute = minute.UTC()
		if err != nil || !minute.Equal(minute.Truncate(time.Minute)) || minute.Year() < 1000 || minute.Add(time.Minute).Year() > 9999 {
			return filter, validationError("请选择有效的缓存统计分钟。")
		}
		filter.minute = &minute
	}
	if details {
		page, pageSize, _, err := parseListPage(query)
		if err != nil {
			return filter, err
		}
		filter.page, filter.pageSize = page, pageSize
		if query.Get("page_size") == "" {
			filter.pageSize = defaultListPageSize
		}
	} else if query.Get("page") != "" || query.Get("page_size") != "" {
		page, pageSize, _, err := parseListPage(query)
		if err != nil {
			return filter, err
		}
		if query.Get("page_size") == "" {
			pageSize = filter.pageSize
		}
		filter.page, filter.pageSize = page, pageSize
	}
	return filter, nil
}

type codexCacheMetrics struct {
	Requests          int64       `json:"requests"`
	CacheSamples      int64       `json:"cache_samples"`
	CacheRate         *float64    `json:"cache_rate"`
	CachedTokens      json.Number `json:"cached_tokens"`
	InputTokens       json.Number `json:"input_tokens"`
	InputMissing      int64       `json:"input_missing"`
	CacheMissing      int64       `json:"cache_missing"`
	CacheAssumedZero  int64       `json:"cache_assumed_zero"`
	InvalidUsage      int64       `json:"invalid_usage"`
	CacheExceedsInput int64       `json:"cache_exceeds_input"`
}

type codexCacheMinute struct {
	Minute time.Time `json:"minute"`
	codexCacheMetrics
}

type codexCacheCombination struct {
	Model       string `json:"model"`
	StationID   int64  `json:"station_id"`
	StationName string `json:"station_name"`
	GroupID     int64  `json:"group_id"`
	GroupName   string `json:"group_name"`
	codexCacheMetrics
}

type codexCacheStationOption struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

type codexCacheGroupOption struct {
	ID        int64  `json:"id"`
	StationID int64  `json:"station_id"`
	Name      string `json:"name"`
}

type codexCacheResult struct {
	AsOf         time.Time                 `json:"as_of"`
	From         time.Time                 `json:"from"`
	Summary      codexCacheMetrics         `json:"summary"`
	Trend        []codexCacheMinute        `json:"trend"`
	Combinations []codexCacheCombination   `json:"combinations"`
	Total        int64                     `json:"total"`
	Page         int                       `json:"page"`
	PageSize     int                       `json:"page_size"`
	Models       []string                  `json:"models"`
	Stations     []codexCacheStationOption `json:"stations"`
	Groups       []codexCacheGroupOption   `json:"groups"`
}

type codexCacheRequestPage struct {
	Requests []codexRelayRequestView `json:"requests"`
	Total    int64                   `json:"total"`
	Page     int                     `json:"page"`
	PageSize int                     `json:"page_size"`
}

func (h *benchmarkHandler) getCodexCache(w http.ResponseWriter, r *http.Request, details bool) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "缓存统计筛选参数无效。")
		return
	}
	filter, err := parseCodexCacheFilter(query, details)
	if err != nil {
		writeStoreResult(w, http.StatusOK, nil, err)
		return
	}
	if h.workspace == nil {
		writeError(w, http.StatusServiceUnavailable, "缓存统计暂不可用。")
		return
	}
	if filter.node == "current" {
		filter.node = h.workspace.node
	}
	if details {
		result, err := h.workspace.codexCacheRequests(r.Context(), filter)
		writeStoreResult(w, http.StatusOK, result, err)
		return
	}
	result, err := h.workspace.codexCacheStats(r.Context(), filter)
	writeStoreResult(w, http.StatusOK, result, err)
}

func (f codexCacheFilter) conditions(node string, omit string) (string, []any) {
	conditions := []string{"r.status = 'success'", "r.finished_at >= ?", "r.finished_at <= ?"}
	args := []any{f.asOf.Add(-time.Duration(f.minutes) * time.Minute), f.asOf}
	add := func(name, expression string, value any) {
		if omit != name {
			conditions = append(conditions, expression+" = ?")
			args = append(args, value)
		}
	}
	if node != "" {
		conditions = append(conditions, codexNodeScopeSQL)
		args = append(args, node)
	}
	if f.model != "" {
		add("model", "CAST(r.model AS BINARY)", []byte(f.model))
	}
	if f.protocol != "" {
		add("protocol", "COALESCE(NULLIF(d.protocol, ''), 'responses')", f.protocol)
	}
	if f.stationID != nil {
		add("station", codexCacheStationID, *f.stationID)
	}
	if f.groupID != nil {
		add("group", codexRequestGroupID, *f.groupID)
	}
	return " WHERE " + strings.Join(conditions, " AND "), args
}

func (f codexCacheFilter) sampleConditions() (string, []any) {
	conditions := []string{"status = 'success'", "finished_at >= ?", "finished_at <= ?"}
	args := []any{f.asOf.Add(-time.Duration(f.minutes) * time.Minute), f.asOf}
	if f.node != "" {
		conditions = append(conditions, "node = ?")
		args = append(args, f.node)
	}
	if f.model != "" {
		conditions = append(conditions, "CAST(model AS BINARY) = CAST(? AS BINARY)")
		args = append(args, []byte(f.model))
	}
	if f.protocol != "" {
		conditions = append(conditions, "protocol = ?")
		args = append(args, f.protocol)
	}
	if f.stationID != nil {
		conditions = append(conditions, "station_id = ?")
		args = append(args, *f.stationID)
	}
	if f.groupID != nil {
		conditions = append(conditions, "group_id = ?")
		args = append(args, *f.groupID)
	}
	return " WHERE " + strings.Join(conditions, " AND "), args
}

func (s *store) codexCacheStats(ctx context.Context, filter codexCacheFilter) (codexCacheResult, error) {
	result := codexCacheResult{
		AsOf: filter.asOf, From: filter.asOf.Add(-time.Duration(filter.minutes) * time.Minute),
		Trend: []codexCacheMinute{}, Combinations: []codexCacheCombination{}, Models: []string{},
		Stations: []codexCacheStationOption{}, Groups: []codexCacheGroupOption{}, Page: filter.page, PageSize: filter.pageSize,
	}
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	where, args := filter.sampleConditions()
	base := `WITH base AS (
		SELECT r.id, CAST(r.model AS BINARY) AS model, r.group_name, r.finished_at, r.status, d.node, ` + codexCacheStationID + ` AS station_id,
			` + codexCacheStationName + ` AS station_name, ` + codexRequestGroupID + ` AS group_id,
			COALESCE(NULLIF(d.protocol, ''), 'responses') AS protocol, d.input_tokens, d.cached_tokens,
			` + codexCacheInputStatus + ` AS input_status, ` + codexCacheCachedStatus + ` AS cached_status
		` + codexRequestJoins + codexCacheUsageJoin + `
	), samples AS (
		SELECT base.*, (input_status = 'valid' AND input_tokens > 0 AND cached_status IN ('valid', 'missing')) AS cache_sample,
			(input_status = 'invalid' OR cached_status = 'invalid') AS invalid_usage
		FROM base
	)`
	joins := base + ` SELECT `
	if err := scanCodexCacheMetrics(tx.QueryRowContext(ctx, joins+cacheMetricsSQL+` FROM samples`+where, args...), &result.Summary); err != nil {
		return result, err
	}
	// A missing cached_tokens field is a zero-hit sample when input_tokens is usable.
	result.Summary.CacheRate = cacheRate(result.Summary.CachedTokens, result.Summary.InputTokens)
	startMinute := result.From.Truncate(time.Minute)
	endMinute := result.AsOf.Truncate(time.Minute)
	for minute := startMinute; !minute.After(endMinute); minute = minute.Add(time.Minute) {
		result.Trend = append(result.Trend, codexCacheMinute{Minute: minute, codexCacheMetrics: codexCacheMetrics{CachedTokens: "0", InputTokens: "0"}})
	}
	rows, err := tx.QueryContext(ctx, joins+`DATE_FORMAT(finished_at, '%Y-%m-%d %H:%i:00') AS minute, `+
		cacheMetricsSQL+` FROM samples`+where+` GROUP BY minute ORDER BY minute`, args...)
	if err != nil {
		return result, err
	}
	for rows.Next() {
		var minuteValue string
		var metrics codexCacheMetrics
		if err := scanCodexCacheMetrics(rows, &metrics, &minuteValue); err != nil {
			rows.Close()
			return result, err
		}
		minute, err := time.ParseInLocation("2006-01-02 15:04:00", minuteValue, time.UTC)
		if err != nil {
			rows.Close()
			return result, err
		}
		metrics.CacheRate = cacheRate(metrics.CachedTokens, metrics.InputTokens)
		index := int(minute.Sub(startMinute) / time.Minute)
		if index >= 0 && index < len(result.Trend) {
			result.Trend[index].codexCacheMetrics = metrics
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return result, err
	}
	if err := rows.Close(); err != nil {
		return result, err
	}
	groupQuery := joins + `model, station_id, MAX(station_name), group_id, MAX(group_name), ` + cacheMetricsSQL +
		` FROM samples` + where + ` GROUP BY model, station_id, group_id ORDER BY COUNT(*) DESC, model, MAX(station_name), MAX(group_name), station_id, group_id`
	countQuery := base + ` SELECT COUNT(*) FROM (SELECT model, station_id, group_id FROM samples` + where +
		` GROUP BY model, station_id, group_id) combinations`
	if err := tx.QueryRowContext(ctx, countQuery, args...).Scan(&result.Total); err != nil {
		return result, err
	}
	if result.Total > 0 {
		pages := (result.Total + int64(filter.pageSize) - 1) / int64(filter.pageSize)
		if int64(result.Page) > pages {
			result.Page = int(pages)
		}
		result.Combinations = make([]codexCacheCombination, 0, filter.pageSize)
		query := groupQuery + ` LIMIT ? OFFSET ?`
		groupRows, err := tx.QueryContext(ctx, query, append(append([]any(nil), args...), filter.pageSize, (result.Page-1)*filter.pageSize)...)
		if err != nil {
			return result, err
		}
		for groupRows.Next() {
			var item codexCacheCombination
			if err := scanCodexCacheMetrics(groupRows, &item.codexCacheMetrics, &item.Model, &item.StationID, &item.StationName, &item.GroupID, &item.GroupName); err != nil {
				groupRows.Close()
				return result, err
			}
			item.CacheRate = cacheRate(item.CachedTokens, item.InputTokens)
			result.Combinations = append(result.Combinations, item)
		}
		if err := groupRows.Err(); err != nil {
			groupRows.Close()
			return result, err
		}
		if err := groupRows.Close(); err != nil {
			return result, err
		}
	}
	if result.Total == 0 {
		result.Page = 1
	}
	if err := cacheDimensionOptions(ctx, tx, filter, &result); err != nil {
		return result, err
	}
	return result, tx.Commit()
}

func cacheRate(cached, input json.Number) *float64 {
	in, err := strconv.ParseFloat(string(input), 64)
	if err != nil || in <= 0 {
		return nil
	}
	hits, err := strconv.ParseFloat(string(cached), 64)
	if err != nil {
		return nil
	}
	rate := hits / in
	return &rate
}

type cacheMetricScanner interface {
	Scan(...any) error
}

func scanCodexCacheMetrics(row cacheMetricScanner, metrics *codexCacheMetrics, prefix ...any) error {
	destinations := append(prefix, &metrics.Requests, &metrics.CacheSamples, &metrics.CachedTokens, &metrics.InputTokens,
		&metrics.InputMissing, &metrics.CacheMissing, &metrics.CacheAssumedZero, &metrics.InvalidUsage, &metrics.CacheExceedsInput)
	return row.Scan(destinations...)
}

func cacheDimensionOptions(ctx context.Context, tx *sql.Tx, filter codexCacheFilter, result *codexCacheResult) error {
	modelWhere, modelArgs := filter.conditions(filter.node, "model")
	modelRows, err := tx.QueryContext(ctx, `SELECT DISTINCT CAST(r.model AS BINARY)`+
		codexRequestJoins+codexCacheUsageJoin+modelWhere+` ORDER BY 1`, modelArgs...)
	if err != nil {
		return err
	}
	for modelRows.Next() {
		var model string
		if err := modelRows.Scan(&model); err != nil {
			modelRows.Close()
			return err
		}
		result.Models = append(result.Models, model)
	}
	if err := modelRows.Err(); err != nil {
		modelRows.Close()
		return err
	}
	if err := modelRows.Close(); err != nil {
		return err
	}
	stationWhere, stationArgs := filter.conditions(filter.node, "station")
	stationRows, err := tx.QueryContext(ctx, `SELECT DISTINCT `+codexCacheStationID+`, `+codexCacheStationName+
		codexRequestJoins+codexCacheUsageJoin+stationWhere+` ORDER BY 2, 1`, stationArgs...)
	if err != nil {
		return err
	}
	for stationRows.Next() {
		var item codexCacheStationOption
		if err := stationRows.Scan(&item.ID, &item.Name); err != nil {
			stationRows.Close()
			return err
		}
		result.Stations = append(result.Stations, item)
	}
	if err := stationRows.Err(); err != nil {
		stationRows.Close()
		return err
	}
	if err := stationRows.Close(); err != nil {
		return err
	}
	groupWhere, groupArgs := filter.conditions(filter.node, "group")
	groupRows, err := tx.QueryContext(ctx, `SELECT DISTINCT `+codexRequestGroupID+`, `+codexCacheStationID+`, r.group_name`+
		codexRequestJoins+codexCacheUsageJoin+groupWhere+` ORDER BY 2, 3, 1`, groupArgs...)
	if err != nil {
		return err
	}
	for groupRows.Next() {
		var item codexCacheGroupOption
		if err := groupRows.Scan(&item.ID, &item.StationID, &item.Name); err != nil {
			groupRows.Close()
			return err
		}
		result.Groups = append(result.Groups, item)
	}
	if err := groupRows.Err(); err != nil {
		groupRows.Close()
		return err
	}
	return groupRows.Close()
}

func (s *store) codexCacheRequests(ctx context.Context, filter codexCacheFilter) (codexCacheRequestPage, error) {
	result := codexCacheRequestPage{Requests: []codexRelayRequestView{}, Page: filter.page, PageSize: filter.pageSize}
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	where, args := filter.conditions(filter.node, "")
	if filter.minute != nil {
		minuteFrom := *filter.minute
		minuteTo := minuteFrom.Add(time.Minute)
		windowFrom := filter.asOf.Add(-time.Duration(filter.minutes) * time.Minute)
		if !minuteTo.After(windowFrom) || minuteFrom.After(filter.asOf) {
			return result, tx.Commit()
		}
		if minuteFrom.Before(windowFrom) {
			minuteFrom = windowFrom
		}
		where += " AND r.finished_at >= ?"
		args = append(args, minuteFrom)
		if minuteTo.After(filter.asOf) {
			where += " AND r.finished_at <= ?"
			args = append(args, filter.asOf)
		} else {
			where += " AND r.finished_at < ?"
			args = append(args, minuteTo)
		}
	}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*)`+codexRequestJoins+codexCacheUsageJoin+where, args...).Scan(&result.Total); err != nil {
		return result, err
	}
	if result.Total > 0 {
		pages := (result.Total + int64(filter.pageSize) - 1) / int64(filter.pageSize)
		if int64(result.Page) > pages {
			result.Page = int(pages)
		}
		result.Requests, err = queryCodexRequests(ctx, tx, where+` ORDER BY r.finished_at DESC, r.id DESC LIMIT ? OFFSET ?`,
			append(args, result.PageSize, (result.Page-1)*result.PageSize)...)
		if err != nil {
			return result, err
		}
	} else {
		result.Page = 1
	}
	return result, tx.Commit()
}
