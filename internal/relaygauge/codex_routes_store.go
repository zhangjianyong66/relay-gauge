package relaygauge

import (
	"context"
	"database/sql"
	"maps"
	"slices"
)

type responsesRoute struct {
	Model           string                `json:"model"`
	GroupID         int64                 `json:"group_id"`
	Channels        []responsesRouteGroup `json:"channels,omitempty"`
	QualityStatus   string                `json:"quality_status"`
	StrictPaused    bool                  `json:"strict_paused"`
	SelectedGroupID int64                 `json:"selected_group_id,omitempty"`
}

type responsesRouteGroup struct {
	GroupID       int64         `json:"group_id"`
	Position      int           `json:"position"`
	StationID     int64         `json:"station_id"`
	StationName   string        `json:"station_name"`
	GroupName     string        `json:"group_name"`
	Status        string        `json:"status"`
	Judgment      string        `json:"judgment,omitempty"`
	OverrideUntil string        `json:"override_until,omitempty"`
	Recovery      *recoveryView `json:"recovery,omitempty"`
	judgedRunID   int64
	FreezeReason  string `json:"freeze_reason,omitempty"`
	FrozenUntil   string `json:"frozen_until,omitempty"`
}

func (s *store) listResponsesRoutes() ([]responsesRoute, error) {
	items, _, err := s.codexRouteOverview()
	return items, err
}

func (s *store) codexRouteOverview() ([]responsesRoute, codexQualitySettings, error) {
	items := make([]responsesRoute, 0)
	var quality codexQualitySettings
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var err error
		quality, err = readCodexQuality(ctx, tx)
		if err != nil {
			return err
		}
		var data []byte
		err = tx.QueryRowContext(ctx, "SELECT routes_json FROM codex_model_routes WHERE id = 1").Scan(&data)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		channels, err := loadCodexRouteChannels(ctx, tx, data)
		if err != nil || len(channels) == 0 {
			return err
		}
		judgments, err := routeJudgments(ctx, tx, "")
		if err != nil {
			return err
		}
		plans, err := recoveryOverview(ctx, tx)
		if err != nil {
			return err
		}
		models := slices.Sorted(maps.Keys(channels))
		for _, model := range models {
			list := channels[model]
			if len(list) == 0 {
				continue
			}
			item := responsesRoute{Model: model, GroupID: list[0]}
			item.Channels, err = s.routeCandidates(ctx, tx, model, list, judgments)
			if err != nil {
				return err
			}
			for index := range item.Channels {
				channel := &item.Channels[index]
				channel.Recovery = plans[detectionTarget{channel.StationID, channel.GroupID, model}]
			}
			choice, status := chooseCodexRoute(item.Channels, quality.Policy)
			_, strictStatus := chooseCodexRoute(item.Channels, qualityStrict)
			item.QualityStatus, item.SelectedGroupID = status, choice.GroupID
			item.StrictPaused = strictStatus == "paused"
			items = append(items, item)
		}
		return nil
	})
	return items, quality, err
}

func (s *store) deleteResponsesRoute(model string) error {
	if err := validateGPTModel(model); err != nil {
		return err
	}
	return s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		data, err := lockCodexModelRoutes(ctx, tx)
		if err != nil || data == nil {
			return err
		}
		channels, err := loadCodexRouteChannels(ctx, tx, data)
		if err != nil {
			return err
		}
		delete(channels, model)
		if err := writeCodexRouteChannels(ctx, tx, channels); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM codex_model_route_health WHERE model = ?", model)
		return err
	})
}
