package relaygauge

import (
	"context"
	"database/sql"
	"time"
)

func countPelicanSuccess(ctx context.Context, tx *sql.Tx, target detectionTarget, settings autoPelicanSettings) (bool, error) {
	if target.StationID <= 0 || target.GroupID <= 0 || !isGPTModel(target.Model) {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO pelican_progress(station_id,group_id,model,request_count)
		VALUES(?,?,?,1) ON DUPLICATE KEY UPDATE request_count=request_count+1`,
		target.StationID, target.GroupID, target.Model); err != nil {
		return false, err
	}
	progress, nowMS, err := loadPelicanProgress(ctx, tx, target)
	if err != nil {
		return false, err
	}
	due, err := pelicanCountDue(ctx, tx, target, settings, progress, nowMS)
	if err != nil || !due {
		return false, err
	}
	return true, mergePelicanDemand(ctx, tx, target, "count")
}

func pelicanCountDue(ctx context.Context, tx *sql.Tx, target detectionTarget, settings autoPelicanSettings, progress pelicanProgress, nowMS int64) (bool, error) {
	base := uint64(settings.RequestThreshold)
	if progress.RequestCount < base ||
		progress.LastSuccessMS != 0 && nowMS-progress.LastSuccessMS < int64(settings.CooldownMinutes)*time.Minute.Milliseconds() {
		return false, nil
	}
	if !settings.PendingLimit && (!settings.PassSlowdown || progress.RequestCount >= 4*base) {
		return true, nil
	}
	pending, passes, err := pelicanReviewHistory(ctx, tx, target)
	if err != nil || settings.PendingLimit && pending {
		return false, err
	}
	if !settings.PassSlowdown || passes < 3 {
		return true, nil
	}
	if passes < 6 {
		return progress.RequestCount >= 2*base, nil
	}
	return progress.RequestCount >= 4*base, nil
}

func pelicanReviewHistory(ctx context.Context, tx *sql.Tx, target detectionTarget) (bool, int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT d.judgment FROM (`+latestWorks+`
		AND work.station_id=? AND grp.group_id=? AND BINARY work.model=?) latest
		LEFT JOIN run_detection d ON d.run_id=latest.id
		WHERE latest.position_in_group=1 OR d.judgment IS NOT NULL
		ORDER BY latest.position_in_group LIMIT 7`, target.StationID, target.GroupID, target.Model)
	if err != nil {
		return false, 0, err
	}
	defer rows.Close()
	var pending bool
	var passes int
	for rows.Next() {
		var verdict sql.NullString
		if err := rows.Scan(&verdict); err != nil {
			return false, 0, err
		}
		if !verdict.Valid {
			pending = true
		} else if verdict.String == "pass" {
			passes++
		} else {
			break
		}
	}
	return pending, passes, rows.Err()
}
