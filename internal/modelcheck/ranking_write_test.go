package modelcheck

import (
	"fmt"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"modelcheck/internal/responses"
)

// Keep the writer unchanged between samples, including prepared statement
// round trips, so this gate also applies to nodes running the older binary.
func TestGroupRankingsWriteGateMySQL(t *testing.T) {
	if os.Getenv("MODELCHECK_RANKING_WRITES") != "1" || os.Getenv("MODELCHECK_TEST_PARALLEL_DB") != "1" {
		t.Skip("requires disposable MySQL and MODELCHECK_RANKING_WRITES=1")
	}
	s, db := openRelayTestStore(t)
	const samples = 1000
	const warm = 50
	var results [2]map[string][]time.Duration
	for i := range results {
		results[i] = make(map[string][]time.Duration)
	}
	for round := range 5 {
		for _, mode := range []int{round % 2, 1 - round%2} {
			if mode == 1 {
				rankingMigration(t, db, "install")
			}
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
				id := fmt.Sprintf("w-%d-%d-%06d", round, mode, i)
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
					{"lease", "UPDATE codex_relay_billing SET lease_version=lease_version+1 WHERE request_id=?"},
					{"billing", "UPDATE codex_relay_billing SET status='matched',amount='0.2',currency='USD' WHERE request_id=?"},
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
						if _, err := db.Exec("UPDATE codex_relay_billing SET amount=IF(amount='0.3','0.4','0.3') WHERE request_id=?", fmt.Sprintf("w-%d-%d-%06d", round, mode, (4*i+j)%(samples+warm))); err != nil {
							t.Error(err)
							return
						}
						if i >= warm {
							writes[j] = append(writes[j], time.Since(start))
						}
					}
				})
			}
			wg.Wait()
			for _, d := range writes {
				times["concurrent"] = append(times["concurrent"], d...)
			}
			for name, d := range times {
				if len(d) != samples {
					t.Fatal(name, len(d))
				}
				slices.Sort(d)
				results[mode][name] = append(results[mode][name], d[949])
				t.Logf("round=%d migrated=%d %s p95=%v", round+1, mode, name, d[949])
			}
			if mode == 1 {
				rankingMigration(t, db, "rollback")
			}
		}
	}
	for name, d := range results[0] {
		after := results[1][name]
		slices.Sort(d)
		slices.Sort(after)
		t.Logf("gate %s %v -> %v (%+.2f%%)", name, d[2], after[2], 100*(float64(after[2])/float64(d[2])-1))
		if after[2]*10 > d[2]*11 {
			t.Errorf("%s exceeds 10%%", name)
		}
	}
}
