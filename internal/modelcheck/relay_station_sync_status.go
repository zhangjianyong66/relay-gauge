package modelcheck

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
)

// One snapshot per station. Batch timestamps from older releases are approximate.
type relayStationSyncStatus struct {
	Source        string            `json:"source"`
	UpdatedAt     time.Time         `json:"updated_at"`
	LastSuccessAt *time.Time        `json:"last_success_at,omitempty"`
	Results       []relaySyncResult `json:"results"`
}

func stationSyncSucceeded(results []relaySyncResult) bool {
	for _, r := range results {
		switch r.Status {
		case "updated", "added", "multiplier_changed":
		default:
			return false
		}
	}
	return len(results) > 0
}

func saveStationSyncStatus(ctx context.Context, tx *sql.Tx, id int64, status relayStationSyncStatus) error {
	if id <= 0 || len(status.Results) == 0 {
		return nil
	}
	data, err := json.Marshal(status.Results)
	if err != nil {
		return err
	}
	at := status.UpdatedAt.UnixMicro()
	var success any
	if status.Source != "legacy" && stationSyncSucceeded(status.Results) {
		success = at
	}
	// Only seed missing rows from a legacy batch. Do not advance the success
	// timestamp on skipped or partially failed attempts.
	if status.Source == "legacy" {
		_, err = tx.ExecContext(ctx, `INSERT INTO relay_station_sync_status (station_id,source,updated_us,results)
   VALUES (?,?,?,?) ON DUPLICATE KEY UPDATE station_id=station_id`, id, status.Source, at, data)
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO relay_station_sync_status (station_id,source,updated_us,success_us,results)
 VALUES (?,?,?,?,?) AS incoming ON DUPLICATE KEY UPDATE
 source=IF(incoming.updated_us>=relay_station_sync_status.updated_us,incoming.source,relay_station_sync_status.source),
 results=IF(incoming.updated_us>=relay_station_sync_status.updated_us,incoming.results,relay_station_sync_status.results),
 success_us=IF(incoming.updated_us>=relay_station_sync_status.updated_us,COALESCE(incoming.success_us,relay_station_sync_status.success_us),relay_station_sync_status.success_us),
 updated_us=GREATEST(relay_station_sync_status.updated_us,incoming.updated_us)`, id, status.Source, at, success, data)
	return err
}

func readStationSyncStatuses(ctx context.Context, tx *sql.Tx) (map[int64]relayStationSyncStatus, error) {
	rows, err := tx.QueryContext(ctx, `SELECT r.station_id,r.source,r.updated_us,r.success_us,r.results
 FROM relay_station_sync_status r JOIN stations s ON s.id=r.station_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	statuses := make(map[int64]relayStationSyncStatus)
	for rows.Next() {
		var id, at int64
		var success sql.NullInt64
		var status relayStationSyncStatus
		var data []byte
		if err := rows.Scan(&id, &status.Source, &at, &success, &data); err != nil {
			return nil, err
		}
		status.UpdatedAt = time.UnixMicro(at).UTC()
		if success.Valid {
			t := time.UnixMicro(success.Int64).UTC()
			status.LastSuccessAt = &t
		}
		if err := json.Unmarshal(data, &status.Results); err != nil {
			return nil, err
		}
		statuses[id] = status
	}
	return statuses, rows.Err()
}

func (job *relaySyncJob) flushStationResults(ctx context.Context, tx *sql.Tx) error {
	for id, status := range job.finishedStations {
		if err := saveStationSyncStatus(ctx, tx, id, status); err != nil {
			return err
		}
	}
	job.finishedStations = nil
	return nil
}

func seedLegacyStationResults(ctx context.Context, tx *sql.Tx, job *relaySyncJob) error {
	if len(job.Results) == 0 || job.UpdatedAt.IsZero() {
		return nil
	}
	connections, err := listRelaySyncConnections(ctx, tx)
	if err != nil {
		return err
	}
	names := map[string]int64{}
	ids := map[int64]bool{}
	for _, c := range connections {
		ids[c.StationID] = true
		if _, seen := names[c.Name]; seen {
			names[c.Name] = 0
		} else {
			names[c.Name] = c.StationID
		}
	}
	grouped := map[int64][]relaySyncResult{}
	for _, r := range job.Results {
		if r.Kind == "channel" || r.Status == "channel_pending" {
			continue
		}
		if r.StationID == 0 {
			r.StationID = names[r.StationName]
		}
		if ids[r.StationID] {
			grouped[r.StationID] = append(grouped[r.StationID], r)
		}
	}
	for id, results := range grouped {
		if err := saveStationSyncStatus(ctx, tx, id, relayStationSyncStatus{Source: "legacy", UpdatedAt: job.UpdatedAt, Results: results}); err != nil {
			return err
		}
	}
	return nil
}
