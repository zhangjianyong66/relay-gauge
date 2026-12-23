package modelcheck

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"modelcheck/internal/responses"
)

// Opt in to large fixtures only on the disposable instance used by scripts/test.sh.
func TestGroupRankingsScaleMySQL(t *testing.T) {
	size, _ := strconv.Atoi(os.Getenv("MODELCHECK_RANKING_ROWS"))
	if os.Getenv("MODELCHECK_RANKING_ROWS") == "" {
		t.Skip("set MODELCHECK_RANKING_ROWS for scale benchmark")
	}
	if size < 1000 || size > 1000000 || os.Getenv("MODELCHECK_TEST_PARALLEL_DB") != "1" {
		t.Fatal("requires temporary MySQL and 1000..1000000 rows")
	}
	s, db := openRelayTestStore(t)
	var first int64
	for i := 0; i < 61; i++ {
		name := fmt.Sprintf("bench%d", i)
		url := "https://" + name + ".fixture.example"
		c, err := s.saveRelayConnection(relayConnection{Provider: "newapi", PanelURL: url, BaseURL: url + "/v1", Name: name, AccountID: "42", Session: []byte("{}")})
		if err != nil {
			t.Fatal(err)
		}
		g, err := s.saveRelayGroup(t.Context(), relayGroupInput{ConnectionID: c.ID, Revision: c.Revision, RemoteID: name, RemoteKeyID: name, Name: name, Model: "gpt-5", Models: []string{"gpt-5"}, APIKey: "test", Multiplier: float64(35+i) / 100, StableID: true})
		if err != nil {
			t.Fatal(err)
		}
		if i < 11 {
			result, err := db.Exec("INSERT INTO runs(station_id,station_name,base_url,model,created_at,status,html) SELECT station_id,'test',?,'gpt-5','2026-01-01T00:00:00Z','success','<svg/>' FROM station_groups WHERE id=?", url, g.ID)
			if err != nil {
				t.Fatal(err)
			}
			id, err := result.LastInsertId()
			if err != nil {
				t.Fatal(err)
			}
			if _, err = db.Exec("INSERT INTO run_groups(run_id,group_id,group_name) VALUES(?,?,'test')", id, g.ID); err != nil {
				t.Fatal(err)
			}
			if err = s.saveDetectionJudgment(id, "pass"); err != nil {
				t.Fatal(err)
			}
		}
		if i == 0 {
			first = g.ID
		}
		if g.ID != first+int64(i) {
			t.Fatal("non-contiguous fixture IDs")
		}
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now().UTC().Truncate(time.Microsecond).Add(-7*24*time.Hour + time.Minute)
	for i := 0; i < size; i += 1000 {
		exec(`INSERT INTO codex_relay_requests(id,model,group_id,group_name,started_at,finished_at,status)
 WITH RECURSIVE nums AS (SELECT ? AS n UNION ALL SELECT n+1 FROM nums WHERE n<?)
 SELECT CONCAT('bench-',LPAD(n,8,'0')),'gpt-5',?+FLOOR(n*11/?),'test',
 TIMESTAMPADD(SECOND,FLOOR(n*604000/?),?),TIMESTAMPADD(SECOND,1+FLOOR(n*604000/?),?),'success' FROM nums`,
			i, min(size, i+1000)-1, first, size, size, start, size, start)
	}
	exec(`INSERT INTO codex_relay_request_details(request_id,protocol,node,first_byte_at,input_tokens,output_tokens,cached_tokens)
 SELECT id,'responses','legacy',started_at,100000,10000,50000 FROM codex_relay_requests`)
	exec(`INSERT INTO codex_relay_request_costs(request_id,currency,input_price_per_million,output_price_per_million,standard_amount)
 SELECT id,'USD',8,40,'1.2' FROM codex_relay_requests`)
	exec(`INSERT INTO codex_cache_estimates(request_id,basis,calculated_at)
 SELECT id,'{"version":2,"cached_price":"0.4"}',UTC_TIMESTAMP(6) FROM codex_relay_requests`)
	config := preflightTestTarget(t, db)
	pool, err := config.openPool(true, true)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var variable, compressed string
	if err := pool.QueryRow("SHOW SESSION STATUS LIKE 'Compression'").Scan(&variable, &compressed); err != nil || compressed != "ON" {
		t.Fatalf("compression %v %v", compressed, err)
	}
	write := func(label string) {
		var d []time.Duration
		for i := 0; i < 320; i++ {
			now := time.Now()
			if err := s.recordCodexRequest(responses.RequestRecord{ID: fmt.Sprintf("write-%s-%d", label, i), Protocol: "responses", StartedAt: now.UTC(), FinishedAt: now.UTC(), Status: "success", Model: "gpt-5"}); err != nil {
				t.Fatal(err)
			}
			if i < 20 {
				continue
			}
			d = append(d, time.Since(now))
		}
		slices.Sort(d)
		t.Logf("%s write p50=%v p95=%v", label, d[149], d[284])
	}
	write("legacy")
	rankingMigration(t, db, "install")
	if _, err := db.Exec("UPDATE group_ranking_meta SET serving=1"); err != nil {
		t.Fatal(err)
	}
	write("trigger")
	now := time.Now()
	drainRanking(t, pool)
	t.Logf("rows=%d backfill=%v", size, time.Since(now))
	s.rankingDB = pool
	s.rankingSummary = true
	h := newHandler(s, false)
	token := h.createSession()
	for _, query := range []string{"period=7d", "period=30d", "period=all", "period=all&model=gpt-5&passed_only=true"} {
		var d []time.Duration
		for i := 0; i <= 30; i++ {
			req := httptest.NewRequest("GET", "/api/group-rankings?"+query, nil)
			req.AddCookie(&http.Cookie{Name: sessionCookie, Value: token})
			w := httptest.NewRecorder()
			t0 := time.Now()
			h.ServeHTTP(w, req)
			d = append(d, time.Since(t0))
			if w.Code != 200 {
				t.Fatal(w.Code)
			}
		}
		slices.Sort(d[1:])
		t.Logf("%s first=%v p50=%v p95=%v max=%v", query, d[0], d[15], d[29], d[30])
	}
	result, err := queryGroupRankings(t.Context(), pool, start, "", false, true)
	if err != nil {
		t.Fatal(err)
	}
	var n int64
	for _, g := range result.Groups {
		n += g.EstimatedCount
	}
	if n != int64(size) || len(result.Groups) != 61 {
		t.Fatalf("count=%d groups=%d", n, len(result.Groups))
	}
	if size <= 20000 {
		for _, period := range []struct {
			since  time.Time
			model  string
			passed bool
		}{{start, "", false}, {start.AddDate(0, 0, -23), "", false}, {time.Time{}, "", false}, {time.Time{}, "gpt-5", true}} {
			compareRanking(t, pool, period.since, period.model, period.passed)
		}
		routes, err := queryGroupRankings(t.Context(), pool, time.Time{}, "gpt-5", true, true)
		if err != nil || len(routes.Groups) != 11 {
			t.Fatalf("routes %d, %v", len(routes.Groups), err)
		}
	}
}
