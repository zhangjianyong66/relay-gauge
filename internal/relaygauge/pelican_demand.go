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
		ON DUPLICATE KEY UPDATE reasons=?,last_used_at=IF(?='recovery',last_used_at,CURRENT_TIMESTAMP(3))`,
		id, string(encoded), runID, string(encoded), reason)
	return err
}

const pelicanSlotAvailableSQL = `NOT EXISTS(SELECT 1 FROM generation_jobs WHERE phase='queued')
	AND (SELECT COUNT(*) FROM generation_jobs WHERE phase='running') < ?`

const pelicanDemandOrderSQL = ` ORDER BY GREATEST(1,
	CASE WHEN JSON_CONTAINS(d.reasons,'"first"') OR JSON_CONTAINS(d.reasons,'"expired"') THEN 1
		WHEN JSON_CONTAINS(d.reasons,'"count"') THEN 2
		WHEN JSON_CONTAINS(d.reasons,'"recovery"') THEN 3 ELSE 2 END
	- (GREATEST(0, COALESCE(TIMESTAMPDIFF(MINUTE,d.created_at,CURRENT_TIMESTAMP(3)),0)) DIV 10)), a.id`

func discardPelicanDemand(ctx context.Context, tx *sql.Tx, id int64) error {
	_, err := tx.ExecContext(ctx, `DELETE a,d FROM auto_pelican_targets a
		LEFT JOIN pelican_demand_details d ON d.target_id=a.id WHERE a.id=? AND a.run_id IS NULL`, id)
	return err
}

func checkPelicanRelayModel(ctx context.Context, tx *sql.Tx, groupID int64, model string) error {
	var cached []byte
	err := tx.QueryRowContext(ctx, "SELECT m.models_json "+codexGroupSourceSQL+" AND g.id=? FOR UPDATE", groupID).Scan(&cached)
	if errors.Is(err, sql.ErrNoRows) {
		return errRelayGroupUnavailable
	}
	if err != nil {
		return err
	}
	models, err := codexGroupModels(cached)
	if err != nil || !slices.Contains(models, model) {
		return errRelayGroupUnavailable
	}
	return nil
}

func expireIdlePelicanDemands(ctx context.Context, tx *sql.Tx) error {
	const idle = `auto_pelican_targets a JOIN pelican_demand_details d ON d.target_id=a.id
		WHERE a.run_id IS NULL AND d.last_used_at < CURRENT_TIMESTAMP(3) - INTERVAL 30 MINUTE`
	if _, err := tx.ExecContext(ctx, `DELETE a,d FROM `+idle+` AND NOT JSON_CONTAINS(d.reasons,'"recovery"')`); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE auto_pelican_targets a JOIN pelican_demand_details d ON d.target_id=a.id
		SET d.reasons=JSON_ARRAY('recovery') WHERE a.run_id IS NULL AND JSON_LENGTH(d.reasons)>1
		AND d.last_used_at < CURRENT_TIMESTAMP(3) - INTERVAL 30 MINUTE AND JSON_CONTAINS(d.reasons,'"recovery"')`)
	return err
}

func (s *store) eligiblePelicanDemand(ctx context.Context, tx *sql.Tx, id int64, settings autoPelicanSettings) (bool, error) {
	if !settings.Enabled {
		return false, cancelQueuedAutoPelican(ctx, tx)
	}
	if err := expireIdlePelicanDemands(ctx, tx); err != nil {
		return false, err
	}
	routes, err := lockCodexModelRoutes(ctx, tx)
	if err != nil {
		return false, err
	}
	ready, err := s.pendingPelicanDemands(ctx, tx, true)
	if err != nil || len(ready) == 0 || ready[0].id != id {
		return false, err
	}
	demand := ready[0]
	channels, err := loadCodexRouteChannels(ctx, tx, routes)
	if err != nil {
		return false, err
	}
	if !slices.Contains(channels[demand.Model], demand.GroupID) {
		return false, discardPelicanDemand(ctx, tx, id)
	}
	due, err := pelicanTriggerReasons(ctx, tx, demand.detectionTarget, settings)
	if err != nil {
		return false, err
	}
	if settings.RecoveryEnabled {
		recoverable, err := s.recoveryDue(ctx, tx, demand.detectionTarget)
		if err != nil {
			return false, err
		}
		if recoverable {
			due = append(due, "recovery")
			if !slices.Contains(demand.Reasons, "recovery") {
				if err := mergePelicanDemand(ctx, tx, demand.detectionTarget, "recovery"); err != nil {
					return false, err
				}
				demand.Reasons = append(demand.Reasons, "recovery")
			}
		}
	}
	reasons := slices.DeleteFunc(demand.Reasons, func(reason string) bool {
		return !slices.Contains(due, reason)
	})
	if len(reasons) == 0 {
		return false, discardPelicanDemand(ctx, tx, id)
	}
	if len(reasons) != len(demand.Reasons) {
		encoded, err := json.Marshal(reasons)
		if err != nil {
			return false, err
		}
		_, err = tx.ExecContext(ctx, "UPDATE pelican_demand_details SET reasons=? WHERE target_id=?", string(encoded), id)
		return false, err
	}
	return true, nil
}

func (s *store) pendingPelicanDemands(ctx context.Context, tx *sql.Tx, readyOnly bool) ([]pelicanDemand, error) {
	query := `SELECT a.id,a.station_id,a.group_id,a.model,d.reasons FROM auto_pelican_targets a
		LEFT JOIN pelican_demand_details d ON d.target_id=a.id WHERE a.run_id IS NULL`
	var args []any
	if readyOnly {
		query += ` AND NOT EXISTS(SELECT 1 FROM generation_jobs j WHERE j.group_id=a.group_id AND j.phase='running')
			AND NOT EXISTS(SELECT 1 FROM model_fingerprint_runs f WHERE f.group_id=a.group_id AND f.status IN ('queued','running'))
			AND NOT EXISTS(SELECT 1 FROM station_egress_settings e
				LEFT JOIN proxy_nodes n ON n.node_id=e.node_id AND n.id=e.current_proxy_node_id
				WHERE e.node_id=? AND e.station_id=a.station_id AND (` + unavailableEgressSQL + `))
			AND ` + pelicanBackoffElapsedSQL + ` AND ` + pelicanSlotAvailableSQL
		args = append(args, s.nodeID, workerCount)
	}
	query += pelicanDemandOrderSQL
	if readyOnly {
		query += " LIMIT 1"
	}
	rows, err := tx.QueryContext(ctx, query, args...)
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
