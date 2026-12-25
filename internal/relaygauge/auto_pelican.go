package relaygauge

import (
	"context"
	"database/sql"
	"time"
)

type autoPelicanSettings struct {
	Enabled          bool   `json:"auto_pelican_enabled"`
	IntervalMinutes  int    `json:"auto_pelican_interval_minutes"`
	ValidityMinutes  int    `json:"auto_pelican_validity_minutes"`
	CooldownMinutes  int    `json:"auto_pelican_cooldown_minutes"`
	PassSlowdown     bool   `json:"auto_pelican_pass_slowdown"`
	PendingLimit     bool   `json:"auto_pelican_pending_limit"`
	RecoveryEnabled  bool   `json:"auto_pelican_recovery_enabled"`
	NextCheckMS      int64  `json:"auto_pelican_next_check_ms"`
	Mode             string `json:"auto_pelican_mode"`
	RequestThreshold uint32 `json:"auto_pelican_request_threshold"`
	RetryCount       int    `json:"auto_pelican_retry_count"`
	requestCount     int64
	Generation       uint64 `json:"-"`
	retryCountSet    bool
	passSlowdownSet  bool
	pendingLimitSet  bool
	recoverySet      bool
}

const (
	autoPelicanModeTime      = "time"
	autoPelicanModeRequests  = "requests"
	autoPelicanModeCombined  = "combined"
	maxAutoPelicanRetryCount = 10
)

func (settings autoPelicanSettings) validTrigger() bool {
	return (settings.Mode == autoPelicanModeTime || settings.Mode == autoPelicanModeRequests || settings.Mode == autoPelicanModeCombined) && settings.RequestThreshold > 0
}

func (settings autoPelicanSettings) intervalMS() int64 {
	return int64(settings.IntervalMinutes) * time.Minute.Milliseconds()
}

func lockAutoPelican(ctx context.Context, tx *sql.Tx) (autoPelicanSettings, error) {
	var settings autoPelicanSettings
	err := tx.QueryRowContext(ctx, `SELECT a.enabled, a.interval_minutes, a.next_check_ms,
  r.mode, r.request_threshold, r.retry_count, r.request_count, g.generation, p.validity_minutes, p.cooldown_minutes,
  v.pass_slowdown, v.pending_limit, c.enabled
  FROM auto_pelican_settings a JOIN auto_pelican_request_settings r ON r.id = 1
	  JOIN auto_pelican_generations g ON g.id = 1
	  JOIN pelican_trigger_settings p ON p.id = 1
	  JOIN pelican_review_settings v ON v.id = 1
	  JOIN pelican_recovery_settings c ON c.id = 1
  WHERE a.id = 1 FOR UPDATE`).Scan(&settings.Enabled, &settings.IntervalMinutes, &settings.NextCheckMS,
		&settings.Mode, &settings.RequestThreshold, &settings.RetryCount, &settings.requestCount, &settings.Generation,
		&settings.ValidityMinutes, &settings.CooldownMinutes, &settings.PassSlowdown, &settings.PendingLimit, &settings.RecoveryEnabled)
	return settings, err
}

func saveAutoPelican(ctx context.Context, tx *sql.Tx, settings autoPelicanSettings) error {
	if err := lockGenerationScheduler(ctx, tx); err != nil {
		return err
	}
	previous, err := lockAutoPelican(ctx, tx)
	if err != nil {
		return err
	}
	if settings.Mode == autoPelicanModeCombined && settings.IntervalMinutes == 0 {
		settings.IntervalMinutes = previous.IntervalMinutes
	} else if settings.IntervalMinutes == 0 && (settings.retryCountSet || settings.ValidityMinutes != 0 ||
		settings.CooldownMinutes != 0 || settings.passSlowdownSet || settings.pendingLimitSet || settings.recoverySet) {
		settings.Enabled = previous.Enabled
		settings.IntervalMinutes = previous.IntervalMinutes
	}
	if settings.IntervalMinutes < 5 || settings.IntervalMinutes > 1440 {
		return validationError("自动鹈鹕测试检查间隔必须为 5–1440 分钟。")
	}
	if settings.Mode == "" && settings.RequestThreshold == 0 {
		settings.Mode = previous.Mode
		settings.RequestThreshold = previous.RequestThreshold
	}
	if !settings.retryCountSet {
		settings.RetryCount = previous.RetryCount
	}
	if settings.RetryCount < 0 || settings.RetryCount > maxAutoPelicanRetryCount {
		return validationError("自动鹈鹕测试失败重试次数必须为 0–10 次。")
	}
	if !settings.validTrigger() {
		return validationError("请指定有效的自动鹈鹕测试触发模式和正整数请求次数阈值。")
	}
	if settings.ValidityMinutes == 0 {
		settings.ValidityMinutes = previous.ValidityMinutes
	}
	if settings.CooldownMinutes == 0 {
		settings.CooldownMinutes = previous.CooldownMinutes
	}
	if settings.ValidityMinutes < 5 || settings.ValidityMinutes > 1440 {
		return validationError("检测有效期必须为 5–1440 分钟。")
	}
	if settings.CooldownMinutes < 1 || settings.CooldownMinutes > settings.ValidityMinutes {
		return validationError("最小冷却时间须至少为 1 分钟且不能超过检测有效期。")
	}
	if settings.ValidityMinutes != previous.ValidityMinutes || settings.CooldownMinutes != previous.CooldownMinutes {
		if _, err := tx.ExecContext(ctx, `UPDATE pelican_trigger_settings SET validity_minutes=?, cooldown_minutes=? WHERE id=1`,
			settings.ValidityMinutes, settings.CooldownMinutes); err != nil {
			return err
		}
	}
	if settings.recoverySet && settings.RecoveryEnabled != previous.RecoveryEnabled {
		if _, err := tx.ExecContext(ctx, `UPDATE pelican_recovery_settings SET enabled=? WHERE id=1`, settings.RecoveryEnabled); err != nil {
			return err
		}
		if !settings.RecoveryEnabled {
			if err := cancelQueuedRecoveries(ctx, tx); err != nil {
				return err
			}
		}
	}
	if !settings.passSlowdownSet {
		settings.PassSlowdown = previous.PassSlowdown
	}
	if !settings.pendingLimitSet {
		settings.PendingLimit = previous.PendingLimit
	}
	if settings.PassSlowdown != previous.PassSlowdown || settings.PendingLimit != previous.PendingLimit {
		if _, err := tx.ExecContext(ctx, `UPDATE pelican_review_settings SET pass_slowdown=?, pending_limit=? WHERE id=1`,
			settings.PassSlowdown, settings.PendingLimit); err != nil {
			return err
		}
	}
	modeChanged := previous.Enabled != settings.Enabled || previous.Mode != settings.Mode
	resetTimer := modeChanged || previous.IntervalMinutes != settings.IntervalMinutes
	resetRequests := modeChanged || previous.RequestThreshold != settings.RequestThreshold
	if !resetTimer && !resetRequests && previous.RetryCount == settings.RetryCount {
		return nil
	}
	switchRules := (previous.Mode == autoPelicanModeCombined) != (settings.Mode == autoPelicanModeCombined)
	if previous.Enabled && (!settings.Enabled || switchRules) {
		if err := cancelQueuedAutoPelican(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE auto_pelican_generations SET generation = generation + 1 WHERE id = 1"); err != nil {
			return err
		}
	}
	if resetTimer {
		_, err = tx.ExecContext(ctx, `UPDATE auto_pelican_settings SET enabled = ?, interval_minutes = ?,
	  next_check_ms = IF(?, CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3)) * 1000 AS SIGNED) + ?, 0) WHERE id = 1`,
			settings.Enabled, settings.IntervalMinutes, settings.Enabled && settings.Mode == autoPelicanModeTime, settings.intervalMS())
		if err != nil {
			return err
		}
	}
	if resetRequests {
		if _, err := tx.ExecContext(ctx, "DELETE FROM auto_pelican_counted_requests"); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE auto_pelican_request_settings
		SET mode = ?, request_threshold = ?, retry_count = ?, request_count = IF(?, 0, request_count)
		WHERE id = 1`, settings.Mode, settings.RequestThreshold, settings.RetryCount, resetRequests)
	return err
}

func countAutoPelicanRequest(ctx context.Context, tx *sql.Tx, requestID string, target detectionTarget) (bool, error) {
	if err := lockGenerationScheduler(ctx, tx); err != nil {
		return false, err
	}
	settings, err := lockAutoPelican(ctx, tx)
	if err != nil || !settings.Enabled {
		return false, err
	}
	if settings.Mode == autoPelicanModeCombined {
		return countPelicanSuccess(ctx, tx, target, settings)
	}
	if settings.Mode != autoPelicanModeRequests {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO auto_pelican_counted_requests (request_id) VALUES (?)", requestID); err != nil {
		return false, err
	}
	_, err = tx.ExecContext(ctx, "UPDATE auto_pelican_request_settings SET request_count = request_count + 1 WHERE id = 1")
	return settings.requestCount+1 >= int64(settings.RequestThreshold), err
}

func (s *store) prepareAutoPelicanRetry(task runTask) bool {
	var allowed bool
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT a.enabled AND NOT EXISTS (
			SELECT 1 FROM relay_group_bindings WHERE group_id = ? AND unavailable = 1)
			FROM auto_pelican_settings a WHERE a.id = 1 FOR UPDATE`, task.groupID).Scan(&allowed); err != nil || !allowed {
			return err
		}
		var generation uint64
		if err := tx.QueryRowContext(ctx, "SELECT generation FROM auto_pelican_generations WHERE id = 1 FOR UPDATE").Scan(&generation); err != nil {
			return err
		}
		if generation != task.autoGeneration {
			allowed = false
			return nil
		}
		return clearGenerationProgress(ctx, tx, task.id)
	})
	return err == nil && allowed && s.ctx.Err() == nil
}
