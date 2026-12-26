package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"slices"
)

func (h *benchmarkHandler) codexQualityOverride(w http.ResponseWriter, request *http.Request) {
	if !h.active(sessionToken(request)) {
		writeError(w, http.StatusUnauthorized, "请先输入访问密码。")
		return
	}
	if request.Method != http.MethodPost && request.Method != http.MethodDelete {
		w.Header().Set("Allow", "POST, DELETE")
		writeError(w, http.StatusMethodNotAllowed, "请求方法不受支持。")
		return
	}
	if !h.sameOrigin(request) {
		writeError(w, http.StatusForbidden, "请从本站页面提交。")
		return
	}
	if h.workspace == nil {
		writeError(w, http.StatusServiceUnavailable, "临时放行暂不可用。")
		return
	}
	data, ok := readRequestJSON(w, request, maxJSONBytes)
	if !ok {
		return
	}
	minutes := 0
	if request.Method == http.MethodPost {
		if raw, provided := data["minutes"]; provided {
			delete(data, "minutes")
			if json.Unmarshal(raw, &minutes) != nil || (minutes != 15 && minutes != 30 && minutes != 60 && minutes != 120) {
				writeError(w, http.StatusBadRequest, "临时放行时长只能为 15、30、60 或 120 分钟。")
				return
			}
		} else {
			minutes = 30
		}
	}
	target, ok := readDetectionTarget(w, data)
	if !ok {
		return
	}
	err := h.workspace.setQualityOverride(target, minutes)
	writeStoreResult(w, http.StatusOK, target, err)
}

func (s *store) setQualityOverride(target detectionTarget, minutes int) error {
	if err := validateGPTModel(target.Model); err != nil {
		return err
	}
	return s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if minutes == 0 {
			_, err := tx.ExecContext(ctx, `DELETE FROM codex_quality_overrides WHERE station_id=? AND group_id=? AND model=?`,
				target.StationID, target.GroupID, target.Model)
			return err
		}
		data, err := lockCodexModelRoutes(ctx, tx)
		if err != nil {
			return err
		}
		channels, err := loadCodexRouteChannels(ctx, tx, data)
		if err != nil {
			return err
		}
		failed, err := loadFailedDetectionTargets(ctx, tx, target)
		if err != nil {
			return err
		}
		if !slices.Contains(channels[target.Model], target.GroupID) || !slices.Contains(failed, target) {
			return validationError("只能临时放行已保存且人工评审不过关的渠道。")
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO codex_quality_overrides (station_id, group_id, model, expires_at)
			VALUES (?, ?, ?, UTC_TIMESTAMP(3) + INTERVAL ? MINUTE)
			ON DUPLICATE KEY UPDATE expires_at=IF(expires_at>UTC_TIMESTAMP(3), expires_at, UTC_TIMESTAMP(3) + INTERVAL ? MINUTE)`,
			target.StationID, target.GroupID, target.Model, minutes, minutes)
		return err
	})
}
