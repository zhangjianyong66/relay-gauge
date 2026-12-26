package relaygauge

import (
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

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
	reads := func() (total, sequential int64) {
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
	measure := func(mode string) int64 {
		t.Helper()
		before, seqBefore := reads()
		config.meter.Drain()
		if more, err := advanceRanking(t.Context(), pool); err != nil || more {
			t.Fatalf("unexpected idle work: more=%v err=%v", more, err)
		}
		sample := config.meter.Drain()
		got := sample.Total
		after, seqAfter := reads()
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
