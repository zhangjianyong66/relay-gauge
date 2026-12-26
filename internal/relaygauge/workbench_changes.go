package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// The revision is part of the business transaction. The local signal is only
// a hint, published after commit; another entry sees the same revision in SQL.
const (
	configChanged  = `UPDATE workbench_versions SET config=config+1 WHERE id=1`
	worksChanged   = `UPDATE workbench_versions SET works=works+1 WHERE id=1`
	reviewsChanged = `UPDATE workbench_versions SET reviews=reviews+1 WHERE id=1`
)

type workbenchMonitor struct {
	mu       sync.Mutex
	changes  chan struct{}
	revision uint64
	reads    map[string]*workbenchFlight
}

func (s *store) workbenchWrite(parent context.Context, change string, action func(context.Context, *sql.Tx) error) error {
	err := s.relayStationTransaction(parent, func(ctx context.Context, tx *sql.Tx) error {
		if err := action(ctx, tx); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, change)
		return err
	})
	if err == nil {
		s.signalWorkbench()
	}
	return err
}

func (s *store) signalWorkbench() {
	m := &s.workbench
	m.mu.Lock()
	defer m.mu.Unlock()
	m.revision++
	if m.changes != nil {
		close(m.changes)
		m.changes = nil
	}
}

func (m *workbenchMonitor) watch() (<-chan struct{}, uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.changes == nil {
		m.changes = make(chan struct{})
	}
	return m.changes, m.revision
}

func (h *benchmarkHandler) workbenchEvents(w http.ResponseWriter, r *http.Request) {
	s := h.workspace
	flusher, ok := w.(http.Flusher)
	if !ok || s == nil || s.ctx == nil || s.ctx.Err() != nil {
		writeError(w, 503, "工作台事件暂不可用。")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	name := "ready"
	for h.active(sessionToken(r)) {
		ch, revision := s.workbench.watch()
		if err := writeActiveRequestEvent(w, flusher, name, revision); err != nil {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			name = "heartbeat"
		case <-ch:
			name = "change"
		}
	}
}

type workbenchQuery func(context.Context, *sql.Tx) (any, error)

func (s *store) workbenchRead(r *http.Request, read workbenchQuery) (any, error) {
	path := r.URL.Path
	return s.shareWorkbenchRead(r, func(ctx context.Context, revision uint64) (any, error) {
		return s.readWorkbenchSnapshot(ctx, path, revision, read)
	})
}

// All authenticated workbench readers have the same administrator scope. The
// monitor belongs to one store/node; never retain results beyond the flight.
func (s *store) shareWorkbenchRead(r *http.Request, read func(context.Context, uint64) (any, error)) (any, error) {
	if s.ctx == nil || s.ctx.Err() != nil {
		return nil, errStoreUnavailable
	}
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	m := &s.workbench
	m.mu.Lock()
	rev := m.revision
	key := strconv.FormatUint(rev, 10) + ":" + r.URL.Path + "?" + r.URL.Query().Encode()
	if m.reads == nil {
		m.reads = make(map[string]*workbenchFlight)
	}
	f := m.reads[key]
	refresh := workspaceRefresh(r)
	if f == nil || refresh && !f.refresh {
		// Keep request values but give each caller its own deadline. The shared
		// read ends at the store timeout or when the last waiter departs.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), storeTimeout)
		f = &workbenchFlight{refresh: refresh, done: make(chan struct{}), cancel: cancel}
		m.reads[key] = f
		go func() {
			defer cancel()
			stop := context.AfterFunc(s.ctx, cancel)
			defer stop()
			f.run(ctx, rev, read)
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.reads[key] == f {
				delete(m.reads, key)
			}
			close(f.done)
		}()
	}
	f.waiters++
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		f.waiters--
		if f.waiters == 0 {
			// A refresh may have replaced this flight. Stop the abandoned
			// read without detaching its replacement.
			if m.reads[key] == f {
				delete(m.reads, key)
			}
			f.cancel()
		}
	}()
	select {
	case <-r.Context().Done():
		return nil, r.Context().Err()
	case <-s.ctx.Done():
		return nil, errStoreUnavailable
	case <-f.done:
		if f.panicValue != nil {
			panic(f.panicValue)
		}
		if s.ctx.Err() != nil {
			return nil, errStoreUnavailable
		}
		return f.value, f.err
	}
}

// Forward panics to the waiting HTTP handlers rather than terminating the process.
func (f *workbenchFlight) run(ctx context.Context, revision uint64, read func(context.Context, uint64) (any, error)) {
	defer func() { f.panicValue = recover() }()
	f.value, f.err = read(ctx, revision)
}

type workbenchFlight struct {
	refresh    bool
	panicValue any
	done       chan struct{}
	cancel     context.CancelFunc
	waiters    int
	value      any
	err        error
}

func (s *store) readWorkbenchSnapshot(ctx context.Context, path string, revision uint64, read workbenchQuery) (any, error) {
	scope := bulkRead
	if path == "/api/workbench/changes" {
		scope = smallRead
	}
	return pooledRead(ctx, s, scope, func(ctx context.Context, conn *sql.Conn) (any, error) {
		return s.workbenchSession(ctx, conn, path, revision, read)
	})
}

func (s *store) workbenchSession(ctx context.Context, conn *sql.Conn, path string, revision uint64, read workbenchQuery) (any, error) {
	var server, database, account, id string
	var sealed []byte
	var owner sql.NullInt64
	err := conn.QueryRowContext(ctx, `SELECT @@server_uuid,DATABASE(),CURRENT_USER(),database_id,key_check,IS_USED_LOCK(?)
 FROM relaygauge_database_identity WHERE id=1`, instanceLockPrefix+s.instanceID).Scan(&server, &database, &account, &id, &sealed, &owner)
	if err != nil {
		if disconnected(err) {
			return nil, err
		}
		if (errors.Is(err, sql.ErrNoRows) || missingTable(err)) && s.guard != nil {
			return nil, s.guard.reject(errIdentityMissing)
		}
		return nil, errStoreUnavailable
	}
	if err = s.target.matchConnection(server, database, account); err != nil {
		return nil, s.guard.reject(err)
	}
	if err = s.matchIdentity(s.target, id, sealed); err != nil {
		return nil, s.guard.reject(err)
	}
	if !owner.Valid || owner.Int64 != s.leaseConnectionID {
		// Confirm on the lock-owning session before stopping this instance.
		signalBackground(s.leaseWake)
		return nil, errStoreUnavailable
	}
	if path == "/api/workbench/changes" {
		return workChanges(ctx, conn, revision)
	}
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	return read(ctx, tx)
}

// A single statement also fixes the version and the queue at one snapshot.
func workChanges(ctx context.Context, conn *sql.Conn, revision uint64) (any, error) {
	var config, works, reviews int64
	var active, demands []byte
	var notifications notificationSummary
	err := conn.QueryRowContext(ctx, `SELECT config,works,reviews,latest,unread,judged,
 (SELECT JSON_ARRAYAGG(JSON_OBJECT('id',r.id,'station_id',r.station_id,'station_name',r.station_name,'group_id',rg.group_id,
 'group_name',rg.group_name,'group_multiplier',rg.multiplier,'model',r.model,'created_at',r.created_at,'status',j.phase,
 'metrics',IF(m.started_at_ms IS NULL,NULL,JSON_OBJECT('started_at_ms',m.started_at_ms,'last_output_at_ms',m.last_output_at_ms,
 'first_text_ms',m.first_text_ms,'characters',m.character_count,'output_tokens',m.output_tokens))))
 FROM generation_jobs j JOIN runs r ON r.id=j.run_id JOIN run_groups rg ON rg.run_id=j.run_id
 JOIN station_groups g ON g.id=rg.group_id AND g.station_id=r.station_id
 LEFT JOIN run_generation_metrics m ON m.run_id=j.run_id WHERE j.phase IN ('running','queued') AND `+visibleWorkSQL+`) AS active,
 (SELECT JSON_ARRAYAGG(JSON_OBJECT('station_id',a.station_id,'group_id',a.group_id,'model',a.model,'reasons',d.reasons))
 FROM auto_pelican_targets a LEFT JOIN pelican_demand_details d ON d.target_id=a.id WHERE a.run_id IS NULL) AS demands
 FROM workbench_versions CROSS JOIN (`+notificationSummarySQL+`) bell WHERE id=1`).Scan(&config, &works, &reviews, &notifications.Latest, &notifications.Unread, &notifications.Judged, &active, &demands)
	if err != nil {
		return nil, err
	}
	runs := []runView{}
	if active != nil {
		if err = json.Unmarshal(active, &runs); err != nil {
			return nil, err
		}
	}
	var pending []pelicanDemand
	if demands != nil {
		if err = json.Unmarshal(demands, &pending); err != nil {
			return nil, err
		}
	}
	return map[string]any{"config": config, "works": works, "reviews": reviews, "runs": runs, "pelican_demands": pending, "revision": revision, "notifications": notifications}, nil
}
