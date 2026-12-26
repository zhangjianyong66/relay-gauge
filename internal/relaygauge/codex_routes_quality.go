package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"slices"
	"time"
)

const (
	qualityStrict = "strict"
	qualityPrefer = "prefer_pass"
	qualityNotify = "notify_only"
)

type codexQualitySettings struct {
	Policy            string `json:"policy"`
	NeedsConfirmation bool   `json:"needs_confirmation"`
}

func (s *store) initCodexQuality(ctx context.Context) error {
	if _, err := s.conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS codex_quality_overrides (
		station_id BIGINT NOT NULL, group_id BIGINT NOT NULL,
		model VARCHAR(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
		expires_at DATETIME(3) NOT NULL, PRIMARY KEY (station_id, group_id, model)
	) ENGINE=InnoDB`); err != nil {
		return err
	}
	if _, err := s.conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS codex_quality_settings (
		id TINYINT PRIMARY KEY, policy VARCHAR(16) CHARACTER SET ascii NOT NULL,
		needs_confirmation BOOLEAN NOT NULL
	) ENGINE=InnoDB`); err != nil {
		return err
	}
	_, err := s.conn.ExecContext(ctx, `INSERT IGNORE INTO codex_quality_settings (id, policy, needs_confirmation)
		SELECT 1, IF(COUNT(*) = 0, 'strict', 'notify_only'), COUNT(*) > 0
		FROM information_schema.tables WHERE table_schema = DATABASE()
		AND table_name IN ('stations','runs','auto_pelican_settings','codex_model_routes')`)
	return err
}

func readCodexQuality(ctx context.Context, tx *sql.Tx) (codexQualitySettings, error) {
	var settings codexQualitySettings
	err := tx.QueryRowContext(ctx, `SELECT policy, needs_confirmation FROM codex_quality_settings WHERE id=1`).
		Scan(&settings.Policy, &settings.NeedsConfirmation)
	return settings, err
}

func routeJudgments(ctx context.Context, tx *sql.Tx, model string) (map[detectionTarget]detectionConclusion, error) {
	conclusions, err := loadDetectionConclusions(ctx, tx, detectionTarget{Model: model}, false)
	if err != nil {
		return nil, err
	}
	judgments := make(map[detectionTarget]detectionConclusion, len(conclusions))
	for _, conclusion := range conclusions {
		judgments[conclusion.detectionTarget] = conclusion
	}
	return judgments, nil
}

const unavailableEgressSQL = `COALESCE(e.blocked,0) OR (COALESCE(e.current_proxy_node_id,'')<>'' AND COALESCE(n.available,0)=0)`

type routeAccess struct {
	models []string
	apiKey string
}

func (s *store) routeCandidates(ctx context.Context, tx *sql.Tx, model string, groups []int64, judgments map[detectionTarget]detectionConclusion) ([]responsesRouteGroup, error) {
	return s.loadRouteCandidates(ctx, tx, model, groups, judgments, nil)
}

func (s *store) loadRouteCandidates(ctx context.Context, tx *sql.Tx, model string, groups []int64, judgments map[detectionTarget]detectionConclusion, access map[int64]routeAccess) ([]responsesRouteGroup, error) {
	data, err := json.Marshal(groups)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT saved.group_id, COALESCE(s.id,0), COALESCE(s.name,''),
		COALESCE(g.name,''), h.frozen_until, COALESCE(h.freeze_reason,''), o.expires_at, k.ciphertext, m.models_json,
		`+unavailableEgressSQL+`
		FROM JSON_TABLE(?, '$[*]' COLUMNS (pos FOR ORDINALITY, group_id BIGINT PATH '$')) saved
		LEFT JOIN station_groups g ON g.id=saved.group_id
		LEFT JOIN stations s ON s.id=g.station_id
		LEFT JOIN codex_model_route_health h ON h.model=? AND h.group_id=g.id
		LEFT JOIN codex_quality_overrides o ON o.station_id=s.id AND o.group_id=g.id AND o.model=? AND o.expires_at>UTC_TIMESTAMP(3)
		LEFT JOIN relay_group_bindings b ON b.group_id=g.id AND g.active=1 AND b.unavailable=0 AND b.remote_key_id<>''
		LEFT JOIN station_group_secrets k ON k.group_id=b.group_id
		LEFT JOIN station_group_models m ON m.group_id=b.group_id AND BINARY m.base_url=BINARY s.base_url
		LEFT JOIN station_egress_settings e ON e.node_id=? AND e.station_id=s.id
		LEFT JOIN proxy_nodes n ON n.node_id=e.node_id AND n.id=e.current_proxy_node_id
		ORDER BY saved.pos`, string(data), model, model, s.nodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	channels := make([]responsesRouteGroup, 0, len(groups))
	now := time.Now()
	for rows.Next() {
		channel := responsesRouteGroup{Position: len(channels) + 1, Status: "unavailable"}
		var frozen, override sql.NullTime
		var blocked bool
		var sealed, cached []byte
		if err := rows.Scan(&channel.GroupID, &channel.StationID, &channel.StationName, &channel.GroupName,
			&frozen, &channel.FreezeReason, &override, &sealed, &cached, &blocked); err != nil {
			return nil, err
		}
		if override.Valid {
			channel.OverrideUntil = override.Time.UTC().Format(time.RFC3339Nano)
		}
		conclusion := judgments[detectionTarget{channel.StationID, channel.GroupID, model}]
		if conclusion.Judgment != nil && conclusion.JudgedRunID != nil {
			channel.Judgment = *conclusion.Judgment
			channel.judgedRunID = *conclusion.JudgedRunID
		}
		if frozen.Valid && frozen.Time.After(now) {
			channel.Status = "frozen"
			channel.FrozenUntil = frozen.Time.UTC().Format(time.RFC3339Nano)
		} else if len(sealed) != 0 && len(cached) != 0 {
			models, err := codexGroupModels(cached)
			if err == nil && slices.Contains(models, model) {
				if key, err := s.decryptGroupKey(channel.GroupID, sealed); err == nil {
					channel.Status = "available"
					if blocked {
						channel.Status = "egress_unavailable"
					} else if access != nil {
						access[channel.GroupID] = routeAccess{models: models, apiKey: key}
					}
				}
			}
		}
		channels = append(channels, channel)
	}
	return channels, rows.Err()
}

func chooseCodexRoute(channels []responsesRouteGroup, policy string) (responsesRouteGroup, string) {
	var original, unreviewed, override responsesRouteGroup
	for _, candidate := range channels {
		if candidate.Status != "available" {
			continue
		}
		if candidate.Judgment == "pass" {
			return candidate, "pass"
		}
		if original.GroupID == 0 {
			original = candidate
		}
		if candidate.Judgment == "" && unreviewed.GroupID == 0 {
			unreviewed = candidate
		}
		if candidate.Judgment == "fail" && candidate.OverrideUntil != "" && override.GroupID == 0 {
			override = candidate
		}
		if policy == qualityNotify {
			break
		}
	}
	if original.GroupID == 0 {
		return original, "unavailable"
	}
	if policy == qualityStrict {
		if unreviewed.GroupID != 0 {
			return unreviewed, "unreviewed"
		}
		if override.GroupID != 0 {
			return override, "override"
		}
		return responsesRouteGroup{}, "paused"
	}
	if original.Judgment == "" {
		return original, "unreviewed"
	}
	return original, original.Judgment
}

func (h *benchmarkHandler) codexQuality(w http.ResponseWriter, request *http.Request) {
	if !h.active(sessionToken(request)) {
		writeError(w, http.StatusUnauthorized, "请先输入访问密码。")
		return
	}
	if h.workspace == nil {
		writeError(w, http.StatusServiceUnavailable, "质量策略暂不可用。")
		return
	}
	var settings codexQualitySettings
	switch request.Method {
	case http.MethodGet:
	case http.MethodPost:
		if !h.sameOrigin(request) {
			writeError(w, http.StatusForbidden, "请从本站页面提交。")
			return
		}
		data, ok := readRequestJSON(w, request, maxJSONBytes)
		if !ok {
			return
		}
		if len(data) != 1 || json.Unmarshal(data["policy"], &settings.Policy) != nil ||
			(settings.Policy != qualityStrict && settings.Policy != qualityPrefer && settings.Policy != qualityNotify) {
			writeError(w, http.StatusBadRequest, "请选择有效的质量策略。")
			return
		}
	default:
		w.Header().Set("Allow", "GET, POST")
		writeError(w, http.StatusMethodNotAllowed, "请求方法不受支持。")
		return
	}
	err := h.workspace.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if request.Method == http.MethodPost {
			_, err := tx.ExecContext(ctx, `UPDATE codex_quality_settings SET policy=?, needs_confirmation=0 WHERE id=1`, settings.Policy)
			return err
		}
		var err error
		settings, err = readCodexQuality(ctx, tx)
		return err
	})
	writeStoreResult(w, http.StatusOK, settings, err)
}
