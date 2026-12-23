package modelcheck

import (
	"net/http"
	"net/url"
	"strconv"
	"time"
)

func (h *benchmarkHandler) getCodexLatency(w http.ResponseWriter, r *http.Request) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	minutes, minuteErr := strconv.Atoi(query.Get("minutes"))
	if err != nil || len(query["scope"]) > 1 ||
		(query.Has("scope") && query.Get("scope") != "all" && query.Get("scope") != "current") ||
		len(query["kind"]) != 1 || (query.Get("kind") != "first_byte" && query.Get("kind") != "duration" && query.Get("kind") != "output_tps") ||
		len(query["minutes"]) != 1 || minuteErr != nil ||
		(minutes != 5 && minutes != 15 && minutes != 30 && minutes != 60) {
		writeError(w, http.StatusBadRequest, "指标统计参数无效。")
		return
	}
	if h.workspace == nil {
		writeError(w, http.StatusServiceUnavailable, "实时指标统计暂不可用。")
		return
	}
	var node string
	if query.Get("scope") == "current" {
		node = h.workspace.node
	}
	result, err := h.workspace.codexLatency(r.Context(), node, query.Get("kind"), minutes, time.Now())
	writeStoreResult(w, http.StatusOK, result, err)
}
