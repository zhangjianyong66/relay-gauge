package relaygauge

import (
	"context"
	"database/sql"
	"time"
)

// Count completions in [from, until) so a request spanning checks is eligible once.
func recentCodexTargets(ctx context.Context, tx *sql.Tx, from, until time.Time) ([]detectionTarget, error) {
	return queryCodexTargets(tx.QueryContext(ctx, `SELECT DISTINCT s.station_id, r.group_id, BINARY r.model AS model_key
		FROM codex_relay_requests r
		JOIN codex_relay_cli_requests c ON c.request_id = r.id
		JOIN codex_relay_request_stations s ON s.request_id = r.id
		WHERE r.status = 'success' AND r.finished_at >= ? AND r.finished_at < ?
		AND r.group_id IS NOT NULL AND `+pelicanUsageAfterBackoffSQL+`
		ORDER BY s.station_id, r.group_id, model_key`, from.UTC(), until.UTC()))
}

func countedCodexTargets(ctx context.Context, tx *sql.Tx, threshold uint32) ([]detectionTarget, error) {
	return queryCodexTargets(tx.QueryContext(ctx, `SELECT DISTINCT s.station_id, r.group_id, BINARY r.model AS model_key
		FROM (SELECT request_id FROM auto_pelican_counted_requests ORDER BY id LIMIT ?) batch
		JOIN codex_relay_requests r ON r.id = batch.request_id
		JOIN codex_relay_request_stations s ON s.request_id = r.id
		WHERE r.group_id IS NOT NULL AND `+pelicanUsageAfterBackoffSQL+`
		ORDER BY s.station_id, r.group_id, model_key`, threshold))
}

func queryCodexTargets(rows *sql.Rows, err error) ([]detectionTarget, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var targets []detectionTarget
	for rows.Next() {
		var target detectionTarget
		if err := rows.Scan(&target.StationID, &target.GroupID, &target.Model); err != nil {
			return nil, err
		}
		targets = append(targets, target)
	}
	return targets, rows.Err()
}
