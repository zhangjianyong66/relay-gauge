package relaygauge

import (
	"context"
	"database/sql"
	"time"
)

type autoPelicanSettings struct {
	Enabled          bool   `json:"auto_pelican_enabled"`
	IntervalMinutes  int    `json:"auto_pelican_interval_minutes"`
	NextCheckMS      int64  `json:"auto_pelican_next_check_ms"`
	Mode             string `json:"auto_pelican_mode"`
	RequestThreshold uint32 `json:"auto_pelican_request_threshold"`
	requestCount     int64
}

const (
	autoPelicanModeTime     = "time"
	autoPelicanModeRequests = "requests"
)

func (settings autoPelicanSettings) validTrigger() bool {
	return (settings.Mode == autoPelicanModeTime || settings.Mode == autoPelicanModeRequests) && settings.RequestThreshold > 0
}

func (settings autoPelicanSettings) intervalMS() int64 {
	return int64(settings.IntervalMinutes) * time.Minute.Milliseconds()
}

func lockAutoPelican(ctx context.Context, tx *sql.Tx) (autoPelicanSettings, error) {
	var settings autoPelicanSettings
	err := tx.QueryRowContext(ctx, `SELECT a.enabled, a.interval_minutes, a.next_check_ms,
  r.mode, r.request_threshold, r.request_count
  FROM auto_pelican_settings a JOIN auto_pelican_request_settings r ON r.id = 1
  WHERE a.id = 1 FOR UPDATE`).Scan(&settings.Enabled, &settings.IntervalMinutes, &settings.NextCheckMS,
		&settings.Mode, &settings.RequestThreshold, &settings.requestCount)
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
	if settings.Mode == "" && settings.RequestThreshold == 0 {
		settings.Mode = previous.Mode
		settings.RequestThreshold = previous.RequestThreshold
	}
	if !settings.validTrigger() {
		return validationError("请指定有效的自动鹈鹕测试触发模式和正整数请求次数阈值。")
	}
	if previous.Enabled == settings.Enabled && previous.IntervalMinutes == settings.IntervalMinutes &&
		previous.Mode == settings.Mode && previous.RequestThreshold == settings.RequestThreshold {
		return nil
	}
	if !settings.Enabled {
		if err := cancelQueuedAutoPelican(ctx, tx); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE auto_pelican_settings SET enabled = ?, interval_minutes = ?,
  next_check_ms = IF(?, CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3)) * 1000 AS SIGNED) + ?, 0) WHERE id = 1`,
		settings.Enabled, settings.IntervalMinutes, settings.Enabled && settings.Mode == autoPelicanModeTime, settings.intervalMS())
	if err != nil {
		return err
	}
	resetRequests := previous.Enabled != settings.Enabled || previous.Mode != settings.Mode || previous.RequestThreshold != settings.RequestThreshold
	if resetRequests {
		if _, err := tx.ExecContext(ctx, "DELETE FROM auto_pelican_counted_requests"); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE auto_pelican_request_settings
		SET mode = ?, request_threshold = ?, request_count = IF(?, 0, request_count)
		WHERE id = 1`, settings.Mode, settings.RequestThreshold, resetRequests)
	return err
}

func countAutoPelicanRequest(ctx context.Context, tx *sql.Tx, requestID string) (bool, error) {
	settings, err := lockAutoPelican(ctx, tx)
	if err != nil || !settings.Enabled || settings.Mode != autoPelicanModeRequests {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO auto_pelican_counted_requests (request_id) VALUES (?)", requestID); err != nil {
		return false, err
	}
	_, err = tx.ExecContext(ctx, "UPDATE auto_pelican_request_settings SET request_count = request_count + 1 WHERE id = 1")
	return settings.requestCount+1 >= int64(settings.RequestThreshold), err
}
