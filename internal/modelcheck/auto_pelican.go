package modelcheck

import (
	"context"
	"database/sql"
	"time"
)

type autoPelicanSettings struct {
	Enabled         bool  `json:"auto_pelican_enabled"`
	IntervalMinutes int   `json:"auto_pelican_interval_minutes"`
	NextCheckMS     int64 `json:"auto_pelican_next_check_ms"`
}

func (settings autoPelicanSettings) intervalMS() int64 {
	return int64(settings.IntervalMinutes) * time.Minute.Milliseconds()
}

func lockAutoPelican(ctx context.Context, tx *sql.Tx) (autoPelicanSettings, error) {
	var settings autoPelicanSettings
	err := tx.QueryRowContext(ctx, `SELECT enabled, interval_minutes, next_check_ms
  FROM auto_pelican_settings WHERE id = 1 FOR UPDATE`).Scan(&settings.Enabled, &settings.IntervalMinutes, &settings.NextCheckMS)
	return settings, err
}

func saveAutoPelican(ctx context.Context, tx *sql.Tx, settings autoPelicanSettings) error {
	if settings.IntervalMinutes < 5 || settings.IntervalMinutes > 1440 {
		return validationError("自动鹈鹕测试检查间隔必须为 5–1440 分钟。")
	}
	if err := lockGenerationScheduler(ctx, tx); err != nil {
		return err
	}
	previous, err := lockAutoPelican(ctx, tx)
	if err != nil {
		return err
	}
	if previous.Enabled == settings.Enabled && previous.IntervalMinutes == settings.IntervalMinutes {
		return nil
	}
	if !settings.Enabled {
		if err := cancelQueuedAutoPelican(ctx, tx); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE auto_pelican_settings SET enabled = ?, interval_minutes = ?,
  next_check_ms = IF(?, CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3)) * 1000 AS SIGNED) + ?, 0) WHERE id = 1`,
		settings.Enabled, settings.IntervalMinutes, settings.Enabled, settings.intervalMS())
	return err
}
