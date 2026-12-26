package relaygauge

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

func (s *store) processAutoPelican() error {
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if err := lockGenerationScheduler(ctx, tx); err != nil {
			return err
		}
		settings, err := lockAutoPelican(ctx, tx)
		if err != nil || !settings.Enabled {
			return err
		}
		if err := expireIdlePelicanDemands(ctx, tx); err != nil || !settings.RecoveryEnabled {
			return err
		}
		return s.schedulePelicanRecoveries(ctx, tx)
	})
	if err != nil {
		return err
	}
	return s.drainAutoPelican()
}

func (s *store) drainAutoPelican() error {
	for {
		var targets []pelicanDemand
		err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
			var err error
			targets, err = s.pendingPelicanDemands(ctx, tx, true)
			return err
		})
		if err != nil || len(targets) == 0 {
			return err
		}
		target := targets[0]
		_, err = s.enqueueGenerationRuns([]RunTarget{{StationID: target.StationID, GroupID: target.GroupID}}, target.Model, target.id)
		if errors.Is(err, errGroupRunActive) {
			return nil
		}
		var invalid validationError
		if errors.As(err, &invalid) || errors.Is(err, errRelayGroupUnavailable) {
			if err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
				if err := lockGenerationScheduler(ctx, tx); err != nil {
					return err
				}
				return discardPelicanDemand(ctx, tx, target.id)
			}); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
	}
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
	_, err := tx.ExecContext(ctx, `DELETE a,d FROM auto_pelican_targets a LEFT JOIN generation_jobs j ON j.run_id=a.run_id
		LEFT JOIN pelican_demand_details d ON d.target_id=a.id AND d.run_id IS NULL WHERE a.run_id IS NULL OR j.phase='finished'`)
	return err
}

// Ordinary validity and request-count triggers remain on the request path.
// Only recovery plans have a wall-clock trigger. Read the DB-relative delay
// on the work session so client clock skew cannot move a plan.
func (s *store) autoPelicanTick() (time.Time, error) {
	start := time.Now()
	var pending bool
	var recovery sql.NullInt64
	var observed time.Time
	err := s.withConnection(func(ctx context.Context, c *sql.Conn) error {
		return c.QueryRowContext(ctx, `SELECT UTC_TIMESTAMP(3),IF(a.enabled,EXISTS(SELECT 1 FROM auto_pelican_targets WHERE run_id IS NULL),0),
   IF(a.enabled AND r.enabled,TIMESTAMPDIFF(MICROSECOND,UTC_TIMESTAMP(3),(SELECT MIN(due_at) FROM pelican_recovery_plans)),NULL)
   FROM auto_pelican_settings a JOIN pelican_recovery_settings r ON r.id=1 WHERE a.id=1`).Scan(&observed, &pending, &recovery)
	})
	if err != nil {
		return time.Time{}, err
	}
	var next time.Time
	if recovery.Valid {
		next = start.Add(time.Duration(recovery.Int64) * time.Microsecond)
	}
	if !pending && (!recovery.Valid || recovery.Int64 > 0) {
		return next, nil
	}
	if err := s.processAutoPelican(); err != nil {
		return time.Time{}, err
	}
	if !recovery.Valid || recovery.Int64 > 0 {
		// A slot may be held on another node. Recheck while work is queued.
		return earlier(next, start.Add(900*time.Millisecond)), nil
	}
	// An expired plan may have no configured route. Do not keep acquiring
	// scheduler locks for it. Route/egress changes wake this worker. Keep the
	// next *other* deadline, even if it elapsed during this batch.
	err = s.withConnection(func(ctx context.Context, c *sql.Conn) error {
		return c.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM auto_pelican_targets WHERE run_id IS NULL),
   TIMESTAMPDIFF(MICROSECOND,UTC_TIMESTAMP(3),MIN(GREATEST(p.due_at,COALESCE(b.retry_at,p.due_at))))
   FROM pelican_recovery_plans p LEFT JOIN pelican_backoffs b ON b.station_id=p.station_id
   AND b.group_id=p.group_id AND b.model_digest=p.model_key
   WHERE p.due_at IS NOT NULL AND (p.due_at>? OR b.retry_at>?)`, observed, observed).Scan(&pending, &recovery)
	})
	if err != nil {
		return time.Time{}, err
	}
	next = time.Time{}
	if recovery.Valid {
		next = time.Now().Add(time.Duration(recovery.Int64) * time.Microsecond)
	}
	if pending {
		next = earlier(next, start.Add(900*time.Millisecond))
	}
	return next, nil
}
