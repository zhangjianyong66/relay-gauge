package relaygauge

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

func (s *store) processAutoPelican(now time.Time) error {
	var moreBatches bool
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if err := lockGenerationScheduler(ctx, tx); err != nil {
			return err
		}
		settings, err := lockAutoPelican(ctx, tx)
		if err != nil || !settings.Enabled {
			return err
		}
		var targets []detectionTarget
		if settings.Mode == autoPelicanModeRequests {
			threshold := int64(settings.RequestThreshold)
			if threshold == 0 || settings.requestCount < threshold {
				return nil
			}
			targets, err = countedCodexTargets(ctx, tx, settings.RequestThreshold)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM auto_pelican_counted_requests ORDER BY id LIMIT ?", threshold); err != nil {
				return err
			}
			moreBatches = settings.requestCount-threshold >= threshold
			_, err = tx.ExecContext(ctx, "UPDATE auto_pelican_request_settings SET request_count = request_count - ? WHERE id = 1", threshold)
		} else {
			end := now.UnixMilli()
			if now.IsZero() {
				if err := tx.QueryRowContext(ctx, `SELECT CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS SIGNED)`).Scan(&end); err != nil {
					return err
				}
			}
			if end < settings.NextCheckMS {
				return nil
			}
			targets, err = recentCodexTargets(ctx, tx, time.UnixMilli(end-settings.intervalMS()), time.UnixMilli(end))
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `UPDATE auto_pelican_settings SET next_check_ms=? WHERE id=1`, end+settings.intervalMS())
		}
		if err != nil {
			return err
		}
		if len(targets) > 0 {
			if _, err := tx.ExecContext(ctx, `DELETE target FROM auto_pelican_targets target
			WHERE target.run_id IS NULL AND IS_FREE_LOCK(CONCAT(CAST(? AS CHAR CHARACTER SET ascii), target.instance_id)) = 1`, instanceLockPrefix); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE t FROM auto_pelican_targets t JOIN runs r ON r.id=t.run_id WHERE r.status <> 'running'`); err != nil {
			return err
		}
		for _, target := range targets {
			if !isGPTModel(target.Model) {
				continue
			}
			var fingerprintActive bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM model_fingerprint_runs
				WHERE group_id = ? AND status IN ('queued','running'))`, target.GroupID).Scan(&fingerprintActive); err != nil {
				return err
			}
			if fingerprintActive {
				continue
			}
			var manual bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM run_groups g JOIN runs r ON r.id=g.run_id
     WHERE g.group_id=? AND r.status='running' AND NOT EXISTS(SELECT 1 FROM auto_pelican_targets a WHERE a.run_id=r.id))`, target.GroupID).Scan(&manual); err != nil {
				return err
			}
			if manual {
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO auto_pelican_targets(station_id,group_id,model,instance_id)
    SELECT ?,?,?,? WHERE NOT EXISTS(SELECT 1 FROM auto_pelican_targets WHERE station_id=? AND group_id=? AND BINARY model=BINARY ?)`, target.StationID, target.GroupID, target.Model, s.instanceID, target.StationID, target.GroupID, target.Model); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if moreBatches {
		s.wakeScheduler()
	}
	return s.drainAutoPelican()
}

func (s *store) drainAutoPelican() error {
	type queuedTarget struct {
		id int64
		detectionTarget
	}
	var targets []queuedTarget
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT id,station_id,group_id,model FROM auto_pelican_targets WHERE run_id IS NULL AND instance_id=? ORDER BY id`, s.instanceID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var target queuedTarget
			if err := rows.Scan(&target.id, &target.StationID, &target.GroupID, &target.Model); err != nil {
				return err
			}
			targets = append(targets, target)
		}
		return rows.Err()
	})
	if err != nil {
		return err
	}
	for _, target := range targets {
		_, err := s.enqueueGenerationRuns([]RunTarget{{StationID: target.StationID, GroupID: target.GroupID}}, target.Model, target.id)
		if errors.Is(err, errGroupRunActive) {
			continue
		}
		var invalid validationError
		if errors.As(err, &invalid) || errors.Is(err, errRelayGroupUnavailable) {
			if err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, "DELETE FROM auto_pelican_targets WHERE id=? AND run_id IS NULL", target.id)
				return err
			}); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func cancelQueuedAutoPelican(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_notifications (kind, source_id, outcome)
        SELECT 'detection', a.run_id, 'error' FROM auto_pelican_targets a
        JOIN generation_jobs j ON j.run_id = a.run_id JOIN runs r ON r.id = a.run_id
        WHERE j.phase = 'queued' AND r.status = 'running'`); err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx, `UPDATE runs r JOIN auto_pelican_targets a ON a.run_id=r.id
  JOIN generation_jobs j ON j.run_id=r.id SET r.status='error',r.error='自动检测已关闭。',j.phase='finished'
  WHERE j.phase='queued' AND r.status='running'`); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE a FROM auto_pelican_targets a LEFT JOIN generation_jobs j ON j.run_id=a.run_id WHERE a.run_id IS NULL OR j.phase='finished'`)
	return err
}
