package relaygauge

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"relaygauge/internal/validation"
)

func parseCodexChannelFilter(query url.Values) (codexChannelFilter, error) {
	var filter codexChannelFilter
	switch query.Get("node") {
	case "", "all":
	case "current":
		filter.currentNode = true
	default:
		return filter, validationError("请选择全部节点或当前节点。")
	}
	filter.protocol = query.Get("protocol")
	switch filter.protocol {
	case "", "responses", "chat_completions":
	default:
		return filter, validationError("请选择支持的请求协议。")
	}
	filter.model = query.Get("model")
	if filter.model != "" {
		if err := validation.GroupText("模型", filter.model); err != nil {
			return filter, err
		}
	}
	for _, field := range []struct {
		key, label string
		value      **int64
	}{
		{"station_id", "站点", &filter.stationID},
		{"group_id", "分组", &filter.groupID},
	} {
		if raw := query.Get(field.key); raw != "" {
			id, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || id < 0 {
				return filter, validationError(field.label + "编号无效。")
			}
			*field.value = &id
		}
	}
	for _, field := range []struct {
		key, label string
		value      *time.Time
	}{
		{"from", "开始", &filter.from},
		{"to", "结束", &filter.to},
	} {
		if raw := query.Get(field.key); raw != "" {
			value, err := time.Parse(time.RFC3339Nano, raw)
			value = value.UTC()
			if err != nil || value.Year() < 1000 || value.Year() > 9999 {
				return filter, validationError(field.label + "时间必须使用有效的 RFC3339 格式。")
			}
			*field.value = value
		}
	}
	if !filter.from.IsZero() && !filter.to.IsZero() && !filter.from.Before(filter.to) {
		return filter, validationError("开始时间必须早于结束时间。")
	}
	// DATETIME(6) only stores microseconds. Round both half-open bounds up to the next stored instant.
	for _, bound := range []*time.Time{&filter.from, &filter.to} {
		if remainder := bound.Nanosecond() % int(time.Microsecond); remainder != 0 {
			*bound = bound.Add(time.Microsecond - time.Duration(remainder))
		}
	}
	if filter.from.Year() > 9999 || filter.to.Year() > 9999 {
		return filter, validationError("时间超出可查询范围。")
	}
	return filter, nil
}

func parseCodexChannelCursor(query url.Values) (codexChannelCursor, error) {
	if !query.Has("before_time") && !query.Has("before_id") {
		return codexChannelCursor{}, nil
	}
	startedAt, err := time.Parse(time.RFC3339Nano, query.Get("before_time"))
	startedAt = startedAt.UTC()
	id := query.Get("before_id")
	if err != nil || startedAt.Year() < 1000 || startedAt.Year() > 9999 || startedAt.Nanosecond()%int(time.Microsecond) != 0 ||
		id == "" || len(id) > 80 || strings.ContainsFunc(id, func(r rune) bool { return r < '!' || r > '~' }) {
		return codexChannelCursor{}, validationError("请同时提供有效的请求分页时间和编号。")
	}
	return codexChannelCursor{startedAt: startedAt, id: id}, nil
}

func (h *benchmarkHandler) getCodexChannels(w http.ResponseWriter, r *http.Request) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "渠道统计筛选参数有误。")
		return
	}
	filter, err := parseCodexChannelFilter(query)
	if err != nil {
		writeStoreResult(w, http.StatusOK, nil, err)
		return
	}
	if r.URL.Path == "/api/group-rankings/requests" {
		if filter.stationID == nil || *filter.stationID <= 0 || filter.groupID == nil || *filter.groupID <= 0 {
			writeStoreResult(w, http.StatusOK, nil, validationError("请选择要查看请求的站点和分组。"))
			return
		}
		filter.inferStationFromGroup = true
		filter.passedOnly, err = parsePassedOnly(query.Get("passed_only"))
		if err != nil {
			writeStoreResult(w, http.StatusOK, nil, err)
			return
		}
		filter.excludeFailed, err = parsePassedOnly(query.Get("exclude_failed"))
		if err != nil || filter.passedOnly && filter.excludeFailed {
			writeStoreResult(w, http.StatusOK, nil, validationError("请选择有效的分组判断筛选。"))
			return
		}
	}
	requests := r.URL.Path != "/api/codex/channel-stats"
	if requests {
		filter.before, err = parseCodexChannelCursor(query)
		if err != nil {
			writeStoreResult(w, http.StatusOK, nil, err)
			return
		}
	}
	paged := !requests && (query.Has("page") || query.Has("page_size") || query.Has("minutes") || query.Has("snapshot"))
	summary := requests && (query.Get("summary") == "1" || query.Has("snapshot"))
	if paged || summary {
		page, size, _, err := parseListPage(query)
		if err == nil {
			err = filter.setHistoryPage(query, page, size, summary)
		}
		if err != nil {
			writeStoreResult(w, http.StatusOK, nil, err)
			return
		}
	}
	if h.workspace == nil {
		writeError(w, http.StatusServiceUnavailable, "渠道统计暂不可用。")
		return
	}
	if summary {
		result, err := h.workspace.channelSummaries(r.Context(), filter)
		writeStoreResult(w, http.StatusOK, result, err)
		return
	}
	if requests {
		result, err := h.workspace.listCodexChannelRequests(r.Context(), filter)
		writeStoreResult(w, http.StatusOK, result, err)
		return
	}
	result, err := h.workspace.listCodexChannelStats(r.Context(), filter)
	writeStoreResult(w, http.StatusOK, result, err)
}
