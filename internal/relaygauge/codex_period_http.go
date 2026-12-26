package relaygauge

import (
	"net/http"
	"net/url"
	"time"
)

func (h *benchmarkHandler) getCodexPeriod(w http.ResponseWriter, r *http.Request) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	period := query.Get("period")
	if err != nil || len(query["scope"]) > 1 ||
		(query.Has("scope") && query.Get("scope") != "all" && query.Get("scope") != "current") ||
		len(query["period"]) != 1 || len(query["granularity"]) > 1 ||
		(period == "custom" && (len(query["from"]) != 1 || len(query["to"]) != 1)) ||
		(period != "custom" && (query.Has("from") || query.Has("to"))) {
		writeError(w, http.StatusBadRequest, "统计时间范围参数无效。")
		return
	}
	if h.workspace == nil {
		writeError(w, http.StatusServiceUnavailable, "时段统计暂不可用。")
		return
	}
	var node string
	if query.Get("scope") == "current" {
		node = h.workspace.nodeID
	}
	result, err := h.workspace.codexPeriod(r.Context(), node, period, query.Get("granularity"), query.Get("from"), query.Get("to"), time.Now())
	writeStoreResult(w, http.StatusOK, result, err)
}

func (h *benchmarkHandler) getCodexPeriodRequests(w http.ResponseWriter, r *http.Request) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	period := query.Get("period")
	if err != nil || len(query["scope"]) > 1 ||
		(query.Has("scope") && query.Get("scope") != "all" && query.Get("scope") != "current") ||
		len(query["period"]) != 1 || len(query["reason"]) > 1 ||
		(query.Has("snapshot") && (len(query["snapshot"]) != 1 || query.Get("snapshot") == "" || period != "bucket")) ||
		((period == "custom" || period == "bucket") && (len(query["from"]) != 1 || len(query["to"]) != 1)) ||
		(period != "custom" && period != "bucket" && (query.Has("from") || query.Has("to"))) {
		writeError(w, http.StatusBadRequest, "请求明细范围参数无效。")
		return
	}
	page, pageSize, offset, err := parseListPage(query)
	if err != nil {
		writeStoreResult(w, http.StatusOK, nil, err)
		return
	}
	if h.workspace == nil {
		writeError(w, http.StatusServiceUnavailable, "时段请求明细暂不可用。")
		return
	}
	node := ""
	if query.Get("scope") == "current" {
		node = h.workspace.nodeID
	}
	result, err := h.workspace.codexPeriodRequestsPage(r.Context(), node, period, query.Get("from"), query.Get("to"), query.Get("reason"), query.Get("snapshot"), page, pageSize, offset, time.Now())
	writeStoreResult(w, http.StatusOK, struct {
		codexRequestListResult
		Snapshot string `json:"snapshot,omitempty"`
	}{result, query.Get("snapshot")}, err)
}
