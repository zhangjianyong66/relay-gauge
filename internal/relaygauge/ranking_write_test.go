package relaygauge

import (
	"database/sql"
	"fmt"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"relaygauge/internal/responses"
)

type rankingWriteMode string

const (
	rankingPlain       rankingWriteMode = "plain"
	rankingSummaryOnly rankingWriteMode = "summary"
	rankingIndexed     rankingWriteMode = "indexed"
)

func (mode rankingWriteMode) install(t *testing.T, db *sql.DB) {
	t.Helper()
	if mode != rankingPlain {
		rankingMigration(t, db, "install")
	}
	if mode == rankingIndexed {
		if err := rankingMarkerIndex(t, db, "install"); err != nil {
			t.Fatal(err)
		}
		checkMarkerIndexes(t, db, 6)
	} else {
		checkMarkerIndexes(t, db, 0)
	}
}

type rankingWriteLoad struct {
	gate          bool
	warm, samples int
}

const rankingWriteRounds = 5

func TestGroupRankingsWriteGateMySQL(t *testing.T) {
	if os.Getenv("RELAYGAUGE_RANKING_WRITES") != "1" || os.Getenv("RELAYGAUGE_TEST_PARALLEL_DB") != "1" {
		t.Skip("requires disposable MySQL and RELAYGAUGE_RANKING_WRITES=1")
	}
	runRankingWrites(t, rankingWriteLoad{gate: true, warm: 50, samples: 1000})
}

// Exercise the same migrations, writers and sample checks, not the latency gate.
func TestGroupRankingsCurrentWritesMySQL(t *testing.T) {
	runRankingWrites(t, rankingWriteLoad{warm: 1, samples: 4})
}

type rankingWriter struct {
	name      string
	scenarios []string
	run       func(*testing.T, rankingWriteMode, rankingWriteLoad) map[string][]time.Duration
}

func runRankingWrites(t *testing.T, load rankingWriteLoad) {
	for _, writer := range []rankingWriter{
		{"legacy", []string{"simple", "start", "finish", "cost", "cache", "concurrent"}, legacyRankingRound},
		{"current", []string{"start", "route", "finish", "concurrent-start", "concurrent-route", "concurrent-finish", "recover", "backfill"}, currentRankingRound},
	} {
		t.Run(writer.name, func(t *testing.T) { writer.compare(t, load) })
	}
}

func (writer rankingWriter) compare(t *testing.T, load rankingWriteLoad) {
	modes := []rankingWriteMode{rankingPlain, rankingSummaryOnly, rankingIndexed}
	results := map[rankingWriteMode]map[string][]time.Duration{}
	for _, mode := range modes {
		results[mode] = make(map[string][]time.Duration)
	}
	rounds := 1
	if load.gate {
		rounds = rankingWriteRounds
	}
	for round := range rounds {
		// A fresh schema per arm. Reverse every pair's order each round.
		for _, mode := range modes {
			t.Run(fmt.Sprintf("round=%d/%s", round+1, mode), func(t *testing.T) {
				times := writer.run(t, mode, load)
				for _, name := range writer.scenarios {
					d := times[name]
					if len(d) != load.samples {
						t.Fatalf("%s samples=%d want=%d", name, len(d), load.samples)
					}
					if load.gate {
						p95 := rankingWriteP95(d)
						results[mode][name] = append(results[mode][name], p95)
						t.Logf("%s n=%d p95=%v", name, load.samples, p95)
					}
				}
			})
		}
		slices.Reverse(modes)
	}
	if !load.gate || t.Failed() {
		return
	}
	for _, pair := range [][2]rankingWriteMode{
		{rankingPlain, rankingSummaryOnly}, {rankingSummaryOnly, rankingIndexed}, {rankingPlain, rankingIndexed},
	} {
		for _, name := range writer.scenarios {
			before, after := results[pair[0]][name], results[pair[1]][name]
			if !rankingWriteWithinGate(before, after) {
				t.Errorf("%s -> %s %s: incomplete or exceeds 10%%", pair[0], pair[1], name)
			}
			if len(before) == rankingWriteRounds && len(after) == rankingWriteRounds {
				t.Logf("gate %s -> %s %s %v -> %v (%+.2f%%)", pair[0], pair[1], name, before[2], after[2], 100*(float64(after[2])/float64(before[2])-1))
			}
		}
	}
}

// Standalone snapshots and direct updates: keep the original writer and
// prepared statement round trips, with no queue or worker on this node.
func legacyRankingRound(t *testing.T, mode rankingWriteMode, load rankingWriteLoad) map[string][]time.Duration {
	warm, samples := load.warm, load.samples
	s, db := openRelayTestStore(t)
	mode.install(t, db)
	times := map[string][]time.Duration{}
	measure := func(name string, i int, fn func() error) {
		start := time.Now()
		if err := fn(); err != nil {
			t.Fatal(name, err)
		}
		if i >= warm {
			times[name] = append(times[name], time.Since(start))
		}
	}
	for i := 0; i < warm+samples; i++ {
		id := fmt.Sprintf("w-%06d", i)
		now := time.Now().UTC()
		r := responses.RequestRecord{ID: "simple-" + id, Model: "gpt-5", Protocol: "responses", StartedAt: now, FinishedAt: now, Status: "success"}
		measure("simple", i, func() error { return s.recordCodexRequest(r) })
		quote, valid := "0.35", "valid"
		r.ID = id
		r.GroupID = 1
		r.StationID = 1
		r.Status = "running"
		r.FinishedAt = time.Time{}
		r.CostSnapshot = responses.CostSnapshot{Provider: "newapi", StationID: 1, ConnectionID: 1, GroupMultiplier: &quote, Currency: "USD", InputPricePerMillion: "8", OutputPricePerMillion: "40", CachedPrice: "0.4"}
		measure("start", i, func() error { return s.recordCodexRequest(r) })
		in, out, cached := int64(100000), int64(10000), int64(50000)
		r.FirstByteAt = now.Add(time.Millisecond)
		r.FinishedAt = now.Add(time.Second)
		r.Status = "success"
		r.InputUsageStatus = &valid
		r.CachedUsageStatus = &valid
		r.InputTokens = &in
		r.OutputTokens = &out
		r.CachedTokens = &cached
		r.UpstreamRequest = responses.UpstreamRequest{ID: id, Source: "newapi", IDStatus: "protocol", Forwarding: "forwarded", HTTPStatus: 200}
		measure("finish", i, func() error { return s.recordCodexRequest(r) })
		for _, item := range []struct{ name, q string }{
			{"cost", "UPDATE codex_relay_request_costs SET standard_amount='1.21' WHERE request_id=?"},
			{"cache", `UPDATE codex_cache_estimates SET basis='{"version":2,"cached_price":"0.45"}' WHERE request_id=?`},
		} {
			measure(item.name, i, func() error {
				result, err := db.Exec(item.q, id)
				if err != nil {
					return err
				}
				if n, err := result.RowsAffected(); err != nil || n != 1 {
					return fmt.Errorf("affected %d: %v", n, err)
				}
				return nil
			})
		}
	}
	var wg sync.WaitGroup
	var writes [4][]time.Duration
	for j := range writes {
		wg.Go(func() {
			for i := 0; i < warm+samples/4; i++ {
				start := time.Now()
				result, err := db.Exec("UPDATE codex_relay_request_costs SET standard_amount=IF(standard_amount='0.3','0.4','0.3') WHERE request_id=?", fmt.Sprintf("w-%06d", (4*i+j)%(samples+warm)))
				if err != nil {
					t.Error(err)
					return
				}
				elapsed := time.Since(start)
				if n, err := result.RowsAffected(); err != nil || n != 1 {
					t.Errorf("concurrent update affected %d: %v", n, err)
					return
				}
				if i >= warm {
					writes[j] = append(writes[j], elapsed)
				}
			}
		})
	}
	wg.Wait()
	for _, d := range writes {
		times["concurrent"] = append(times["concurrent"], d...)
	}
	if mode == rankingIndexed {
		if err := rankingMarkerIndex(t, db, "rollback"); err != nil {
			t.Fatal(err)
		}
		checkMarkerIndexes(t, db, 0)
	}
	if mode != rankingPlain {
		rankingMigration(t, db, "rollback")
	}
	return times
}

func TestGroupRankingsWriteP95(t *testing.T) {
	for n, rank := range map[int]int{21: 20, 100: 95, 1000: 950} {
		samples := make([]time.Duration, n)
		for i := range samples {
			samples[i] = time.Duration(n-i) * time.Millisecond
		}
		if got, want := rankingWriteP95(samples), time.Duration(rank)*time.Millisecond; got != want {
			t.Errorf("%d samples: P95=%s want %s", n, got, want)
		}
	}
}

func rankingWriteP95(samples []time.Duration) time.Duration {
	slices.Sort(samples)
	return samples[(len(samples)*95+99)/100-1]
}

func TestGroupRankingsWriteGateBoundary(t *testing.T) {
	// One slow round must not dominate the median. No rounding at the limit.
	before := []time.Duration{105, 100, 102, 100, 98}
	after := []time.Duration{1000, 110, 108, 109, 111}
	if !rankingWriteWithinGate(before, after) {
		t.Fatal("exactly +10% must pass")
	}
	if rankingWriteWithinGate(before, []time.Duration{111, 111, 111, 109, 108}) {
		t.Fatal("+11% must fail")
	}
	if rankingWriteWithinGate(before, after[:4]) {
		t.Fatal("incomplete comparison must not pass")
	}
}

func rankingWriteWithinGate(before, after []time.Duration) bool {
	if len(before) != rankingWriteRounds || len(after) != rankingWriteRounds {
		return false
	}
	slices.Sort(before)
	slices.Sort(after)
	return before[2] > 0 && after[2] > 0 && after[2]*10 <= before[2]*11
}

func TestGroupRankingsWriteOverlap(t *testing.T) {
	// A discovery read or an entirely deferred worker isn't a concurrent write load.
	if rankingWorkerCovered(true, true, 0, 8) || rankingWorkerCovered(true, true, 0, 0) {
		t.Fatal("formal sample without worker updates during writes")
	}
	if !rankingWorkerCovered(true, true, 10, 0) || !rankingWorkerCovered(true, false, 0, 8) {
		t.Fatal("missing worker coverage for an already drained gate or a short smoke run")
	}
	if rankingWorkerCovered(false, true, 0, 5) {
		t.Fatal("plain baseline unexpectedly consumed ranking events")
	}
}
