package relaygauge

import (
	"net/http"
	"net/url"
	"strconv"
	"time"
)

func (h *benchmarkHandler) getCodexOverview(w http.ResponseWriter, r *http.Request, minuteDetail bool) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if !validRealtimeScope(w, query, err) {
		return
	}
	if !minuteDetail && (len(query["status"]) > 1 || (query.Has("status") && query.Get("status") != "error")) {
		writeError(w, http.StatusBadRequest, "请求状态筛选无效。")
		return
	}
	var minute, asOf time.Time
	metric := query.Get("metric")
	if minuteDetail {
		minute, err = time.Parse(time.RFC3339, query.Get("minute"))
		minute = minute.UTC()
		if err != nil || len(query["minute"]) != 1 || !minute.Equal(minute.Truncate(time.Minute)) ||
			minute.Year() < 1000 || minute.Add(time.Minute).Year() > 9999 {
			writeError(w, http.StatusBadRequest, "请选择有效的分钟。")
			return
		}
		if len(query["metric"]) != 1 || (metric != "rpm" && metric != "tpm") {
			writeError(w, http.StatusBadRequest, "请求指标必须是 rpm 或 tpm。")
			return
		}
		if query.Has("as_of") {
			asOf, err = time.Parse(time.RFC3339Nano, query.Get("as_of"))
			asOf = asOf.UTC()
			if err != nil || len(query["as_of"]) != 1 || asOf.Year() < 1000 || asOf.Year() > 9999 {
				writeError(w, http.StatusBadRequest, "请选择有效的统计截止时间。")
				return
			}
		}
	}
	if h.workspace == nil {
		writeError(w, http.StatusServiceUnavailable, "中转概览暂不可用。")
		return
	}
	node := h.workspace.nodeID
	if minuteDetail {
		page, pageSize, offset, err := parseListPage(query)
		if err != nil {
			writeStoreResult(w, http.StatusOK, nil, err)
			return
		}
		result, err := h.workspace.codexMinuteRequestsPage(r.Context(), node, minute, asOf, metric == "tpm", page, pageSize, offset)
		writeStoreResult(w, http.StatusOK, result, err)
		return
	}
	result, err := h.workspace.codexOverviewWithRecent(r.Context(), node, time.Now(), 10, query.Get("status") == "error")
	result.Active = h.activeRequests.count()
	writeStoreResult(w, http.StatusOK, result, err)
}

func (h *benchmarkHandler) getCodexLive(w http.ResponseWriter, r *http.Request, trend bool) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if !validRealtimeScope(w, query, err) {
		return
	}
	minutes, err := strconv.Atoi(query.Get("minutes"))
	if !trend && (len(query["minutes"]) != 1 || err != nil || minutes != 5 && minutes != 15 && minutes != 30 && minutes != 60) {
		writeError(w, http.StatusBadRequest, "指标统计参数无效。")
		return
	}
	if h.workspace == nil {
		writeError(w, http.StatusServiceUnavailable, "中转概览暂不可用。")
		return
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if trend {
		result, err := h.workspace.codexLiveTrend(r.Context(), now)
		writeStoreResult(w, http.StatusOK, result, err)
		return
	}
	result, err := h.workspace.codexLiveSummary(r.Context(), minutes, now)
	writeStoreResult(w, http.StatusOK, result, err)
}
