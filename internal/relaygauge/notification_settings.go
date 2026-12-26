package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"slices"
)

var defaultNotificationEvents = []string{"first", "expired", "count", "recovery", "auto_failed", "quality_paused", "recovery_exhausted"}

type notificationSubscription struct {
	Enabled bool     `json:"enabled"`
	Events  []string `json:"events"`
}

func (sub notificationSubscription) Accepts(event string) bool {
	return sub.Enabled && slices.Contains(sub.Events, event)
}

func (sub notificationSubscription) deliveryEvent(item notification) string {
	if item.Kind == "inherited_review" || item.Result == "success" && !item.Pending {
		return ""
	}
	if sub.Accepts(item.Event) {
		return item.Event
	}
	if item.Result == "success" {
		for _, reason := range item.Run.PelicanReasons {
			if sub.Accepts(reason) {
				return reason
			}
		}
	}
	return ""
}

func (s *store) notificationSubscription(channel string) (notificationSubscription, error) {
	var sub notificationSubscription
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var events []byte
		err := tx.QueryRowContext(ctx, `SELECT enabled,events_json FROM notification_subscriptions WHERE channel=?`, channel).Scan(&sub.Enabled, &events)
		if err == sql.ErrNoRows {
			sub.Events = slices.Clone(defaultNotificationEvents)
			return nil
		}
		if err != nil {
			return err
		}
		return json.Unmarshal(events, &sub.Events)
	})
	return sub, err
}

func (s *store) saveNotificationSubscription(channel string, sub notificationSubscription) error {
	if channel != "browser" && channel != "feishu" {
		return validationError("通知渠道无效。")
	}
	for index, event := range sub.Events {
		if slices.Contains(sub.Events[:index], event) || (!slices.Contains(defaultNotificationEvents, event) && event != "manual" && event != "manual_failed") {
			return validationError("通知事件无效或重复。")
		}
	}
	events, err := json.Marshal(sub.Events)
	if err != nil {
		return err
	}
	err = s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if channel == "feishu" {
			if err := prepareFeishuSubscription(ctx, tx, sub.Enabled); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO notification_subscriptions(channel,enabled,events_json) VALUES (?,?,?)
			ON DUPLICATE KEY UPDATE enabled=?, events_json=?`, channel, sub.Enabled, events, sub.Enabled, events)
		return err
	})
	if err == nil && channel == "feishu" {
		signalBackground(s.feishuWake)
	}
	return err
}

func (h *benchmarkHandler) notificationSettings(w http.ResponseWriter, data map[string]json.RawMessage) {
	if h.workspace == nil {
		writeStoreResult(w, http.StatusOK, nil, errStoreUnavailable)
		return
	}
	if data != nil {
		var channel string
		var enabled *bool
		var sub notificationSubscription
		if json.Unmarshal(data["channel"], &channel) != nil || json.Unmarshal(data["enabled"], &enabled) != nil || enabled == nil ||
			json.Unmarshal(data["events"], &sub.Events) != nil || sub.Events == nil {
			writeError(w, http.StatusBadRequest, "通知设置无效。")
			return
		}
		sub.Enabled = *enabled
		writeStoreResult(w, http.StatusOK, sub, h.workspace.saveNotificationSubscription(channel, sub))
		return
	}
	settings := make(map[string]notificationSubscription)
	for _, channel := range []string{"browser", "feishu"} {
		sub, err := h.workspace.notificationSubscription(channel)
		if err != nil {
			writeStoreResult(w, http.StatusOK, nil, err)
			return
		}
		settings[channel] = sub
	}
	writeJSON(w, http.StatusOK, settings)
}
