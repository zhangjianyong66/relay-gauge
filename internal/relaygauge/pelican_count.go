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
	if err != nil || !pelicanCountDue(settings, progress, nowMS) {
		return false, err
	}
	return true, mergePelicanDemand(ctx, tx, target, "count")
}

func pelicanCountDue(settings autoPelicanSettings, progress pelicanProgress, nowMS int64) bool {
	return progress.RequestCount >= uint64(settings.RequestThreshold) &&
		(progress.LastSuccessMS == 0 || nowMS-progress.LastSuccessMS >= int64(settings.CooldownMinutes)*time.Minute.Milliseconds())
}
