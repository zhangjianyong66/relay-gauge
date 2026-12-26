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
}

var rankingMarkerSQL = rankingMarkers(false)

func rankingMarkers(terminalOnly bool) string {
	var parts []string
	for i, source := range rankingSources {
		filter := ""
		if terminalOnly && source.table == "codex_relay_requests" {
			filter = " AND s.status<>'running'"
		} else if terminalOnly {
			// Keep running snapshots visible to the read overlay without
			// queueing them at admission, routing or remote discovery.
			filter = " AND NOT EXISTS (SELECT 1 FROM codex_relay_requests r WHERE r.id=s." + source.key + " AND r.status='running')"
		}
		parts = append(parts, "(SELECT "+strconv.Itoa(i)+" AS src,"+source.key+" AS request_id FROM "+source.table+" s WHERE ranking_changed IS NOT NULL"+filter+" LIMIT 501)")
	}
	return strings.Join(parts, " UNION ALL ")
}

// During reset and backfill leave markers in place and skip the queue page.
// The worker still rechecks the generation under the meta lock before writing.
const rankingIncrementalSQL = `EXISTS(SELECT 1 FROM group_ranking_meta
	WHERE id=1 AND version=2 AND enabled AND ready AND price_epoch=built_epoch)`

// An empty result rules out queue work and rebuilds in the same snapshot
// as the marker check. The -1 hint does not consume a marker slot.
var rankingDiscoverySQL = `SELECT -1 AS src,'' AS request_id FROM group_ranking_meta
	WHERE id=1 AND version=2 AND enabled
	AND (NOT ready OR price_epoch<>built_epoch OR EXISTS(SELECT 1 FROM group_ranking_dirty))
	UNION ALL (SELECT src,request_id FROM (` + rankingMarkers(true) + `) markers
	WHERE ` + rankingIncrementalSQL + ` LIMIT ?)`

type rankingDiscovery struct {
	markers   int
	otherWork bool
}

// Older peers only set source markers. Neither their clocks nor insertion
// order are commit watermarks. Check even when the indexed queue stays busy.
func discoverRankingMarkers(ctx context.Context, db *sql.DB) (rankingDiscovery, error) {
	var work rankingDiscovery
	rows, err := db.QueryContext(ctx, rankingDiscoverySQL, rankingBatchSize)
	if err != nil {
		return work, err
	}
	defer rows.Close()
	batches := make([][]any, len(rankingSources))
	for rows.Next() {
		var src int
		var id string
		if err := rows.Scan(&src, &id); err != nil {
			return work, err
		}
		if src == -1 {
			work.otherWork = true
			continue
		}
		batches[src] = append(batches[src], id)
		work.markers++
	}
	if err := rows.Err(); err != nil {
		return work, err
	}
	return work, enqueueRankingMarkers(ctx, db, batches)
}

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

// Even FORCE INDEX on seq IN (...) can scan and lock unrelated uncommitted
// inserts. Drive both writes from the batch, probing the queue by primary key.
const rankingBatchEvents = `JSON_TABLE(?, '$[*]' COLUMNS(seq BIGINT PATH '$')) batch
 STRAIGHT_JOIN group_ranking_dirty q ON q.seq=batch.seq`

// Preserve the request-first source order as well as the event order. Do
// not let hash joins or batched key access reorder the locking probes.
var clearRankingMarkersSQL = func() string {
	var joins, sets []string
	for i, src := range rankingSources {
		alias := "s" + strconv.Itoa(i)
		joins = append(joins, " LEFT JOIN "+src.table+" "+alias+" ON "+alias+"."+src.key+"=q.request_id")
		sets = append(sets, alias+".ranking_changed=NULL")
	}
	return "UPDATE /*+ JOIN_FIXED_ORDER() NO_BNL() NO_BKA() */ " + rankingBatchEvents + strings.Join(joins, "") + " SET " + strings.Join(sets, ",")
}()
