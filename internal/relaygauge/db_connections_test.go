package relaygauge

import (
	"context"
	"database/sql"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/dbtraffic"
)

func TestConnectionPolicy(t *testing.T) {
	t.Setenv("RELAYGAUGE_RANKING_LEGACY", "")
	for _, name := range []string{"MAIN_COMPRESS", "BULK_COMPRESS", "INTERPOLATE", "SUMMARY_READ", "SUMMARY_WORKER", "MAIN_OPEN", "MAIN_IDLE", "RANKING_OPEN", "RANKING_IDLE", "IDLE_TIME", "LIFETIME"} {
		t.Setenv("RELAYGAUGE_DB_"+name, "")
	}
	p, err := connectionPolicyFromEnv()
	if err != nil || p != (connectionPolicy{BulkCompress: "ranking", Interpolate: true, SummaryRead: true, SummaryWorker: true, MainIdle: 2, RankingOpen: 4, RankingIdle: 2}) {
		t.Fatalf("unexpected defaults: %+v %v", p, err)
	}
	t.Setenv("RELAYGAUGE_DB_MAIN_COMPRESS", "1")
	t.Setenv("RELAYGAUGE_DB_MAIN_OPEN", "16")
	t.Setenv("RELAYGAUGE_DB_BULK_COMPRESS", "selective")
	t.Setenv("RELAYGAUGE_DB_INTERPOLATE", "0")
	t.Setenv("RELAYGAUGE_DB_IDLE_TIME", "5m")
	t.Setenv("RELAYGAUGE_DB_LIFETIME", "60m")
	t.Setenv("RELAYGAUGE_DB_SUMMARY_READ", "0")
	p, err = connectionPolicyFromEnv()
	if err != nil || p != (connectionPolicy{MainCompress: true, BulkCompress: "selective", SummaryWorker: true, MainOpen: 16, MainIdle: 2, RankingOpen: 4, RankingIdle: 2, IdleTime: 5 * time.Minute, Lifetime: time.Hour}) {
		t.Fatalf("independent overrides: %+v %v", p, err)
	}
	for _, name := range []string{"MAIN_OPEN", "RANKING_IDLE", "IDLE_TIME", "LIFETIME", "BULK_COMPRESS", "SUMMARY_WORKER"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("RELAYGAUGE_DB_"+name, "3")
			if _, err := connectionPolicyFromEnv(); err == nil {
				t.Fatal("invalid policy accepted")
			}
		})
	}
}

func TestConnectionPoolsMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := make([]byte, 32)
	config := preflightTestTarget(t, db)
	config.Target = enrollTestDatabase(t, db, key)
	config.meter = new(dbtraffic.Meter)
	for _, test := range []struct {
		main, bulk    string
		prepare       int64
		open, ranking int
	}{{"OFF", "ON", 0, 0, 4}, {"ON", "OFF", 1, 16, 8}} {
		t.Run(test.main, func(t *testing.T) {
			p, err := connectionPolicyFromEnv()
			if err != nil {
				t.Fatal(err)
			}
			if test.main == "ON" {
				p.MainCompress = true
				p.BulkCompress = "off"
				p.Interpolate = false
				p.MainOpen = 16
				p.RankingOpen = 8
			}
			main, err := config.openRuntimePool(p, key)
			if err != nil {
				t.Fatal(err)
			}
			defer main.Close()
			s, err := connectStore(t.Context(), main, key)
			if err != nil {
				t.Fatal(err)
			}
			defer s.conn.Close()
			if err = s.verifyDatabase(t.Context(), config.Target); err != nil {
				t.Fatal(err)
			}
			if err = s.configureRanking(t.Context(), config, p); err != nil {
				t.Fatal(err)
			}
			defer s.rankingDB.Close()
			check := func(pool *sql.DB, want string, max int) {
				t.Helper()
				var name, status string
				if err := pool.QueryRow("SHOW SESSION STATUS LIKE 'Compression'").Scan(&name, &status); err != nil || status != want || pool.Stats().MaxOpenConnections != max {
					t.Fatalf("compression=%s limit=%d err=%v", status, pool.Stats().MaxOpenConnections, err)
				}
				config.meter.Drain()
				const data = "引号'\\🍐"
				var value string
				if err := pool.QueryRow("SELECT ?", data).Scan(&value); err != nil || value != data || config.meter.Drain().Total.Prepare != test.prepare {
					t.Fatalf("utf8mb4 binding: %v", err)
				}
			}
			check(main, test.main, test.open)
			check(s.rankingDB, test.bulk, test.ranking)
			bad := config
			bad.Target.Account = "wrong"
			if err := s.configureRanking(t.Context(), bad, p); err == nil || main.Ping() == nil {
				t.Fatal("wrong configured identity did not stop both pools")
			}
		})
	}
}

func TestConnectionIdentityStopsMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := make([]byte, 32)
	config := preflightTestTarget(t, db)
	config.Target = enrollTestDatabase(t, db, key)
	p, err := connectionPolicyFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	main, err := config.openRuntimePool(p, key)
	if err != nil {
		t.Fatal(err)
	}
	defer main.Close()
	s, err := startTestStore(t, main, config.Target, key)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	if err = s.configureRanking(t.Context(), config, p); err != nil {
		t.Fatal(err)
	}
	defer s.rankingDB.Close()
	held, err := main.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if _, err = db.Exec("UPDATE relaygauge_database_identity SET database_id=REPEAT('0',32)"); err != nil {
		t.Fatal(err)
	}
	s.rankingDB.SetMaxIdleConns(0)
	if _, err = s.listGroupRankings(t.Context(), time.Time{}, "", false); err == nil {
		t.Fatal("served a ranking from an unverified reconnect")
	}
	select {
	case <-s.lost():
	case <-time.After(time.Second):
		t.Fatal("identity failure did not stop service")
	}
	if err := held.PingContext(t.Context()); err == nil {
		t.Fatal("already borrowed session continued after identity failure")
	}
	if err := main.Ping(); err == nil {
		t.Fatal("main pool continued after identity failure")
	}
}

func TestConnectionThrottle(t *testing.T) {
	config := mysqlSettings{Socket: t.TempDir() + "/missing", meter: new(dbtraffic.Meter)}
	p, err := connectionPolicyFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	db, err := config.openRuntimePool(p, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for range 12 {
		if err := db.Ping(); err == nil {
			t.Fatal("missing socket reachable")
		} else if strings.Contains(err.Error(), config.Socket) {
			t.Fatal("connection diagnostic exposed the socket path")
		}
	}
	if n := config.meter.Drain().Total.Connect; n != 1 {
		t.Fatalf("rapid reconnects: %d", n)
	}
}

func TestConnectionFallbackMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := make([]byte, 32)
	config := preflightTestTarget(t, db)
	config.Target = enrollTestDatabase(t, db, key)
	config.meter = new(dbtraffic.Meter)
	p, err := connectionPolicyFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	main, err := config.openRuntimePool(p, key)
	if err != nil {
		t.Fatal(err)
	}
	defer main.Close()
	s, err := startTestStore(t, main, config.Target, key)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	saveCodexFixtureGroup(t, s, "fallback", "gpt-5")
	rankingMigration(t, db, "install")
	p.SummaryWorker = false
	config.Socket = t.TempDir() + "/missing"
	if err := s.configureRanking(t.Context(), config, p); err != nil {
		t.Fatal(err)
	}
	config.meter.Drain()
	result, err := s.listGroupRankings(t.Context(), time.Time{}, "", false)
	if err != nil || len(result.Groups) != 1 {
		t.Fatal("ranking unavailable", err)
	}
	got := map[string]bool{}
	for _, row := range config.meter.Drain().Rows {
		if row.Pool == "main" && row.Kind == "read" && row.SQL > 0 && row.Received > 0 {
			got[row.Business] = true
		}
	}
	if !got["pool_fallback"] || !got["pool_summary_fallback"] {
		t.Fatalf("missing separate fallback costs: %v", got)
	}
}

func TestConnectionSelectiveMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := make([]byte, 32)
	config := preflightTestTarget(t, db)
	config.Target = enrollTestDatabase(t, db, key)
	config.meter = new(dbtraffic.Meter)
	var work, main, ranking atomic.Int64
	config.waitObserver = func(kind string, _ time.Duration) {
		switch kind {
		case "main":
			main.Add(1)
		case "ranking":
			ranking.Add(1)
		case "work":
			work.Add(1)
		}
	}
	p, err := connectionPolicyFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	p.BulkCompress = "selective"
	pool, err := config.openRuntimePool(p, key)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	s, err := startTestStore(t, pool, config.Target, key)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	if err = s.configureRanking(t.Context(), config, p); err != nil {
		t.Fatal(err)
	}
	defer s.rankingDB.Close()
	ctx := t.Context()
	config.meter.Drain()
	if _, err = s.listCodexRequestsPage(ctx, 1, 200, 0, false, false); err != nil {
		t.Fatal(err)
	}
	if _, err = s.readHistory(ctx, nil, 1, 200, 0); err != nil {
		t.Fatal(err)
	}
	n := int64(0)
	for _, r := range config.meter.Drain().Rows {
		if r.Business == "history" && r.Kind == "read" {
			if r.Pool != "ranking" {
				t.Fatal("history did not use ranking pool")
			}
			n += r.SQL
		}
	}
	if n < 4 {
		t.Fatalf("missing history reads: %d", n)
	}
	// A retry may see a late terminal. An unpinned first page must not
	// inherit a snapshot token from a previous attempt using this filter.
	now := time.Now().UTC()
	filter := codexChannelFilter{from: now.Add(-time.Hour), to: now, page: &HistoryPage{Page: 1, PageSize: 10}}
	first, err := s.listCodexChannelStats(ctx, filter)
	if err != nil || first.Total != 0 {
		t.Fatal("initial channel page", err)
	}
	if _, err = db.Exec(`INSERT INTO codex_relay_requests(id,model,group_id,group_name,started_at,status) VALUES ('a','m',1,'one',?,'success')`, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	second, err := s.listCodexChannelStats(ctx, filter)
	if err != nil || second.Total != 1 || first.Total != 0 {
		t.Fatal("channel attempts shared page state", err)
	}
	before := ranking.Load()
	if _, err = s.codexOverview(ctx, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err = s.codexPeriod(ctx, "", "today", "auto", "", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err = s.codexLatency(ctx, "", "duration", 15, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err = s.codexCacheStats(ctx, codexCacheFilter{asOf: time.Now(), minutes: 15, page: 1, pageSize: 10}); err != nil {
		t.Fatal(err)
	}
	if ranking.Load()-before != 4 {
		t.Fatal("missing bulk routing for aggregates")
	}
	if _, err = s.workbenchRead(httptest.NewRequestWithContext(ctx, "GET", "/api/workbench/changes", nil), nil); err != nil {
		t.Fatal(err)
	}
	if err = s.withConnection(func(ctx context.Context, c *sql.Conn) error { return c.PingContext(ctx) }); err != nil {
		t.Fatal(err)
	}
	if work.Load() == 0 || main.Load() == 0 || ranking.Load() < 2 {
		t.Fatal("incomplete wait observations")
	}
	// A lost read may restart the whole snapshot on the verified normal pool,
	// never the lease connection and never with a fresh timeout budget.
	var attempts int
	var deadline time.Time
	err = s.withCodexChannelRead(ctx, func(ctx context.Context, tx *sql.Tx) error {
		attempts++
		d, _ := ctx.Deadline()
		if attempts == 1 {
			deadline = d
		} else if d != deadline {
			t.Fatal("deadline extended")
		}
		var id int64
		if err := tx.QueryRowContext(ctx, "SELECT CONNECTION_ID()").Scan(&id); err != nil {
			return err
		}
		if id == s.leaseConnectionID {
			t.Fatal("borrowed work session")
		}
		if _, err := db.Exec(fmt.Sprintf("KILL CONNECTION %d", id)); err != nil {
			t.Fatal(err)
		}
		var value int
		return tx.QueryRowContext(ctx, "SELECT 1").Scan(&value)
	})
	if err == nil || attempts != 2 {
		t.Fatalf("lost reads: attempts=%d err=%v", attempts, err)
	}
	for _, r := range config.meter.Drain().Rows {
		if r.Pool == "main" && r.Business == "pool_fallback" && r.SQL > 0 {
			return
		}
	}
	t.Fatal("missing fallback traffic")
}

func TestConnectionLockReserveMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := make([]byte, 32)
	config := preflightTestTarget(t, db)
	config.Target = enrollTestDatabase(t, db, key)
	p, err := connectionPolicyFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	p.MainOpen = 16
	pool, err := config.openRuntimePool(p, key)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	s, err := startTestStore(t, pool, config.Target, key)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	var first *storeNamedLock
	for i := range p.MainOpen {
		lock, err := s.namedLock(ctx, "fixture", fmt.Sprint(i), true)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			t.Fatal(err)
		}
		if first == nil {
			first = lock
		}
		defer lock.release()
	}
	probe, stop := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer stop()
	if first == nil || first.checkOwner(probe) != nil {
		t.Fatal("lock holders starved ownership checks")
	}
	if _, _, err := s.recoverCodexBatch(probe, nil); err != nil {
		t.Fatal("lock holders starved recovery")
	}
	// A different session holding the same instance name is not our lease.
	if err := s.withConnection(func(ctx context.Context, c *sql.Conn) error {
		return releaseLock(ctx, c, instanceLockPrefix+s.instanceID)
	}); err != nil {
		t.Fatal(err)
	}
	other, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer discardConnection(other)
	var held int
	if err := other.QueryRowContext(t.Context(), "SELECT GET_LOCK(?,0)", instanceLockPrefix+s.instanceID).Scan(&held); err != nil || held != 1 {
		t.Fatal("replacement lock unavailable")
	}
	if first.checkOwner(probe) == nil {
		t.Fatal("accepted replacement instance lock")
	}
	select {
	case <-s.lost():
	case <-time.After(time.Second):
		t.Fatal("continued after observing a replacement instance lock")
	}
}

func TestConnectionWorkLossMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := make([]byte, 32)
	config := preflightTestTarget(t, db)
	config.Target = enrollTestDatabase(t, db, key)
	p, err := connectionPolicyFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	pool, err := config.openRuntimePool(p, key)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	s, err := startTestStore(t, pool, config.Target, key)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	lock, err := s.namedLock(t.Context(), "fixture", "work", false)
	if err != nil || lock == nil {
		t.Fatal("station lock unavailable")
	}
	defer lock.release()
	pool.SetConnMaxLifetime(time.Millisecond)
	time.Sleep(5 * time.Millisecond)
	if err := lock.checkSession(t.Context()); err != nil {
		t.Fatal("lifetime evicted held lock")
	}
	calls := 0
	err = s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		calls++
		if _, err := tx.ExecContext(ctx, "UPDATE relaygauge_database_identity SET database_id=database_id WHERE id=1"); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(fmt.Sprintf("KILL CONNECTION %d", s.leaseConnectionID)); err != nil {
			t.Fatal(err)
		}
		return nil
	})
	if err == nil || calls != 1 {
		t.Fatalf("unknown write result: err=%v calls=%d", err, calls)
	}
	select {
	case <-s.lost():
	case <-time.After(time.Second):
		t.Fatal("work session loss did not stop node")
	}
	if err := s.transaction(func(context.Context, *sql.Tx) error { t.Fatal("accepted subsequent work"); return nil }); err == nil {
		t.Fatal("did not reject work")
	}
	if _, err := s.codexLiveSummary(t.Context(), 15, time.Now()); err == nil {
		t.Fatal("served pooled read after lease loss")
	}
}

func TestConnectionSummaryWorkerMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := make([]byte, 32)
	config := preflightTestTarget(t, db)
	config.Target = enrollTestDatabase(t, db, key)
	config.meter = new(dbtraffic.Meter)
	p, err := connectionPolicyFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	p.SummaryRead = false
	pool, err := config.openRuntimePool(p, key)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	s, err := startTestStore(t, pool, config.Target, key)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	saveCodexFixtureGroup(t, s, "worker", "gpt-5")
	rankingMigration(t, db, "install")
	config.Socket = t.TempDir() + "/missing"
	if err := s.configureRanking(t.Context(), config, p); err != nil {
		t.Fatal(err)
	}
	config.meter.Drain()
	result, err := s.listGroupRankings(t.Context(), time.Time{}, "", false)
	if err != nil || len(result.Groups) != 1 {
		t.Fatal("detail read unavailable", err)
	}
	for _, row := range config.meter.Drain().Rows {
		if row.Business == "pool_summary_fallback" || row.Business == "summary_fallback" {
			t.Fatal("read disabled summary")
		}
	}
	s.startRankingWorker()
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(25 * time.Millisecond) {
		var ready bool
		if err := db.QueryRow("SELECT ready FROM group_ranking_meta WHERE id=1").Scan(&ready); err != nil {
			t.Fatal(err)
		}
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("read switch also disabled worker")
		}
	}
	for _, row := range config.meter.Drain().Rows {
		if row.Business == "pool_fallback" && row.Pool == "main" && row.Kind == "write" && row.SQL > 0 {
			return
		}
	}
	t.Fatal("missing ranking worker fallback cost")
}
