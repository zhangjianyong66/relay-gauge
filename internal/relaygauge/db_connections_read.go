package relaygauge

import (
	"context"
	"database/sql"
	"log/slog"
	"time"

	"relaygauge/internal/dbtraffic"
)

type readScope int

const (
	smallRead readScope = iota
	bulkRead
	rankingRead
)

func (s *store) observeWait(kind string, start time.Time) {
	if s.guard != nil && s.guard.waitObserver != nil {
		s.guard.waitObserver(kind, time.Since(start))
	}
}

// Long-held station locks and ordinary reads share a budget. Recovery and
// lease probes borrow directly; neither ever needs a second ordinary slot.
func (s *store) borrow(ctx context.Context, db *sql.DB, ordinary bool) (*sql.Conn, func(), error) {
	kind := "main"
	if db != s.db {
		kind = "ranking"
	}
	defer s.observeWait(kind, time.Now())
	release := func() {}
	if ordinary && db == s.db && s.guard != nil && s.guard.ordinary != nil {
		select {
		case s.guard.ordinary <- struct{}{}:
			release = func() { <-s.guard.ordinary }
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-s.guard.ctx.Done():
			return nil, nil, errStoreUnavailable
		}
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		release()
		return nil, nil, err
	}
	return conn, release, nil
}

// Only complete, side-effect-free reads enter here. Each attempt owns one
// session, so database/sql cannot replay statements on a different snapshot.
// The caller must build a fresh result on every invocation.
func pooledRead[T any](parent context.Context, s *store, scope readScope, read func(context.Context, *sql.Conn) (T, error)) (T, error) {
	ctx, cancel := context.WithTimeout(parent, storeTimeout)
	defer cancel()
	db := s.db
	if s.rankingDB != nil && (scope == rankingRead || scope == bulkRead && s.selectiveReads) {
		db = s.rankingDB
		if s.poolFallback || s.fallbackUntil.Load() > time.Now().UnixNano() {
			db = s.db
			ctx = dbtraffic.PoolFallback.Context(ctx)
		}
	}
	result, err := readAttempt(ctx, s, db, read)
	if !disconnected(err) || ctx.Err() != nil || s.guard != nil && s.guard.ctx.Err() != nil {
		return result, err
	}
	if db != s.db && s.allowPoolFallback {
		db = s.db
		ctx = dbtraffic.PoolFallback.Context(ctx)
		s.fallbackUntil.Store(time.Now().Add(5 * time.Second).UnixNano())
		slog.Warn("ranking.pool_fallback", "event", "ranking.pool_fallback")
	} else {
		ctx = dbtraffic.ReadRetry.Context(ctx)
	}
	return readAttempt(ctx, s, db, read)
}

func readAttempt[T any](ctx context.Context, s *store, db *sql.DB, read func(context.Context, *sql.Conn) (T, error)) (T, error) {
	var zero T
	conn, release, err := s.borrow(ctx, db, true)
	if err != nil {
		return zero, err
	}
	defer release()
	defer conn.Close()
	return read(ctx, conn)
}
