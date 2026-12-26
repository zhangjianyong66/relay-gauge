package relaygauge

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"relaygauge/internal/dbtraffic"
)

// The application pools survive cold/hot pairs. No scheduler, upstream or
// management client participates in an isolated business read.
type readBenchmark struct {
	config        mysqlSettings
	policy        connectionPolicy
	main, ranking *sql.DB
	observer      trafficObserver
	size, works   int
	first         int64
	anchor        time.Time
}

func newReadBenchmark(t *testing.T, size int) *readBenchmark {
	t.Helper()
	return newReadBenchmarkWithPolicy(t, size, defaultTrafficPolicy(t))
}

func newReadBenchmarkWithPolicy(t *testing.T, size int, policy connectionPolicy) *readBenchmark {
	t.Helper()
	db := newTestDatabase(t)
	key := bytes.Repeat([]byte{73}, 32)
	target := enrollTestDatabase(t, db, key)
	setup, err := connectStore(t.Context(), db, key)
	if err != nil {
		t.Fatal(err)
	}
	defer setup.conn.Close()
	if err := setup.verifyDatabase(t.Context(), target); err != nil {
		t.Fatal(err)
	}
	// This is a fresh, private schema. Initialize without starting schedulers.
	if err := setup.initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	b := &readBenchmark{policy: policy, size: size, works: 40, config: preflightTestTarget(t, db)}
	if size == 100000 {
		b.works = 400
	}
	if size == 1000000 {
		b.works = 1000
	}
	for i := range 10 {
		group := saveCodexFixtureGroup(t, setup, fmt.Sprintf("read%02d", i), "gpt-5")
		if i == 0 {
			b.first = group
		}
		if group != b.first+int64(i) {
			t.Fatal("non-contiguous fixture groups")
		}
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	// The integration base predates the persistent node attribution table.
	var scoped bool
	if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM information_schema.tables WHERE table_schema=DATABASE() AND table_name='codex_relay_request_nodes')`).Scan(&scoped); err != nil {
		t.Fatal(err)
	}
	// Fixed-width IDs. Only the first 100 successes are recent, another
	// 15,900 fall inside seven days but outside today. Extra rows are older.
	insertBatch := func(start, end int, anchor time.Time) {
		for n := start; n < end; n += 1000 {
			exec(`INSERT INTO codex_relay_requests(id,model,group_id,group_name,started_at,finished_at,status)
 WITH RECURSIVE nums AS (SELECT ? AS n UNION ALL SELECT n+1 FROM nums WHERE n<?),
 samples AS (SELECT n, MOD(FLOOR(n/2),10) AS g,
 TIMESTAMPADD(MICROSECOND,-(CASE WHEN n<100 THEN 2000000+n*1000
 WHEN n<16000 THEN (90000+n*25)*1000000 ELSE (691200+n*60)*1000000 END),?) AS ts FROM nums)
 SELECT CONCAT('read-',LPAD(n,8,'0')),'gpt-5',?+g,CONCAT('read',LPAD(g,2,'0')),ts,TIMESTAMPADD(SECOND,1,ts),'success' FROM samples`, n, min(end, n+1000)-1, anchor, b.first)
		}
		lo, hi := fmt.Sprintf("read-%08d", start), fmt.Sprintf("read-%08d", end)
		exec(`INSERT INTO codex_relay_request_stations(request_id,station_id,station_name)
 SELECT r.id,g.station_id,r.group_name FROM codex_relay_requests r JOIN station_groups g ON g.id=r.group_id WHERE r.id>=? AND r.id<?`, lo, hi)
		exec(`INSERT INTO codex_relay_request_details(request_id,protocol,node,first_byte_at,input_tokens,output_tokens,total_tokens,cached_tokens)
 SELECT id,'responses',IF(RIGHT(id,1)<'6','node-a','node-b'),started_at,1000,100,1100,0 FROM codex_relay_requests WHERE id>=? AND id<?`, lo, hi)
		if scoped {
			exec(`INSERT INTO codex_relay_request_nodes(request_id,node_id) SELECT request_id,node FROM codex_relay_request_details WHERE request_id>=? AND request_id<?`, lo, hi)
		}
		exec(`INSERT INTO codex_relay_request_costs(request_id,currency,price_version,input_price_per_million,output_price_per_million,group_multiplier,standard_amount,estimate_amount,estimate_recorded)
 SELECT id,'USD','fixture',5,30,1,'0.008','0.008',1 FROM codex_relay_requests WHERE id>=? AND id<?`, lo, hi)
		exec(`INSERT INTO codex_cache_estimates(request_id,basis,calculated_at)
 SELECT id,'{"version":2,"amount":"0.008","cached_price":"0.5"}',finished_at FROM codex_relay_requests WHERE id>=? AND id<?`, lo, hi)
	}
	// Keep auxiliary INSERT ... SELECT statements bounded as history grows.
	historyAt := time.Now().UTC()
	for start := 100; start < size; start += 10000 {
		insertBatch(start, min(start+10000, size), historyAt)
	}
	exec(`INSERT INTO runs(id,station_id,station_name,base_url,model,created_at,status,html)
 WITH RECURSIVE nums AS (SELECT 1 AS n UNION ALL SELECT n+1 FROM nums WHERE n<?)
 SELECT n,g.station_id,g.name,'https://fixture.example','gpt-5','2026-01-01T00:00:00Z','success','<svg/>'
 FROM nums JOIN station_groups g ON g.id=?+MOD(n-1,10)`, b.works, b.first)
	exec(`INSERT INTO run_groups(run_id,group_id,group_name) SELECT id,?+MOD(id-1,10),station_name FROM runs`, b.first)
	exec(`INSERT INTO run_detection(run_id,judgment) SELECT id,'pass' FROM runs`)
	rankingMigration(t, db, "install")
	exec(`UPDATE group_ranking_meta SET serving=1`)
	b.config.meter = new(dbtraffic.Meter)
	b.main, err = b.config.openRuntimePool(policy, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.main.Close() })
	b.ranking, err = setup.rankingPool(t.Context(), b.config, policy)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.ranking.Close() })
	drainRanking(t, b.ranking)
	// Do not let the million-row backfill age out the recent minute buckets.
	b.anchor = time.Now().UTC().Truncate(time.Second)
	insertBatch(0, 100, b.anchor)
	drainRanking(t, b.ranking)
	b.observer = newTrafficObserver(t)
	return b
}

// Keep the normal database identity and instance lock checks. Install the
// request lifetime after constructing the handler so it starts no background jobs.
func (b *readBenchmark) handler(t *testing.T, node string) (*benchmarkHandler, func()) {
	t.Helper()
	s, err := connectStore(t.Context(), b.main, bytes.Repeat([]byte{73}, 32))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.verifyDatabase(t.Context(), b.config.Target); err != nil {
		s.conn.Close()
		t.Fatal(err)
	}
	s.node, s.nodeID, s.instanceID = node, node, rand.Text()[:24]
	if err := s.acquireLock(t.Context(), instanceLockPrefix+s.instanceID, 0); err != nil {
		s.conn.Close()
		t.Fatal(err)
	}
	if err := s.conn.QueryRowContext(t.Context(), "SELECT CONNECTION_ID()").Scan(&s.leaseConnectionID); err != nil {
		discardConnection(s.conn)
		t.Fatal(err)
	}
	s.rankingDB, s.rankingSummary = b.ranking, true
	s.selectiveReads = b.policy.BulkCompress == "selective"
	s.allowPoolFallback = !b.policy.MainCompress && b.policy.BulkCompress != "off"
	h := newHandler(s, false)
	s.ctx, s.cancel = context.WithCancel(t.Context())
	return h, func() {
		s.cancel()
		if err := releaseLock(context.Background(), s.conn, instanceLockPrefix+s.instanceID); err != nil {
			t.Error(err)
		}
		s.conn.Close()
	}
}
