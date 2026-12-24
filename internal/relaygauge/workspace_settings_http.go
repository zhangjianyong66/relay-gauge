package relaygauge

import (
	"encoding/json"
	"net/http"
)

func (h *benchmarkHandler) updateWorkspacePassword(w http.ResponseWriter, data map[string]json.RawMessage) {
	if h.workspace == nil {
		writeError(w, http.StatusServiceUnavailable, "工作台设置暂不可用。")
		return
	}
	var current, next string
	if len(data) != 2 || json.Unmarshal(data["current_password"], &current) != nil || json.Unmarshal(data["new_password"], &next) != nil || current == "" {
		writeError(w, http.StatusBadRequest, "请输入当前访问密码及新密码。")
		return
	}
	err := h.workspace.changeWorkspacePassword(current, next)
	writeStoreResult(w, http.StatusOK, map[string]bool{"ok": true}, err)
}

func (h *benchmarkHandler) getCodexRelaySettings(w http.ResponseWriter) {
	if h.workspace == nil {
		writeError(w, http.StatusServiceUnavailable, "Codex 中转设置暂不可用。")
		return
	}
	settings, err := h.workspace.codexRelaySettings()
	writeStoreResult(w, http.StatusOK, settings, err)
}

func (h *benchmarkHandler) updateCodexRelaySettings(w http.ResponseWriter, path string, data map[string]json.RawMessage) {
	if h.workspace == nil {
		writeError(w, http.StatusServiceUnavailable, "Codex 中转设置暂不可用。")
		return
	}
	switch path {
	case "/api/codex/relay-group":
		var groupID int64
		if json.Unmarshal(data["group_id"], &groupID) != nil || groupID <= 0 {
			writeError(w, http.StatusBadRequest, "请选择可用的已导入中转分组。")
			return
		}
		if rawModel, ok := data["model"]; ok {
			var model string
			if len(data) != 2 || json.Unmarshal(rawModel, &model) != nil || model == "" {
				writeError(w, http.StatusBadRequest, "请选择要配置的文本模型。")
				return
			}
			err := h.workspace.saveCodexModelRoute(model, groupID)
			writeStoreResult(w, http.StatusOK, map[string]any{"model": model, "group_id": groupID}, err)
			return
		}
		if len(data) != 1 {
			writeError(w, http.StatusBadRequest, "中转分组设置含有未知字段。")
			return
		}
		err := h.workspace.saveCodexRelayGroup(groupID)
		writeStoreResult(w, http.StatusOK, map[string]any{"group_id": groupID}, err)
	case "/api/codex/key/issue", "/api/codex/key/reveal", "/api/codex/key/revoke":
		if len(data) != 0 {
			writeError(w, http.StatusBadRequest, "无效的 Key 管理请求。")
			return
		}
		if path == "/api/codex/key/revoke" {
			err := h.workspace.revokeCodexKey()
			writeStoreResult(w, http.StatusOK, map[string]bool{"ok": true}, err)
			return
		}
		readKey := h.workspace.revealCodexKey
		if path == "/api/codex/key/issue" {
			readKey = h.workspace.issueCodexKey
		}
		key, keyID, err := readKey()
		writeStoreResult(w, http.StatusOK, map[string]string{"client_key": key, "key_id": keyID}, err)
	}
}
