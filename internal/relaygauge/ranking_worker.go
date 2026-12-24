package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

const rankingBatchSize = 500

func (s *store) scheduleRanking() {
	defer s.group.Done()
	delay := time.Duration(0)
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(delay):
		}
		ctx, cancel := context.WithTimeout(s.ctx, storeTimeout)
		more, err := advanceRanking(ctx, s.rankingDB)
		cancel()
		delay = 30 * time.Second
		if err != nil {
			if s.ctx.Err() != nil {
				return
			}
			slog.Warn("ranking.batch_failed", "event", "ranking.batch_failed", "error_type", fmt.Sprintf("%T", err))
			delay = 30 * time.Second
		} else if more {
			// Leave room for foreground requests between batches while still
			// draining a backlog at a steady pace.
			delay = 100 * time.Millisecond
		}
	}
}

// The meta row serializes workers. Delete only the exact events visible in our
// snapshot. AUTO_INCREMENT order is not commit order, even for the same request.
func advanceRanking(ctx context.Context, db *sql.DB) (bool, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var ready, reset bool
	var last sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT ready,price_epoch<>built_epoch,last_id FROM group_ranking_meta
 WHERE id=1 AND version=2 AND enabled=1 FOR UPDATE SKIP LOCKED`).Scan(&ready, &reset, &last)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if reset {
		for _, stmt := range []string{"DELETE FROM group_ranking_hourly", "DELETE FROM group_ranking_facts",
			"UPDATE group_ranking_meta SET built_epoch=price_epoch,ready=0,last_id=NULL WHERE id=1"} {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return false, err
			}
		}
		return true, tx.Commit()
	}
	var ids string
	var args []any
	var events []any
	if !ready {
		ids = "SELECT id AS request_id FROM codex_relay_requests"
		if last.Valid {
			ids += " WHERE id>?"
			args = append(args, last.String)
		}
		ids += " ORDER BY id LIMIT ?"
		args = append(args, rankingBatchSize)
	} else {
		rows, err := tx.QueryContext(ctx, "SELECT seq FROM group_ranking_dirty ORDER BY seq LIMIT ?", rankingBatchSize)
		if err != nil {
			return false, err
		}
		defer rows.Close()
		for rows.Next() {
			var seq int64
			if err := rows.Scan(&seq); err != nil {
				return false, err
			}
			events = append(events, seq)
		}
		if err := rows.Err(); err != nil {
			return false, err
		}
		if len(events) == 0 {
			markers, err := tx.QueryContext(ctx, "SELECT src,request_id FROM ("+rankingMarkerSQL+") markers LIMIT 500")
			if err != nil {
				return false, err
			}
			defer markers.Close()
			batches := make([][]any, len(rankingSources))
			pending := false
			for markers.Next() {
				var src int
				var id string
				if err := markers.Scan(&src, &id); err != nil {
					return false, err
				}
				batches[src] = append(batches[src], id)
				pending = true
			}
			if err := markers.Err(); err != nil {
				return false, err
			}
			if err := tx.Commit(); err != nil {
				return false, err
			}
			return pending, enqueueRankingMarkers(ctx, db, batches)
		}
		ids = "SELECT DISTINCT request_id FROM group_ranking_dirty WHERE seq IN " + rankingPlaceholders(len(events))
		args = events
	}
	changes, err := rankingChanges(ctx, tx, ids, args...)
	if err != nil {
		return false, err
	}
	if err := updateRankingHours(ctx, tx, changes); err != nil {
		return false, err
	}
	if ready {
		_, err = tx.ExecContext(ctx, "DELETE FROM group_ranking_dirty WHERE seq IN "+rankingPlaceholders(len(events)), events...)
	} else {
		for _, c := range changes {
			if !last.Valid || last.String < c.id {
				last = sql.NullString{String: c.id, Valid: true}
			}
		}
		complete := len(changes) < rankingBatchSize
		if complete {
			if err := checkRankingBackfill(ctx, tx); err != nil {
				return false, err
			}
		}
		_, err = tx.ExecContext(ctx, "UPDATE group_ranking_meta SET last_id=?,ready=? WHERE id=1", last, complete)
	}
	if err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func rankingPlaceholders(n int) string {
	return "(" + strings.TrimSuffix(strings.Repeat("?,", n), ",") + ")"
}

func updateRankingHours(ctx context.Context, tx *sql.Tx, changes []rankChange) error {
	hours := map[time.Time]rankingHour{}
	var keys, remove, facts []any
	for _, c := range changes {
		for _, f := range []*rankFact{c.old, c.next} {
			if f == nil {
				continue
			}
			t := f.Start.Truncate(time.Hour)
			if hours[t] == nil {
				hours[t] = rankingHour{}
				keys = append(keys, t)
			}
		}
		if c.next == nil {
			if c.old != nil {
				remove = append(remove, c.id)
			}
		} else {
			data, err := json.Marshal(c.next)
			if err != nil {
				return err
			}
			facts = append(facts, c.id, c.next.Start, data)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	rows, err := tx.QueryContext(ctx, "SELECT bucket,data FROM group_ranking_hourly WHERE bucket IN "+rankingPlaceholders(len(keys)), keys...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var bucket time.Time
		var raw []byte
		var h rankingHour
		if err := rows.Scan(&bucket, &raw); err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &h); err != nil {
			return err
		}
		if h == nil {
			return errRankingPending
		}
		hours[bucket] = h
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, c := range changes {
		if f := c.old; f != nil {
			if err := hours[f.Start.Truncate(time.Hour)].add(f, -1); err != nil {
				return err
			}
		}
		if f := c.next; f != nil {
			if err := hours[f.Start.Truncate(time.Hour)].add(f, 1); err != nil {
				return err
			}
		}
	}
	if len(remove) > 0 {
		if _, err := tx.ExecContext(ctx, "DELETE FROM group_ranking_facts WHERE request_id IN "+rankingPlaceholders(len(remove)), remove...); err != nil {
			return err
		}
	}
	if len(facts) > 0 {
		if _, err := tx.ExecContext(ctx, "INSERT INTO group_ranking_facts(request_id,started_at,data) VALUES "+
			strings.TrimSuffix(strings.Repeat("(?,?,?),", len(facts)/3), ",")+" ON DUPLICATE KEY UPDATE started_at=VALUES(started_at),data=VALUES(data)", facts...); err != nil {
			return err
		}
	}
	var values []any
	for t, h := range hours {
		data, err := json.Marshal(h)
		if err != nil {
			return err
		}
		values = append(values, t, data)
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO group_ranking_hourly(bucket,data) VALUES "+
		strings.TrimSuffix(strings.Repeat("(?,?),", len(hours)), ",")+" ON DUPLICATE KEY UPDATE data=VALUES(data)", values...)
	return err
}

// Concurrent source writes may be waiting in the dirty queue. Verify the two
// materialized representations against each other before publishing either.
func checkRankingBackfill(ctx context.Context, tx *sql.Tx) error {
	var facts int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM group_ranking_facts").Scan(&facts); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, "SELECT data FROM group_ranking_hourly")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		var h rankingHour
		if err := rows.Scan(&raw); err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &h); err != nil {
			return err
		}
		if h == nil {
			return errRankingPending
		}
		for _, a := range h {
			if a == nil || a.Total <= 0 || a.Total > facts {
				return errRankingPending
			}
			facts -= a.Total
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if facts != 0 {
		return errRankingPending
	}
	return nil
}
