package relaygauge

import (
	"context"
	"database/sql"
	"errors"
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
