package relaygauge

import (
	"context"
	"database/sql"
)

func updatePelicanBackoff(ctx context.Context, tx *sql.Tx, runID int64, outcome string) error {
	if outcome == "success" {
		_, err := tx.ExecContext(ctx, `DELETE b FROM runs r JOIN run_groups g ON g.run_id=r.id
			JOIN pelican_backoffs b ON b.station_id=r.station_id AND b.group_id=g.group_id
			AND b.model_digest=UNHEX(SHA2(r.model,256)) WHERE r.id=?`, runID)
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO pelican_backoffs(station_id,group_id,model_digest,failures,retry_at)
		SELECT r.station_id,g.group_id,UNHEX(SHA2(r.model,256)),1,UTC_TIMESTAMP(3) + INTERVAL 5 MINUTE
		FROM runs r JOIN run_groups g ON g.run_id=r.id JOIN run_request_details d ON d.run_id=r.id
		WHERE r.id=? AND d.automatic=1
		ON DUPLICATE KEY UPDATE retry_at=TIMESTAMPADD(MINUTE,
			CASE failures WHEN 1 THEN 15 WHEN 2 THEN 30 ELSE 60 END, UTC_TIMESTAMP(3)),
			failures=failures+1`, runID)
	return err
}

func pelicanInBackoff(ctx context.Context, tx *sql.Tx, target detectionTarget) (bool, error) {
	var blocked bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pelican_backoffs
		WHERE station_id=? AND group_id=? AND model_digest=UNHEX(SHA2(?,256)) AND retry_at>UTC_TIMESTAMP(3) FOR UPDATE)`,
		target.StationID, target.GroupID, target.Model).Scan(&blocked)
	return blocked, err
}

const pelicanBackoffElapsedSQL = `NOT EXISTS(SELECT 1 FROM pelican_backoffs b
	WHERE b.station_id=a.station_id AND b.group_id=a.group_id AND b.model_digest=UNHEX(SHA2(a.model,256))
	AND b.retry_at>UTC_TIMESTAMP(3))`

const pelicanUsageAfterBackoffSQL = `NOT EXISTS(SELECT 1 FROM pelican_backoffs b
	WHERE b.station_id=s.station_id AND b.group_id=r.group_id AND b.model_digest=UNHEX(SHA2(r.model,256))
	AND b.retry_at>r.finished_at)`
