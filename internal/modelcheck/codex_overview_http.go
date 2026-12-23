package modelcheck

import (
	"net/http"
	"net/url"
	"time"
)

func (h *benchmarkHandler) getCodexOverview(w http.ResponseWriter, r *http.Request, minuteDetail bool) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(query["scope"]) > 1 ||
		(query.Has("scope") && query.Get("scope") != "all" && query.Get("scope") != "current") {
		writeError(w, http.StatusBadRequest, "请求范围必须是 all 或 current。")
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
	var node string
	if query.Get("scope") == "current" {
		node = h.workspace.node
	}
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
	writeStoreResult(w, http.StatusOK, result, err)
}
