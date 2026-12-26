package relaygauge

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// All entries take this row before assigning a run ID or changing a slot.
// The lock ends at commit, so both ID order and slot order agree across entries.
func lockGenerationScheduler(ctx context.Context, tx *sql.Tx) error {
	var id int
	return tx.QueryRowContext(ctx, "SELECT id FROM generation_scheduler WHERE id = 1 FOR UPDATE").Scan(&id)
}

func (s *store) wakeScheduler() {
	signalBackground(s.schedulerWake)
	signalBackground(s.autoWake)
}

func (s *store) scheduleGenerations() {
	defer s.group.Done()
	runBackground(s.ctx, s.schedulerWake, func() (time.Time, error) {
		start := time.Now()
		var err error
		for {
			more, e := s.dispatchNextGeneration()
			if !more {
				err = e
				break
			}
		}
		err = errors.Join(err, s.dispatchNextFingerprint())
		s.queueMu.Lock()
		defer s.queueMu.Unlock()
		switch {
		case len(s.pendingTasks)+len(s.fingerprintPending) > 0:
			// Another owner may release a global slot without a local event.
			return start.Add(900 * time.Millisecond), err
		case len(s.fingerprintCancels) > 0:
			return start.Add(1900 * time.Millisecond), err
		}
		return time.Time{}, err
	})
}

// A peer can accept and die between two ordinary discovery rounds. Only the
// indexed existence check is unconditional; never infer death from a timeout.
func (s *store) instanceTick() (time.Time, error) {
	next := time.Now().Add(5 * time.Second)
	var active bool
	err := s.withConnection(func(ctx context.Context, c *sql.Conn) error {
		return c.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM generation_jobs WHERE phase IN ('running','queued')) OR EXISTS(SELECT 1 FROM model_fingerprint_runs WHERE status IN ('running','queued'))`).Scan(&active)
	})
	if err == nil && active {
		err = s.reapStoppedInstances()
	}
	return next, err
}

func (s *store) dispatchNextGeneration() (bool, error) {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.closed || s.ctx.Err() != nil || len(s.pendingTasks) == 0 {
		return false, nil
	}
	var task runTask
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if err := lockGenerationScheduler(ctx, tx); err != nil {
			return err
		}
		// A settings save can cancel queued automatic jobs on another entry.
		// Drop their in-memory credentials before looking for executable work.
		rows, err := tx.QueryContext(ctx, "SELECT run_id FROM generation_jobs WHERE instance_id = ? AND phase = 'queued'", s.instanceID)
		if err != nil {
			return err
		}
		queued := make(map[int64]bool)
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			queued[id] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for id := range s.pendingTasks {
			if !queued[id] {
				delete(s.pendingTasks, id)
			}
		}
		var running int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM generation_jobs WHERE phase = 'running'").Scan(&running); err != nil {
			return err
		}
		if running >= workerCount {
			return nil
		}
		var id int64
		err = tx.QueryRowContext(ctx, "SELECT run_id FROM generation_jobs WHERE phase = 'queued' ORDER BY run_id LIMIT 1").Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// Only the accepting instance holds the original request and its credentials.
		var mine bool
		task, mine = s.pendingTasks[id]
		if !mine {
			return nil
		}
		return startPelicanRun(ctx, tx, id)
	})
	if err != nil || task.id == 0 {
		return false, err
	}
	s.signalWorkbench()
	delete(s.pendingTasks, task.id)
	s.group.Go(func() { s.completeRun(task) })
	return true, nil
}

func failInstanceRuns(ctx context.Context, tx *sql.Tx, instance string) error {
	if err := interruptFingerprintRuns(ctx, tx, instance); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE c FROM model_fingerprint_cancel_requests c
		JOIN model_fingerprint_runs r ON r.id=c.run_id WHERE r.accepted_instance=?`, instance); err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx, `UPDATE run_generation_metrics m JOIN runs r ON r.id = m.run_id
		JOIN run_owners o ON o.run_id = r.id
		SET m.duration_ms = GREATEST(0, CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3)) * 1000 AS SIGNED) - m.started_at_ms),
			m.failure_kind = 'cancelled'
		WHERE o.instance_id = ? AND r.status = 'running' AND m.duration_ms IS NULL`, instance); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE runs JOIN run_owners ON run_owners.run_id = runs.id
		SET runs.status = 'error', runs.error = ?, runs.html = NULL
		WHERE run_owners.instance_id = ? AND runs.status = 'running'`, stoppedMessage, instance); err != nil {
		return err
	}
	if err := finishInterruptedPelicanRuns(ctx, tx, instance); err != nil {
		return err
	}
	if err := notifyInterruptedRuns(ctx, tx, instance); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE generation_jobs SET phase = 'finished'
		WHERE instance_id = ? AND phase IN ('queued', 'running')`, instance)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n > 0 {
		_, err = tx.ExecContext(ctx, worksChanged)
	}
	return err
}

func (s *store) reapStoppedInstances() error {
	var changed bool
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT instance_id FROM (SELECT instance_id FROM generation_jobs WHERE phase IN ('queued', 'running')
			UNION SELECT accepted_instance FROM model_fingerprint_runs WHERE status IN ('queued','running')) owners
            WHERE IS_FREE_LOCK(CONCAT(CAST(? AS CHAR CHARACTER SET ascii), instance_id)) = 1`, instanceLockPrefix)
		if err != nil {
			return err
		}
		defer rows.Close()
		var stopped []string
		for rows.Next() {
			var instance string
			if err := rows.Scan(&instance); err != nil {
				return err
			}
			stopped = append(stopped, instance)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(stopped) == 0 {
			return nil
		}
		if err := lockGenerationScheduler(ctx, tx); err != nil {
			return err
		}
		for _, instance := range stopped {
			if err := failInstanceRuns(ctx, tx, instance); err != nil {
				return err
			}
		}
		changed = true
		return nil
	})
	if err == nil && changed {
		s.signalWorkbench()
		s.wakeScheduler()
		signalBackground(s.feishuWake)
	}
	return err
}
