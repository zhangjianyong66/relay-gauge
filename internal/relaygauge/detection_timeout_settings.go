package relaygauge

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

const (
	minDetectionTotalTimeout = time.Minute
	maxDetectionTotalTimeout = time.Hour
	minDetectionIdleTimeout  = 10 * time.Second
	maxDetectionIdleTimeout  = 10 * time.Minute
)

var defaultDetectionTimeoutSettings = detectionTimeoutSettings{
	Total: 10 * time.Minute,
	Idle:  2 * time.Minute,
}

type detectionTimeoutSettings struct {
	Total time.Duration
	Idle  time.Duration
}

type detectionTimeoutSettingsView struct {
	TotalTimeoutMS int64 `json:"total_timeout_ms"`
	IdleTimeoutMS  int64 `json:"idle_timeout_ms"`
}

func detectionTimeoutSettingsResponse(settings detectionTimeoutSettings) detectionTimeoutSettingsView {
	return detectionTimeoutSettingsView{
		TotalTimeoutMS: settings.Total.Milliseconds(),
		IdleTimeoutMS:  settings.Idle.Milliseconds(),
	}
}

func detectionTimeoutSettingsFromMilliseconds(view detectionTimeoutSettingsView) (detectionTimeoutSettings, error) {
	if view.TotalTimeoutMS < minDetectionTotalTimeout.Milliseconds() || view.TotalTimeoutMS > maxDetectionTotalTimeout.Milliseconds() ||
		view.IdleTimeoutMS < minDetectionIdleTimeout.Milliseconds() || view.IdleTimeoutMS > maxDetectionIdleTimeout.Milliseconds() {
		return detectionTimeoutSettings{}, validationError("检测生成时限超出允许范围。")
	}
	return detectionTimeoutSettings{
		Total: time.Duration(view.TotalTimeoutMS) * time.Millisecond,
		Idle:  time.Duration(view.IdleTimeoutMS) * time.Millisecond,
	}, nil
}

func validateDetectionTimeoutSettings(settings detectionTimeoutSettings) error {
	if settings.Total < minDetectionTotalTimeout || settings.Total > maxDetectionTotalTimeout {
		return validationError("检测生成总时限须为 1–60 分钟。")
	}
	if settings.Idle < minDetectionIdleTimeout || settings.Idle > maxDetectionIdleTimeout {
		return validationError("检测生成无流时限须为 10 秒–10 分钟。")
	}
	return nil
}

func loadDetectionTimeoutSettings(ctx context.Context, tx *sql.Tx, nodeID string) (detectionTimeoutSettings, error) {
	settings := defaultDetectionTimeoutSettings
	var totalMS, idleMS int64
	err := tx.QueryRowContext(ctx, `SELECT total_timeout_ms, idle_timeout_ms
		FROM detection_timeout_settings WHERE node_id = ?`, nodeID).Scan(&totalMS, &idleMS)
	if errors.Is(err, sql.ErrNoRows) {
		return settings, nil
	}
	if err != nil {
		return settings, err
	}
	settings.Total = time.Duration(totalMS) * time.Millisecond
	settings.Idle = time.Duration(idleMS) * time.Millisecond
	return settings, validateDetectionTimeoutSettings(settings)
}

func (s *store) loadDetectionTimeoutSettings() (detectionTimeoutSettings, error) {
	var settings detectionTimeoutSettings
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var err error
		settings, err = loadDetectionTimeoutSettings(ctx, tx, s.nodeID)
		return err
	})
	return settings, err
}

func (s *store) saveDetectionTimeoutSettings(settings detectionTimeoutSettings) (detectionTimeoutSettings, error) {
	if err := validateDetectionTimeoutSettings(settings); err != nil {
		return detectionTimeoutSettings{}, err
	}
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO detection_timeout_settings
			(node_id, total_timeout_ms, idle_timeout_ms) VALUES (?, ?, ?)
			ON DUPLICATE KEY UPDATE total_timeout_ms = ?, idle_timeout_ms = ?`,
			s.nodeID, settings.Total.Milliseconds(), settings.Idle.Milliseconds(),
			settings.Total.Milliseconds(), settings.Idle.Milliseconds())
		return err
	})
	return settings, err
}
