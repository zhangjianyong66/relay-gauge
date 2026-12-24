package relaygauge

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"math"
	"reflect"
	"time"
)

func verifyRankings(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var model string
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE((SELECT model FROM codex_relay_requests WHERE group_id IS NOT NULL AND model<>'' GROUP BY BINARY model,model ORDER BY COUNT(*) DESC LIMIT 1),'')").Scan(&model); err != nil {
		return err
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	for _, scope := range []struct {
		name   string
		since  time.Time
		model  string
		passed bool
	}{
		{"7d", now.AddDate(0, 0, -7), "", false}, {"30d", now.AddDate(0, 0, -30), "", false}, {"all", time.Time{}, "", false}, {"route", time.Time{}, model, true},
	} {
		start := time.Now()
		old, err := readRankingTx(ctx, tx, scope.since, scope.model, scope.passed, false, false)
		if err != nil {
			return err
		}
		mid := time.Now()
		fresh, err := readRankingTx(ctx, tx, scope.since, scope.model, scope.passed, true, true)
		if err != nil {
			return err
		}
		equal := sameRankings(old, fresh)
		slog.Info("ranking.compare", "event", "ranking.compare", "scope", scope.name, "groups", len(fresh.Groups), "equal", equal, "legacy_ms", mid.Sub(start).Milliseconds(), "summary_ms", time.Since(mid).Milliseconds())
		if !equal {
			return errors.New("排名汇总与明细不一致")
		}
	}
	return tx.Commit()
}

func sameRankings(old, fresh groupRankings) bool {
	if len(old.Groups) != len(fresh.Groups) || !reflect.DeepEqual(old.Models, fresh.Models) || old.From != fresh.From {
		return false
	}
	for i, a := range old.Groups {
		b := fresh.Groups[i]
		// MySQL averages floating-point milliseconds in a different order.
		close := func(x, y *float64) bool { return x != nil && y != nil && math.Abs(*x-*y) < 1e-8 }
		if close(a.AvgDurationMS, b.AvgDurationMS) {
			b.AvgDurationMS = a.AvgDurationMS
		}
		if close(a.AvgFirstByteMS, b.AvgFirstByteMS) {
			b.AvgFirstByteMS = a.AvgFirstByteMS
		}
		if !reflect.DeepEqual(a, b) {
			return false
		}
	}
	return true
}
