package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// Group IDs are globally unique. Both request readers validate the station against the group.
const passedDetectionRequestSQL = `EXISTS (
	SELECT 1 FROM JSON_TABLE(?, '$[*]' COLUMNS (
		group_id BIGINT PATH '$.group_id', model TEXT PATH '$.model'
	)) AS passed
	WHERE passed.group_id = r.group_id AND BINARY passed.model = BINARY r.model
)`
const failedDetectionRequestSQL = `NOT EXISTS (
	SELECT 1 FROM JSON_TABLE(?, '$[*]' COLUMNS (
		group_id BIGINT PATH '$.group_id', model TEXT PATH '$.model'
	)) AS failed
	WHERE failed.group_id = r.group_id AND BINARY failed.model = BINARY r.model
)`

type detectionTarget struct {
	StationID int64  `json:"station_id"`
	GroupID   int64  `json:"group_id"`
	Model     string `json:"model"`
}

type detectionConclusion struct {
	detectionTarget
	Judgment     *string `json:"judgment"`
	JudgedRunID  *int64  `json:"judged_run_id"`
	LatestWorkID int64   `json:"latest_work_id"`
	Pending      bool    `json:"pending"`
}

func (s *store) startDetectionRun(target detectionTarget) ([]int64, error) {
	if err := validateGPTModel(target.Model); err != nil {
		return nil, err
	}
	return s.enqueueGroupRuns([]RunTarget{{StationID: target.StationID, GroupID: target.GroupID}}, target.Model)
}

func (s *store) saveGroupDefaultGenerationModel(target detectionTarget) error {
	if err := validateGPTModel(target.Model); err != nil {
		return err
	}
	return s.workbenchWrite(context.Background(), configChanged, func(ctx context.Context, tx *sql.Tx) error {
		var groupID int64
		var unavailable bool
		err := tx.QueryRowContext(ctx, `SELECT g.id, COALESCE(b.unavailable, 0) FROM station_groups g
			LEFT JOIN relay_group_bindings b ON b.group_id = g.id
			WHERE g.id = ? AND g.station_id = ? AND g.active = 1 FOR UPDATE`, target.GroupID, target.StationID).Scan(&groupID, &unavailable)
		if errors.Is(err, sql.ErrNoRows) {
			return validationError("指定分组不存在或已停用。")
		}
		if err != nil {
			return err
		}
		if unavailable {
			return errRelayGroupUnavailable
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO station_group_generation_settings (group_id, default_model)
			VALUES (?, ?) ON DUPLICATE KEY UPDATE default_model = ?`, groupID, target.Model, target.Model)
		return err
	})
}

func validJudgment(judgment string) bool {
	return judgment == "pass" || judgment == "fail"
}

func (s *store) saveDetectionJudgment(runID int64, judgment string) error {
	if !validJudgment(judgment) {
		return validationError("请选择过关或不过关。")
	}
	err := s.workbenchWrite(context.Background(), reviewsChanged, func(ctx context.Context, tx *sql.Tx) error {
		if err := lockGenerationScheduler(ctx, tx); err != nil {
			return err
		}
		var target detectionTarget
		var previous sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT r.station_id,g.group_id,r.model,d.judgment FROM runs r
			JOIN run_groups g ON g.run_id=r.id LEFT JOIN run_detection d ON d.run_id=r.id
			WHERE r.id=? AND r.status='success' AND r.html IS NOT NULL FOR UPDATE`, runID).
			Scan(&target.StationID, &target.GroupID, &target.Model, &previous); err != nil || previous.String == judgment {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO run_detection (run_id, judgment) VALUES (?, ?)
			ON DUPLICATE KEY UPDATE judgment = ?`, runID, judgment, judgment); err != nil {
			return err
		}
		return reviewPelicanRecovery(ctx, tx, target, runID, judgment)
	})
	if err == nil {
		signalBackground(s.autoWake)
		signalBackground(s.feishuWake)
	}
	return err
}

func parsePassedOnly(value string) (bool, error) {
	switch value {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	default:
		return false, validationError("请选择有效的过关筛选。")
	}
}

func loadPassedDetectionTargets(ctx context.Context, tx *sql.Tx, scope detectionTarget) ([]detectionTarget, error) {
	return loadDetectionTargets(ctx, tx, scope, "pass", nil)
}

func loadFailedDetectionTargets(ctx context.Context, tx *sql.Tx, scope detectionTarget) ([]detectionTarget, error) {
	return loadDetectionTargets(ctx, tx, scope, "fail", nil)
}

// loadDetectionTargets returns targets whose latest manual judgment matches the requested verdict.
func loadDetectionTargets(ctx context.Context, tx *sql.Tx, scope detectionTarget, judgment string, candidates map[int64][]string) ([]detectionTarget, error) {
	conclusions, err := loadDetectionConclusions(ctx, tx, scope, candidates != nil)
	if err != nil {
		return nil, err
	}
	targets := []detectionTarget{}
	for _, conclusion := range conclusions {
		if candidates != nil {
			candidates[conclusion.GroupID] = append(candidates[conclusion.GroupID], conclusion.Model)
		}
		if conclusion.Judgment != nil && *conclusion.Judgment == judgment {
			targets = append(targets, conclusion.detectionTarget)
		}
	}
	return targets, nil
}

func loadDetectionConclusions(ctx context.Context, tx *sql.Tx, scope detectionTarget, includePending bool) ([]detectionConclusion, error) {
	// All-model rankings also need to know about models with unreviewed works.
	query := `SELECT id,station_id,group_id,model,created_at,judgment FROM (
        SELECT r.id, r.station_id, g.id AS group_id, r.model, r.created_at, d.judgment,
        ROW_NUMBER() OVER (PARTITION BY g.id,BINARY r.model ORDER BY ` + workTimeSQL + ` DESC,r.id DESC) AS latest,
        ROW_NUMBER() OVER (PARTITION BY g.id,BINARY r.model ORDER BY d.judgment IS NULL,` + workTimeSQL + ` DESC,r.id DESC) AS judged
		FROM runs r JOIN run_groups rg ON rg.run_id = r.id
		JOIN station_groups g ON g.id = rg.group_id AND g.station_id = r.station_id
		LEFT JOIN run_detection d ON d.run_id = r.id
		WHERE r.status = 'success'`
	if !includePending {
		query += " AND d.judgment IS NOT NULL"
	}
	var args []any
	if scope.GroupID != 0 {
		query += " AND g.id = ? AND r.station_id = ?"
		args = append(args, scope.GroupID, scope.StationID)
	}
	if scope.Model != "" {
		query += " AND BINARY r.model = ?"
		args = append(args, scope.Model)
	}
	query += ") evidence WHERE latest=1 OR (judged=1 AND judgment IS NOT NULL)"
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var works []runView
	for rows.Next() {
		work := runView{Status: "success"}
		if err := rows.Scan(&work.ID, &work.StationID, &work.GroupID, &work.Model, &work.CreatedAt, &work.Judgment); err != nil {
			return nil, err
		}
		works = append(works, work)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return detectionConclusions(works), nil
}

func encodeDetectionTargets(targets []detectionTarget) (string, error) {
	data, err := json.Marshal(targets)
	return string(data), err
}

func detectionConclusions(runs []runView) []detectionConclusion {
	type generatedWork struct {
		id int64
		at time.Time
	}
	newer := func(work, other generatedWork) bool {
		return other.id == 0 || work.at.After(other.at) || work.at.Equal(other.at) && work.id > other.id
	}
	type evidence struct {
		index          int
		latest, judged generatedWork
	}
	targets := make(map[detectionTarget]evidence)
	conclusions := []detectionConclusion{}
	for _, run := range runs {
		if run.Status != "success" || run.GroupID == nil {
			continue
		}
		target := detectionTarget{StationID: run.StationID, GroupID: *run.GroupID, Model: run.Model}
		works, found := targets[target]
		if !found {
			works.index = len(conclusions)
			conclusions = append(conclusions, detectionConclusion{detectionTarget: target})
		}
		conclusion := &conclusions[works.index]
		generatedAt, _ := time.Parse(time.RFC3339Nano, run.CreatedAt)
		work := generatedWork{id: run.ID, at: generatedAt}
		if newer(work, works.latest) {
			works.latest = work
			conclusion.LatestWorkID = run.ID
			conclusion.Pending = run.Judgment == nil
		}
		if run.Judgment != nil && newer(work, works.judged) {
			works.judged = work
			conclusion.JudgedRunID = &run.ID
			conclusion.Judgment = run.Judgment
		}
		targets[target] = works
	}
	return conclusions
}
