package relaygauge

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"relaygauge/internal/dbtraffic"
	"relaygauge/internal/responses"
)

func TestGroupRankingsQueueOutageMySQL(t *testing.T) {
	for _, fault := range []struct{ name, inject, restore string }{
		{"missing", "RENAME TABLE group_ranking_dirty TO offline_queue", "RENAME TABLE offline_queue TO group_ranking_dirty"},
		{"incompatible", "ALTER TABLE group_ranking_dirty ADD required_value INT NOT NULL", "ALTER TABLE group_ranking_dirty DROP COLUMN required_value"},
	} {
		t.Run(fault.name, func(t *testing.T) {
			checkRankingOutage(t, fault.inject, fault.restore)
		})
	}
}

func checkRankingOutage(t *testing.T, inject, restore string) {
	s, db := openRelayTestStore(t)
	rankingMigration(t, db, "install")
	drainRanking(t, db)
	s.rankingDB, s.rankingSummary = db, true
	r := responses.RequestRecord{ID: "ranking-outage", GroupID: 1, GroupName: "fixture", Model: "gpt-5", Protocol: "responses", Status: "running", StartedAt: time.Now().UTC()}
	if err := s.recordCodexRequest(r); err != nil {
		t.Fatal(err)
	}

	// Keep the source markers installed while the optional queue is unavailable.
	admin := rankingTestAdmin(t, db)
	defer admin.Close()
	if _, err := admin.Exec(inject); err != nil {
		t.Fatal(err)
	}
	r.Status, r.FinishedAt = "success", r.StartedAt.Add(time.Second)
	if err := s.recordCodexRequest(r); err != nil {
		t.Fatalf("optional queue prevented terminal commit: %v", err)
	}
	page, err := s.listCodexRequestsPage(t.Context(), 1, 10, 0, false, false)
	if err != nil || len(page.Requests) != 1 || page.Requests[0].ID != r.ID || page.Requests[0].Status != "success" {
		t.Fatalf("terminal snapshot missing from history: %v", err)
	}
	if _, err := admin.Exec(restore); err != nil {
		t.Fatal(err)
	}
	drainRanking(t, db)
	var published bool
	if err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM group_ranking_facts WHERE request_id=?)", r.ID).Scan(&published); err != nil || !published {
		t.Fatalf("missing publication after queue repair: %v", err)
	}
}

func rankingTestAdmin(t *testing.T, db *sql.DB) *sql.DB {
	t.Helper()
	cfg := mysqlTestAdminConfig(t)
	if err := db.QueryRow("SELECT DATABASE()").Scan(&cfg.DBName); err != nil || !strings.HasPrefix(cfg.DBName, "pelican_test_") {
		t.Fatal("expected disposable test schema")
	}
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	return admin
}

// Use a fresh migration session, including for retries after failed DDL.
func rankingMarkerIndex(t *testing.T, db *sql.DB, action string) error {
	t.Helper()
	script, err := os.ReadFile("../../deploy/ranking-marker-index.sql")
	if err != nil {
		t.Fatal(err)
	}
	admin := rankingTestAdmin(t, db)
	defer admin.Close()
	conn, err := admin.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if action != "" {
		if _, err := conn.ExecContext(t.Context(), "SET @rg_marker_action = ?", action); err != nil {
			t.Fatal(err)
		}
	}
	for q := range strings.SplitSeq(string(script), ";") {
		if strings.TrimSpace(q) != "" {
			if _, err := conn.ExecContext(t.Context(), q); err != nil {
				return err
			}
		}
	}
	return nil
}

func rankingHandlerReads(t *testing.T, pool *sql.DB) (total, sequential int64) {
	t.Helper()
	rows, err := pool.Query("SHOW SESSION STATUS LIKE 'Handler_read_%'")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var found bool
	for rows.Next() {
		var name string
		var count int64
		if err := rows.Scan(&name, &count); err != nil {
			t.Fatal(err)
		}
		total += count
		if name == "Handler_read_rnd_next" {
			sequential, found = count, true
		}
	}
	if err := rows.Err(); err != nil || !found {
		t.Fatalf("missing session handler reads: %v", err)
	}
	return total, sequential
}

func TestGroupRankingsQueueDrainMySQL(t *testing.T) {
	_, db := openRelayTestStore(t)
	rankingMigration(t, db, "install")
	drainRanking(t, db)
	// Include -1 and 0 (UPDATE avoids AUTO_INCREMENT on zero). The last
	// event sorts first by request, but must wait for the next FIFO page.
	for _, q := range []string{
		`INSERT INTO group_ranking_dirty(seq,request_id)
		 WITH RECURSIVE n AS (SELECT 1 i UNION ALL SELECT i+1 FROM n WHERE i<501)
		 SELECT i,IF(i=501,'a','z') FROM n`,
		`UPDATE group_ranking_dirty SET seq=seq-2 WHERE seq<=2`,
		`UPDATE group_ranking_meta SET price_epoch=price_epoch+1 WHERE id=1`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	config := preflightTestTarget(t, db)
	config.meter = new(dbtraffic.Meter)
	pool, err := config.openPool(true, os.Getenv("RELAYGAUGE_TEST_INTERPOLATE") == "1")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	pool.SetMaxOpenConns(1)
	step := func(phase string, wantMore bool) (selects, reads int64) {
		t.Helper()
		before, _ := rankingHandlerReads(t, pool)
		config.meter.Drain()
		if more, err := consumeRankingBatch(t.Context(), pool); err != nil || more != wantMore {
			t.Fatalf("%s: more=%t err=%v", phase, more, err)
		}
		sample := config.meter.Drain()
		for _, row := range sample.Rows {
			if row.Kind == "read" {
				selects += row.SQL
			}
		}
		got := sample.Total
		after, _ := rankingHandlerReads(t, pool)
		t.Logf("%s: SQL=%d bytes=%d Handler_read_*=%d", phase, got.SQL, got.Sent+got.Received, after-before)
		if !wantMore && (got.SQL != 1 || selects != 1) {
			t.Errorf("empty drain: got %d SQL (%d SELECTs), want one read", got.SQL, selects)
		}
		return selects, after - before
	}
	// One candidate read and one locked recheck. Backfill also reads
	// the sources and validates both summary tables before publication.
	if selects, reads := step("reset", true); selects != 2 || reads >= 256 {
		t.Errorf("reset: expected two SELECTs without a queue scan, got %d SELECTs and %d reads", selects, reads)
	}
	if selects, reads := step("rebuild", true); selects != 5 || reads >= 256 {
		t.Errorf("rebuild: expected five SELECTs without a queue scan, got %d SELECTs and %d reads", selects, reads)
	}
	step("full", true)
	var remaining bool
	if err := db.QueryRow(`SELECT COUNT(*)=1 AND MIN(seq)=501 FROM group_ranking_dirty`).Scan(&remaining); err != nil || !remaining {
		t.Fatalf("expected only the last event to remain: %v", err)
	}
	step("single", true)
	step("empty", false)
}

func TestGroupRankingsIdleMySQL(t *testing.T) {
	s, db := openRelayTestStore(t)
	group := saveCodexFixtureGroup(t, s, "fixture", "gpt-5")
	if _, err := db.Exec(`INSERT INTO codex_relay_requests(id,model,group_id,group_name,started_at,status)
		 WITH RECURSIVE n AS (SELECT 1 i UNION ALL SELECT i+1 FROM n WHERE i<512)
		 SELECT CONCAT('idle-',i),'gpt-5',?,'fixture',UTC_TIMESTAMP(6),'error' FROM n`, group); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO codex_relay_request_stations(request_id,station_id,station_name)
		 SELECT r.id,g.station_id,'fixture' FROM codex_relay_requests r JOIN station_groups g ON g.id=r.group_id`,
		`INSERT INTO codex_relay_request_details(request_id,protocol,node) SELECT id,'responses','fixture' FROM codex_relay_requests`,
		`INSERT INTO codex_relay_request_usage(request_id,input_status,cached_status) SELECT id,'missing','missing' FROM codex_relay_requests`,
		`INSERT INTO codex_relay_request_costs(request_id) SELECT id FROM codex_relay_requests`,
		`INSERT INTO codex_cache_estimates(request_id,basis,calculated_at) SELECT id,'{}',started_at FROM codex_relay_requests`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	rankingMigration(t, db, "install")
	drainRanking(t, db)
	config := preflightTestTarget(t, db)
	config.meter = new(dbtraffic.Meter)
	pool, err := config.openPool(true, true)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	// Bracket each sample on the same warm connection. Count index scans
	// too: a covering full scan would not show up in read_rnd_next.
	pool.SetMaxOpenConns(1)
	measure := func(mode string) int64 {
		t.Helper()
		before, seqBefore := rankingHandlerReads(t, pool)
		config.meter.Drain()
		if more, err := advanceRanking(t.Context(), pool); err != nil || more {
			t.Fatalf("unexpected idle work: more=%v err=%v", more, err)
		}
		sample := config.meter.Drain()
		got := sample.Total
		after, seqAfter := rankingHandlerReads(t, pool)
		delta := after - before
		t.Logf("idle ranking %s: SQL=%d bytes=%d Handler_read_rnd_next=%d Handler_read_*=%d",
			mode, got.SQL, got.Sent+got.Received, seqAfter-seqBefore, delta)
		for _, row := range sample.Rows {
			if row.Pool == "ranking" && row.Business == "ranking" && row.Kind == "read" && row.SQL == 1 && got.SQL == 1 && got.Failed == 0 {
				return delta
			}
		}
		t.Fatal("expected one successful ranking read for idle peer discovery")
		return 0
	}
	checkMarkerIndexes(t, db, 0)
	baseline := measure("default")
	if err := rankingMarkerIndex(t, db, "install"); err != nil {
		t.Fatal(err)
	}
	checkIndexed := func(mode string) {
		t.Helper()
		// Allow plan variation, but stay well below even one 512-row scan.
		if n := measure(mode); n <= 0 || n >= 64 || n >= baseline {
			t.Fatalf("expected bounded idle reads with marker indexes, got %d (baseline %d)", n, baseline)
		}
	}
	checkIndexed("indexed")

	// One old row per source. No queue signal or timestamp watermark can
	// reveal these mutations while another peer's event is being drained.
	late, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer late.Rollback()
	for _, q := range []string{
		"UPDATE codex_relay_requests SET status='success' WHERE id='idle-1'",
		"UPDATE codex_relay_request_stations SET station_id=station_id+1 WHERE request_id='idle-2'",
		"UPDATE codex_relay_request_details SET input_tokens=10 WHERE request_id='idle-3'",
		"UPDATE codex_relay_request_usage SET input_status='valid' WHERE request_id='idle-4'",
		"UPDATE codex_relay_request_costs SET standard_amount='1' WHERE request_id='idle-5'",
		"UPDATE codex_cache_estimates SET calculated_at=calculated_at+INTERVAL 1 SECOND WHERE request_id='idle-6'",
	} {
		if _, err := late.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	s.rankingDB, s.rankingSummary = db, true
	now := time.Now().UTC()
	if err := s.recordCodexRequest(responses.RequestRecord{
		ID: "new-peer", GroupID: group, Model: "gpt-5", Protocol: "responses",
		Status: "success", StartedAt: now, FinishedAt: now.Add(time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	queue := func(want int) {
		t.Helper()
		var n int
		if err := db.QueryRow("SELECT COUNT(DISTINCT request_id) FROM group_ranking_dirty").Scan(&n); err != nil || n != want {
			t.Fatalf("queued requests=%d want %d: %v", n, want, err)
		}
	}
	queue(1)
	drainRanking(t, db)
	queue(0)
	if err := late.Commit(); err != nil {
		t.Fatal(err)
	}
	queue(0)
	if err := verifyRankings(t.Context(), db); err != nil {
		t.Fatalf("late marker overlay: %v", err)
	}
	if more, err := advanceRanking(t.Context(), pool); err != nil || !more {
		t.Fatalf("missed late markers: more=%v err=%v", more, err)
	}
	queue(6)
	drainRanking(t, db)
	queue(0)
	if err := verifyRankings(t.Context(), db); err != nil {
		t.Fatalf("indexed publication: %v", err)
	}
	checkIndexed("drained")

	// Roll back with both a legacy marker and a queued event outstanding.
	// Neither may disappear, and v2 must still be able to publish them.
	if _, err := db.Exec("UPDATE codex_relay_requests SET status='success' WHERE id='idle-7'"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO group_ranking_dirty(request_id) VALUES ('idle-8')"); err != nil {
		t.Fatal(err)
	}
	if err := rankingMarkerIndex(t, db, "rollback"); err != nil {
		t.Fatal(err)
	}
	checkMarkerIndexes(t, db, 0)
	queue(1)
	if more, err := advanceRanking(t.Context(), pool); err != nil || !more {
		t.Fatalf("missing work after rollback: more=%v err=%v", more, err)
	}
	queue(2)
	drainRanking(t, db)
	queue(0)
	measure("rolled back")
	if err := verifyRankings(t.Context(), db); err != nil {
		t.Fatalf("publication after rollback: %v", err)
	}
}

func checkMarkerIndexes(t *testing.T, db *sql.DB, want int) {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM information_schema.statistics
		WHERE table_schema=DATABASE() AND index_name='rg_marker_v2'`).Scan(&n); err != nil || n != want {
		t.Fatalf("marker index parts=%d, want %d: %v", n, want, err)
	}
}

func TestGroupRankingsMarkerIndexLifecycleMySQL(t *testing.T) {
	_, db := openRelayTestStore(t)
	rankingMigration(t, db, "install")
	checkMarkerIndexes(t, db, 0)
	admin := rankingTestAdmin(t, db)
	defer admin.Close()
	migrate := func(action string, want int) {
		t.Helper()
		if err := rankingMarkerIndex(t, db, action); err != nil {
			t.Fatalf("%s: %v", action, err)
		}
		checkMarkerIndexes(t, db, want)
	}
	interrupt := func() {
		t.Helper()
		// Model a stopped migration: only a subset of the DDL committed.
		if _, err := admin.Exec("ALTER TABLE codex_relay_request_usage DROP INDEX rg_marker_v2"); err != nil {
			t.Fatal(err)
		}
	}
	migrate("install", 6)
	migrate("install", 6)
	interrupt()
	migrate("install", 6)
	interrupt()
	migrate("rollback", 0)
	migrate("rollback", 0)
	rankingMigration(t, db, "rollback")
}

func TestGroupRankingsMarkerIndexRollbackMySQL(t *testing.T) {
	_, db := openRelayTestStore(t)
	rankingMigration(t, db, "install")
	if err := rankingMarkerIndex(t, db, "install"); err != nil {
		t.Fatal(err)
	}
	// Removing our indexes must not require a working queue or re-enable
	// the worker. Keep an unrelated index even if it covers the same marker.
	admin := rankingTestAdmin(t, db)
	defer admin.Close()
	for _, q := range []string{
		"UPDATE group_ranking_meta SET enabled=0",
		"DROP TRIGGER ranking_codex_cache_estimates_delete",
		"RENAME TABLE group_ranking_dirty TO offline_queue",
		"ALTER TABLE codex_cache_estimates ADD INDEX other_marker (ranking_changed,calculated_at)",
	} {
		if _, err := admin.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := rankingMarkerIndex(t, db, "rollback"); err != nil {
		t.Fatal(err)
	}
	checkMarkerIndexes(t, db, 0)
	var intact bool
	if err := db.QueryRow(`SELECT NOT enabled AND (SELECT COUNT(*) FROM information_schema.statistics
		WHERE table_schema=DATABASE() AND table_name='codex_cache_estimates' AND index_name='other_marker')=2
		FROM group_ranking_meta WHERE id=1`).Scan(&intact); err != nil || !intact {
		t.Fatalf("rollback changed worker state or unrelated index: %v", err)
	}
}

func TestGroupRankingsMarkerIndexConflictMySQL(t *testing.T) {
	_, db := openRelayTestStore(t)
	rankingMigration(t, db, "install")
	if err := rankingMarkerIndex(t, db, "install"); err != nil {
		t.Fatal(err)
	}
	admin := rankingTestAdmin(t, db)
	defer admin.Close()
	exec := func(q string) {
		t.Helper()
		if _, err := admin.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	// Conflict on the last source must block changes on the first five.
	exec("ALTER TABLE codex_relay_requests DROP INDEX rg_marker_v2")
	exec("ALTER TABLE codex_cache_estimates DROP INDEX rg_marker_v2")
	for _, index := range []struct {
		definition string
		parts      int
	}{
		{"INDEX rg_marker_v2 (ranking_changed)", 1},
		{"INDEX rg_marker_v2 (ranking_changed, calculated_at) COMMENT 'RelayGauge:ranking-marker:v2'", 2},
		{"INDEX rg_marker_v2 (calculated_at) COMMENT 'RelayGauge:ranking-marker:v2'", 1},
		{"INDEX rg_marker_v2 (ranking_changed) COMMENT 'RelayGauge:ranking-marker:v2' INVISIBLE", 1},
	} {
		exec("ALTER TABLE codex_cache_estimates ADD " + index.definition)
		for _, action := range []string{"install", "rollback"} {
			if err := rankingMarkerIndex(t, db, action); err == nil {
				t.Fatalf("%s accepted %s", action, index.definition)
			}
			checkMarkerIndexes(t, db, 4+index.parts)
		}
		exec("ALTER TABLE codex_cache_estimates DROP INDEX rg_marker_v2")
	}
}

func TestGroupRankingsMarkerIndexPreflightMySQL(t *testing.T) {
	_, db := openRelayTestStore(t)
	admin := rankingTestAdmin(t, db)
	defer admin.Close()
	exec := func(q string) {
		t.Helper()
		if _, err := admin.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	reject := func(reason, action string) {
		t.Helper()
		if err := rankingMarkerIndex(t, db, action); err == nil {
			t.Fatal("accepted", reason)
		}
		checkMarkerIndexes(t, db, 0)
	}
	reject("missing migration", "install")
	rankingMigration(t, db, "install")
	reject("unset mode", "")
	reject("unknown mode", "uninstall")
	lock := rankingTestAdmin(t, db)
	defer lock.Close()
	var held int
	if err := lock.QueryRow("SELECT GET_LOCK(SHA2(CONCAT('rg_marker_v2:',DATABASE()),256),0)").Scan(&held); err != nil || held != 1 {
		t.Fatal("failed to reserve migration lock", err)
	}
	reject("concurrent migration", "install")
	lock.Close()
	exec("UPDATE group_ranking_meta SET version=1")
	reject("v1", "install")
	exec("UPDATE group_ranking_meta SET version=2, enabled=0")
	reject("unfinished migration", "install")
	exec("UPDATE group_ranking_meta SET enabled=1")
	exec("ALTER TABLE codex_cache_estimates ADD INDEX other_marker (ranking_changed)")
	reject("existing marker index", "install")
	exec("ALTER TABLE codex_cache_estimates DROP INDEX other_marker")
	exec("RENAME TABLE group_ranking_dirty TO offline_queue")
	reject("missing queue", "install")
	exec("RENAME TABLE offline_queue TO group_ranking_dirty")
	exec("ALTER TABLE codex_cache_estimates MODIFY ranking_changed DATETIME NULL DEFAULT CURRENT_TIMESTAMP INVISIBLE")
	reject("marker without automatic updates", "install")
	exec("ALTER TABLE codex_cache_estimates DROP COLUMN ranking_changed")
	reject("missing last marker", "install")
	exec("ALTER TABLE codex_cache_estimates ADD ranking_changed DATETIME NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP INVISIBLE")
	exec("ALTER TABLE codex_cache_estimates DROP PRIMARY KEY, ADD PRIMARY KEY(request_id,calculated_at)")
	reject("unexpected source key", "install")
	exec("ALTER TABLE codex_cache_estimates DROP PRIMARY KEY, ADD PRIMARY KEY(request_id)")
	exec("DROP TRIGGER ranking_codex_cache_estimates_delete")
	reject("missing delete trigger", "install")
}

func TestGroupRankingsPriceResetBatchesMySQL(t *testing.T) {
	s, db := openRelayTestStore(t)
	group := saveCodexFixtureGroup(t, s, "reset", "gpt-5")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	// One request per hour: the first batch stops within hourly, the
	// second crosses into facts, and the third has just two rows left.
	exec(`INSERT INTO codex_relay_requests(id,model,group_id,group_name,started_at,status)
	 WITH RECURSIVE n AS (SELECT 1 i UNION ALL SELECT i+1 FROM n WHERE i<501)
	 SELECT CONCAT('reset-',LPAD(i,3,'0')),'gpt-5',?,'fixture',
	 TIMESTAMPADD(HOUR,i,'2026-01-01 00:00:00'),'error' FROM n`, group)
	rankingMigration(t, db, "install")
	drainRanking(t, db)
	s.rankingDB, s.rankingSummary = db, true
	exec("UPDATE group_ranking_meta SET serving=1")
	const changePrice = `INSERT INTO official_model_price_history(model,data) VALUES ('legacy','{}')`
	exec(changePrice)
	step := func(worker *sql.DB) {
		t.Helper()
		if more, err := consumeRankingBatch(t.Context(), worker); err != nil || !more {
			t.Fatalf("ranking batch: more=%t err=%v", more, err)
		}
	}
	check := func(hours, facts, price, built int) {
		t.Helper()
		var ok bool
		if err := db.QueryRow(`SELECT price_epoch=? AND built_epoch=? AND NOT ready AND last_id IS NULL
		 AND (SELECT COUNT(*) FROM group_ranking_hourly)=? AND (SELECT COUNT(*) FROM group_ranking_facts)=?
		 FROM group_ranking_meta WHERE id=1`, price, built, hours, facts).Scan(&ok); err != nil || !ok {
			t.Fatalf("want hours=%d facts=%d price=%d built=%d: %v", hours, facts, price, built, err)
		}
		if _, err := queryGroupRankings(t.Context(), db, time.Time{}, "", false, true); !errors.Is(err, errRankingPending) {
			t.Fatalf("partial summary available: %v", err)
		}
		got, err := s.listGroupRankings(t.Context(), time.Time{}, "", false)
		if err != nil || len(got.Groups) != 1 || got.Groups[0].Total != 501 {
			t.Fatalf("expected all 501 requests via detail fallback: %v", err)
		}
	}
	step(db)
	check(1, 501, 1, 0)
	var lastHour bool
	if err := db.QueryRow(`SELECT bucket=TIMESTAMPADD(HOUR,501,'2026-01-01 00:00:00') FROM group_ranking_hourly`).Scan(&lastHour); err != nil || !lastHour {
		t.Fatalf("expected newest bucket to survive: %v", err)
	}

	// A failed delete from the second table must restore the last hour.
	exec(changePrice)
	admin := rankingTestAdmin(t, db)
	defer admin.Close()
	if _, err := admin.Exec(`CREATE TRIGGER reject_reset BEFORE DELETE ON group_ranking_facts
	 FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='fixture'`); err != nil {
		t.Fatal(err)
	}
	_, err := consumeRankingBatch(t.Context(), db)
	requireRankingMySQLError(t, err, 1644)
	check(1, 501, 2, 0)
	if _, err := admin.Exec("DROP TRIGGER reject_reset"); err != nil {
		t.Fatal(err)
	}
	// Resume on another worker without any local reset state.
	peer, err := preflightTestTarget(t, db).openPool(true, true)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	step(peer)
	check(0, 2, 2, 0)
	var remaining string
	if err := db.QueryRow(`SELECT GROUP_CONCAT(request_id ORDER BY request_id) FROM group_ranking_facts`).Scan(&remaining); err != nil || remaining != "reset-500,reset-501" {
		t.Fatalf("wrong remaining facts: %q, %v", remaining, err)
	}
	step(db)
	check(0, 0, 2, 2)

	// Invalidate a partially rebuilt generation. Its 500-hour prefix
	// and 500 facts take two full batches; the old cursor must not survive.
	step(peer)
	exec(changePrice)
	step(db)
	check(0, 500, 3, 2)
	step(peer)
	check(0, 0, 3, 3)
	drainRanking(t, db)
	if err := verifyRankings(t.Context(), db); err != nil {
		t.Fatal(err)
	}
}

func rankingBackfillFixture(t *testing.T, count int) (*store, *sql.DB) {
	t.Helper()
	s, db := openRelayTestStore(t)
	group := rankingWriteTarget(t, s, db).GroupID
	if _, err := db.Exec(`INSERT INTO codex_relay_requests(id,model,group_id,group_name,started_at,finished_at,status)
 WITH RECURSIVE n AS (SELECT 1 i UNION ALL SELECT i+1 FROM n WHERE i<?)
 SELECT CONCAT('fill-',i),'gpt-write-fill',?,'fixture',UTC_TIMESTAMP(6),UTC_TIMESTAMP(6),'success' FROM n`, count, group); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO codex_relay_request_details(request_id,protocol,node,input_tokens,output_tokens,cached_tokens)
 SELECT id,'responses','fixture',100000,10000,50000 FROM codex_relay_requests`,
		`INSERT INTO codex_relay_request_costs(request_id,group_multiplier) SELECT id,1 FROM codex_relay_requests`,
		`UPDATE official_price_sync_runs SET fill=1 WHERE id=1`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	rankingMigration(t, db, "install")
	drainRanking(t, db)
	s.rankingDB, s.rankingSummary = db, true
	return s, db
}

func TestGroupRankingsPriceResetWithBacklogMySQL(t *testing.T) {
	// Exactly 500 summary rows (one hour and 499 facts). Keep a legacy
	// marker and more than one page of queued events across both steps.
	_, db := rankingBackfillFixture(t, 499)
	for _, q := range []string{
		`UPDATE codex_relay_requests SET status='error' WHERE id='fill-1'`,
		`INSERT INTO group_ranking_dirty(request_id)
		 WITH RECURSIVE n AS (SELECT 1 i UNION ALL SELECT i+1 FROM n WHERE i<501)
		 SELECT 'fill-2' FROM n`,
		`INSERT INTO official_model_price_history(model,data) VALUES ('legacy','{}')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	// Measure only the reset on a warm, uncompressed worker connection.
	// Even 500 one-digit sequence numbers would cost over 3 KB on the wire.
	config := preflightTestTarget(t, db)
	config.meter = new(dbtraffic.Meter)
	pool, err := config.newPool(true, false, true)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := pool.PingContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	config.meter.Drain()
	for _, phase := range []string{"reset", "rebuild"} {
		if more, err := advanceRanking(t.Context(), pool); err != nil || !more {
			t.Fatalf("%s: more=%t err=%v", phase, more, err)
		}
		if phase == "reset" {
			if n := config.meter.Drain().Total.Received; n <= 0 || n > 2048 {
				t.Fatalf("reset received %d bytes; expected a small response without a queue page", n)
			}
		}
		var intact bool
		if err := db.QueryRow(`SELECT built_epoch=price_epoch AND ready=?
		 AND (SELECT COUNT(*) FROM group_ranking_dirty)=501
		 AND (SELECT ranking_changed IS NOT NULL FROM codex_relay_requests WHERE id='fill-1')
		 FROM group_ranking_meta WHERE id=1`, phase == "rebuild").Scan(&intact); err != nil || !intact {
			t.Fatalf("%s did not finish in one batch or lost pending changes: %v", phase, err)
		}
	}
	drainRanking(t, db)
	if err := verifyRankings(t.Context(), db); err != nil {
		t.Fatal(err)
	}
}

func TestGroupRankingsConcurrentBackfillMySQL(t *testing.T) {
	s, db := rankingBackfillFixture(t, 33)
	// Only one request needs a price. Its uncommitted event gets the lowest
	// sequence number, but must not block publication of the other 32.
	if _, err := db.Exec(`UPDATE codex_relay_request_costs SET standard_amount='1.2' WHERE request_id<>'fill-1'`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(t.Context(), &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if n, err := s.backfillPrices(t.Context(), tx); err != nil || n != 1 {
		t.Fatalf("backfilled=%d: %v", n, err)
	}
	if _, err := db.Exec(`INSERT INTO group_ranking_dirty(request_id)
 WITH RECURSIVE n AS (SELECT 2 i UNION ALL SELECT i+1 FROM n WHERE i<33)
 SELECT CONCAT('fill-',i) FROM n`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if more, err := consumeRankingBatch(ctx, db); err != nil || !more {
		t.Fatalf("independent batch: more=%t err=%v", more, err)
	}
	// Hold a read snapshot across an epoch reset and the late commit. The
	// rebuild must neither wait for nor consume the uncommitted backfill.
	reader, err := db.BeginTx(t.Context(), &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Rollback()
	before, err := readRankingTx(t.Context(), reader, time.Time{}, "", false, true, true)
	if err != nil || len(before.Groups) != 1 || before.Groups[0].EstimatedCount != 0 {
		t.Fatalf("expected the unpriced snapshot: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO official_model_price_history(model,data) VALUES ('legacy','{}')`); err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"reset", "rebuild"} {
		if more, err := consumeRankingBatch(ctx, db); err != nil || !more {
			t.Fatalf("%s during backfill: more=%t err=%v", phase, more, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	after, err := readRankingTx(t.Context(), reader, time.Time{}, "", false, true, true)
	if err != nil || !sameRankings(before, after) {
		t.Fatalf("reader changed across rebuild: %v", err)
	}
	if err := reader.Commit(); err != nil {
		t.Fatal(err)
	}
	// A failure at the final DELETE must roll back both source marker clears
	// and the derived facts. New readers still overlay the late event once.
	admin := rankingTestAdmin(t, db)
	defer admin.Close()
	if _, err := admin.Exec(`CREATE TRIGGER reject_consume BEFORE DELETE ON group_ranking_dirty
	 FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='fixture'`); err != nil {
		t.Fatal(err)
	}
	_, err = consumeRankingBatch(t.Context(), db)
	requireRankingMySQLError(t, err, 1644)
	if _, err := admin.Exec(`DROP TRIGGER reject_consume`); err != nil {
		t.Fatal(err)
	}
	var pending bool
	if err := db.QueryRow(`SELECT (SELECT GROUP_CONCAT(request_id) FROM group_ranking_dirty)='fill-1'
	 AND f.ranking_changed IS NOT NULL AND e.ranking_changed IS NOT NULL
	 FROM codex_relay_request_costs f JOIN codex_cache_estimates e USING(request_id) WHERE request_id='fill-1'`).Scan(&pending); err != nil || !pending {
		t.Fatalf("lost late backfill event or markers: %v", err)
	}
	current, err := queryGroupRankings(t.Context(), db, time.Time{}, "", false, false)
	if err != nil || len(current.Groups) != 1 || current.Groups[0].EstimatedCount != 1 {
		t.Fatalf("expected exactly one new priced sample: %v", err)
	}
	if err := verifyRankings(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	drainRanking(t, db)
	if err := verifyRankings(t.Context(), db); err != nil {
		t.Fatal(err)
	}
}

func TestGroupRankingsBackfillLockOrderMySQL(t *testing.T) {
	s, db := rankingBackfillFixture(t, 201)
	// Reverse the price batch's request order and include a deleted request
	// whose missing cache row must not block inserts for other requests.
	if _, err := db.Exec(`INSERT INTO group_ranking_dirty(request_id) VALUES ('fill-2'),('fill-1'),('deleted')`); err != nil {
		t.Fatal(err)
	}
	admin := rankingTestAdmin(t, db)
	defer admin.Close()
	var writers sync.WaitGroup
	defer writers.Wait() // Roll back the blocker first on test failure.
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE codex_relay_request_costs SET standard_amount='77' WHERE request_id='fill-1'`); err != nil {
		t.Fatal(err)
	}
	writers.Go(func() {
		if ran, err := s.runPriceBatch(false, true); err != nil || !ran {
			t.Errorf("first price batch ran=%t: %v", ran, err)
		}
	})
	waitRankingBlocked(t, admin, "codex_relay_request_costs")
	ctx := t.Context()
	writers.Go(func() {
		if more, err := consumeRankingBatch(ctx, db); err != nil || !more {
			t.Errorf("ranking batch more=%t: %v", more, err)
		}
	})
	waitRankingBlocked(t, admin, "codex_relay_requests")
	// Publish another event for the very same request after selection.
	late, err := tx.Exec(`INSERT INTO group_ranking_dirty(request_id) VALUES ('fill-1')`)
	if err != nil {
		t.Fatal(err)
	}
	seq, err := late.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	writers.Wait()
	if t.Failed() {
		return
	}
	var pending bool
	if err := db.QueryRow(`SELECT fill AND EXISTS(SELECT 1 FROM group_ranking_dirty WHERE seq=?)
	 AND (SELECT COUNT(*) FROM official_price_backfills)=199 FROM official_price_sync_runs WHERE id=1`, seq).Scan(&pending); err != nil || !pending {
		t.Fatalf("lost late same-request event or stopped at a changed candidate: %v", err)
	}
	// A concurrent price made the first candidate ineligible. The remaining
	// page still has work, and that price must not be overwritten.
	if ran, err := s.runPriceBatch(false, true); err != nil || !ran {
		t.Fatalf("second price batch ran=%t: %v", ran, err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM codex_relay_request_costs
 WHERE standard_amount=IF(request_id='fill-1','77','1.2')`).Scan(&n); err != nil || n != 201 {
		t.Fatalf("correct prices=%d want 201: %v", n, err)
	}
	drainRanking(t, db)
	if err := verifyRankings(t.Context(), db); err != nil {
		t.Fatal(err)
	}
}

// Synchronize real transactions, without sleeping to guess their order.
func waitRankingBlocked(t *testing.T, admin *sql.DB, table string) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		var blocked bool
		if err := admin.QueryRow(`SELECT EXISTS(SELECT 1 FROM performance_schema.data_lock_waits w
 JOIN performance_schema.data_locks l ON w.requesting_engine_lock_id=l.engine_lock_id
 WHERE l.OBJECT_SCHEMA=DATABASE() AND l.OBJECT_NAME=?)`, table).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			return
		}
	}
	t.Fatalf("expected concurrent writer waiting on %s", table)
}

func TestGroupRankingsBackfillLateCostMySQL(t *testing.T) {
	s, db := rankingBackfillFixture(t, 2)
	if _, err := db.Exec(`DELETE FROM codex_relay_request_costs WHERE request_id='fill-1'`); err != nil {
		t.Fatal(err)
	}
	drainRanking(t, db)
	admin := rankingTestAdmin(t, db)
	defer admin.Close()
	// Hold the second cost until the first, missing one has been read. RC
	// allows the same transaction to insert the first cost before committing.
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	var writers sync.WaitGroup
	defer writers.Wait()
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE codex_relay_request_costs SET group_multiplier=2 WHERE request_id='fill-2'`); err != nil {
		t.Fatal(err)
	}
	var batchErr error
	writers.Go(func() { _, batchErr = s.runPriceBatch(false, true) })
	waitRankingBlocked(t, admin, "codex_relay_request_costs")
	if _, err := tx.Exec(`INSERT INTO codex_relay_request_costs(request_id,standard_amount) VALUES ('fill-1','0')`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	writers.Wait()
	var intact bool
	if err := db.QueryRow(`SELECT standard_amount='0' AND price_version IS NULL AND ranking_changed IS NOT NULL
	 FROM codex_relay_request_costs WHERE request_id='fill-1'`).Scan(&intact); err != nil || !intact {
		t.Fatalf("lost concurrent zero price or marker: %v", err)
	}
	requireRankingMySQLError(t, batchErr, 1062)
	checkRollback := func() {
		t.Helper()
		if err := db.QueryRow(`SELECT fill AND NOT EXISTS(SELECT 1 FROM official_price_backfills)
		 AND NOT EXISTS(SELECT 1 FROM codex_cache_estimates) AND NOT EXISTS(SELECT 1 FROM group_ranking_dirty)
		 AND (SELECT standard_amount IS NULL AND ranking_changed IS NOT NULL FROM codex_relay_request_costs WHERE request_id='fill-2')
		 FROM official_price_sync_runs WHERE id=1`).Scan(&intact); err != nil || !intact {
			t.Fatalf("price batch did not roll back: %v", err)
		}
	}
	checkRollback()
	// Fail the final enqueue, after all price and cache writes have succeeded.
	if _, err := admin.Exec(`CREATE TRIGGER reject_enqueue BEFORE INSERT ON group_ranking_dirty
	 FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='fixture'`); err != nil {
		t.Fatal(err)
	}
	_, err = s.runPriceBatch(false, true)
	requireRankingMySQLError(t, err, 1644)
	checkRollback()
	if _, err := admin.Exec(`DROP TRIGGER reject_enqueue`); err != nil {
		t.Fatal(err)
	}
	if ran, err := s.runPriceBatch(false, true); err != nil || !ran {
		t.Fatalf("retry ran=%t: %v", ran, err)
	}
	if err := db.QueryRow(`SELECT NOT fill AND (SELECT GROUP_CONCAT(request_id) FROM official_price_backfills)='fill-2'
	 AND (SELECT standard_amount='0' FROM codex_relay_request_costs WHERE request_id='fill-1')
	 FROM official_price_sync_runs WHERE id=1`).Scan(&intact); err != nil || !intact {
		t.Fatalf("retry failed to preserve late zero price: %v", err)
	}
	drainRanking(t, db)
	if err := verifyRankings(t.Context(), db); err != nil {
		t.Fatal(err)
	}
}

func requireRankingMySQLError(t *testing.T, err error, code uint16) {
	t.Helper()
	var server *mysql.MySQLError
	if !errors.As(err, &server) || server.Number != code {
		t.Fatalf("expected MySQL error %d, got %v", code, err)
	}
}
