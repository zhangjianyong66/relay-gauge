package relaygauge

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/dbtraffic"
	"relaygauge/internal/proxysub"
)

// Only the probe scheduler uses the metered connection. Fixture edits and
// egressView observations use a separate connection to the same private schema.
func probeCostStores(t *testing.T) (*store, *store, *dbtraffic.Meter) {
	t.Helper()
	db := newTestDatabase(t)
	key := bytes.Repeat([]byte{73}, 32)
	target := enrollTestDatabase(t, db, key)
	open := func(pool *sql.DB) *store {
		s, err := connectStore(t.Context(), pool, key)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.conn.Close() })
		if err := s.verifyDatabase(t.Context(), target); err != nil {
			t.Fatal(err)
		}
		s.nodeID = "probe-cost"
		return s
	}
	fixture := open(db)
	if err := fixture.initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	cfg := preflightTestTarget(t, db)
	cfg.meter = new(dbtraffic.Meter)
	pool, err := cfg.openPool(false, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })
	return fixture, open(pool), cfg.meter
}

func TestSiteProbeCostMySQL(t *testing.T) {
	for _, tc := range []struct{ sites, groups, wakes int }{{1, 1, 1}, {3, 1, 1}, {1, 6, 1}, {1, 1, 12}} {
		t.Run(fmt.Sprintf("sites%d_groups%d_wakes%d", tc.sites, tc.groups, tc.wakes), func(t *testing.T) {
			fixture, s, meter := probeCostStores(t)
			var input StationInput
			for i := range tc.sites {
				input = StationInput{Name: fmt.Sprintf("site%d", i), BaseURL: "https://initial.example.test/v1"}
				for g := range tc.groups {
					input.Groups = append(input.Groups, GroupInput{Name: fmt.Sprintf("group%d", g), Model: "gpt-5", APIKey: "fixture", Multiplier: 1})
				}
				v, err := fixture.saveStation(input)
				if err != nil {
					t.Fatal(err)
				}
				site := v.(stationView)
				input.ID = &site.ID
				for j := range site.Groups {
					input.Groups[j].ID = site.Groups[j].ID
				}
				if err := fixture.configureEgress(egressInput{StationID: site.ID, Mode: "auto"}); err != nil {
					t.Fatal(err)
				}
			}

			s.probes.init()
			var calls, changed atomic.Int64
			s.probes.transport = func(*proxysub.Node) http.RoundTripper {
				return relayTestTransport(func(r *http.Request) (*http.Response, error) {
					calls.Add(1)
					if r.URL.Host == "changed.example.test" {
						changed.Add(1)
					}
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-5"}]}`))}, nil
				})
			}
			s.ctx = t.Context()
			s.autoWake = make(chan struct{}, tc.sites)
			s.group.Add(1)
			go s.scheduleProbes()
			t.Cleanup(s.group.Wait)

			// Each worker notifies auto after publication and requeue. Two sends
			// through the one-slot wake channel fence the pending queue refresh.
			settle := func(rounds int) {
				t.Helper()
				timeout := time.After(3 * time.Second)
				for range rounds {
					select {
					case <-s.autoWake:
					case <-timeout:
						t.Fatal("probe did not finish")
					}
				}
				for range 2 {
					select {
					case s.probes.wake <- struct{}{}:
					case <-timeout:
						t.Fatal("scheduler did not settle")
					}
				}
			}

			// Bound both active phases by group count, never by sites or wakes.
			var maxSQL, maxChange, maxDue int64 = 28, 23000, 24000
			if tc.groups == 6 {
				maxSQL, maxChange, maxDue = 48, 41000, 52000
			}
			round := int64(3 * (1 + tc.groups))
			settle(tc.sites)
			if calls.Swap(0) != round*int64(tc.sites) {
				t.Fatal("incomplete initial probes")
			}
			meter.Drain()

			var due time.Time
			check := func(phase string, seq, maxBytes int64) {
				t.Helper()
				for range tc.wakes {
					time.Sleep(120 * time.Millisecond / time.Duration(tc.wakes))
					s.probes.wakeUp()
				}
				if seq > 1 {
					settle(1)
				} else {
					settle(0)
				}
				got := meter.Drain().Total
				n, fresh := calls.Swap(0), changed.Swap(0)
				t.Logf("%s SQL=%d sent=%d received=%d bytes=%d requests=%d changed=%d", phase, got.SQL, got.Sent, got.Received, got.Sent+got.Received, n, fresh)
				if seq > 1 {
					if got.SQL > maxSQL || got.Sent+got.Received > maxBytes {
						t.Fatalf("probe exceeded %d SQL or %d bytes", maxSQL, maxBytes)
					}
					if n != round || fresh != round || got.SQL == 0 || got.Sent == 0 || got.Received == 0 || got.Failed != 0 {
						t.Fatal("expected one metered probe of the changed site")
					}
				} else if got.SQL != 0 || got.Sent != 0 || got.Received != 0 || n != 0 {
					t.Fatal("not due: unexpected work")
				}
				view, err := fixture.egressView()
				if err != nil || len(view.Sites) != tc.sites {
					t.Fatalf("egress sites=%d: %v", len(view.Sites), err)
				}
				for _, e := range view.Sites {
					want := int64(1)
					if e.StationID == *input.ID {
						want = seq
					}
					checkProbeCostResult(t, e, want, tc.groups, due)
				}
			}

			check("not_due", 1, 0)
			input.BaseURL = "https://changed.example.test/v1"
			if _, err := fixture.saveStation(input); err != nil {
				t.Fatal(err)
			}
			s.probes.invalidate(false)
			check("change", 2, maxChange)

			// Re-arm the real scheduler with a short deadline. Count the
			// metadata refresh separately from the round triggered by time.
			due = time.Now().Add(300 * time.Millisecond)
			if err := fixture.transaction(func(ctx context.Context, tx *sql.Tx) error {
				e, err := fixture.readEgress(ctx, tx, *input.ID, true)
				if err != nil {
					return err
				}
				e.Next = due.UnixMilli()
				return fixture.writeEgress(ctx, tx, e)
			}); err != nil {
				t.Fatal(err)
			}
			s.probes.invalidate(false)
			settle(0)
			refresh := meter.Drain().Total
			t.Logf("refresh SQL=%d sent=%d received=%d bytes=%d", refresh.SQL, refresh.Sent, refresh.Received, refresh.Sent+refresh.Received)
			if refresh.SQL != 1 || refresh.Failed != 0 || refresh.Sent == 0 || refresh.Received == 0 || refresh.Sent+refresh.Received > 1000 || calls.Load() != 0 {
				t.Fatal("expected one lightweight queue refresh")
			}
			check("due", 3, maxDue)
		})
	}
}

func checkProbeCostResult(t *testing.T, e siteEgress, want int64, groups int, due time.Time) {
	t.Helper()
	r := e.Routes["direct"]
	if e.seq != want || e.Version != min(want, 2) || e.Probe.Status != "waiting" || e.Probe.CompletedAt < e.Probe.StartedAt {
		t.Fatalf("site %d: seq=%d want=%d version=%d status=%s", e.StationID, e.seq, want, e.Version, e.Probe.Status)
	}
	if !e.Chosen || e.Blocked || e.Current != "direct" || !e.Comparison.Comparable || e.Comparison.TestedAt != e.Probe.CompletedAt ||
		r == nil || r.Tested < e.Probe.StartedAt || r.Score <= 0 || len(r.Groups) != groups {
		t.Fatalf("site %d: missing current direct route scores", e.StationID)
	}
	for _, g := range r.Groups {
		if g.Successes != 3 || g.Score <= 0 {
			t.Fatal("missing group samples")
		}
	}
	if want == 3 && (e.Probe.StartedAt < due.UnixMilli() || e.Probe.StartedAt > due.Add(time.Second).UnixMilli()) {
		t.Fatal("probe did not start within one second of its deadline")
	}
	if want > 1 && e.Next-e.Probe.StartedAt != (5*time.Minute).Milliseconds() {
		t.Fatal("lost five-minute cadence")
	}
}
