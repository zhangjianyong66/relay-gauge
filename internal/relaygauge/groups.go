package relaygauge

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"relaygauge/internal/openai"
)

const defaultGroupName = "默认分组"

const errRelayGroupUnavailable = validationError("中转站已撤销此分组的访问权限。")
const errGroupRunActive = validationError("该分组已有生成任务排队或执行中，请等待完成。")

type RunTarget struct {
	StationID     int64   `json:"station_id"`
	GroupID       int64   `json:"group_id"`
	ExpectedModel *string `json:"expected_model,omitempty"`
}

func (input *GroupInput) UnmarshalJSON(data []byte) error {
	var decoded struct {
		ID         int64    `json:"id"`
		Name       string   `json:"name"`
		Model      string   `json:"model"`
		Models     []string `json:"models"`
		APIKey     string   `json:"api_key"`
		Multiplier *float64 `json:"multiplier"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	input.ID = decoded.ID
	input.Name = decoded.Name
	input.Model = decoded.Model
	input.Models = decoded.Models
	input.APIKey = decoded.APIKey
	input.Multiplier = 1
	if decoded.Multiplier != nil {
		input.Multiplier = *decoded.Multiplier
	}
	return nil
}

func validateMultiplier(value float64) error {
	if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value >= 10_000_000_000 {
		return validationError("分组倍率必须是小于 10000000000 的非负有限数字。")
	}
	decimal := strconv.FormatFloat(value, 'f', -1, 64)
	if _, fraction, found := strings.Cut(decimal, "."); found && len(fraction) > 8 {
		return validationError("分组倍率最多支持 8 位小数。")
	}
	return nil
}

func (s *store) migrateGroups(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO station_groups
		(station_id, position, name, model, multiplier, active)
		SELECT stations.id, 0, ?, stations.model, 1, 1
		FROM stations LEFT JOIN station_groups ON stations.id = station_groups.station_id
		WHERE station_groups.id IS NULL`, defaultGroupName); err != nil {
		return err
	}

	rows, err := tx.QueryContext(ctx, `SELECT station_groups.id, station_groups.station_id,
		stations.api_key, station_secrets.ciphertext
		FROM station_groups
		JOIN stations ON stations.id = station_groups.station_id
		LEFT JOIN station_group_secrets ON station_group_secrets.group_id = station_groups.id
		LEFT JOIN station_secrets ON station_secrets.station_id = stations.id
		WHERE station_group_secrets.group_id IS NULL
		AND station_groups.position = 0 AND station_groups.name = ? FOR UPDATE`, defaultGroupName)
	if err != nil {
		return err
	}
	type migration struct {
		groupID   int64
		stationID int64
		marker    string
		sealed    []byte
	}
	var migrations []migration
	for rows.Next() {
		var item migration
		if err := rows.Scan(&item.groupID, &item.stationID, &item.marker, &item.sealed); err != nil {
			rows.Close()
			return err
		}
		migrations = append(migrations, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, item := range migrations {
		if item.marker != encryptedKey {
			return fmt.Errorf("站点 %d 的 API Key 存储格式无效。", item.stationID)
		}
		key, err := s.decryptKey(item.stationID, item.sealed)
		if err != nil {
			return err
		}
		sealed, err := s.encryptGroupKey(item.groupID, key)
		if err != nil {
			return err
		}
		if err := saveGroupSecret(ctx, tx, item.groupID, sealed); err != nil {
			return err
		}
	}
	return nil
}

func (s *store) loadStationViews(ctx context.Context, tx *sql.Tx, state *benchmarkState) error {
	stationIndexes := make(map[int64]int, len(state.Stations))
	for index := range state.Stations {
		stationIndexes[state.Stations[index].ID] = index
		state.Stations[index].Groups = []groupView{}
	}
	rows, err := tx.QueryContext(ctx, `SELECT station_groups.station_id, station_groups.id,
		station_groups.name, station_groups.model, station_groups.multiplier, COALESCE(station_group_models.models_json, '[]'),
		COALESCE(station_group_generation_settings.default_model, ''),
		COALESCE(relay_group_bindings.unavailable, 0),
		COALESCE(relay_group_bindings.unavailable = 0 AND relay_group_bindings.remote_key_id <> ''
			AND station_group_models.group_id IS NOT NULL AND station_group_secrets.group_id IS NOT NULL, 0)
		FROM stations JOIN station_groups ON stations.id = station_groups.station_id
		LEFT JOIN station_group_models ON station_groups.id = station_group_models.group_id
			AND BINARY stations.base_url = BINARY station_group_models.base_url
		LEFT JOIN station_group_generation_settings ON station_groups.id = station_group_generation_settings.group_id
		LEFT JOIN relay_group_bindings ON station_groups.id = relay_group_bindings.group_id
		LEFT JOIN station_group_secrets ON station_groups.id = station_group_secrets.group_id
		WHERE station_groups.active = 1 ORDER BY station_groups.station_id, station_groups.position, station_groups.id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var stationID int64
		var group groupView
		var modelsJSON []byte
		if err := rows.Scan(&stationID, &group.ID, &group.Name, &group.Model, &group.Multiplier, &modelsJSON,
			&group.DefaultGenerationModel, &group.RelayUnavailable, &group.CodexRoutable); err != nil {
			return err
		}
		if err := json.Unmarshal(modelsJSON, &group.Models); err != nil {
			return fmt.Errorf("分组 %d 的模型列表缓存格式无效：%w", group.ID, err)
		}
		group.Models = filterGPTModels(group.Models)
		group.CodexRoutable = group.CodexRoutable && len(group.Models) > 0
		index, exists := stationIndexes[stationID]
		if !exists {
			continue
		}
		if len(state.Stations[index].Groups) == 0 {
			state.Stations[index].Model = group.Model
		}
		state.Stations[index].Groups = append(state.Stations[index].Groups, group)
	}
	return rows.Err()
}

func (s *store) saveStationGroups(input StationInput) (any, error) {
	if input.ID != nil && *input.ID <= 0 {
		return nil, validationError("站点编号无效。")
	}
	station := stationView{Name: strings.TrimSpace(input.Name), BaseURL: strings.TrimSpace(input.BaseURL)}
	for _, field := range []struct{ label, value string }{{"站点名称", station.Name}, {"Base URL", station.BaseURL}} {
		if err := validateGroupText(field.label, field.value); err != nil {
			return nil, err
		}
	}
	if _, err := openai.ChatEndpoint(station.BaseURL); err != nil {
		return nil, validationError(err.Error())
	}

	groupListMode := input.Groups != nil
	groups := make([]GroupInput, 0, len(input.Groups))
	legacyKey := strings.TrimSpace(input.APIKey)
	if !groupListMode {
		station.Model = strings.TrimSpace(input.Model)
		if err := validateGPTModel(station.Model); err != nil {
			return nil, err
		}
		if !validAPIKey(legacyKey) {
			return nil, validationError("API Key 含有无效字符。")
		}
		if input.ID == nil && legacyKey == "" {
			return nil, validationError("新增站点需要填写 API Key。")
		}
	} else {
		if len(input.Groups) == 0 {
			return nil, validationError("站点至少需要一个分组。")
		}
		groups = append(groups, input.Groups...)
		if err := validateGroupList(groups); err != nil {
			return nil, err
		}
		station.Model = strings.TrimSpace(groups[0].Model)
	}

	err := s.workbenchWrite(context.Background(), configChanged, func(ctx context.Context, tx *sql.Tx) error {
		baseURLChanged := false
		if input.ID == nil {
			result, err := tx.ExecContext(ctx, `INSERT INTO stations (name, base_url, model, api_key)
				VALUES (?, ?, ?, ?)`, station.Name, station.BaseURL, station.Model, encryptedKey)
			if err != nil {
				return err
			}
			station.ID, err = result.LastInsertId()
			if err != nil {
				return err
			}
			if station.ID <= 0 {
				return errors.New("站点编号无效。")
			}
		} else {
			var previousURL string
			err := tx.QueryRowContext(ctx, `SELECT base_url FROM stations WHERE id = ? FOR UPDATE`, *input.ID).Scan(&previousURL)
			if errors.Is(err, sql.ErrNoRows) {
				return validationError("指定站点不存在。")
			}
			if err != nil {
				return err
			}
			station.ID = *input.ID
			baseURLChanged = previousURL != station.BaseURL
			if baseURLChanged {
				var imported bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM station_groups
					JOIN relay_group_bindings ON station_groups.id = relay_group_bindings.group_id WHERE station_groups.station_id = ?)`,
					station.ID).Scan(&imported); err != nil {
					return err
				}
				if imported {
					return validationError("包含导入分组的站点由中转站连接管理 Base URL。")
				}
			}
			if !groupListMode {
				groups, err = loadActiveGroupInputs(ctx, tx, station.ID)
				if err != nil {
					return err
				}
				if len(groups) == 0 {
					return validationError("指定站点不存在。")
				}
				if baseURLChanged && len(groups) > 1 {
					return validationError("更改 Base URL 时请提交完整的分组列表和各组新 API Key。")
				}
				groups[0].Model = station.Model
				groups[0].APIKey = legacyKey
			}
		}

		if !groupListMode && input.ID == nil {
			groups = []GroupInput{{Name: defaultGroupName, Model: station.Model, APIKey: legacyKey, Multiplier: 1}}
		}
		if err := validateGroupList(groups); err != nil {
			return err
		}
		station.Model = strings.TrimSpace(groups[0].Model)
		if _, err := tx.ExecContext(ctx, `UPDATE stations SET name = ?, base_url = ?, model = ? WHERE id = ?`,
			station.Name, station.BaseURL, station.Model, station.ID); err != nil {
			return err
		}

		savedGroups, err := s.writeActiveGroups(ctx, tx, station.ID, station.BaseURL, groups, baseURLChanged)
		if err != nil {
			return err
		}
		station.Groups = make([]groupView, len(savedGroups))
		for index, group := range savedGroups {
			station.Groups[index] = group.groupView
		}
		station.Model = station.Groups[0].Model
		if input.ID != nil {
			if err := invalidateProbeInputs(ctx, tx, station.ID); err != nil {
				return err
			}
		}
		return s.mirrorStationKey(ctx, tx, station.ID, savedGroups[0].apiKey)
	})
	if err == nil && input.ID != nil {
		s.probes.invalidate(false)
		signalBackground(s.autoWake)
	}
	return station, err
}

func (s *store) mirrorStationKey(ctx context.Context, tx *sql.Tx, stationID int64, apiKey string) error {
	var current []byte
	err := tx.QueryRowContext(ctx, "SELECT ciphertext FROM station_secrets WHERE station_id = ?", stationID).Scan(&current)
	if err == nil {
		currentKey, err := s.decryptKey(stationID, current)
		if err != nil {
			return err
		}
		if currentKey == apiKey {
			return nil
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	sealed, err := s.encryptKey(stationID, apiKey)
	if err != nil {
		return err
	}
	return saveSecret(ctx, tx, stationID, sealed)
}

type savedGroup struct {
	groupView
	apiKey string
}

func validateGroupList(groups []GroupInput) error {
	if len(groups) == 0 {
		return validationError("站点至少需要一个分组。")
	}
	groupIDs := make(map[int64]bool, len(groups))
	groupNames := make(map[string]bool, len(groups))
	for index := range groups {
		group := &groups[index]
		group.Name = strings.TrimSpace(group.Name)
		group.Model = strings.TrimSpace(group.Model)
		group.APIKey = strings.TrimSpace(group.APIKey)
		if group.ID < 0 {
			return validationError("分组编号无效。")
		}
		if group.ID > 0 {
			if groupIDs[group.ID] {
				return validationError("分组编号不能重复。")
			}
			groupIDs[group.ID] = true
		}
		if err := validateGroupText("分组名称", group.Name); err != nil {
			return err
		}
		if groupNames[group.Name] {
			return validationError("同一站点的分组名称不能重复。")
		}
		groupNames[group.Name] = true
		if err := validateGPTModel(group.Model); err != nil {
			return err
		}
		if !validAPIKey(group.APIKey) {
			return validationError("API Key 含有无效字符。")
		}
		if err := validateMultiplier(group.Multiplier); err != nil {
			return err
		}
		models, err := normalizeGroupModels(group.Models)
		if err != nil {
			return err
		}
		group.Models = models
	}
	return nil
}

func normalizeGroupModels(models []string) ([]string, error) {
	if models == nil {
		return nil, nil
	}

	unique := make([]string, 0, len(models))
	seen := make(map[string]struct{}, len(models))
	for _, model := range models {
		if !utf8.ValidString(model) || strings.TrimSpace(model) == "" {
			return nil, validationError("模型列表包含无效的模型名称。")
		}
		if !isGPTModel(model) {
			continue
		}
		if _, exists := seen[model]; exists {
			continue
		}
		seen[model] = struct{}{}
		unique = append(unique, model)
	}
	return unique, nil
}

func loadActiveGroupInputs(ctx context.Context, tx *sql.Tx, stationID int64) ([]GroupInput, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, name, model, multiplier FROM station_groups
		WHERE station_id = ? AND active = 1 ORDER BY position, id FOR UPDATE`, stationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var groups []GroupInput
	for rows.Next() {
		var group GroupInput
		if err := rows.Scan(&group.ID, &group.Name, &group.Model, &group.Multiplier); err != nil {
			return nil, err
		}
		groups = append(groups, group)
	}
	return groups, rows.Err()
}

func (s *store) writeActiveGroups(ctx context.Context, tx *sql.Tx, stationID int64, baseURL string, groups []GroupInput, baseURLChanged bool) ([]savedGroup, error) {
	if _, err := tx.ExecContext(ctx, "UPDATE station_groups SET active = 0 WHERE station_id = ? AND active = 1", stationID); err != nil {
		return nil, err
	}
	saved := make([]savedGroup, 0, len(groups))
	for position, group := range groups {
		groupID := group.ID
		var relayUnavailable sql.NullBool
		if groupID == 0 {
			if group.APIKey == "" {
				return nil, validationError("新增分组需要填写 API Key。")
			}
			result, err := tx.ExecContext(ctx, `INSERT INTO station_groups
				(station_id, position, name, model, multiplier, active) VALUES (?, ?, ?, ?, ?, 1)`,
				stationID, position, group.Name, group.Model, group.Multiplier)
			if err != nil {
				return nil, err
			}
			groupID, err = result.LastInsertId()
			if err != nil {
				return nil, err
			}
			if groupID <= 0 {
				return nil, errors.New("分组编号无效。")
			}
		} else {
			var ownerID int64
			if err := tx.QueryRowContext(ctx, `SELECT station_id, relay_group_bindings.unavailable FROM station_groups
				LEFT JOIN relay_group_bindings ON station_groups.id = relay_group_bindings.group_id WHERE station_groups.id = ? FOR UPDATE`,
				groupID).Scan(&ownerID, &relayUnavailable); errors.Is(err, sql.ErrNoRows) {
				return nil, validationError("指定分组不存在。")
			} else if err != nil {
				return nil, err
			} else if ownerID != stationID {
				return nil, validationError("指定分组不属于该站点。")
			}
			if relayUnavailable.Valid && group.APIKey != "" {
				return nil, validationError("已导入分组的 API Key 由中转站连接管理。")
			}
			if _, err := tx.ExecContext(ctx, `UPDATE station_groups SET position = ?, name = ?, model = ?, multiplier = ?, active = 1
				WHERE id = ? AND station_id = ?`, position, group.Name, group.Model, group.Multiplier, groupID, stationID); err != nil {
				return nil, err
			}
		}

		apiKey := group.APIKey
		if apiKey == "" {
			if baseURLChanged {
				return nil, validationError("更改 Base URL 后需要为每个分组重新填写 API Key。")
			}
			var sealed []byte
			if err := tx.QueryRowContext(ctx, "SELECT ciphertext FROM station_group_secrets WHERE group_id = ?", groupID).Scan(&sealed); errors.Is(err, sql.ErrNoRows) {
				return nil, validationError("保留分组需要已有 API Key 或填写新 API Key。")
			} else if err != nil {
				return nil, err
			}
			var err error
			apiKey, err = s.decryptGroupKey(groupID, sealed)
			if err != nil {
				return nil, err
			}
		} else {
			sealed, err := s.encryptGroupKey(groupID, apiKey)
			if err != nil {
				return nil, err
			}
			if err := saveGroupSecret(ctx, tx, groupID, sealed); err != nil {
				return nil, err
			}
		}
		models := group.Models
		switch {
		case models != nil || (group.ID != 0 && group.APIKey != ""):
			if models == nil {
				models = []string{}
			}
			if err := saveGroupModelCache(ctx, tx, groupID, baseURL, models); err != nil {
				return nil, err
			}
		case group.ID != 0:
			var err error
			models, err = loadGroupModelCache(ctx, tx, groupID, baseURL)
			if err != nil {
				return nil, err
			}
		}
		if models == nil {
			models = []string{}
		}
		saved = append(saved, savedGroup{
			groupView: groupView{ID: groupID, Name: group.Name, Model: group.Model, Models: models, Multiplier: group.Multiplier,
				RelayUnavailable: relayUnavailable.Bool},
			apiKey: apiKey,
		})
	}
	return saved, nil
}

func saveGroupSecret(ctx context.Context, tx *sql.Tx, groupID int64, sealed []byte) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO station_group_secrets (group_id, ciphertext) VALUES (?, ?)
		ON DUPLICATE KEY UPDATE ciphertext = ?`, groupID, sealed, sealed)
	return err
}

func saveGroupModelCache(ctx context.Context, tx *sql.Tx, groupID int64, baseURL string, models []string) error {
	encoded, err := json.Marshal(filterGPTModels(models))
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO station_group_models (group_id, base_url, models_json) VALUES (?, ?, ?)
		ON DUPLICATE KEY UPDATE base_url = VALUES(base_url), models_json = VALUES(models_json)`, groupID, baseURL, encoded)
	return err
}

func loadGroupModelCache(ctx context.Context, tx *sql.Tx, groupID int64, baseURL string) ([]string, error) {
	var cached []byte
	err := tx.QueryRowContext(ctx, `SELECT models_json FROM station_group_models
		WHERE group_id = ? AND BINARY base_url = ?`, groupID, baseURL).Scan(&cached)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var models []string
	err = json.Unmarshal(cached, &models)
	return filterGPTModels(models), err
}

func (s *store) saveGroupModels(stationID, groupID int64, baseURL, queriedKey string, models []string) error {
	return s.workbenchWrite(context.Background(), configChanged, func(ctx context.Context, tx *sql.Tx) error {
		key, _, err := s.readGroupCredentials(ctx, tx, stationID, groupID, baseURL)
		if err != nil {
			return err
		}
		if key != queriedKey {
			return validationError("分组密钥已更改，请重新查询。")
		}
		return saveGroupModelCache(ctx, tx, groupID, baseURL, models)
	})
}

func groupKeyAAD(groupID int64) []byte {
	return binary.BigEndian.AppendUint64([]byte("pelican-benchmark/station-groups/api-key/v1/"), uint64(groupID))
}

func (s *store) encryptGroupKey(groupID int64, apiKey string) ([]byte, error) {
	nonce := make([]byte, s.cipher.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	prefix := append([]byte{keyVersion}, nonce...)
	return s.cipher.Seal(prefix, nonce, []byte(apiKey), groupKeyAAD(groupID)), nil
}

func (s *store) decryptGroupKey(groupID int64, sealed []byte) (string, error) {
	headerSize := 1 + s.cipher.NonceSize()
	if len(sealed) < headerSize+s.cipher.Overhead() || sealed[0] != keyVersion {
		return "", fmt.Errorf("分组 %d 的 API Key 密文格式无效。", groupID)
	}
	value, err := s.cipher.Open(nil, sealed[1:headerSize], sealed[headerSize:], groupKeyAAD(groupID))
	if err != nil {
		return "", fmt.Errorf("无法解密分组 %d 的 API Key，请检查加密主密钥。", groupID)
	}
	if len(value) == 0 || !validAPIKey(string(value)) {
		return "", fmt.Errorf("分组 %d 的 API Key 存储格式无效。", groupID)
	}
	return string(value), nil
}

func (s *store) lookupGroupKey(stationID, groupID int64, baseURL string) (string, error) {
	apiKey, _, err := s.lookupGroupCredentials(stationID, groupID, baseURL)
	return apiKey, err
}

func (s *store) lookupGroupCredentials(stationID, groupID int64, baseURL string) (string, bool, error) {
	if stationID <= 0 || groupID <= 0 {
		return "", false, validationError("站点或分组编号无效。")
	}
	var apiKey string
	var relay bool
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var err error
		apiKey, relay, err = s.readGroupCredentials(ctx, tx, stationID, groupID, baseURL)
		return err
	})
	return apiKey, relay, err
}

func (s *store) readGroupCredentials(ctx context.Context, tx *sql.Tx, stationID, groupID int64, baseURL string) (string, bool, error) {
	var savedURL string
	var sealed []byte
	var relay, unavailable bool
	err := tx.QueryRowContext(ctx, `SELECT stations.base_url, station_group_secrets.ciphertext,
		relay_group_bindings.group_id IS NOT NULL, COALESCE(relay_group_bindings.unavailable, 0)
		FROM stations JOIN station_groups ON stations.id = station_groups.station_id
		JOIN station_group_secrets ON station_groups.id = station_group_secrets.group_id
		LEFT JOIN relay_group_bindings ON station_groups.id = relay_group_bindings.group_id
		WHERE stations.id = ? AND station_groups.id = ? AND station_groups.active = 1`, stationID, groupID).
		Scan(&savedURL, &sealed, &relay, &unavailable)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, validationError("指定分组不存在。")
	}
	if err != nil {
		return "", false, err
	}
	if savedURL != baseURL {
		return "", false, validationError("查询地址与站点配置不一致。")
	}
	if unavailable {
		return "", false, errRelayGroupUnavailable
	}
	apiKey, err := s.decryptGroupKey(groupID, sealed)
	return apiKey, relay, err
}

func (s *store) startGroupRuns(targets []RunTarget) ([]int64, error) {
	return s.enqueueGroupRuns(targets, "")
}

// An explicit model is used for a single detection run without changing its group settings.
func (s *store) enqueueGroupRuns(targets []RunTarget, detectionModel string) ([]int64, error) {
	return s.enqueueGenerationRuns(targets, detectionModel, 0)
}

func (s *store) enqueueGenerationRuns(targets []RunTarget, detectionModel string, automaticID int64) ([]int64, error) {
	if len(targets) == 0 {
		return nil, validationError("请选择至少一个有效分组。")
	}
	type groupTarget struct {
		stationID, groupID int64
	}
	uniqueTargets := make([]groupTarget, 0, len(targets))
	seen := make(map[groupTarget]bool, len(targets))
	for _, target := range targets {
		if target.StationID <= 0 || target.GroupID <= 0 {
			return nil, validationError("请选择至少一个有效分组。")
		}
		id := groupTarget{target.StationID, target.GroupID}
		if !seen[id] {
			uniqueTargets = append(uniqueTargets, id)
			seen[id] = true
		}
	}

	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.closed || s.ctx.Err() != nil {
		return nil, errStoreUnavailable
	}
	tasks := make([]runTask, 0, len(uniqueTargets))
	runIDs := make([]int64, 0, len(uniqueTargets))
	timeouts := defaultDetectionTimeoutSettings
	var autoRetries int
	var autoGeneration uint64
	err := s.workbenchWrite(context.Background(), worksChanged, func(ctx context.Context, tx *sql.Tx) error {
		if err := lockGenerationScheduler(ctx, tx); err != nil {
			return err
		}
		if automaticID != 0 {
			settings, err := lockAutoPelican(ctx, tx)
			if err != nil {
				return err
			}
			eligible, err := s.eligiblePelicanDemand(ctx, tx, automaticID, settings)
			if err != nil || !eligible {
				return err
			}
			autoRetries = settings.RetryCount
			autoGeneration = settings.Generation
		}
		conditions := make([]string, 0, len(uniqueTargets))
		arguments := make([]any, 0, len(uniqueTargets)*2)
		groupIDs := make([]any, 0, len(uniqueTargets))
		for _, target := range uniqueTargets {
			conditions = append(conditions, "(stations.id = ? AND station_groups.id = ?)")
			arguments = append(arguments, target.stationID, target.groupID)
			groupIDs = append(groupIDs, target.groupID)
		}
		rows, err := tx.QueryContext(ctx, `SELECT stations.id, stations.name, COALESCE(station_generation_settings.base_url, stations.base_url),
			station_groups.id, station_groups.name, station_groups.model, station_groups.multiplier,
			station_group_secrets.ciphertext, (relay_group_bindings.group_id IS NOT NULL OR station_generation_settings.base_url IS NOT NULL),
			COALESCE(relay_group_bindings.unavailable, 0), COALESCE(relay_connections.provider, '')
			FROM stations JOIN station_groups ON stations.id = station_groups.station_id
			JOIN station_group_secrets ON station_groups.id = station_group_secrets.group_id
			LEFT JOIN station_generation_settings ON station_generation_settings.station_id = stations.id
			LEFT JOIN relay_group_bindings ON station_groups.id = relay_group_bindings.group_id
			LEFT JOIN relay_connections ON relay_connections.station_id = stations.id
			WHERE station_groups.active = 1 AND (`+strings.Join(conditions, " OR ")+`) FOR UPDATE`, arguments...)
		if err != nil {
			return err
		}
		type runGroup struct {
			stationID   int64
			station     string
			baseURL     string
			groupID     int64
			name        string
			model       string
			multiplier  float64
			sealed      []byte
			relay       bool
			unavailable bool
			provider    string
		}
		found := make(map[groupTarget]runGroup, len(uniqueTargets))
		for rows.Next() {
			var group runGroup
			if err := rows.Scan(&group.stationID, &group.station, &group.baseURL, &group.groupID,
				&group.name, &group.model, &group.multiplier, &group.sealed, &group.relay, &group.unavailable, &group.provider); err != nil {
				rows.Close()
				return err
			}
			found[groupTarget{group.stationID, group.groupID}] = group
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if len(found) != len(uniqueTargets) {
			return validationError("指定分组不存在或已停用。")
		}
		for _, target := range targets {
			group := found[groupTarget{target.StationID, target.GroupID}]
			if target.ExpectedModel != nil && *target.ExpectedModel != group.model {
				return validationError("分组模型已更改，请刷新页面后在当前模型所在行重新生成。")
			}
		}
		// The scheduler row serializes admission before this transaction takes a snapshot.
		for _, target := range uniqueTargets {
			var fingerprintActive bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM model_fingerprint_runs
				WHERE group_id = ? AND status IN ('queued','running'))`, target.groupID).Scan(&fingerprintActive); err != nil {
				return err
			}
			if fingerprintActive {
				return errGroupRunActive
			}
		}
		var existingID int64
		placeholders := strings.Repeat("?,", len(groupIDs)-1) + "?"
		err = tx.QueryRowContext(ctx, `SELECT runs.id FROM run_groups JOIN runs ON runs.id = run_groups.run_id
			WHERE runs.status = 'running' AND run_groups.group_id IN (`+placeholders+`) LIMIT 1`, groupIDs...).Scan(&existingID)
		if err == nil {
			if len(uniqueTargets) != 1 || detectionModel != "" {
				return errGroupRunActive
			}
			runIDs = append(runIDs, existingID)
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if detectionModel != "" {
			timeouts, err = loadDetectionTimeoutSettings(ctx, tx, s.nodeID)
			if err != nil {
				return err
			}
		}
		createdAt := time.Now().UTC().Format("2006-01-02T15:04:05.000-07:00")
		for _, target := range uniqueTargets {
			group := found[target]
			if group.unavailable {
				return errRelayGroupUnavailable
			}
			if automaticID != 0 && group.relay {
				if err := checkPelicanRelayModel(ctx, tx, group.groupID, detectionModel); err != nil {
					return err
				}
			}
			if detectionModel != "" {
				group.model = detectionModel
			}
			if err := validateGPTModel(group.model); err != nil {
				return err
			}
			apiKey, err := s.decryptGroupKey(group.groupID, group.sealed)
			if err != nil {
				return err
			}
			snap, err := s.siteEgressNode(ctx, tx, group.stationID)
			if err != nil {
				return err
			}
			egress, proxyName := snap.mode(), snap.name
			result, err := tx.ExecContext(ctx, `INSERT INTO runs (station_id, station_name, base_url, model, created_at, status)
				VALUES (?, ?, ?, ?, ?, 'running')`, group.stationID, group.station, group.baseURL, group.model, createdAt)
			if err != nil {
				return err
			}
			runID, err := result.LastInsertId()
			if err != nil {
				return err
			}
			var priceJSON any
			var priceData []byte
			if err := tx.QueryRowContext(ctx, "SELECT data FROM official_model_prices WHERE model=?", priceModel(group.model)).Scan(&priceData); err == nil {
				var current modelPrice
				if json.Unmarshal(priceData, &current) == nil && current.Active != nil {
					encoded, marshalErr := json.Marshal(current.Active)
					if marshalErr != nil {
						return marshalErr
					}
					priceJSON = string(encoded)
				}
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO run_request_details(run_id,automatic,node_name,egress_mode,proxy_name,price_json) VALUES(?,?,?,?,?,?)`, runID, automaticID != 0, s.node, egress, proxyName, priceJSON); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO run_groups (run_id, group_id, group_name, multiplier)
				VALUES (?, ?, ?, ?)`, runID, group.groupID, group.name, group.multiplier); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO run_owners (run_id, instance_id) VALUES (?, ?)`, runID, s.instanceID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO generation_jobs (group_id, run_id, instance_id, phase)
				VALUES (?, ?, ?, 'queued') ON DUPLICATE KEY UPDATE run_id = ?, instance_id = ?, phase = 'queued'`,
				group.groupID, runID, s.instanceID, runID, s.instanceID); err != nil {
				return err
			}
			if automaticID != 0 {
				if _, err := tx.ExecContext(ctx, "UPDATE auto_pelican_targets SET run_id = ?, instance_id = ? WHERE id = ?", runID, s.instanceID, automaticID); err != nil {
					return err
				}
				if err := startPelicanRun(ctx, tx, runID); err != nil {
					return err
				}
				if err := setPelicanNotificationTrigger(ctx, tx, runID); err != nil {
					return err
				}
			}
			runIDs = append(runIDs, runID)
			tasks = append(tasks, runTask{
				id: runID, stationID: group.stationID, groupID: group.groupID, baseURL: group.baseURL, model: group.model,
				apiKey: apiKey, relay: group.relay, requestIDHeader: billingRequestIDHeader(group.provider),
				route: snap, owner: s,
				totalTimeout: timeouts.Total, idleTimeout: timeouts.Idle, autoRetries: autoRetries, autoGeneration: autoGeneration,
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, task := range tasks {
		if automaticID != 0 {
			s.group.Go(func() { s.completeRun(task) })
			continue
		}
		s.pendingTasks[task.id] = task
	}
	if automaticID == 0 {
		s.wakeScheduler()
	}
	return runIDs, nil
}
