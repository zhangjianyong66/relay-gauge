package relaygauge

import (
	"context"
	"database/sql"
	"time"
)

func migratePelicanSettings(ctx context.Context, tx *sql.Tx) error {
	var mode string
	if err := tx.QueryRowContext(ctx, `SELECT mode FROM auto_pelican_request_settings WHERE id=1 FOR UPDATE`).Scan(&mode); err != nil || mode == "combined" {
		return err
	}
	if err := inheritPelicanHistory(ctx, tx); err != nil {
		return err
	}
	var counted bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM information_schema.tables
		WHERE table_schema=DATABASE() AND table_name='auto_pelican_counted_requests')`).Scan(&counted); err != nil {
		return err
	}
	if counted {
		if _, err := tx.ExecContext(ctx, `DELETE FROM auto_pelican_counted_requests`); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM auto_pelican_targets`); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE auto_pelican_settings a JOIN auto_pelican_request_settings r ON r.id=a.id
		SET a.next_check_ms=0,r.request_count=0,r.request_threshold=IF(?='requests',r.request_threshold,200),r.mode='combined'
		WHERE a.id=1`, mode)
	return err
}

func inheritPelicanHistory(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT r.station_id,g.group_id,r.model,r.created_at,m.started_at_ms+m.duration_ms,
		r.id, latest.position_in_group=1 AND d.judgment IS NULL AND r.html IS NOT NULL
		AND NOT EXISTS(SELECT 1 FROM workspace_notifications n WHERE n.source_id=r.id AND n.outcome='success')
		FROM runs r JOIN run_groups g ON g.run_id=r.id LEFT JOIN run_generation_metrics m ON m.run_id=r.id
		JOIN (`+latestWorks+`) latest ON latest.id=r.id LEFT JOIN run_detection d ON d.run_id=r.id
		WHERE r.status='success'`)
	if err != nil {
		return err
	}
	defer rows.Close()
	latest := make(map[detectionTarget]int64)
	var pending []int64
	for rows.Next() {
		var target detectionTarget
		var created string
		var finished sql.NullInt64
		var runID int64
		var missing bool
		if err := rows.Scan(&target.StationID, &target.GroupID, &target.Model, &created, &finished, &runID, &missing); err != nil {
			return err
		}
		if missing {
			pending = append(pending, runID)
		}
		when := finished.Int64
		if !finished.Valid {
			parsed, err := time.Parse(time.RFC3339Nano, created)
			if err != nil {
				continue
			}
			when = parsed.UnixMilli()
		}
		if when > latest[target] {
			latest[target] = when
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, runID := range pending {
		if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_notifications(kind,source_id,outcome) VALUES ('inherited_review',?,'success')`, runID); err != nil {
			return err
		}
	}
	for target, when := range latest {
		if _, err := tx.ExecContext(ctx, `INSERT INTO pelican_progress(station_id,group_id,model,last_success_ms)
			VALUES(?,?,?,?) ON DUPLICATE KEY UPDATE last_success_ms=GREATEST(last_success_ms,VALUES(last_success_ms))`,
			target.StationID, target.GroupID, target.Model, when); err != nil {
			return err
		}
	}
	return nil
}
