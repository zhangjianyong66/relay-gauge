package relaygauge

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"relaygauge/internal/responses"
)

type codexRelayGroup struct {
	StationID int64    `json:"station_id"`
	ID        int64    `json:"id"`
	Station   string   `json:"station"`
	Name      string   `json:"name"`
	Models    []string `json:"models"`
}

type codexRelaySettings struct {
	GroupID       int64              `json:"group_id"`
	KeyID         string             `json:"key_id"`
	KeyViewable   bool               `json:"key_viewable"`
	Routes        map[string]int64   `json:"routes"`
	RouteChannels map[string][]int64 `json:"route_channels"`
	Groups        []codexRelayGroup  `json:"groups"`
}

const codexStationGroupSQL = "FROM station_groups g JOIN stations s ON s.id = g.station_id"

const codexGroupSourceSQL = codexStationGroupSQL + `
	JOIN relay_group_bindings b ON b.group_id = g.id
	JOIN station_group_secrets k ON k.group_id = g.id
	JOIN station_group_models m ON m.group_id = g.id AND BINARY m.base_url = BINARY s.base_url
	WHERE g.active = 1 AND b.unavailable = 0 AND b.remote_key_id <> ''`

const codexGroupOrderSQL = " ORDER BY s.name, g.position, g.id"

const codexSettingsSQL = `FROM codex_relay_settings s
	LEFT JOIN codex_model_routes r ON r.id = s.id WHERE s.id = 1`

// An older instance can rotate or revoke the key by updating only the digest.
const codexSecretJoin = `LEFT JOIN codex_client_secret k ON k.id = s.id AND k.key_digest = s.key_digest`

func lockCodexModelRoutes(ctx context.Context, tx *sql.Tx) ([]byte, error) {
	// NULL allows another instance to import its legacy file when this instance has none.
	if _, err := tx.ExecContext(ctx, `INSERT INTO codex_model_routes (id)
		VALUES (1) ON DUPLICATE KEY UPDATE id = id`); err != nil {
		return nil, err
	}
	var data []byte
	err := tx.QueryRowContext(ctx, "SELECT routes_json FROM codex_model_routes WHERE id = 1 FOR UPDATE").Scan(&data)
	return data, err
}

func writeCodexModelRoutes(ctx context.Context, tx *sql.Tx, routes map[string]int64) error {
	channels := make(map[string][]int64, len(routes))
	for model, groupID := range routes {
		channels[model] = []int64{groupID}
	}
	return writeCodexRouteChannels(ctx, tx, channels)
}

// loadCodexRouteChannels reads the new ordered table while retaining the old
// JSON map as the compatibility source for databases upgraded in place. If an
// older process changed the legacy map, the whole map wins so stale channel
// rows cannot resurrect a removed route or hide a newly added one.
type routeQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func loadCodexRouteChannels(ctx context.Context, tx routeQueryer, data []byte) (map[string][]int64, error) {
	legacy, err := decodeCodexModelRoutes(data)
	if err != nil {
		return nil, err
	}
	channels := make(map[string][]int64, len(legacy))
	for model, groupID := range legacy {
		channels[model] = []int64{groupID}
	}
	rows, err := tx.QueryContext(ctx, `SELECT model, position, group_id
		FROM codex_model_route_channels ORDER BY model, position`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	stored := make(map[string][]int64)
	for rows.Next() {
		var model string
		var position uint
		var groupID int64
		if err := rows.Scan(&model, &position, &groupID); err != nil {
			return nil, err
		}
		stored[model] = append(stored[model], groupID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	compatible := len(stored) == len(legacy)
	if compatible {
		for model, legacyGroup := range legacy {
			list, ok := stored[model]
			if !ok || len(list) == 0 || list[0] != legacyGroup {
				compatible = false
				break
			}
		}
	}
	if compatible {
		for model, list := range stored {
			channels[model] = list
		}
	}
	return channels, nil
}

func writeCodexRouteChannels(ctx context.Context, tx *sql.Tx, channels map[string][]int64) error {
	legacy := make(map[string]int64, len(channels))
	for model, list := range channels {
		if len(list) > 0 && list[0] > 0 {
			legacy[model] = list[0]
		}
	}
	data, err := json.Marshal(legacy)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE codex_model_routes SET routes_json = ? WHERE id = 1", data); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM codex_model_route_channels"); err != nil {
		return err
	}
	for model, list := range channels {
		for position, groupID := range list {
			if groupID <= 0 {
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO codex_model_route_channels (model, position, group_id) VALUES (?, ?, ?)`, model, position, groupID); err != nil {
				return err
			}
		}
	}
	return nil
}

func decodeCodexModelRoutes(data []byte) (map[string]int64, error) {
	routes := make(map[string]int64)
	if len(data) == 0 {
		return routes, nil
	}
	err := json.Unmarshal(data, &routes)
	return routes, err
}

func codexGroupModels(data []byte) ([]string, error) {
	var models []string
	if err := json.Unmarshal(data, &models); err != nil {
		return nil, err
	}
	models = filterGPTModels(models)
	if models == nil {
		models = []string{}
	}
	return models, nil
}

func (s *store) bootstrapCodexRelay(dir string) error {
	return s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		data, err := lockCodexModelRoutes(ctx, tx)
		if err != nil || data != nil {
			return err
		}
		var groupID sql.NullInt64
		err = tx.QueryRowContext(ctx, "SELECT group_id FROM codex_relay_settings WHERE id = 1 FOR UPDATE").Scan(&groupID)
		if errors.Is(err, sql.ErrNoRows) {
			var found bool
			groupID.Int64, found, err = s.importLegacyCodexRelay(ctx, tx, dir)
			if err != nil || !found {
				return err
			}
			groupID.Valid = groupID.Int64 > 0
		} else if err != nil {
			return err
		}

		routes := make(map[string]int64)
		if groupID.Valid {
			// Preserve previously known models even if their group is temporarily unavailable.
			var cached []byte
			err := tx.QueryRowContext(ctx, "SELECT models_json FROM station_group_models WHERE group_id = ?", groupID.Int64).Scan(&cached)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if cached != nil {
				models, err := codexGroupModels(cached)
				if err != nil {
					return err
				}
				for _, model := range models {
					routes[model] = groupID.Int64
				}
			}
		}
		return writeCodexModelRoutes(ctx, tx, routes)
	})
}

func (s *store) importLegacyCodexRelay(ctx context.Context, tx *sql.Tx, dir string) (int64, bool, error) {
	data, err := os.ReadFile(filepath.Join(dir, "codex-relay.json"))
	if errors.Is(err, os.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	var config struct {
		GroupID   int64  `json:"group_id"`
		ClientKey string `json:"client_key"`
	}
	if json.Unmarshal(data, &config) != nil || config.GroupID < 0 || config.ClientKey == "" || !validAPIKey(config.ClientKey) {
		return 0, false, errors.New("codex-relay.json 需要有效的客户端 Key 和非负的 group_id")
	}
	digest := sha256.Sum256([]byte(config.ClientKey))
	_, err = tx.ExecContext(ctx, "INSERT INTO codex_relay_settings (id, group_id, key_digest) VALUES (1, NULLIF(?, 0), ?)",
		config.GroupID, digest[:])
	if err == nil {
		err = s.saveCodexSecret(ctx, tx, digest[:], config.ClientKey)
	}
	return config.GroupID, err == nil, err
}

func (s *store) codexRelaySettings() (codexRelaySettings, error) {
	settings := codexRelaySettings{Groups: []codexRelayGroup{}}
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var groupID sql.NullInt64
		var digest, routes []byte
		err := tx.QueryRowContext(ctx, `SELECT s.group_id, s.key_digest, r.routes_json, k.ciphertext IS NOT NULL
			FROM codex_relay_settings s LEFT JOIN codex_model_routes r ON r.id = s.id `+codexSecretJoin+" WHERE s.id = 1").
			Scan(&groupID, &digest, &routes, &settings.KeyViewable)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		settings.GroupID = groupID.Int64
		settings.KeyID = codexKeyID(digest)
		channels, channelErr := loadCodexRouteChannels(ctx, tx, routes)
		if channelErr != nil {
			return channelErr
		}
		settings.RouteChannels = channels
		settings.Routes = make(map[string]int64, len(channels))
		for model, list := range channels {
			if len(list) > 0 {
				settings.Routes[model] = list[0]
			}
		}
		rows, err := tx.QueryContext(ctx, "SELECT g.id, s.id, s.name, g.name, m.models_json, k.ciphertext "+codexGroupSourceSQL+codexGroupOrderSQL)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var group codexRelayGroup
			var cached, sealed []byte
			if err := rows.Scan(&group.ID, &group.StationID, &group.Station, &group.Name, &cached, &sealed); err != nil {
				return err
			}
			if _, err := s.decryptGroupKey(group.ID, sealed); err != nil {
				continue
			}
			group.Models, err = codexGroupModels(cached)
			if err != nil {
				return err
			}
			settings.Groups = append(settings.Groups, group)
		}
		return rows.Err()
	})
	return settings, err
}

// Route selection checks the same station, group and exact model as the ranking filter.
// Existing routes and legacy imports deliberately do not depend on a review.
func (s *store) reviewedRouteModels(ctx context.Context, tx *sql.Tx, groupID int64, model string) ([]string, error) {
	var cached, sealed []byte
	scope := detectionTarget{GroupID: groupID, Model: model}
	err := tx.QueryRowContext(ctx, "SELECT s.id, m.models_json, k.ciphertext "+codexGroupSourceSQL+" AND g.id = ?", groupID).
		Scan(&scope.StationID, &cached, &sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, validationError("请选择可用的已导入中转分组。")
	}
	if err != nil {
		return nil, err
	}
	if _, err := s.decryptGroupKey(groupID, sealed); err != nil {
		return nil, validationError("所选中转分组的专用 Key 不可用。")
	}
	models, err := codexGroupModels(cached)
	if err != nil {
		return nil, err
	}
	if model != "" {
		if !slices.Contains(models, model) {
			return nil, validationError("所选中转分组不支持该模型。")
		}
		models = []string{model}
	} else if len(models) == 0 {
		return nil, validationError("所选中转分组没有可用模型。")
	}
	for _, name := range models {
		if !responses.HasCodexModelMetadata(name) {
			return nil, validationError("模型「" + name + "」没有对应的 Codex CLI 目录元数据，请更新模型目录映射后重试。")
		}
	}
	passed, err := loadPassedDetectionTargets(ctx, tx, scope)
	if err != nil {
		return nil, err
	}
	for _, name := range models {
		scope.Model = name
		if !slices.Contains(passed, scope) {
			return nil, validationError("请先完成模型「" + name + "」在此分组的检测并判定过关。")
		}
	}
	return models, nil
}

func (s *store) saveCodexRelayGroup(groupID int64) error {
	return s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if _, err := lockCodexModelRoutes(ctx, tx); err != nil {
			return err
		}
		models, err := s.reviewedRouteModels(ctx, tx, groupID, "")
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO codex_relay_settings (id, group_id) VALUES (1, ?) ON DUPLICATE KEY UPDATE group_id = ?", groupID, groupID)
		if err != nil {
			return err
		}
		routes := make(map[string]int64, len(models))
		for _, model := range models {
			routes[model] = groupID
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM codex_quality_pauses`); err != nil {
			return err
		}
		return writeCodexModelRoutes(ctx, tx, routes)
	})
}

func (s *store) saveCodexModelRoute(model string, groupID int64) error {
	return s.saveCodexModelChannels(model, []int64{groupID})
}

func (s *store) saveCodexModelChannels(model string, groupIDs []int64) error {
	if err := validateGPTModel(model); err != nil {
		return err
	}
	if !responses.HasCodexModelMetadata(model) {
		return validationError("模型「" + model + "」没有对应的 Codex CLI 目录元数据，请更新模型目录映射后重试。")
	}
	if len(groupIDs) == 0 {
		return validationError("至少保留一条模型渠道。")
	}
	seen := make(map[int64]bool, len(groupIDs))
	for _, groupID := range groupIDs {
		if groupID <= 0 || seen[groupID] {
			return validationError("模型渠道不能重复，且必须选择有效分组。")
		}
		seen[groupID] = true
	}
	return s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		data, err := lockCodexModelRoutes(ctx, tx)
		if err != nil {
			return err
		}
		for _, groupID := range groupIDs {
			if _, err := s.reviewedRouteModels(ctx, tx, groupID, model); err != nil {
				return err
			}
		}
		channels, err := loadCodexRouteChannels(ctx, tx, data)
		if err != nil {
			return err
		}
		previous := append([]int64(nil), channels[model]...)
		channels[model] = append([]int64(nil), groupIDs...)
		if _, err := tx.ExecContext(ctx, "INSERT INTO codex_relay_settings (id) VALUES (1) ON DUPLICATE KEY UPDATE id = id"); err != nil {
			return err
		}
		if err := writeCodexRouteChannels(ctx, tx, channels); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM codex_quality_pauses WHERE model=?`, model); err != nil {
			return err
		}
		retained := make(map[int64]bool, len(groupIDs))
		for _, groupID := range groupIDs {
			retained[groupID] = true
		}
		for _, groupID := range previous {
			if !retained[groupID] {
				if _, err := tx.ExecContext(ctx, "DELETE FROM codex_model_route_health WHERE model = ? AND group_id = ?", model, groupID); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func codexKeyID(digest []byte) string {
	if len(digest) != sha256.Size {
		return ""
	}
	return hex.EncodeToString(digest[:6])
}

func (s *store) saveCodexSecret(ctx context.Context, tx *sql.Tx, digest []byte, key string) error {
	sealed, err := s.sealRelayValue("codex-client-key", digest, []byte(key))
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO codex_client_secret (id, key_digest, ciphertext) VALUES (1, ?, ?)
		ON DUPLICATE KEY UPDATE key_digest = ?, ciphertext = ?`, digest, sealed, digest, sealed)
	return err
}

func (s *store) revealCodexKey() (string, string, error) {
	var digest, sealed []byte
	err := s.withConnection(func(ctx context.Context, conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, "SELECT s.key_digest, k.ciphertext FROM codex_relay_settings s "+
			codexSecretJoin+" WHERE s.id = 1").Scan(&digest, &sealed)
	})
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", "", err
	}
	if len(digest) == 0 {
		return "", "", validationError("当前没有有效的客户端 Key。")
	}
	if sealed == nil {
		return "", "", validationError("旧版仅保存了客户端 Key 的摘要，无法查看原文。")
	}
	key, err := s.openRelayValue("codex-client-key", digest, sealed)
	if err != nil || checkCodexKey(string(key), digest) != nil {
		return "", "", validationError("无法读取客户端 Key，请检查加密主密钥和密文。")
	}
	return string(key), codexKeyID(digest), nil
}

func (s *store) issueCodexKey() (string, string, error) {
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return "", "", err
	}
	key := fmt.Sprintf("mc_%x", secret[:])
	digest := sha256.Sum256([]byte(key))
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO codex_relay_settings (id, key_digest) VALUES (1, ?) ON DUPLICATE KEY UPDATE key_digest = ?", digest[:], digest[:])
		if err != nil {
			return err
		}
		return s.saveCodexSecret(ctx, tx, digest[:], key)
	})
	return key, codexKeyID(digest[:]), err
}

func (s *store) revokeCodexKey() error {
	return s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "INSERT INTO codex_relay_settings (id) VALUES (1) ON DUPLICATE KEY UPDATE key_digest = NULL"); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "UPDATE codex_client_secret SET key_digest = NULL, ciphertext = NULL WHERE id = 1")
		return err
	})
}

func checkCodexKey(clientKey string, digest []byte) error {
	got := sha256.Sum256([]byte(clientKey))
	if clientKey == "" || subtle.ConstantTimeCompare(got[:], digest) != 1 {
		return responses.ErrUnauthorized
	}
	return nil
}

func (s *store) authorizeCodexKey(clientKey string) error {
	var digest []byte
	err := s.withConnection(func(ctx context.Context, conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, "SELECT key_digest FROM codex_relay_settings WHERE id = 1").Scan(&digest)
	})
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return checkCodexKey(clientKey, digest)
}

func (s *store) availableCodexModels(ctx context.Context, tx *sql.Tx, routes map[string]int64) ([]string, error) {
	models := make([]string, 0, len(routes))
	if len(routes) == 0 {
		return models, nil
	}
	groupIDs := make(map[int64]bool)
	for _, groupID := range routes {
		groupIDs[groupID] = true
	}
	rows, err := tx.QueryContext(ctx, "SELECT g.id, k.ciphertext, m.models_json "+codexGroupSourceSQL+codexGroupOrderSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var groupID int64
		var sealed, cached []byte
		if err := rows.Scan(&groupID, &sealed, &cached); err != nil {
			return nil, err
		}
		if !groupIDs[groupID] {
			continue
		}
		if _, err := s.decryptGroupKey(groupID, sealed); err != nil {
			continue
		}
		candidates, err := codexGroupModels(cached)
		if err != nil {
			return nil, err
		}
		for _, model := range candidates {
			if routes[model] == groupID {
				models = append(models, model)
			}
		}
	}
	return models, rows.Err()
}

func (s *store) availableCodexRouteModels(ctx context.Context, tx *sql.Tx, channels map[string][]int64) ([]string, error) {
	models := make([]string, 0, len(channels))
	for _, model := range slices.Sorted(maps.Keys(channels)) {
		candidates, err := s.routeCandidates(ctx, tx, model, channels[model], nil)
		if err != nil {
			return nil, err
		}
		if choice, _ := chooseCodexRoute(candidates, qualityNotify); choice.GroupID != 0 {
			models = append(models, model)
		}
	}
	return models, nil
}

func (s *store) codexRouteHealthObserver(model string, groupID int64) func(responses.HealthResult) {
	return func(result responses.HealthResult) {
		failure := result.Outcome == "error" && (result.Kind == "connect" || result.Kind == "timeout" || result.Kind == "upstream_idle_timeout" || result.Kind == "upstream_timeout" || result.Kind == "http" && (result.HTTPStatus == 408 || result.HTTPStatus == 429 || result.HTTPStatus >= 500) || result.Kind == "format" || result.Kind == "stream")
		s.transaction(func(ctx context.Context, tx *sql.Tx) error {
			now := time.Now().UTC()
			var routeData []byte
			if err := tx.QueryRowContext(ctx, "SELECT routes_json FROM codex_model_routes WHERE id=1").Scan(&routeData); err != nil {
				return err
			}
			configuredChannels, err := loadCodexRouteChannels(ctx, tx, routeData)
			if err != nil || !slices.Contains(configuredChannels[model], groupID) {
				if err != nil {
					return err
				}
				return nil
			}
			if !failure && result.Outcome == "success" {
				_, err := tx.ExecContext(ctx, `INSERT INTO codex_model_route_health (model, group_id, updated_at)
					VALUES (?, ?, ?) ON DUPLICATE KEY UPDATE failure_count=0, window_started_at=NULL,
					frozen_at=IF(frozen_until IS NOT NULL AND frozen_until <= VALUES(updated_at), NULL, frozen_at),
					frozen_until=IF(frozen_until IS NOT NULL AND frozen_until <= VALUES(updated_at), NULL, frozen_until),
					freeze_reason=IF(frozen_until IS NOT NULL AND frozen_until <= VALUES(updated_at), NULL, freeze_reason),
					updated_at=VALUES(updated_at)`, model, groupID, now)
				return err
			}
			if !failure {
				return nil
			}
			if _, err := tx.ExecContext(ctx, `INSERT IGNORE INTO codex_model_route_health (model, group_id, updated_at)
				VALUES (?, ?, ?)`, model, groupID, now); err != nil {
				return err
			}
			var count int
			var window sql.NullTime
			var dbFrozenUntil sql.NullTime
			if err := tx.QueryRowContext(ctx, `SELECT failure_count, window_started_at, frozen_until FROM codex_model_route_health
				WHERE model=? AND group_id=? FOR UPDATE`, model, groupID).Scan(&count, &window, &dbFrozenUntil); errors.Is(err, sql.ErrNoRows) {
				return nil
			} else if err != nil {
				return err
			}
			if dbFrozenUntil.Valid && dbFrozenUntil.Time.After(now) {
				return nil
			}
			if !window.Valid || now.Sub(window.Time) >= time.Minute {
				count = 0
				window.Time, window.Valid = now, true
			}
			count++
			var frozenUntil any
			var frozenAt any
			reason := result.Kind
			if count >= 3 {
				frozenAt = now
				frozenUntil = now.Add(5 * time.Minute)
				count = 0
				window.Valid = false
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO codex_model_route_health
				(model, group_id, failure_count, window_started_at, frozen_at, frozen_until, freeze_reason, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?)
				ON DUPLICATE KEY UPDATE failure_count=VALUES(failure_count), window_started_at=VALUES(window_started_at),
				frozen_at=COALESCE(VALUES(frozen_at), frozen_at), frozen_until=COALESCE(VALUES(frozen_until), frozen_until),
				freeze_reason=COALESCE(VALUES(freeze_reason), freeze_reason), updated_at=VALUES(updated_at)`,
				model, groupID, count, nullableTime(window), frozenAt, frozenUntil, reason, now)
			return err
		})
	}
}

func nullableTime(value sql.NullTime) any {
	if !value.Valid {
		return nil
	}
	return value.Time
}

func (s *store) responsesUpstream(clientKey, model string) (responses.Upstream, error) {
	var upstream responses.Upstream
	var outcome error
	var pausedRunID int64
	err := s.withConnection(func(ctx context.Context, conn *sql.Conn) error {
		// The authentication, route and group credentials come from one snapshot.
		// The open stream retains them after the database transaction ends.
		tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
		if err != nil {
			return err
		}
		defer tx.Rollback()

		var digest, data []byte
		err = tx.QueryRowContext(ctx, "SELECT s.key_digest, r.routes_json "+codexSettingsSQL).Scan(&digest, &data)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		outcome = checkCodexKey(clientKey, digest)
		if outcome != nil {
			return nil
		}
		channels, err := loadCodexRouteChannels(ctx, tx, data)
		if err != nil {
			return err
		}
		if model == "" {
			upstream.Models, err = s.availableCodexRouteModels(ctx, tx, channels)
			return err
		}
		groupIDs, ok := channels[model]
		if !ok || len(groupIDs) == 0 {
			outcome = responses.ErrUnconfigured
			return nil
		}
		quality, err := readCodexQuality(ctx, tx)
		if err != nil {
			return err
		}
		var judgments map[detectionTarget]detectionConclusion
		if quality.Policy != qualityNotify {
			judgments, err = routeJudgments(ctx, tx, model)
			if err != nil {
				return err
			}
		}
		candidates, err := s.routeCandidates(ctx, tx, model, groupIDs, judgments)
		if err != nil {
			return err
		}
		choice, status := chooseCodexRoute(candidates, quality.Policy)
		groupID, routePosition := choice.GroupID, choice.Position
		if groupID == 0 {
			outcome = responses.ErrUnavailable
			if status == "paused" {
				outcome = responses.ErrQualityUnavailable
				for _, candidate := range candidates {
					if candidate.Status == "available" && candidate.Judgment == "fail" {
						pausedRunID = max(pausedRunID, candidate.judgedRunID)
					}
				}
				return nil
			}
			for _, candidate := range candidates {
				if candidate.Status == "egress_unavailable" {
					snapshot, cause := s.siteEgressNode(ctx, tx, candidate.StationID)
					upstream.EgressMode, upstream.ProxyNodeID, upstream.ProxyName = snapshot.mode(), snapshot.id, snapshot.name
					outcome = errors.Join(outcome, cause)
					break
				}
			}
			return nil
		}
		upstream.GroupID = groupID
		upstream.RoutePosition = routePosition
		upstream.RouteSwitched = routePosition > 1
		if status == "unreviewed" && quality.Policy == qualityStrict {
			upstream.RouteReason = "历史渠道未评审，请尽快复测并评审"
		} else if status == "override" {
			upstream.RouteReason = "人工评审不过关，按管理员临时放行转发"
		} else if upstream.RouteSwitched {
			upstream.RouteReason = "前序渠道临时冻结或不可用"
			for _, earlier := range candidates[:routePosition-1] {
				if earlier.Status == "available" {
					upstream.RouteReason = "按质量策略优先使用过关渠道"
					break
				}
			}
		}
		var provider, panelURL, baseURL, remoteID, remoteKeyID string
		var quoteCapturedAt []byte
		var quoteUpdatedAt string
		var connectionID int64
		var connectionIdentity []byte
		var multiplier sql.NullString
		var sealed, cached []byte
		err = tx.QueryRowContext(ctx, `SELECT s.id, s.name, s.base_url, g.name, k.ciphertext, m.models_json,
			COALESCE(c.id, 0), COALESCE(c.provider, ''), COALESCE(c.panel_url, ''), COALESCE(c.base_url, ''),
			c.identity_hash, b.remote_id, b.remote_key_id, q.multiplier, COALESCE(DATE_FORMAT(qt.updated_at,'%Y-%m-%dT%H:%i:%s.%fZ'),''),
			CAST(UTC_TIMESTAMP(6) AS CHAR) `+
			`FROM station_groups g JOIN stations s ON s.id = g.station_id
			JOIN relay_group_bindings b ON b.group_id = g.id
			JOIN station_group_secrets k ON k.group_id = g.id
			JOIN station_group_models m ON m.group_id = g.id AND BINARY m.base_url = BINARY s.base_url
			LEFT JOIN relay_connections c ON c.id = b.connection_id AND c.station_id = s.id
			LEFT JOIN relay_group_quotes q ON q.group_id = g.id LEFT JOIN relay_quote_times qt ON qt.group_id=q.group_id AND qt.multiplier=q.multiplier
			WHERE g.active = 1 AND b.unavailable = 0 AND b.remote_key_id <> '' AND g.id = ?`, groupID).
			Scan(&upstream.StationID, &upstream.StationName, &upstream.BaseURL, &upstream.GroupName, &sealed, &cached,
				&connectionID, &provider, &panelURL, &baseURL, &connectionIdentity, &remoteID, &remoteKeyID, &multiplier, &quoteUpdatedAt, &quoteCapturedAt)
		if errors.Is(err, sql.ErrNoRows) {
			outcome = responses.ErrUnavailable
			// An unavailable group may still have station and group names to snapshot.
			err = tx.QueryRowContext(ctx, "SELECT s.id, s.name, g.name "+codexStationGroupSQL+" WHERE g.id = ?", groupID).
				Scan(&upstream.StationID, &upstream.StationName, &upstream.GroupName)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			return nil
		}
		if err != nil {
			return err
		}
		capturedAt, err := time.ParseInLocation("2006-01-02 15:04:05.999999", string(quoteCapturedAt), time.UTC)
		if err != nil {
			return err
		}
		upstream.CostSnapshot = responses.CostSnapshot{
			StationID: upstream.StationID, StationName: upstream.StationName, ConnectionID: connectionID,
			Provider: provider, PanelURL: relayOrigin(panelURL), BaseURL: baseURL,
			AccountIDHash: hex.EncodeToString(connectionIdentity), RemoteGroupID: remoteID, RemoteKeyID: remoteKeyID,
			QuoteCapturedAt: capturedAt, QuoteUpdatedAt: quoteUpdatedAt,
		}
		if multiplier.Valid {
			value := multiplier.String
			upstream.CostSnapshot.GroupMultiplier = &value
		}
		var priceData []byte
		err = tx.QueryRowContext(ctx, "SELECT data FROM official_model_prices WHERE model=?", priceModel(model)).Scan(&priceData)
		if err == nil {
			var p modelPrice
			if err = json.Unmarshal(priceData, &p); err != nil {
				return err
			}
			if p.Active != nil {
				rate := p.Active.snapshot()
				snap := &upstream.CostSnapshot
				snap.CachedPrice, snap.LongCachedPrice = rate.CachedPrice, rate.LongCachedPrice
				snap.Currency, snap.PriceVersion = rate.Currency, p.Version
				snap.InputPricePerMillion, snap.OutputPricePerMillion = rate.InputPricePerMillion, rate.OutputPricePerMillion
				snap.LongContext, snap.LongContextThreshold = rate.LongContext, rate.LongContextThreshold
				snap.LongContextInputMultiplier, snap.LongContextOutputMultiplier = rate.LongContextInputMultiplier, rate.LongContextOutputMultiplier
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		upstream.RequestIDHeader = billingRequestIDHeader(provider)
		upstream.Models, err = codexGroupModels(cached)
		if err != nil {
			return err
		}
		if !slices.Contains(upstream.Models, model) {
			outcome = responses.ErrUnavailable
			return nil
		}
		upstream.APIKey, err = s.decryptGroupKey(groupID, sealed)
		if err != nil {
			outcome = responses.ErrUnavailable
			return nil
		}
		snap, err := s.siteEgressNode(ctx, tx, upstream.StationID)
		upstream.EgressMode, upstream.ProxyNodeID, upstream.ProxyName = snap.mode(), snap.id, snap.name
		if err != nil {
			return err
		}
		upstream.Transport, err = stationNodeTransportSnapshot(snap.node, true)
		if snap.auto {
			trip := &routeTrip{rt: upstream.Transport}
			upstream.Transport = trip
			upstream.Observe = s.requestObserver(upstream.StationID, snap, trip)
		}
		if err != nil {
			return err
		}
		upstream.Health = s.codexRouteHealthObserver(model, groupID)
		return nil
	})
	if err != nil {
		upstream.APIKey = ""
		upstream.Transport = nil
		return upstream, err
	}
	if pausedRunID != 0 {
		if err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
			return notifyQualityPaused(ctx, tx, pausedRunID)
		}); err != nil {
			slog.Warn("codex.quality_notification_failed", "error_type", fmt.Sprintf("%T", err))
		}
	}
	return upstream, outcome
}

func billingRequestIDHeader(provider string) string {
	switch provider {
	case "newapi", "new-api", browserNewAPIProvider:
		return responses.NewAPIRequestIDHeader
	case "sub2api", browserRelayProvider, browserSub2APIProvider:
		return responses.Sub2APIRequestIDHeader
	default:
		return ""
	}
}
