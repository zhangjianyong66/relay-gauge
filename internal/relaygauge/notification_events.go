package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strconv"
)

func isNotificationTrigger(trigger string) bool {
	switch trigger {
	case "first", "expired", "count", "recovery":
		return true
	}
	return false
}

func setPelicanNotificationTrigger(ctx context.Context, tx *sql.Tx, runID int64) error {
	var data []byte
	err := tx.QueryRowContext(ctx, `SELECT reasons FROM pelican_demand_details WHERE run_id=?`, runID).Scan(&data)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	var reasons []string
	if err := json.Unmarshal(data, &reasons); err != nil {
		return err
	}
	reasons = slices.DeleteFunc(reasons, func(reason string) bool { return !isNotificationTrigger(reason) })
	if len(reasons) == 0 {
		return nil
	}
	if err := setNotificationTrigger(ctx, tx, runID, reasons[0]); err != nil || len(reasons) == 1 {
		return err
	}
	encoded, err := json.Marshal(reasons)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO notification_trigger_sets(run_id,reasons) VALUES (?,?)`, runID, string(encoded))
	return err
}

func setNotificationTrigger(ctx context.Context, tx *sql.Tx, runID int64, trigger string) error {
	if !isNotificationTrigger(trigger) {
		return validationError("检测触发原因无效。")
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO notification_triggers(run_id,reason) VALUES (?,?)`, runID, trigger)
	return err
}

func notifyQualityPaused(ctx context.Context, tx *sql.Tx, runID int64) error {
	claim, err := tx.ExecContext(ctx, `INSERT INTO codex_quality_pauses(model,source_id)
		SELECT r.model,r.id FROM runs r JOIN run_detection d ON d.run_id=r.id
		WHERE r.id=? AND d.judgment='fail' ON DUPLICATE KEY UPDATE source_id=source_id`, runID)
	if err != nil {
		return err
	}
	if created, err := claim.RowsAffected(); err != nil || created == 0 {
		return err
	}
	return notifyReviewException(ctx, tx, "quality_paused", runID)
}

func clearRecoveredPause(ctx context.Context, tx *sql.Tx, target detectionTarget) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM codex_quality_pauses WHERE model=? AND (
		EXISTS(SELECT 1 FROM codex_model_route_channels WHERE model=? AND group_id=?) OR
		EXISTS(SELECT 1 FROM run_groups WHERE run_id=codex_quality_pauses.source_id AND group_id=?))`,
		target.Model, target.Model, target.GroupID, target.GroupID)
	return err
}

func notifyRecoveryExhausted(ctx context.Context, tx *sql.Tx, runID int64) error {
	return notifyReviewException(ctx, tx, "recovery_exhausted", runID)
}

func notifyReviewException(ctx context.Context, tx *sql.Tx, kind string, runID int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO workspace_notifications(kind,source_id,outcome)
		SELECT ?,r.id,CASE WHEN d.judgment='fail' THEN 'fail' WHEN d.timed_out THEN 'timeout' ELSE 'error' END
		FROM runs r LEFT JOIN run_detection d ON d.run_id=r.id
		WHERE r.id=? AND (d.judgment='fail' OR r.status='error')
		ON DUPLICATE KEY UPDATE source_id=source_id`, kind, runID)
	return err
}

func notifyReviewReminder(ctx context.Context, tx *sql.Tx, runID int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO workspace_notifications(kind,source_id,outcome)
		SELECT 'review_reminder',latest.id,'success' FROM (`+latestWorks+`) latest
		LEFT JOIN run_detection d ON d.run_id=latest.id
		WHERE latest.id=? AND latest.position_in_group=1 AND d.judgment IS NULL
		ON DUPLICATE KEY UPDATE source_id=source_id`, runID)
	return err
}

func (item *notification) classify(automatic bool, trigger string) {
	item.Link = "/#notification=" + strconv.FormatInt(item.ID, 10)
	item.Round = 1
	if item.Kind == "review_reminder" {
		item.Round = 2
	}
	switch {
	case item.Kind == "quality_paused" || item.Kind == "recovery_exhausted" || item.Kind == "inherited_review":
		item.Event = item.Kind
	case item.Result != "success":
		item.Event = "manual_failed"
		if automatic || trigger != "" {
			item.Event = "auto_failed"
		}
	case trigger != "":
		item.Event = trigger
	case automatic:
		item.Event = "automatic"
	default:
		item.Event = "manual"
	}
}
