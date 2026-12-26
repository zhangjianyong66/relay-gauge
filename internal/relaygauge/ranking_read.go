package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// Keep historical models selectable without transferring all their hourly data.
func rankingModels(ctx context.Context, tx *sql.Tx, models map[string]struct{}) error {
	// Reject already selectable models before looking up route snapshots.
	// Bound the parameter list; a large catalog can use the unfiltered query.
	query := "SELECT DISTINCT BINARY r.model " + groupRankingRequestBase + groupRankingMembership
	var args []any
	budget := 4096
	for model := range models {
		budget -= len(model) + 3 // quotes and separator
		if budget < 0 {
			args = nil
			break
		}
		args = append(args, model)
	}
	if len(args) > 0 {
		query += " AND BINARY r.model NOT IN " + rankingPlaceholders(len(args))
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		if name != "" {
			models[name] = struct{}{}
		}
	}
	return rows.Err()
}

func loadRankingSummary(ctx context.Context, tx *sql.Tx, groups, catalog []groupRanking, models map[string]struct{}, since time.Time, model string, passed []detectionTarget, passedOnly, shadow bool) error {
	return loadRankingSummaryFiltered(ctx, tx, groups, catalog, models, since, time.Time{}, model, passed, passedOnly, false, shadow)
}

// Limit events before deduplication so even a queue of repeated IDs has a
// bounded probe. Only a distinct full prefix proves overflow; otherwise the
// usual overlay still checks the entire queue together with all six markers.
var rankingReadySQL = fmt.Sprintf(`SELECT enabled AND (serving OR ?) AND ready AND version=2 AND price_epoch=built_epoch
 AND (SELECT COUNT(DISTINCT request_id) <= %d FROM (`+rankingEventSQL+` ORDER BY seq LIMIT %d) q) AS ok
 FROM group_ranking_meta WHERE id=1`, rankingBatchSize, rankingBatchSize+1)

func loadRankingSummaryFiltered(ctx context.Context, tx *sql.Tx, groups, catalog []groupRanking, models map[string]struct{}, since, to time.Time, model string, judged []detectionTarget, passedOnly, excludeFailed, shadow bool) error {
	var ready bool
	if err := tx.QueryRowContext(ctx, rankingReadySQL, shadow).Scan(&ready); err != nil {
		return err
	}
	if !ready {
		return errRankingPending
	}
	all := map[rankingKey]int64{}
	sums := map[rankingKey]*rankStats{}
	add := func(key rankingKey, a *rankStats, sign int64) {
		if sums[key] == nil {
			sums[key] = new(rankStats)
		}
		sums[key].merge(a, sign)
	}
	cutoff := since.Truncate(time.Hour)
	hours := "SELECT bucket,data FROM group_ranking_hourly"
	var args []any
	if !since.IsZero() {
		if err := rankingModels(ctx, tx, models); err != nil {
			return err
		}
		hours += " WHERE bucket>=?"
		args = append(args, cutoff)
	}
	rows, err := tx.QueryContext(ctx, hours, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var t time.Time
		var raw []byte
		var h rankingHour
		if err := rows.Scan(&t, &raw); err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &h); err != nil {
			return err
		}
		if h == nil {
			return errRankingPending
		}
		for encoded, a := range h {
			var k rankingKey
			if err := json.Unmarshal([]byte(encoded), &k); err != nil {
				return err
			}
			if a == nil || a.Total <= 0 {
				return errRankingPending
			}
			all[k] += a.Total
			if !t.Before(since) {
				add(k, a, 1)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !cutoff.Equal(since) {
		rows, err := tx.QueryContext(ctx, "SELECT data FROM group_ranking_facts WHERE started_at>=? AND started_at<?", since, cutoff.Add(time.Hour))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var raw []byte
			var f rankFact
			if err := rows.Scan(&raw); err != nil {
				return err
			}
			if err := json.Unmarshal(raw, &f); err != nil {
				return err
			}
			add(f.Key, &f.Stats, 1)
		}
		if err := rows.Err(); err != nil {
			return err
		}
	}
	changes, err := rankingChanges(ctx, tx, rankingPendingSQL)
	if err != nil {
		return err
	}
	if len(changes) > rankingBatchSize {
		return errRankingPending
	}
	overlay := func(f *rankFact, sign int64) {
		if f == nil {
			return
		}
		if !f.Start.Before(cutoff) {
			all[f.Key] += sign
		}
		if !f.Start.Before(since) {
			add(f.Key, &f.Stats, sign)
		}
	}
	for _, c := range changes {
		overlay(c.old, -1)
		overlay(c.next, 1)
	}
	// The shared facts also serve legacy reads (including in-flight requests).
	// After overlay they represent current rows: subtract only their current contribution.
	if !to.IsZero() {
		ids := "SELECT id AS request_id FROM codex_relay_requests WHERE group_id IS NOT NULL AND (status='running' OR started_at>=?)"
		args := []any{to}
		if !since.IsZero() {
			ids += " AND started_at>=?"
			args = append(args, since)
		}
		excluded, err := rankingChanges(ctx, tx, ids+" LIMIT 501", args...)
		if err != nil {
			return err
		}
		if len(excluded) > rankingBatchSize {
			return errRankingPending
		}
		for _, c := range excluded {
			if c.next != nil {
				add(c.next.Key, &c.next.Stats, -1)
			}
		}
		counts := make(map[int64]int64)
		for k, a := range sums {
			// Partial-hour facts can outlive a missing hourly key. A key
			// absent from all would otherwise disappear during filtering.
			if a.Total < 0 || a.Total > all[k] {
				return errRankingPending
			}
			counts[k.Group] += a.Total
		}
		if err := checkRankingPopulation(ctx, tx, since, to, counts); err != nil {
			return err
		}
	}
	allowed := map[rankingKey]bool{}
	for _, p := range judged {
		allowed[rankingKey{Group: p.GroupID, Model: p.Model}] = true
	}
	totals := map[int64]*rankStats{}
	stations := map[int64]int64{}
	for _, g := range catalog {
		totals[g.GroupID] = new(rankStats)
		stations[g.GroupID] = g.StationID
	}
	for k, n := range all {
		if n < 0 {
			return errRankingPending
		}
		if n == 0 || totals[k.Group] == nil || k.HasStation && k.Station != stations[k.Group] {
			continue
		}
		if k.Model != "" {
			models[k.Model] = struct{}{}
		}
		judgedTarget := allowed[rankingKey{Group: k.Group, Model: k.Model}]
		if model != "" && model != k.Model || passedOnly && !judgedTarget || excludeFailed && judgedTarget {
			continue
		}
		if a := sums[k]; a != nil {
			if a.Total < 0 || a.Total > n {
				return errRankingPending
			}
			totals[k.Group].merge(a, 1)
		}
	}
	for i := range groups {
		a := totals[groups[i].GroupID]
		if err := a.apply(&groups[i]); err != nil {
			return err
		}
		// paginate binds this intermediate digest to the full request filter.
		// Interruptions have no independent ranking marker; recheck groups
		// containing disconnected requests directly against the live tables.
		if !to.IsZero() && a.Total > 0 && a.Total == a.Success+a.Failed {
			groups[i].Snapshot = fmt.Sprintf("%X", a.Stamp)
		}
	}
	return nil
}

// Reconcile before station, model and judgment filters. Facts include every
// assigned request, so validating terminal counts here needs no route or cost
// joins and still detects a completely missing hour (including the last key).
func checkRankingPopulation(ctx context.Context, tx *sql.Tx, since, to time.Time, counts map[int64]int64) error {
	query := `SELECT r.group_id,COUNT(*) FROM codex_relay_requests r WHERE r.group_id IS NOT NULL AND ` + codexTerminalSQL + ` AND r.started_at<?`
	args := []any{to}
	if !since.IsZero() {
		query += " AND r.started_at>=?"
		args = append(args, since)
	}
	rows, err := tx.QueryContext(ctx, query+" GROUP BY r.group_id", args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, n int64
		if err := rows.Scan(&id, &n); err != nil {
			return err
		}
		if counts[id] != n {
			return errRankingPending
		}
		delete(counts, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, n := range counts {
		if n != 0 {
			return errRankingPending
		}
	}
	return nil
}
