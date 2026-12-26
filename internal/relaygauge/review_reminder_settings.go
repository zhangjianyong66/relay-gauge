package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
)

const reviewReminderSettingsSchema = `CREATE TABLE IF NOT EXISTS review_reminder_settings (
	id TINYINT NOT NULL PRIMARY KEY,
	enabled BOOLEAN NOT NULL DEFAULT TRUE,
	interval_minutes INT NOT NULL DEFAULT 15
) ENGINE=InnoDB`

type reviewReminderSettings struct {
	Enabled         bool `json:"enabled"`
	IntervalMinutes int  `json:"interval_minutes"`
}

func (h *benchmarkHandler) reviewReminderSettings(w http.ResponseWriter, data map[string]json.RawMessage) {
	if h.workspace == nil {
		writeStoreResult(w, http.StatusOK, nil, errStoreUnavailable)
		return
	}
	var settings reviewReminderSettings
	if data != nil {
		var enabled *bool
		if len(data) != 2 || json.Unmarshal(data["enabled"], &enabled) != nil || enabled == nil ||
			json.Unmarshal(data["interval_minutes"], &settings.IntervalMinutes) != nil || settings.IntervalMinutes < 1 || settings.IntervalMinutes > 1440 {
			writeError(w, http.StatusBadRequest, "请设置补提醒开关和 1–1440 分钟的整数间隔。")
			return
		}
		settings.Enabled = *enabled
	}
	err := h.workspace.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if data == nil {
			return tx.QueryRowContext(ctx, `SELECT enabled,interval_minutes FROM review_reminder_settings WHERE id=1`).
				Scan(&settings.Enabled, &settings.IntervalMinutes)
		}
		if err := lockGenerationScheduler(ctx, tx); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE review_reminder_settings SET enabled=?,interval_minutes=? WHERE id=1`,
			settings.Enabled, settings.IntervalMinutes)
		if err == nil && !settings.Enabled {
			_, err = tx.ExecContext(ctx, `DELETE FROM review_reminders`)
		}
		return err
	})
	if data != nil && err == nil {
		signalBackground(h.workspace.reminderWake)
	}
	writeStoreResult(w, http.StatusOK, settings, err)
}
