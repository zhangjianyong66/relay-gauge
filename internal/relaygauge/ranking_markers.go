package relaygauge

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
)

// Request IDs are immutable in the relay. A non-NULL marker means the
// source row has changed, independent of clock precision or commit order.
var rankingSources = []struct{ table, key string }{
	{"codex_relay_requests", "id"},
	{"codex_relay_request_stations", "request_id"},
	{"codex_relay_request_details", "request_id"},
	{"codex_relay_request_usage", "request_id"},
	{"codex_relay_request_costs", "request_id"},
	{"codex_cache_estimates", "request_id"},
	{"codex_relay_billing", "request_id"},
}

var rankingMarkerSQL = func() string {
	var parts []string
	for i, source := range rankingSources {
		parts = append(parts, "(SELECT "+strconv.Itoa(i)+" AS src,"+source.key+" AS request_id FROM "+source.table+" WHERE ranking_changed IS NOT NULL LIMIT 501)")
	}
	return strings.Join(parts, " UNION ALL ")
}()

const rankingEventSQL = "SELECT request_id FROM group_ranking_dirty"

var rankingPendingSQL = "SELECT DISTINCT request_id FROM (" + rankingEventSQL + " UNION ALL SELECT request_id FROM (" + rankingMarkerSQL + ") markers) pending LIMIT 501"

// Move markers to the durable queue before recomputing facts. Each update is
// the last operation before commit and touches one source only. A racing write
// either commits before this handoff (covered by the event) or sets a new
// marker after it. No source locks are held while building the aggregates.
func enqueueRankingMarkers(ctx context.Context, db *sql.DB, batches [][]any) error {
	for i, ids := range batches {
		if len(ids) == 0 {
			continue
		}
		source := rankingSources[i]
		tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO group_ranking_dirty(request_id) VALUES "+strings.TrimSuffix(strings.Repeat("(?),", len(ids)), ","), ids...); err == nil {
			_, err = tx.ExecContext(ctx, "UPDATE "+source.table+" FORCE INDEX (PRIMARY) SET ranking_changed=NULL WHERE ranking_changed IS NOT NULL AND "+source.key+" IN "+rankingPlaceholders(len(ids)), ids...)
		}
		if err != nil {
			tx.Rollback()
			return err
		}
		if err = tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}
