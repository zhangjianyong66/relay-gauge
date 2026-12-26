package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"relaygauge/internal/dbtraffic"
)

func rankingMigration(t *testing.T, db *sql.DB, script string) {
	t.Helper()
	cfg := mysqlTestAdminConfig(t)
	if err := db.QueryRow("SELECT DATABASE()").Scan(&cfg.DBName); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(cfg.DBName, "pelican_test_") {
		t.Fatal("unexpected test schema")
	}
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	data, err := os.ReadFile("../../deploy/ranking-" + script + ".sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range strings.Split(string(data), ";") {
		if strings.TrimSpace(q) == "" {
			continue
		}
		if _, err := admin.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
}

func drainRanking(t *testing.T, db *sql.DB) {
	t.Helper()
	for {
		more, err := advanceRanking(t.Context(), db)
		if err != nil {
			t.Fatal(err)
		}
		if !more {
			return
		}
	}
}

func compareRanking(t *testing.T, db *sql.DB, since time.Time, model string, passed bool) {
	t.Helper()
	compareRankingFiltered(t, db, since, model, passed, false)
}

func compareRankingFiltered(t *testing.T, db *sql.DB, since time.Time, model string, passed, excludeFailed bool) {
	t.Helper()
	begin := time.Now()
	orig, err := queryGroupRankingsFiltered(t.Context(), db, since, model, passed, excludeFailed, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("legacy since=%v passed=%v duration=%v", since, passed, time.Since(begin))
	got, err := queryGroupRankingsFiltered(t.Context(), db, since, model, passed, excludeFailed, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(orig.Groups) != len(got.Groups) {
		t.Fatalf("group count %d != %d", len(orig.Groups), len(got.Groups))
	}
	for i := range got.Groups {
		a, b := &orig.Groups[i], &got.Groups[i]
		for _, pair := range [][2]*float64{{a.AvgDurationMS, b.AvgDurationMS}, {a.AvgFirstByteMS, b.AvgFirstByteMS}} {
			if pair[0] != nil && pair[1] != nil && math.Abs(*pair[0]-*pair[1]) < 1e-8 {
				*pair[1] = *pair[0]
			}
		}
	}
	if !reflect.DeepEqual(orig, got) {
		a, _ := json.Marshal(orig)
		b, _ := json.Marshal(got)
		t.Fatalf("legacy %s\nsummary %s", a, b)
	}
}

func TestGroupRankingsIncrementalMySQL(t *testing.T) {
	if os.Getenv("RELAYGAUGE_TEST_PARALLEL_DB") != "1" {
		t.Skip("requires disposable MySQL")
	}
	s, db := openRelayTestStore(t)
	url := "https://summary.fixture.example"
	c, err := s.saveRelayConnection(relayConnection{Provider: "newapi", PanelURL: url, BaseURL: url + "/v1", Name: "summary", AccountID: "42", Session: []byte("{}")})
	if err != nil {
		t.Fatal(err)
	}
	g, err := s.saveRelayGroup(t.Context(), relayGroupInput{ConnectionID: c.ID, Revision: c.Revision, RemoteID: "one", RemoteKeyID: "key", Name: "one", Model: "gpt-5", Models: []string{"gpt-5"}, APIKey: "test", Multiplier: 0.35, StableID: true})
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now().UTC().Truncate(time.Hour).Add(-7*24*time.Hour + 10*time.Minute)
	insert := func(id string, at time.Time) {
		exec("INSERT INTO codex_relay_requests(id,model,group_id,group_name,started_at,finished_at,status) VALUES (?, 'gpt-5',?,'test',?,?,'success')", id, g.ID, at, at.Add(123456*time.Microsecond))
		exec("INSERT INTO codex_relay_request_details(request_id,protocol,node,first_byte_at,input_tokens,output_tokens,cached_tokens) VALUES (?,'responses','legacy',?,100000,10000,50000)", id, at.Add(1234*time.Microsecond))
		exec("INSERT INTO codex_relay_request_costs(request_id,currency,input_price_per_million,output_price_per_million,standard_amount) VALUES (?,'USD',8,40,'1.2')", id)
		exec(`INSERT INTO codex_cache_estimates(request_id,basis,calculated_at) VALUES (?, '{"version":2,"cached_price":"0.4"}',UTC_TIMESTAMP(6))`, id)
	}
	insert("before", start.Add(-time.Microsecond))
	insert("boundary", start)
	insert("after", start.Add(2*time.Hour))
	rankingMigration(t, db, "install")

	if _, err := queryGroupRankings(t.Context(), db, start, "", false, true); !errors.Is(err, errRankingPending) {
		t.Fatal(err)
	}
	drainRanking(t, db)
	if _, err := queryGroupRankings(t.Context(), db, start, "", false, true); !errors.Is(err, errRankingPending) {
		t.Fatal("served before activation", err)
	}
	if err := verifyRankings(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	exec("UPDATE group_ranking_meta SET serving=1")
	verify := func() {
		t.Helper()
		compareRanking(t, db, start, "", false)
		compareRanking(t, db, time.Time{}, "gpt-5", false)
		compareRanking(t, db, start, "", true)
	}
	verify()
	// A legacy upsert must set the marker even after it was cleared in the same second.
	for _, status := range []string{"error", "success"} {
		exec("INSERT INTO codex_relay_requests(id,model,group_name,started_at,status) VALUES ('boundary','gpt-5','test',?,?) ON DUPLICATE KEY UPDATE status=VALUES(status)", start, status)
		verify()
		moved, err := advanceRanking(t.Context(), db)
		if err != nil || !moved {
			t.Fatalf("marker handoff %v %v", moved, err)
		}
		var queued bool
		if err = db.QueryRow("SELECT ranking_changed IS NULL AND EXISTS(SELECT 1 FROM group_ranking_dirty WHERE request_id='boundary') FROM codex_relay_requests WHERE id='boundary'").Scan(&queued); err != nil || !queued {
			t.Fatalf("handoff state %v %v", queued, err)
		}
		verify()
		drainRanking(t, db)
		verify()
	}
	// A write that commits after another batch must remain visible.

	pending, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer pending.Rollback()
	if _, err := pending.Exec("UPDATE codex_relay_requests SET status='error' WHERE id='after'"); err != nil {
		t.Fatal(err)
	}
	exec("UPDATE codex_relay_requests SET status='error' WHERE id='before'")
	drainRanking(t, db)
	if err := pending.Commit(); err != nil {
		t.Fatal(err)
	}
	verify()
	drainRanking(t, db)
	verify()
	insert("new", start.Add(time.Hour))
	exec("UPDATE relay_group_quotes SET multiplier=0 WHERE group_id=?", g.ID)
	exec("UPDATE codex_relay_requests SET status='disconnected' WHERE id='boundary'")
	exec("INSERT INTO codex_relay_billing(request_id,status,next_at,amount,currency) VALUES('new','matched',UTC_TIMESTAMP(6),'0.2','USD')")
	verify()
	drainRanking(t, db)
	verify()
	exec("UPDATE relay_group_quotes SET multiplier=0.01234567 WHERE group_id=?", g.ID)
	exec("DELETE FROM codex_relay_requests WHERE id='after'")
	exec("UPDATE codex_relay_requests SET model='Gpt-5',started_at=? WHERE id='new'", start.Add(-time.Hour))
	exec("UPDATE codex_relay_billing SET status='conflict' WHERE request_id='new'")
	verify()
	drainRanking(t, db)
	verify()
	exec(`INSERT INTO official_model_price_history(model,data) VALUES ('legacy','{}')`)
	if _, err := queryGroupRankings(t.Context(), db, start, "", false, true); !errors.Is(err, errRankingPending) {
		t.Fatal(err)
	}
	drainRanking(t, db)
	verify()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := advanceRanking(ctx, db); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	exec("INSERT INTO group_ranking_dirty(request_id) WITH RECURSIVE n AS (SELECT 1 AS i UNION ALL SELECT i+1 FROM n WHERE i<501) SELECT CONCAT('missing-',i) FROM n")
	if _, err := queryGroupRankings(t.Context(), db, start, "", false, true); !errors.Is(err, errRankingPending) {
		t.Fatal(err)
	}
	drainRanking(t, db)
	verify()
	s.rankingDB, s.rankingSummary = db, true
	exec("UPDATE group_ranking_hourly SET data='invalid'")
	expected, err := queryGroupRankings(t.Context(), db, start, "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.listGroupRankings(t.Context(), start, "", false)
	if err != nil || !reflect.DeepEqual(got, expected) {
		t.Fatalf("invalid summary fallback: %v", err)
	}
	rankingMigration(t, db, "rollback")
	var remaining int
	if err := db.QueryRow("SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=DATABASE() AND column_name='ranking_changed'").Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("rollback %d columns %v", remaining, err)
	}
	if _, err := s.listGroupRankings(t.Context(), start, "", false); err != nil {
		t.Fatal(err)
	}
}

func TestGroupRankingsPendingPrefixMySQL(t *testing.T) {
	s, db := rankingBackfillFixture(t, 2)
	exec := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	exec("UPDATE group_ranking_meta SET serving=1")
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
	since := time.Now().UTC().Truncate(time.Hour).Add(-7*24*time.Hour + 10*time.Minute)
	read := func(stage string, want error, budget int64) int64 {
		t.Helper()
		config.meter.Drain()
		_, err := queryGroupRankings(t.Context(), pool, since, "", false, true)
		cost := config.meter.Drain().Total
		t.Logf("%s: SQL=%d sent=%d received=%d", stage, cost.SQL, cost.Sent, cost.Received)
		if !errors.Is(err, want) || cost.SQL == 0 || cost.SQL > budget || cost.Failed != 0 {
			t.Fatalf("%s: SQL=%d (budget %d), error=%v", stage, cost.SQL, budget, err)
		}
		return cost.Received
	}
	// Three transaction statements, catalog and metadata. A normal window
	// also reads models, hours, the first partial hour and pending changes.
	empty := read("empty", nil, 9)
	exec(`INSERT INTO group_ranking_dirty(request_id)
	 WITH RECURSIVE n AS (SELECT 1 i UNION ALL SELECT i+1 FROM n WHERE i<501)
	 SELECT CONCAT('missing-',i) FROM n`)
	if n := read("distinct", errRankingPending, 5); n <= 0 || n > empty {
		t.Fatalf("backlog probe received %d bytes, empty queue read %d", n, empty)
	}
	want, err := queryGroupRankings(t.Context(), db, since, "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.listGroupRankings(t.Context(), since, "", false)
	if err != nil || !sameRankings(want, got) {
		t.Fatalf("backlog fallback differs from detail: %v", err)
	}

	// 501 events but only 500 IDs. A marker outside the queue takes us
	// over the limit; with one fewer distinct ID it must be applied instead.
	exec("UPDATE group_ranking_dirty SET request_id='missing-1' WHERE request_id='missing-501'")
	read("duplicate", nil, 9)
	// A duplicate in the probe must not hide a distinct ID beyond it.
	exec("INSERT INTO group_ranking_dirty(request_id) VALUES ('missing-tail')")
	read("distinct after prefix", errRankingPending, 9)
	exec("DELETE FROM group_ranking_dirty WHERE request_id='missing-tail'")
	exec("UPDATE codex_relay_requests SET status='error' WHERE id='fill-1'")
	read("extra marker", errRankingPending, 9)
	exec("UPDATE group_ranking_dirty SET request_id='missing-1' WHERE request_id='missing-500'")
	compareRanking(t, db, since, "", false)
}

func TestGroupRankingsLongContextRounding(t *testing.T) {
	// 2e-30 USD at unit quote. Each sample rounds to 1e-30 at 0.35.
	// Multiplying the sum by 0.35 and rounding once would give 1e-30 for both.
	value := func(n int64) sql.NullInt64 { return sql.NullInt64{Int64: n, Valid: true} }
	src := rankingSource{status: "success", input: value(2), output: value(0), cached: value(0),
		unit:     sql.NullString{String: "USD", Valid: true},
		standard: sql.NullString{String: "0.000000000000000000000000000002", Valid: true},
		snap:     codexRequestCostSnapshot{InputPricePerMillion: "0.000000000001", OutputPricePerMillion: "1", LongContext: true, LongContextThreshold: 1, LongContextInputMultiplier: "0.000000000001", LongContextOutputMultiplier: "1"}}
	var fact, sum rankStats
	src.stats(&fact, priceRate{})
	sum.merge(&fact, 1)
	sum.merge(&fact, 1)
	quote, multiplier := "0.35", 0.35
	g := groupRanking{quote: &quote, DeclaredMultiplier: &multiplier}
	if err := sum.apply(&g); err != nil || g.EstimatedCount != 0 || g.Multiplier != nil {
		t.Fatalf("missing cache price should not rank: %+v, %v", g, err)
	}
}

func TestRankingPricingUsesEightyPercentCacheBaseline(t *testing.T) {
	input, output := int64(100), int64(0)
	quote := "0.035"
	makeMultiplier := func(hit int64) float64 {
		p := rankingPricing{}
		snap := codexRequestCostSnapshot{Currency: "USD", InputPricePerMillion: "1", OutputPricePerMillion: "1", CachedTokens: &hit}
		standard := "0.0001"
		p.record(snap, &input, &output, &standard, nil, priceRate{Input: "1", Output: "1", Cached: "0.1"})
		g := groupRanking{quote: &quote, DeclaredMultiplier: ptrFloat(.035)}
		p.apply(&g)
		if g.Multiplier == nil {
			t.Fatal("missing multiplier")
		}
		return *g.Multiplier
	}
	if got := makeMultiplier(80); math.Abs(got-.035) > 1e-12 {
		t.Fatalf("80%% baseline = %v", got)
	}
	if got := makeMultiplier(70); math.Abs(got-.04625) > 1e-12 {
		t.Fatalf("70%% = %v", got)
	}
	if got := makeMultiplier(90); math.Abs(got-.02375) > 1e-12 {
		t.Fatalf("90%% = %v", got)
	}
}

func ptrFloat(v float64) *float64 { return &v }
