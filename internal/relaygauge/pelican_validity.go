package relaygauge

import (
	"context"
	"database/sql"
	"time"
)

const pelicanProgressSchema = `CREATE TABLE IF NOT EXISTS pelican_progress (
	station_id BIGINT NOT NULL,
	group_id BIGINT NOT NULL,
	model TEXT CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
	model_key BINARY(32) GENERATED ALWAYS AS (UNHEX(SHA2(model,256))) STORED,
	last_success_ms BIGINT NOT NULL DEFAULT 0,
	request_count BIGINT UNSIGNED NOT NULL DEFAULT 0,
	snapshot_count BIGINT UNSIGNED NOT NULL DEFAULT 0,
	UNIQUE KEY pelican_combination (station_id,group_id,model_key)
) ENGINE=InnoDB`

type pelicanProgress struct {
	LastSuccessMS int64
	RequestCount  uint64
}

func loadPelicanProgress(ctx context.Context, tx *sql.Tx, target detectionTarget) (pelicanProgress, int64, error) {
	var progress pelicanProgress
	var nowMS int64
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(p.last_success_ms,0), COALESCE(p.request_count,0),
		CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS SIGNED)
		FROM (SELECT 1) clock LEFT JOIN pelican_progress p
		ON p.station_id=? AND p.group_id=? AND p.model_key=UNHEX(SHA2(?,256)) FOR UPDATE`,
		target.StationID, target.GroupID, target.Model).Scan(&progress.LastSuccessMS, &progress.RequestCount, &nowMS)
	return progress, nowMS, err
}

func recordPelicanSuccess(ctx context.Context, tx *sql.Tx, runID int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO pelican_progress(station_id,group_id,model,last_success_ms)
		SELECT r.station_id,g.group_id,r.model,CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS SIGNED)
		FROM runs r JOIN run_groups g ON g.run_id=r.id WHERE r.id=?
		ON DUPLICATE KEY UPDATE last_success_ms=CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS SIGNED),
		request_count=request_count-snapshot_count, snapshot_count=0`, runID)
	return err
}

func pelicanTriggerReasons(ctx context.Context, tx *sql.Tx, target detectionTarget, settings autoPelicanSettings) ([]string, error) {
	progress, nowMS, err := loadPelicanProgress(ctx, tx, target)
	if err != nil {
		return nil, err
	}
	var reasons []string
	if progress.LastSuccessMS == 0 {
		reasons = append(reasons, "first")
	} else if nowMS-progress.LastSuccessMS >= int64(settings.ValidityMinutes)*time.Minute.Milliseconds() {
		reasons = append(reasons, "expired")
	}
	countDue, err := pelicanCountDue(ctx, tx, target, settings, progress, nowMS)
	if err != nil {
		return nil, err
	}
	if countDue {
		reasons = append(reasons, "count")
	}
	return reasons, nil
}

func (s *store) pelicanChannelSelected(target detectionTarget) error {
	var due bool
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if err := lockGenerationScheduler(ctx, tx); err != nil {
			return err
		}
		settings, err := lockAutoPelican(ctx, tx)
		if err != nil || !settings.Enabled || settings.Mode != autoPelicanModeCombined {
			return err
		}
		reasons, err := pelicanTriggerReasons(ctx, tx, target, settings)
		if err != nil {
			return err
		}
		for _, reason := range reasons {
			if err := mergePelicanDemand(ctx, tx, target, reason); err != nil {
				return err
			}
		}
		due = len(reasons) > 0
		return nil
	})
	if err == nil && due {
		s.wakeScheduler()
	}
	return err
}
