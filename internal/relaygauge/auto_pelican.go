package relaygauge

import (
	"context"
	"database/sql"
)

type autoPelicanSettings struct {
	Enabled          bool   `json:"auto_pelican_enabled"`
	ValidityMinutes  int    `json:"auto_pelican_validity_minutes"`
	CooldownMinutes  int    `json:"auto_pelican_cooldown_minutes"`
	PassSlowdown     bool   `json:"auto_pelican_pass_slowdown"`
	PendingLimit     bool   `json:"auto_pelican_pending_limit"`
	RecoveryEnabled  bool   `json:"auto_pelican_recovery_enabled"`
	RequestThreshold uint32 `json:"auto_pelican_request_threshold"`
	RetryCount       int    `json:"auto_pelican_retry_count"`
	Generation       uint64 `json:"-"`
	enabledSet       bool
	retryCountSet    bool
	passSlowdownSet  bool
	pendingLimitSet  bool
	recoverySet      bool
}

const maxAutoPelicanRetryCount = 10

const (
	maxPelicanValidity = 1440
	invalidValidity    = "检测有效期必须为 5–1440 分钟。"
	invalidCooldown    = "最小冷却时间须至少为 1 分钟且不能超过检测有效期。"
)

func validPelicanValidity(minutes int) bool {
	return minutes >= 5 && minutes <= maxPelicanValidity
}

func validPelicanCooldown(minutes, validity int) bool {
	if validity == 0 {
		validity = maxPelicanValidity
	}
	return minutes >= 1 && minutes <= validity
}

const pelicanSettingsSQL = `SELECT a.enabled,r.request_threshold,r.retry_count,g.generation,p.validity_minutes,p.cooldown_minutes,
	v.pass_slowdown,v.pending_limit,c.enabled FROM auto_pelican_settings a
	JOIN auto_pelican_request_settings r ON r.id=1 JOIN auto_pelican_generations g ON g.id=1
	JOIN pelican_trigger_settings p ON p.id=1 JOIN pelican_review_settings v ON v.id=1
	JOIN pelican_recovery_settings c ON c.id=1 WHERE a.id=1`

func readAutoPelican(ctx context.Context, tx *sql.Tx, lock bool) (autoPelicanSettings, error) {
	query := pelicanSettingsSQL
	if lock {
		query += " FOR UPDATE"
	}
	var settings autoPelicanSettings
	err := tx.QueryRowContext(ctx, query).Scan(&settings.Enabled, &settings.RequestThreshold,
		&settings.RetryCount, &settings.Generation, &settings.ValidityMinutes, &settings.CooldownMinutes,
		&settings.PassSlowdown, &settings.PendingLimit, &settings.RecoveryEnabled)
	return settings, err
}

func lockAutoPelican(ctx context.Context, tx *sql.Tx) (autoPelicanSettings, error) {
	return readAutoPelican(ctx, tx, true)
}

func saveAutoPelican(ctx context.Context, tx *sql.Tx, settings autoPelicanSettings) error {
	if err := lockGenerationScheduler(ctx, tx); err != nil {
		return err
	}
	previous, err := lockAutoPelican(ctx, tx)
	if err != nil {
		return err
	}
	if !settings.enabledSet {
		settings.Enabled = previous.Enabled
	}
	if settings.RequestThreshold == 0 {
		settings.RequestThreshold = previous.RequestThreshold
	}
	if !settings.retryCountSet {
		settings.RetryCount = previous.RetryCount
	}
	if settings.RetryCount < 0 || settings.RetryCount > maxAutoPelicanRetryCount {
		return validationError("自动鹈鹕测试失败重试次数必须为 0–10 次。")
	}
	if settings.ValidityMinutes == 0 {
		settings.ValidityMinutes = previous.ValidityMinutes
	}
	if settings.CooldownMinutes == 0 {
		settings.CooldownMinutes = previous.CooldownMinutes
	}
	if !validPelicanValidity(settings.ValidityMinutes) {
		return validationError(invalidValidity)
	}
	if !validPelicanCooldown(settings.CooldownMinutes, settings.ValidityMinutes) {
		return validationError(invalidCooldown)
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
	if previous.Enabled && !settings.Enabled {
		if err := cancelQueuedAutoPelican(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE auto_pelican_generations SET generation = generation + 1 WHERE id = 1"); err != nil {
			return err
		}
	}
	if previous.Enabled != settings.Enabled {
		if _, err := tx.ExecContext(ctx, `UPDATE auto_pelican_settings SET enabled=? WHERE id=1`, settings.Enabled); err != nil {
			return err
		}
	}
	if previous.RequestThreshold != settings.RequestThreshold || previous.RetryCount != settings.RetryCount {
		_, err = tx.ExecContext(ctx, `UPDATE auto_pelican_request_settings SET request_threshold=?,retry_count=? WHERE id=1`, settings.RequestThreshold, settings.RetryCount)
	}
	return err
}

func countAutoPelicanRequest(ctx context.Context, tx *sql.Tx, target detectionTarget) (bool, error) {
	if err := lockGenerationScheduler(ctx, tx); err != nil {
		return false, err
	}
	settings, err := lockAutoPelican(ctx, tx)
	if err != nil || !settings.Enabled {
		return false, err
	}
	return countPelicanSuccess(ctx, tx, target, settings)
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
