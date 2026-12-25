package relaygauge

import (
	"context"
	"database/sql"
	"log/slog"
	"sync"
	"time"

	"relaygauge/internal/openai"
)

// Keep DB latency off the SSE read path. A quiet stream still publishes its
// last delta on the next tick. The final write always uses the full snapshot.
func (s *store) generateWithProgress(task runTask) (string, openai.Metrics, error) {
	var mu sync.Mutex
	var latest openai.Metrics
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				mu.Lock()
				snapshot := latest
				latest = openai.Metrics{}
				mu.Unlock()
				if snapshot.StartedAtMS != 0 {
					if err := s.writeProgress(task.id, snapshot); err != nil {
						slog.Error("generation.metrics_write_failed", "event", "generation.metrics_write_failed", "run_id", task.id, "error", err.Error())
						mu.Lock()
						if latest.StartedAtMS == 0 {
							latest = snapshot
						}
						mu.Unlock()
					}
				}
			}
		}
	}()
	defer func() {
		close(stop)
		<-done
	}()
	return generate(s.ctx, task, func(metrics openai.Metrics) {
		mu.Lock()
		latest = metrics
		mu.Unlock()
	})
}

func (s *store) writeProgress(id int64, metrics openai.Metrics) error {
	return s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var owned int64
		err := tx.QueryRowContext(ctx, `SELECT r.id FROM runs r JOIN run_owners o ON o.run_id = r.id
			WHERE r.id = ? AND r.status = 'running' AND o.instance_id = ? FOR UPDATE`, id, s.instanceID).Scan(&owned)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		return saveGenerationMetrics(ctx, tx, id, metrics)
	})
}

func clearGenerationProgress(ctx context.Context, tx *sql.Tx, id int64) error {
	_, err := tx.ExecContext(ctx, `DELETE metrics, tokens, upstream FROM run_generation_metrics metrics
		LEFT JOIN run_generation_usage tokens ON tokens.run_id = metrics.run_id
		LEFT JOIN run_generation_upstream_ids upstream ON upstream.run_id = metrics.run_id
		WHERE metrics.run_id = ?`, id)
	return err
}

func saveGenerationMetrics(ctx context.Context, tx *sql.Tx, id int64, m openai.Metrics) error {
	if m.UpstreamRequestID != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO run_generation_upstream_ids(run_id,request_id) VALUES(?,?) ON DUPLICATE KEY UPDATE request_id=VALUES(request_id)`, id, m.UpstreamRequestID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO run_generation_metrics
        (run_id,started_at_ms,last_output_at_ms,first_text_ms,duration_ms,character_count,output_tokens,failure_kind)
        VALUES (?,?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE last_output_at_ms=?,first_text_ms=?,duration_ms=?,character_count=?,output_tokens=?,failure_kind=?`,
		id, m.StartedAtMS, m.LastOutputAtMS, m.FirstTextMS, m.DurationMS, m.Characters, m.OutputTokens, m.FailureKind,
		m.LastOutputAtMS, m.FirstTextMS, m.DurationMS, m.Characters, m.OutputTokens, m.FailureKind); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO run_generation_usage(run_id,input_tokens,cached_tokens,total_tokens) VALUES (?,?,?,?)
        ON DUPLICATE KEY UPDATE input_tokens=VALUES(input_tokens),cached_tokens=VALUES(cached_tokens),total_tokens=VALUES(total_tokens)`,
		id, m.InputTokens, m.CachedTokens, m.TotalTokens)
	return err
}
