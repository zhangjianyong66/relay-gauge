package modelcheck

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"time"
)

const unlockedRunning = `status='running' AND finished_at IS NULL
 AND IS_FREE_LOCK(CONCAT(CAST(? AS CHAR CHARACTER SET ascii),LEFT(SHA2(id,256),40)))=1`

// Older nodes release ownership before their final transaction. Observe the
// same unowned row twice, never inferring a disconnect from request age.
func (s *store) recoverCodexRequests() {
	defer s.group.Done()
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	var previous map[string]time.Time
	for {
		ctx, cancel := context.WithTimeout(s.ctx, storeTimeout)
		next, count, err := s.recoverCodexBatch(ctx, previous)
		cancel()
		if err != nil && s.ctx.Err() == nil {
			slog.Warn("codex.request_recovery_failed", "event", "codex.request_recovery_failed", "error", err.Error())
			previous = nil
		} else {
			previous = next
			if count > 0 {
				slog.Info("codex.requests_recovered", "event", "codex.requests_recovered", "count", count)
			}
		}
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *store) recoverCodexBatch(ctx context.Context, previous map[string]time.Time) (map[string]time.Time, int64, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer conn.Close()
	if err = s.target.checkConnection(ctx, conn); err != nil {
		return nil, 0, err
	}
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT id FROM codex_relay_requests WHERE `+unlockedRunning+`
 ORDER BY started_at,id LIMIT 500`, codexRequestLockPrefix)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	now := time.Now()
	next := make(map[string]time.Time)
	var ids []any
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, 0, err
		}
		first, ok := previous[id]
		if !ok {
			first = now
		}
		if now.Sub(first) >= 30*time.Second {
			ids = append(ids, id)
		} else {
			next[id] = first
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if len(ids) == 0 {
		return next, 0, nil
	}
	in := "(" + strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",") + ")"
	result, err := tx.ExecContext(ctx, `UPDATE codex_relay_requests SET status='disconnected',
 error='请求锁已释放，未能保存最终状态，实际结束时间未知。' WHERE `+unlockedRunning+" AND id IN "+in, append([]any{codexRequestLockPrefix}, ids...)...)
	if err != nil {
		return nil, 0, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return nil, 0, err
	}
	if n == 0 {
		// Another node may have committed the same batch first.
		return next, 0, nil
	}
	if n != int64(len(ids)) {
		return nil, 0, errors.New("恢复期间请求状态已变化")
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO codex_relay_interruptions(request_id)
 SELECT id FROM codex_relay_requests WHERE id IN `+in, ids...); err != nil {
		return nil, 0, err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM codex_relay_request_live_metrics WHERE request_id IN "+in, ids...); err != nil {
		return nil, 0, err
	}
	if err = tx.Commit(); err != nil {
		return nil, 0, err
	}
	return next, n, nil
}
