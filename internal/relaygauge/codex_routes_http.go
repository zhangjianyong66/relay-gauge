package relaygauge

import (
	"encoding/json"
	"net/http"
)

func (h *benchmarkHandler) codexRoutes(w http.ResponseWriter, r *http.Request) {
	if !h.active(sessionToken(r)) {
		writeError(w, http.StatusUnauthorized, "请先输入访问密码。")
		return
	}
	if (r.Method == http.MethodPost || r.Method == http.MethodDelete) && !h.sameOrigin(r) {
		writeError(w, http.StatusForbidden, "请从本站页面提交。")
		return
	}
	if h.workspace == nil {
		writeError(w, http.StatusServiceUnavailable, "模型路由暂不可用。")
		return
	}
	switch r.Method {
	case http.MethodGet:
		items, quality, err := h.workspace.codexRouteOverview()
		writeStoreResult(w, http.StatusOK, map[string]any{"routes": items, "quality": quality}, err)
	case http.MethodPost, http.MethodDelete:
		data, ok := readRequestJSON(w, r, maxJSONBytes)
		if !ok {
			return
		}
		var route struct {
			Model    string  `json:"model"`
			GroupID  int64   `json:"group_id"`
			Channels []int64 `json:"channels"`
		}
		if json.Unmarshal(data["model"], &route.Model) != nil || route.Model == "" {
			writeError(w, http.StatusBadRequest, "请选择文本模型。")
			return
		}
		var err error
		if r.Method == http.MethodPost {
			if raw, ok := data["channels"]; ok {
				if len(data) != 2 {
					writeError(w, http.StatusBadRequest, "保存渠道列表只需提供模型和渠道。")
					return
				}
				if json.Unmarshal(raw, &route.Channels) != nil {
					writeError(w, http.StatusBadRequest, "渠道列表格式无效。")
					return
				}
				err = h.workspace.saveCodexModelChannels(route.Model, route.Channels)
			} else {
				if len(data) != 2 || json.Unmarshal(data["group_id"], &route.GroupID) != nil || route.GroupID <= 0 {
					writeError(w, http.StatusBadRequest, "请选择有效分组。")
					return
				}
				err = h.workspace.saveCodexModelRoute(route.Model, route.GroupID)
			}
		} else {
			if len(data) != 1 {
				writeError(w, http.StatusBadRequest, "删除路由只需提供模型名。")
				return
			}
			err = h.workspace.deleteResponsesRoute(route.Model)
		}
		writeStoreResult(w, http.StatusOK, map[string]bool{"ok": true}, err)
	default:
		w.Header().Set("Allow", "GET, POST, DELETE")
		writeError(w, http.StatusMethodNotAllowed, "请求方法不受支持。")
	}
}
