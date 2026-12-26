package relaygauge

import (
	"database/sql"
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
	cfg := mysqlTestAdminConfig(t)
	if err := db.QueryRow("SELECT DATABASE()").Scan(&cfg.DBName); err != nil || !strings.HasPrefix(cfg.DBName, "pelican_test_") {
		t.Fatal("expected disposable test schema")
	}
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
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

func TestGroupRankingsIdleMySQL(t *testing.T) {
	_, db := openRelayTestStore(t)
	for _, q := range []string{
		`INSERT INTO codex_relay_requests(id,model,group_id,group_name,started_at,status)
		 WITH RECURSIVE n AS (SELECT 1 i UNION ALL SELECT i+1 FROM n WHERE i<512)
		 SELECT CONCAT('idle-',i),'gpt-5',1,'fixture',UTC_TIMESTAMP(6),'error' FROM n`,
		`INSERT INTO codex_relay_request_stations(request_id,station_id,station_name) SELECT id,1,'fixture' FROM codex_relay_requests`,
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
	// Bracket the sample on one warm connection. Handler counts are a
	// diagnostic, not a requirement to use any particular query plan.
	pool.SetMaxOpenConns(1)
	reads := func() int64 {
		t.Helper()
		var name string
		var count int64
		if err := pool.QueryRow("SHOW SESSION STATUS LIKE 'Handler_read_rnd_next'").Scan(&name, &count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	before := reads()
	config.meter.Drain()
	if more, err := advanceRanking(t.Context(), pool); err != nil || more {
		t.Fatalf("unexpected idle work: more=%v err=%v", more, err)
	}
	sample := config.meter.Drain()
	got := sample.Total
	t.Logf("idle ranking discovery: SQL=%d bytes=%d Handler_read_rnd_next=%d", got.SQL, got.Sent+got.Received, reads()-before)
	for _, row := range sample.Rows {
		if row.Pool == "ranking" && row.Business == "ranking" && row.Kind == "read" && row.SQL == 1 && got.SQL == 1 && got.Failed == 0 {
			return
		}
	}
	t.Fatal("expected one successful ranking read for idle peer discovery")
}
