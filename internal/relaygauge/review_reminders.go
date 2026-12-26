package relaygauge

import (
	"context"
	"database/sql"
	"time"
)

const reviewReminderQueueSchema = `CREATE TABLE IF NOT EXISTS review_reminders (
	run_id BIGINT NOT NULL PRIMARY KEY,
	generated_ms BIGINT NOT NULL,
	KEY review_reminders_generated (generated_ms)
) ENGINE=InnoDB`

func scheduleReviewReminder(ctx context.Context, tx *sql.Tx, runID int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO review_reminders(run_id,generated_ms)
		SELECT source_id,UNIX_TIMESTAMP(created_at)*1000 FROM workspace_notifications
		JOIN review_reminder_settings settings ON settings.id=1 AND settings.enabled
		WHERE kind='detection' AND source_id=?`, runID)
	return err
}

func (s *store) processReviewReminders(now time.Time) error {
	var clock any
	if !now.IsZero() {
		clock = now.UnixMilli()
	}
	for range notificationPageSize {
		var found, notify bool
		err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
			var runID, generatedMS, minutes int64
			err := tx.QueryRowContext(ctx, `SELECT run_id,generated_ms,interval_minutes FROM review_reminders
				JOIN review_reminder_settings settings ON settings.id=1 AND settings.enabled
				WHERE generated_ms <= COALESCE(?,UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000) - interval_minutes*60000
				ORDER BY generated_ms,run_id LIMIT 1`, clock).Scan(&runID, &generatedMS, &minutes)
			if err == sql.ErrNoRows {
				return nil
			}
			if err != nil {
				return err
			}
			found = true
			var active bool
			generated := time.UnixMilli(generatedMS).UTC()
			err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM runs work
				JOIN run_groups grp ON grp.run_id=work.id
				JOIN codex_relay_requests req ON req.group_id=grp.group_id AND BINARY req.model=BINARY work.model
				JOIN codex_relay_request_stations station ON station.request_id=req.id AND station.station_id=work.station_id
				JOIN codex_relay_cli_requests cli ON cli.request_id=req.id
				WHERE work.id=? AND req.status='success' AND req.finished_at>? AND req.finished_at<=?)`,
				runID, generated, generated.Add(time.Duration(minutes)*time.Minute)).Scan(&active)
			if err != nil {
				return err
			}
			if err := lockGenerationScheduler(ctx, tx); err != nil {
				return err
			}
			result, err := tx.ExecContext(ctx, `DELETE pending FROM review_reminders pending
				JOIN review_reminder_settings settings ON settings.id=1 AND settings.enabled
				WHERE pending.run_id=? AND settings.interval_minutes=?`, runID, minutes)
			if err != nil {
				return err
			}
			if changed, err := result.RowsAffected(); err != nil || changed == 0 || !active {
				return err
			}
			notify = true
			return notifyReviewReminder(ctx, tx, runID)
		})
		if err != nil || !found {
			return err
		}
		if notify {
			signalBackground(s.feishuWake)
		}
	}
	return nil
}

func (s *store) reminderTick() (time.Time, error) {
	start := time.Now()
	var delay sql.NullInt64
	err := s.withConnection(func(ctx context.Context, c *sql.Conn) error {
		return c.QueryRowContext(ctx, `SELECT IF(enabled,(SELECT MIN(generated_ms) FROM review_reminders)+interval_minutes*60000-CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS SIGNED),NULL) FROM review_reminder_settings WHERE id=1`).Scan(&delay)
	})
	if err != nil || !delay.Valid {
		return time.Time{}, err
	}
	if delay.Int64 > 0 {
		return start.Add(time.Duration(delay.Int64) * time.Millisecond), nil
	}
	if err := s.processReviewReminders(time.Time{}); err != nil {
		return time.Time{}, err
	}
	return time.Now(), nil
}
