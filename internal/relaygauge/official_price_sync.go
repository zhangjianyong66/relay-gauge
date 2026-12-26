package relaygauge

import (
	"context"
	"database/sql"
	"log/slog"
	"time"

	"relaygauge/internal/logging"
)

func nextPriceCheck(now time.Time, failures int) time.Time {
	t := now.In(time.FixedZone("CST", 8*3600))
	next := time.Date(t.Year(), t.Month(), t.Day(), 3, 0, 0, 0, t.Location()).UTC()
	if !next.After(now) {
		next = next.Add(24 * time.Hour)
	}
	if failures >= 1 && failures <= 3 {
		retry := now.Add([]time.Duration{10 * time.Minute, time.Hour, 6 * time.Hour}[failures-1])
		if retry.Before(next) {
			return retry
		}
	}
	return next
}

// Row 1 serializes the schedule, manual decisions and each backfill batch.
// Subsequent rows are the audit log of individual fetches.
func (s *store) schedulePrices() {
	defer s.group.Done()
	runBackground(s.ctx, s.priceWake, func() (time.Time, error) {
		next, err := s.priceTick()
		if err != nil && s.ctx.Err() == nil {
			// A duplicate-key message can contain the request ID.
			slog.Error("official_price.task_failed", logging.ErrorMetadata(err)...)
		}
		return next, err
	})
}

func (s *store) priceTick() (time.Time, error) {
	var delay sql.NullInt64
	var fill bool
	// Match the lease and same-node grace in claimPriceCheck. An unbound
	// worker can still backfill estimates, but must not spin on a past check.
	err := s.withConnection(func(ctx context.Context, c *sql.Conn) error {
		return c.QueryRowContext(ctx, `SELECT IF(EXISTS(SELECT 1 FROM official_price_proxy_bindings b JOIN proxy_nodes n
   ON n.id=b.proxy_node_id AND n.node_id=b.node_id WHERE b.node_id=? AND n.available),
   TIMESTAMPDIFF(MICROSECOND,UTC_TIMESTAMP(6),GREATEST(COALESCE(lease_until,next_at),
   IF(attempt>0 AND node=?,next_at+INTERVAL 30 SECOND,next_at))),NULL),fill
   FROM official_price_sync_runs WHERE id=1`, s.nodeID, s.nodeID).Scan(&delay, &fill)
	})
	if err != nil {
		return time.Time{}, err
	}
	now := time.Now()
	var next time.Time
	due := delay.Valid && delay.Int64 <= 0
	if delay.Valid && !due {
		next = now.Add(time.Duration(delay.Int64) * time.Microsecond)
	}
	if !due && !fill && s.nextEstimateSweep.After(now) {
		return earlier(next, s.nextEstimateSweep), nil
	}
	more, err := s.runPriceBatch(due, fill)
	if err != nil {
		return next, err
	}
	if more || due {
		return earlier(next, time.Now().Add(250*time.Millisecond)), nil
	}
	return earlier(next, s.nextEstimateSweep), nil
}

func (s *store) runPriceBatch(due, fill bool) (bool, error) {
	conn, release, err := s.borrow(s.ctx, s.db, true)
	if err != nil {
		return false, err
	}
	defer release()
	defer conn.Close()
	if err = s.target.checkConnection(s.ctx, conn); err != nil {
		return false, err
	}
	if due {
		var check *priceCheck
		err = inTransaction(s.ctx, conn, func(ctx context.Context, tx *sql.Tx) error {
			var claimErr error
			check, claimErr = s.claimPriceCheck(ctx, tx, false)
			return claimErr
		})
		if err != nil {
			return false, err
		}
		if check != nil {
			conn.Close()
			return true, s.runPriceCheck(check)
		}
	}

	// Run the historical sweep at startup, then periodically for records
	// written by older nodes during a rolling upgrade.
	if !fill && time.Now().Before(s.nextEstimateSweep) {
		return false, nil
	}
	tx, err := conn.BeginTx(s.ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err = tx.QueryRowContext(s.ctx, "SELECT fill FROM official_price_sync_runs WHERE id=1 FOR UPDATE").Scan(&fill); err != nil {
		return false, err
	}
	if !fill {
		n, err := s.backfillCacheEstimates(s.ctx, tx)
		if err != nil {
			return false, err
		}
		if err := tx.Commit(); err != nil {
			return false, err
		}
		if n > 0 {
			signalBackground(s.rankingWake)
		}
		if n < 200 {
			s.nextEstimateSweep = time.Now().Add(10 * time.Minute)
		}
		return n >= 200, nil
	}
	n, err := s.backfillPrices(s.ctx, tx)
	if err != nil {
		return false, err
	}
	if n < 200 {
		if _, err = tx.ExecContext(s.ctx, "UPDATE official_price_sync_runs SET fill=0 WHERE id=1"); err != nil {
			return false, err
		}
	}
	err = tx.Commit()
	if err == nil && n > 0 {
		signalBackground(s.rankingWake)
	}
	return true, err
}

func (s *store) finishPriceCheck(owner string, rates map[string]priceRate, fetchErr error) error {
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var now time.Time
		var failures int
		err := tx.QueryRowContext(ctx, `SELECT UTC_TIMESTAMP(6),attempt FROM official_price_sync_runs WHERE id=1 AND owner=? AND lease_until>UTC_TIMESTAMP(6) FOR UPDATE`, owner).Scan(&now, &failures)
		if err != nil {
			return err
		}
		message := ""
		if fetchErr != nil {
			failures++
			message = fetchErr.Error()
			slog.Warn("official_price.check_failed", "reason", message)
		} else {
			failures = 0
			prices, err := readPrices(ctx, tx)
			if err != nil {
				return err
			}
			for model := range rates {
				if prices[model] == nil {
					prices[model] = &modelPrice{Model: model}
				}
			}
			var changes []priceChange
			for model, p := range prices {
				var observed *priceRate
				if r, ok := rates[model]; ok {
					observed = &r
				}
				changes = append(changes, p.observe(observed, priceTime(now))...)
			}
			if err = savePrices(ctx, tx, prices, changes); err != nil {
				return err
			}
		}
		next := nextPriceCheck(now, failures)
		if failures >= 4 || next.Equal(nextPriceCheck(now, 0)) {
			failures = 0
		}
		_, err = tx.ExecContext(ctx, `UPDATE official_price_sync_runs SET finished=?,message=?,attempt=?,node=?,next_at=?,lease_until=NULL,owner=NULL,
 last_success=IF(?, ?,last_success),fill=fill OR ? WHERE id=1`, now, message, failures, s.nodeID, next, fetchErr == nil, now, fetchErr == nil)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO official_price_sync_runs(started,finished,message,node,next_at) SELECT started,finished,message,node,next_at FROM official_price_sync_runs WHERE id=1`)
		return err
	})
	if err == nil && fetchErr == nil {
		signalBackground(s.rankingWake)
	}
	return err
}

func (s *store) changePrice(action, model, id string) error {
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var now time.Time
		if err := tx.QueryRowContext(ctx, "SELECT UTC_TIMESTAMP(6) FROM official_price_sync_runs WHERE id=1 FOR UPDATE").Scan(&now); err != nil {
			return err
		}
		prices, err := readPrices(ctx, tx)
		if err != nil {
			return err
		}
		p := prices[model]
		if p == nil {
			return validationError("未找到模型。")
		}
		c, err := p.decide(id, action == "confirm", priceTime(now))
		if err != nil {
			return err
		}
		if err = savePrices(ctx, tx, map[string]*modelPrice{model: p}, []priceChange{c}); err != nil {
			return err
		}
		if action == "confirm" {
			_, err = tx.ExecContext(ctx, "UPDATE official_price_sync_runs SET fill=1 WHERE id=1")
		}
		return err
	})
	if err == nil {
		signalBackground(s.rankingWake)
		s.wakePrices()
	}
	return err
}
