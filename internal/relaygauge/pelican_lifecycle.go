package relaygauge

import (
	"context"
	"database/sql"
)

func startPelicanRun(ctx context.Context, tx *sql.Tx, runID int64) error {
	if _, err := tx.ExecContext(ctx, `UPDATE runs r JOIN run_groups g ON g.run_id=r.id
		JOIN pelican_progress p ON p.station_id=r.station_id AND p.group_id=g.group_id AND p.model_key=UNHEX(SHA2(r.model,256))
		SET p.snapshot_count=p.request_count WHERE r.id=?`, runID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE pelican_demand_details d JOIN auto_pelican_targets a ON a.id=d.target_id
		SET d.run_id=a.run_id WHERE a.run_id=?`, runID); err != nil {
		return err
	}
	if err := startPelicanRecovery(ctx, tx, runID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "UPDATE generation_jobs SET phase = 'running' WHERE run_id = ?", runID)
	return err
}

func finishPelicanRun(ctx context.Context, tx *sql.Tx, runID int64, outcome string) error {
	if outcome == "success" {
		if err := recordPelicanSuccess(ctx, tx, runID); err != nil {
			return err
		}
		if err := pausePelicanRecovery(ctx, tx, runID); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `DELETE demand,detail FROM runs r JOIN run_groups g ON g.run_id=r.id
		JOIN auto_pelican_targets demand ON demand.station_id=r.station_id AND demand.group_id=g.group_id
		AND BINARY demand.model=BINARY r.model
		LEFT JOIN pelican_demand_details detail ON detail.target_id=demand.id AND detail.run_id IS NULL
		WHERE r.id=? AND (demand.run_id=r.id OR (demand.run_id IS NULL AND ?='success'))`, runID, outcome)
	if err != nil {
		return err
	}
	if err := updatePelicanBackoff(ctx, tx, runID, outcome); err != nil || outcome == "success" {
		return err
	}
	return failPelicanRecovery(ctx, tx, runID)
}

func finishInterruptedPelicanRuns(ctx context.Context, tx *sql.Tx, instance string) error {
	rows, err := tx.QueryContext(ctx, `SELECT j.run_id FROM generation_jobs j JOIN runs r ON r.id=j.run_id
		WHERE j.phase='running' AND r.status='error' AND (?='' OR j.instance_id=?)`, instance, instance)
	if err != nil {
		return err
	}
	defer rows.Close()
	var interrupted []int64
	for rows.Next() {
		var runID int64
		if err := rows.Scan(&runID); err != nil {
			return err
		}
		interrupted = append(interrupted, runID)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, runID := range interrupted {
		if err := finishPelicanRun(ctx, tx, runID, "error"); err != nil {
			return err
		}
	}
	return nil
}
