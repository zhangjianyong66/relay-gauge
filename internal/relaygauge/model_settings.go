package relaygauge

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
)

func (s *store) loadDefaultGPTModel() (string, error) {
	var model string
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, "SELECT default_model FROM model_settings WHERE id = 1").Scan(&model)
		if errors.Is(err, sql.ErrNoRows) {
			model = initialDefaultGPTModel
			return nil
		}
		return err
	})
	return model, err
}

func (s *store) saveDefaultGPTModel(model string) (string, error) {
	model = strings.TrimSpace(model)
	if err := validateGPTModel(model); err != nil {
		return "", err
	}
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO model_settings (id, default_model) VALUES (1, ?)
			ON DUPLICATE KEY UPDATE default_model = ?`, model, model)
		return err
	})
	return model, err
}

func (s *store) saveGroupGPTModel(stationID, groupID int64, model string) (groupView, error) {
	if stationID <= 0 || groupID <= 0 {
		return groupView{}, validationError("站点或分组编号无效。")
	}
	if err := validateGPTModel(model); err != nil {
		return groupView{}, err
	}
	group := groupView{ID: groupID, Model: model}
	err := s.workbenchWrite(context.Background(), configChanged, func(ctx context.Context, tx *sql.Tx) error {
		var baseURL string
		err := tx.QueryRowContext(ctx, `SELECT stations.base_url, station_groups.name, station_groups.multiplier,
			COALESCE(relay_group_bindings.unavailable, 0)
			FROM stations JOIN station_groups ON stations.id = station_groups.station_id
			LEFT JOIN relay_group_bindings ON station_groups.id = relay_group_bindings.group_id
			WHERE stations.id = ? AND station_groups.id = ? AND station_groups.active = 1 FOR UPDATE`,
			stationID, groupID).Scan(&baseURL, &group.Name, &group.Multiplier, &group.RelayUnavailable)
		if errors.Is(err, sql.ErrNoRows) {
			return validationError("指定分组不存在。")
		}
		if err != nil {
			return err
		}
		if group.RelayUnavailable {
			return errRelayGroupUnavailable
		}
		group.Models, err = loadGroupModelCache(ctx, tx, groupID, baseURL)
		if err != nil {
			return err
		}
		if !slices.Contains(group.Models, model) {
			return validationError("分组模型列表中没有此 GPT 模型，请刷新列表后重试。")
		}
		if _, err := tx.ExecContext(ctx, `UPDATE station_groups SET model = ? WHERE id = ?`, model, groupID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE stations SET model = ? WHERE id = ? AND ? = (
			SELECT id FROM station_groups WHERE station_id = ? AND active = 1 ORDER BY position, id LIMIT 1
		)`, model, stationID, groupID, stationID)
		return err
	})
	return group, err
}
