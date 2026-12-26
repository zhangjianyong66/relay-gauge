package relaygauge

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"relaygauge/internal/dbtraffic"
	"relaygauge/internal/responses"
)

// Only the proxy can acknowledge a committed predecessor. Constructing three
// RequestRecords by hand would benchmark the standalone upsert three times.
func currentRankingWrite(s *store, upstream responses.Upstream, check func(responses.RequestRecord)) ([3]time.Duration, error) {
	var elapsed [3]time.Duration
	var writeErr error
	var calls, writes int
	transport := relayTestTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		const body = `{"status":"completed","output":[],"usage":{"input_tokens":100000,"output_tokens":10000,"total_tokens":110000,"input_tokens_details":{"cached_tokens":50000}}}`
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})
	proxy := responses.NewProxy(func(string) error { return nil }, func(string, string) (responses.Upstream, error) { return upstream, nil }, transport)
	proxy.SetRecorder(func(record responses.RequestRecord) error {
		steps := [...]responses.RequestWriteStep{responses.AcceptRequest, responses.RouteAfterAcceptance, responses.FinishAfterRoute}
		if writeErr != nil {
			return writeErr
		}
		if writes >= len(steps) || record.WriteStep() != steps[writes] {
			writeErr = fmt.Errorf("unexpected write step %d at %d", record.WriteStep(), writes)
			return writeErr
		}
		start := time.Now()
		writeErr = s.recordCodexRequest(record)
		elapsed[writes] = time.Since(start)
		writes++
		if check != nil && writeErr == nil {
			check(record)
		}
		return writeErr
	})
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5","input":[]}`))
	request.Header.Set("Authorization", "Bearer "+rand.Text())
	result := httptest.NewRecorder()
	proxy.ServeHTTP(result, request)
	if writeErr != nil {
		return elapsed, writeErr
	}
	if result.Code != http.StatusOK || calls != 1 || writes != len(elapsed) {
		return elapsed, fmt.Errorf("HTTP %d: %d calls, %d writes", result.Code, calls, writes)
	}
	return elapsed, nil
}

func rankingWriteTarget(t *testing.T, s *store, db *sql.DB) responses.Upstream {
	group := saveCodexFixtureGroup(t, s, "write-gate", "gpt-5", "gpt-write-fill")
	if _, err := db.Exec(`INSERT INTO official_model_prices(model,data) VALUES ('gpt-write-fill',
 '{"version":"fixture","kind":"confirmed","active":{"input":"8","output":"40","cached":"0.4"}}')`); err != nil {
		t.Fatal(err)
	}
	var station int64
	if err := db.QueryRow("SELECT station_id FROM station_groups WHERE id=?", group).Scan(&station); err != nil {
		t.Fatal(err)
	}
	quote := "1"
	return responses.Upstream{BaseURL: "https://fixture.example/v1",
		StationID: station, StationName: "write-gate", GroupID: group, GroupName: "write-gate", RoutePosition: 1, EgressMode: "direct",
		CostSnapshot: responses.CostSnapshot{Provider: "newapi", StationID: station, GroupMultiplier: &quote, Currency: "USD",
			InputPricePerMillion: "8", OutputPricePerMillion: "40", CachedPrice: "0.4"}}
}

// Keep the observer and fixture writes off both nodes' application pools.
func rankingWriteNodes(t *testing.T, db *sql.DB, main, ranking *dbtraffic.Meter) (*store, *store) {
	t.Helper()
	key := bytes.Repeat([]byte{73}, 32)
	config := preflightTestTarget(t, db)
	config.Target = enrollTestDatabase(t, db, key)
	policy, err := connectionPolicyFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	policy.Interpolate = os.Getenv("RELAYGAUGE_TEST_INTERPOLATE") == "1"
	t.Logf("runtime pools: interpolate=%t compression=%s", policy.Interpolate, policy.BulkCompress)
	open := func(id string) *store {
		t.Helper()
		config.meter = main
		pool, err := config.openRuntimePool(policy, key)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { pool.Close() })
		s, err := startTestStoreOnNode(t, pool, config.Target, key, id)
		if err != nil {
			t.Fatal(err)
		}
		config.meter = ranking
		s.rankingDB, err = s.rankingPool(t.Context(), config, policy)
		if err != nil {
			s.close()
			t.Fatal(err)
		}
		t.Cleanup(func() { s.close(); s.rankingDB.Close() })
		if s.guard == nil || s.guard != config.guard {
			t.Fatal("write benchmark needs the service database guard")
		}
		return s
	}
	return open("node-a"), open("node-b")
}

func rankingWorkerCovered(summary, gate bool, active, drain int64) bool {
	if !summary {
		return active+drain == 0
	}
	// In a tiny smoke run all commits can fit inside one coalescing window.
	return active > 0 || !gate && drain > 0
}

func probeRankingWrite(t *testing.T, a, b *store, db *sql.DB, upstream responses.Upstream) {
	t.Helper()
	// Before the workers start, check each committed step from another session.
	_, err := currentRankingWrite(a, upstream, func(r responses.RequestRecord) {
		var free, routed, finished bool
		err := db.QueryRow(`SELECT IS_FREE_LOCK(CONCAT(?, LEFT(SHA2(r.id,256),40))),
 r.group_id IS NOT NULL AND p.position=1, r.status='success' AND r.finished_at IS NOT NULL
 FROM codex_relay_requests r LEFT JOIN codex_relay_request_routes p ON p.request_id=r.id WHERE r.id=?`,
			codexRequestLockPrefix, r.ID).Scan(&free, &routed, &finished)
		terminal := r.WriteStep() == responses.FinishAfterRoute
		if err != nil || free != terminal || finished != terminal || routed != (r.WriteStep() != responses.AcceptRequest) {
			t.Fatalf("step %d: unlocked=%t finished=%t routed=%t: %v", r.WriteStep(), free, finished, routed, err)
		}
		if !terminal {
			seen := map[string]time.Time{r.ID: time.Now().Add(-time.Minute)}
			if _, n, err := b.recoverCodexBatch(t.Context(), seen); err != nil || n != 0 {
				t.Fatalf("recovered locked request: %d: %v", n, err)
			}
		}
		if a.rankingSummary {
			var queued int
			err = db.QueryRow("SELECT COUNT(*) FROM group_ranking_dirty WHERE request_id=?", r.ID).Scan(&queued)
			want := 0
			if terminal {
				want = 1
			}
			if err != nil || queued != want {
				t.Fatalf("step %d queued=%d want=%d: %v", r.WriteStep(), queued, want, err)
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
}

func currentRankingRound(t *testing.T, mode rankingWriteMode, load rankingWriteLoad) map[string][]time.Duration {
	warm, samples := load.warm, load.samples
	// Avoid emitting a completion log for every synthetic request.
	defer slog.SetLogLoggerLevel(slog.SetLogLoggerLevel(slog.LevelWarn))
	db := newTestDatabase(t)
	var main, ranking dbtraffic.Meter
	a, b := rankingWriteNodes(t, db, &main, &ranking)
	nodes := []*store{a, b}
	upstream := rankingWriteTarget(t, a, db)
	summary := mode != rankingPlain
	mode.install(t, db)
	if summary {
		drainRanking(t, db) // Only initialize the empty schema; never assist the measured worker.
		if _, err := db.Exec("UPDATE group_ranking_meta SET serving=1 WHERE id=1"); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range nodes {
		s.rankingSummary = summary
	}
	probeRankingWrite(t, a, b, db, upstream)
	if summary {
		// Start the second worker on an empty queue, as in a rolling upgrade.
		a.startRankingWorker()
		waitRankingWrites(t, db, 1)
		b.startRankingWorker()
		// Let the peer finish its initial marker scan on the empty queue.
		time.Sleep(250 * time.Millisecond)
	}
	if failures := main.Drain().Total.Failed + ranking.Drain().Total.Failed; failures != 0 {
		t.Fatalf("startup SQL failures: %d", failures)
	}
	finishPhase := func(stage string, start time.Time, want int) {
		t.Helper()
		writes := time.Since(start)
		active := ranking.Drain().Total
		if summary {
			waitRankingWrites(t, db, want)
		}
		drain := ranking.Drain().Total
		app := main.Drain().Total
		t.Logf("%s writes=%s main_sql=%d main_bytes=%d worker_sql=%d worker_bytes=%d worker_affected=%d drain_sql=%d drain_bytes=%d drain_affected=%d", stage, writes,
			app.SQL, app.Sent+app.Received, active.SQL, active.Sent+active.Received, active.Affected, drain.SQL, drain.Sent+drain.Received, drain.Affected)
		if !rankingWorkerCovered(summary, load.gate, active.Affected, drain.Affected) {
			t.Fatalf("%s unexpected worker coverage: affected during writes=%d during drain=%d", stage, active.Affected, drain.Affected)
		}
		if app.SQL == 0 || (active.SQL+drain.SQL > 0) != summary || app.Failed+active.Failed+drain.Failed != 0 {
			t.Fatalf("%s missing or unexpected traffic or SQL errors: main=%d worker=%d", stage, app.Failed, active.Failed+drain.Failed)
		}
	}
	times := map[string][]time.Duration{}
	start := time.Now()
	batches := warm + samples
	for i := range batches {
		recovery, price := rankingMaintenanceWrites(t, a, db, upstream.GroupID, i)
		if i >= warm {
			times["recover"] = append(times["recover"], recovery)
			times["backfill"] = append(times["backfill"], price)
		}
	}
	want := 1 + 2*batches
	finishPhase("maintenance", start, want)
	var recovered, filled int
	err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM codex_relay_interruptions i JOIN codex_relay_requests r ON r.id=i.request_id WHERE r.status='disconnected' AND r.finished_at IS NULL),
 (SELECT COUNT(*) FROM official_price_backfills p JOIN codex_relay_request_costs c ON c.request_id=p.request_id WHERE c.estimate_amount='0.82' AND c.standard_amount='1.2')`).Scan(&recovered, &filled)
	if err != nil || recovered != batches || filled != batches {
		t.Fatalf("recovered=%d backfilled=%d want each=%d: %v", recovered, filled, batches, err)
	}
	for _, workers := range []int{1, 4} {
		start := time.Now()
		var wg sync.WaitGroup
		lanes := make([][][3]time.Duration, workers)
		for j := range lanes {
			wg.Go(func() {
				for i := 0; i < warm+samples/workers; i++ {
					elapsed, err := currentRankingWrite(nodes[j%len(nodes)], upstream, nil)
					if err != nil {
						t.Error(err)
						return
					}
					if i >= warm {
						lanes[j] = append(lanes[j], elapsed)
					}
				}
			})
		}
		wg.Wait()
		if t.Failed() {
			t.FailNow()
		}
		want += workers*warm + samples
		finishPhase(fmt.Sprintf("workers=%d", workers), start, want)
		for _, lane := range lanes {
			for _, elapsed := range lane {
				for k, stage := range []string{"start", "route", "finish"} {
					if workers > 1 {
						stage = "concurrent-" + stage
					}
					times[stage] = append(times[stage], elapsed[k])
				}
			}
		}
	}
	var complete int
	err = db.QueryRow(`SELECT COUNT(*) FROM codex_relay_requests r
 JOIN codex_relay_request_routes p ON p.request_id=r.id
 JOIN codex_relay_request_details d ON d.request_id=r.id
 JOIN codex_relay_request_costs c ON c.request_id=r.id
 WHERE r.status='success' AND r.finished_at IS NOT NULL AND r.group_id=? AND p.position=1
 AND d.input_tokens=100000 AND d.output_tokens=10000 AND d.cached_tokens=50000
 AND c.standard_amount='1.2' AND c.estimate_amount='0.82'
 AND IS_FREE_LOCK(CONCAT(?,LEFT(SHA2(r.id,256),40)))=1`, upstream.GroupID, codexRequestLockPrefix).Scan(&complete)
	if err != nil || complete != want-2*batches {
		t.Fatalf("complete terminal snapshots with released locks=%d want=%d: %v", complete, want-2*batches, err)
	}
	detail, err := queryGroupRankings(t.Context(), db, time.Time{}, "", false, false)
	if err != nil || len(detail.Groups) != 1 || detail.Groups[0].Total != int64(want) || detail.Groups[0].EstimatedCount != int64(want-batches) {
		t.Fatalf("incomplete ranking, want %d requests and %d estimates: %v", want, want-batches, err)
	}
	if summary {
		fast, err := queryGroupRankings(t.Context(), a.rankingDB, time.Time{}, "", false, true)
		if err != nil || !sameRankings(detail, fast) {
			t.Fatalf("summary differs from detail after drain: %v", err)
		}
	}
	return times
}

func waitRankingWrites(t *testing.T, db *sql.DB, want int) {
	t.Helper()
	start := time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var queued, facts int
	var pending bool
	for i := 0; ; i++ {
		err := db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM group_ranking_dirty), (SELECT COUNT(*) FROM group_ranking_facts), EXISTS(SELECT 1 FROM (`+rankingPendingSQL+`) p)`).Scan(&queued, &facts, &pending)
		if err != nil {
			t.Fatalf("ranking drain: queued=%d facts=%d/%d pending=%t: %v", queued, facts, want, pending, err)
		}
		if i == 0 {
			t.Logf("before drain: queued=%d facts=%d/%d pending=%t", queued, facts, want, pending)
		}
		if !pending && queued == 0 && facts == want {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Logf("drain=%s facts=%d", time.Since(start), facts)
	// Include follow-up empty checks after the 100ms wake coalescing delay
	// in drain traffic, not in time to publication or the next writer's P95.
	time.Sleep(250 * time.Millisecond)
}

// Seed one unowned request and one missing-price terminal per batch. Only
// time the actual recovery recheck/commit and the offline price batch.
func rankingMaintenanceWrites(t *testing.T, s *store, db *sql.DB, group int64, i int) (time.Duration, time.Duration) {
	t.Helper()
	lost, fill := fmt.Sprintf("lost-%06d", i), fmt.Sprintf("fill-%06d", i)
	if _, err := db.Exec(`INSERT INTO codex_relay_requests(id,model,group_id,group_name,started_at,finished_at,status) VALUES
 (?, 'gpt-5',?,'write-gate',UTC_TIMESTAMP(6),NULL,'running'),
 (?, 'gpt-write-fill',?,'write-gate',UTC_TIMESTAMP(6),UTC_TIMESTAMP(6),'success')`, lost, group, fill, group); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO codex_relay_request_details(request_id,protocol,node,input_tokens,output_tokens,cached_tokens)
 VALUES (?,'responses','fixture',100000,10000,50000)`, fill); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO codex_relay_request_costs(request_id,group_multiplier) VALUES (?,1)`, fill); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE official_price_sync_runs SET fill=1 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	previous := map[string]time.Time{lost: time.Now().Add(-time.Minute)}
	start := time.Now()
	_, n, err := s.recoverCodexBatch(t.Context(), previous)
	recovery := time.Since(start)
	if err != nil || n != 1 {
		t.Fatalf("recovered %d requests: %v", n, err)
	}
	start = time.Now()
	ran, err := s.runPriceBatch(false, true)
	price := time.Since(start)
	if err != nil || !ran {
		t.Fatalf("price backfill ran=%t: %v", ran, err)
	}
	return recovery, price
}
