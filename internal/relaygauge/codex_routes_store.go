package relaygauge

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"time"
)

type responsesRoute struct {
	Model    string                `json:"model"`
	GroupID  int64                 `json:"group_id"`
	Channels []responsesRouteGroup `json:"channels,omitempty"`
}

type responsesRouteGroup struct {
	GroupID      int64  `json:"group_id"`
	Position     int    `json:"position"`
	StationID    int64  `json:"station_id"`
	StationName  string `json:"station_name"`
	GroupName    string `json:"group_name"`
	Status       string `json:"status"`
	FreezeReason string `json:"freeze_reason,omitempty"`
	FrozenUntil  string `json:"frozen_until,omitempty"`
}

func (s *store) listResponsesRoutes() ([]responsesRoute, error) {
	items := make([]responsesRoute, 0)
	err := s.withConnection(func(ctx context.Context, conn *sql.Conn) error {
		var data []byte
		err := conn.QueryRowContext(ctx, "SELECT routes_json FROM codex_model_routes WHERE id = 1").Scan(&data)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		channels, err := loadCodexRouteChannels(ctx, conn, data)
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
			for position, groupID := range list {
				var channel responsesRouteGroup
				var frozenUntil sql.NullTime
				err := conn.QueryRowContext(ctx, `SELECT g.id, s.id, s.name, g.name,
					COALESCE(h.frozen_until, NULL), COALESCE(h.freeze_reason, '')
					FROM station_groups g JOIN stations s ON s.id=g.station_id
					LEFT JOIN codex_model_route_health h ON h.model=? AND h.group_id=g.id
					WHERE g.id=?`, model, groupID).Scan(&channel.GroupID, &channel.StationID,
					&channel.StationName, &channel.GroupName, &frozenUntil, &channel.FreezeReason)
				if errors.Is(err, sql.ErrNoRows) {
					channel.GroupID = groupID
				} else if err != nil {
					return err
				}
				channel.Position = position + 1
				if frozenUntil.Valid && frozenUntil.Time.After(time.Now().UTC()) {
					channel.Status = "frozen"
					channel.FrozenUntil = frozenUntil.Time.UTC().Format(time.RFC3339Nano)
				} else {
					channel.Status = "available"
				}
				item.Channels = append(item.Channels, channel)
			}
			items = append(items, item)
		}
		return nil
	})
	return items, err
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
