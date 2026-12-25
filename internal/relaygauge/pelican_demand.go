package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
)

type pelicanDemand struct {
	id int64
	detectionTarget
	Reasons []string `json:"reasons"`
}

func (s *store) submitPelicanDemand(target detectionTarget, reason string) error {
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if err := lockGenerationScheduler(ctx, tx); err != nil {
			return err
		}
		settings, err := lockAutoPelican(ctx, tx)
		if err != nil || !settings.Enabled {
			return err
		}
		return mergePelicanDemand(ctx, tx, target, reason)
	})
	if err == nil {
		s.wakeScheduler()
	}
	return err
}

func mergePelicanDemand(ctx context.Context, tx *sql.Tx, target detectionTarget, reason string) error {
	if target.StationID <= 0 || target.GroupID <= 0 || !isGPTModel(target.Model) || reason == "" {
		return validationError("无效的鹈鹕待测需求。")
	}
	if reason != "recovery" {
		if blocked, err := pelicanInBackoff(ctx, tx, target); err != nil || blocked {
			return err
		}
	}
	var id int64
	var runID sql.NullInt64
	var data []byte
	err := tx.QueryRowContext(ctx, `SELECT a.id,a.run_id,d.reasons FROM auto_pelican_targets a
		LEFT JOIN pelican_demand_details d ON d.target_id=a.id
		WHERE a.station_id=? AND a.group_id=? AND BINARY a.model=BINARY ? FOR UPDATE`,
		target.StationID, target.GroupID, target.Model).Scan(&id, &runID, &data)
	if errors.Is(err, sql.ErrNoRows) {
		result, err := tx.ExecContext(ctx, `INSERT INTO auto_pelican_targets(station_id,group_id,model,instance_id)
			VALUES(?,?,?,'')`, target.StationID, target.GroupID, target.Model)
		if err != nil {
			return err
		}
		id, err = result.LastInsertId()
		if err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	var reasons []string
	if data != nil {
		if err := json.Unmarshal(data, &reasons); err != nil {
			return err
		}
	}
	if !slices.Contains(reasons, reason) {
		reasons = append(reasons, reason)
	}
	encoded, err := json.Marshal(reasons)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO pelican_demand_details(target_id,reasons,run_id) VALUES(?,?,?)
		ON DUPLICATE KEY UPDATE reasons=?,last_used_at=CURRENT_TIMESTAMP(3)`, id, string(encoded), runID, string(encoded))
	return err
}

const pelicanSlotAvailableSQL = `NOT EXISTS(SELECT 1 FROM generation_jobs WHERE phase='queued')
	AND (SELECT COUNT(*) FROM generation_jobs WHERE phase='running') < ?`

func eligiblePelicanDemand(ctx context.Context, tx *sql.Tx, id int64) (bool, error) {
	var eligible bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM auto_pelican_targets a WHERE a.id=? AND a.run_id IS NULL
		AND `+pelicanBackoffElapsedSQL+`)
		AND `+pelicanSlotAvailableSQL, id, workerCount).Scan(&eligible)
	return eligible, err
}

func pendingPelicanDemands(ctx context.Context, tx *sql.Tx, readyOnly bool) ([]pelicanDemand, error) {
	query := `SELECT a.id,a.station_id,a.group_id,a.model,d.reasons FROM auto_pelican_targets a
		LEFT JOIN pelican_demand_details d ON d.target_id=a.id WHERE a.run_id IS NULL`
	var args []any
	if readyOnly {
		query += ` AND NOT EXISTS(SELECT 1 FROM generation_jobs j WHERE j.group_id=a.group_id AND j.phase='running')
			AND NOT EXISTS(SELECT 1 FROM model_fingerprint_runs f WHERE f.group_id=a.group_id AND f.status IN ('queued','running'))
			AND ` + pelicanBackoffElapsedSQL + ` AND ` + pelicanSlotAvailableSQL
		args = append(args, workerCount)
	}
	rows, err := tx.QueryContext(ctx, query+" ORDER BY a.id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var targets []pelicanDemand
	for rows.Next() {
		var target pelicanDemand
		var reasons []byte
		if err := rows.Scan(&target.id, &target.StationID, &target.GroupID, &target.Model, &reasons); err != nil {
			return nil, err
		}
		if reasons != nil {
			if err := json.Unmarshal(reasons, &target.Reasons); err != nil {
				return nil, err
			}
		}
		targets = append(targets, target)
	}
	return targets, rows.Err()
}
