package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"relaygauge/internal/logging"
)

const rankingBatchSize = 500

func (s *store) scheduleRanking() {
	defer s.group.Done()
	s.runRanking(30 * time.Second)
}

func (s *store) runRanking(interval time.Duration) {
	// Anchor peer discovery independently of local activity. Leave room for
	// the coalescing delay without moving the next scan on every wake.
	const merge = 100 * time.Millisecond
	var scanAt time.Time
	runBackground(s.ctx, s.rankingWake, func() (time.Time, error) {
		select {
		case <-s.ctx.Done():
			return time.Time{}, s.ctx.Err()
		case <-time.After(merge):
		}
		ctx, cancel := context.WithTimeout(s.ctx, storeTimeout)
		defer cancel()
		var scanErr error
		if now := time.Now(); !now.Before(scanAt) {
			var work rankingDiscovery
			work, scanErr = discoverRankingMarkers(ctx, s.rankingDB)
			if scanErr == nil && work.markers < rankingBatchSize {
				scanAt = now.Add(interval - merge)
				if work.markers == 0 && !work.otherWork {
					return scanAt, nil
				}
			}
		}
		more, err := consumeRankingBatch(ctx, s.rankingDB)
		err = errors.Join(scanErr, err)
		if err != nil {
			if s.ctx.Err() == nil {
				slog.Warn("ranking.batch_failed", append([]any{"event", "ranking.batch_failed"}, logging.ErrorMetadata(err)...)...)
			}
			return time.Time{}, err
		}
		if more || scanAt.IsZero() {
			return time.Now(), nil
		}
		return scanAt, nil
	})
}

func advanceRanking(ctx context.Context, db *sql.DB) (bool, error) {
	work, err := discoverRankingMarkers(ctx, db)
	if err != nil || work.markers > 0 || !work.otherWork {
		return work.markers > 0, err
	}
	return consumeRankingBatch(ctx, db)
}

// Source markers are durable even without the optional fast path. Only
// tolerate errors rejecting this INSERT before execution; never hide a
// transaction rollback (e.g. deadlock), cancellation or connection failure.
func (s *store) queueRanking(ctx context.Context, tx *sql.Tx, ids ...any) error {
	if !s.rankingSummary || len(ids) == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO group_ranking_dirty(request_id) VALUES "+strings.TrimSuffix(strings.Repeat("(?),", len(ids)), ","), ids...)
	if err == nil {
		return nil
	}
	var server *mysql.MySQLError
	if errors.As(err, &server) {
		switch server.Number {
		case 1054, 1146, 1364, // unknown column, missing table, required column without default
			1142, 1143: // table or column access denied
			slog.Warn("ranking.queue_unavailable", "event", "ranking.queue_unavailable", "mysql_code", server.Number)
			return nil
		}
	}
	return err
}

// The meta row serializes workers. Delete only the exact events visible in our
// snapshot. AUTO_INCREMENT order is not commit order, even for the same request.
func consumeRankingBatch(ctx context.Context, db *sql.DB) (bool, error) {
	// Read candidate sequence numbers without taking a gap lock against
	// incoming inserts. The worker rechecks these exact rows under the meta lock.
	// Select FIFO, then lock requests in the same primary-key order as price backfill.
	// The mutually exclusive rebuild hint shares the snapshot, not the queue
	// page. Only NULL is outside the signed BIGINT primary key's domain.
	rows, err := db.QueryContext(ctx, `SELECT seq FROM (
 (SELECT seq,request_id FROM group_ranking_dirty WHERE `+rankingIncrementalSQL+` ORDER BY seq LIMIT ?)
 UNION ALL SELECT NULL,NULL FROM group_ranking_meta
 WHERE id=1 AND version=2 AND enabled AND (NOT ready OR price_epoch<>built_epoch)
 ) batch ORDER BY request_id,seq`, rankingBatchSize)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var events []int64
	var rebuild bool
	var seq sql.NullInt64
	for rows.Next() {
		if err := rows.Scan(&seq); err != nil {
			return false, err
		}
		if seq.Valid {
			events = append(events, seq.Int64)
		} else {
			rebuild = true
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if len(events) == 0 && !rebuild {
		return false, nil
	}

	// Missing source rows (e.g. a not-yet-written cache estimate) must not
	// gap-lock inserts while we wait for another request. Read sources and
	// old facts in one statement, including during rebuild. Additional price
	// and aggregate reads are stable under the meta lock: price triggers must
	// advance the epoch and other workers need the same lock. Rebuild never
	// consumes pending events. Later source writes leave fresh markers.
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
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
		if err := resetRankingBatch(ctx, tx); err != nil {
			return false, err
		}
		return true, tx.Commit()
	}
	var ids string
	var args []any
	if !ready {
		ids = "SELECT id AS request_id FROM codex_relay_requests"
		if last.Valid {
			ids += " WHERE id>?"
			args = append(args, last.String)
		}
		ids += " ORDER BY id LIMIT ?"
		args = append(args, rankingBatchSize)
	} else {
		if len(events) == 0 {
			return false, nil
		}
		// Clear only markers covered by still-pending events, before taking
		// the statement snapshot. A concurrent writer either precedes this
		// update or sets a fresh marker after commit.
		batch, err := json.Marshal(events)
		if err != nil {
			return false, err
		}
		args = []any{string(batch)}
		if _, err := tx.ExecContext(ctx, clearRankingMarkersSQL, args...); err != nil {
			return false, err
		}
		ids = "SELECT DISTINCT q.request_id FROM " + rankingBatchEvents
	}
	changes, err := rankingChanges(ctx, tx, ids, args...)
	if err != nil {
		return false, err
	}
	if err := updateRankingHours(ctx, tx, changes); err != nil {
		return false, err
	}
	if ready {
		_, err = tx.ExecContext(ctx, "DELETE /*+ NO_BNL() */ q FROM "+rankingBatchEvents, args...)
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

// The epoch mismatch is the durable reset signal, including for older workers.
// Under the meta lock, drain both primary keys in order with one shared budget.
func resetRankingBatch(ctx context.Context, tx *sql.Tx) error {
	result, err := tx.ExecContext(ctx, "DELETE FROM group_ranking_hourly ORDER BY bucket LIMIT ?", rankingBatchSize)
	if err != nil {
		return err
	}
	hours, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if remaining := rankingBatchSize - hours; remaining > 0 {
		if _, err := tx.ExecContext(ctx, "DELETE FROM group_ranking_facts ORDER BY request_id LIMIT ?", remaining); err != nil {
			return err
		}
	}
	// Even an exactly full batch can finish the reset. Only then start a
	// fresh backfill at the latest price epoch, never at an old cursor.
	_, err = tx.ExecContext(ctx, `UPDATE group_ranking_meta SET ready=0,last_id=NULL,
 built_epoch=IF(EXISTS(SELECT 1 FROM group_ranking_hourly) OR EXISTS(SELECT 1 FROM group_ranking_facts),
                built_epoch,price_epoch) WHERE id=1`)
	return err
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
