package relaygauge

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/dbtraffic"
	"relaygauge/internal/proxysub"
	"relaygauge/internal/responses"
)

func meteredScheduler(t *testing.T) (*store, *dbtraffic.Meter) {
	t.Helper()
	db := newTestDatabase(t)
	key := bytes.Repeat([]byte{8}, 32)
	config := preflightTestTarget(t, db)
	config.Target = enrollTestDatabase(t, db, key)
	meter := new(dbtraffic.Meter)
	config.meter = meter
	pool, err := config.openPool(false, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })
	s, err := startTestStoreOnNode(t, pool, config.Target, key, "background")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	return s, meter
}

func TestBackgroundIdleMySQL(t *testing.T) {
	s, meter := meteredScheduler(t)
	newHandler(s, false)
	time.Sleep(500 * time.Millisecond)
	meter.Drain()
	time.Sleep(2400 * time.Millisecond)
	if got := meter.Drain().Total; got.SQL > 1 {
		t.Fatalf("empty queues did work before peer discovery: %d SQL, %d bytes", got.SQL, got.Sent+got.Received)
	}
}

func TestBackgroundProbeCacheMySQL(t *testing.T) {
	for _, tc := range []struct{ sites, groups, wakes int }{{1, 1, 1}, {3, 1, 1}, {1, 6, 1}, {1, 1, 12}} {
		t.Run(fmt.Sprintf("sites%d_groups%d_wakes%d", tc.sites, tc.groups, tc.wakes), func(t *testing.T) {
			s, meter := meteredScheduler(t)
			var requests atomic.Int64
			s.probes.transport = func(*proxysub.Node) http.RoundTripper {
				return relayTestTransport(func(r *http.Request) (*http.Response, error) {
					requests.Add(1)
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-5"}]}`))}, nil
				})
			}
			cost := func(label string) {
				got := meter.Drain().Total
				t.Logf("%s (including fixture writes and observations): SQL=%d bytes=%d requests=%d", label, got.SQL, got.Sent+got.Received, requests.Load())
			}
			meter.Drain()
			var input StationInput
			var id int64
			for i := range tc.sites {
				input = StationInput{Name: fmt.Sprintf("probe%d", i), BaseURL: "https://probe.example.test/v1"}
				for g := range tc.groups {
					input.Groups = append(input.Groups, GroupInput{Name: fmt.Sprintf("group%d", g), Model: "gpt-5", APIKey: "fixture", Multiplier: 1})
				}
				v, err := s.saveStation(input)
				if err != nil {
					t.Fatal(err)
				}
				site := v.(stationView)
				id = site.ID
				for j := range site.Groups {
					input.Groups[j].ID = site.Groups[j].ID
				}
				if err := s.configureEgress(egressInput{StationID: id, Mode: "auto"}); err != nil {
					t.Fatal(err)
				}
			}
			wait := func(count int64) {
				t.Helper()
				for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(15 * time.Millisecond) {
					if requests.Load() < count {
						continue
					}
					v, err := s.egressView()
					if err != nil {
						t.Fatal(err)
					}
					completed := 0
					for _, e := range v.Sites {
						if e.Probe.Status == "waiting" {
							completed++
						}
					}
					if completed == tc.sites {
						return
					}
				}
				t.Fatalf("expected %d simulated requests, got %d", count, requests.Load())
			}
			round := int64(3 * (1 + tc.groups))
			first := round * int64(tc.sites)
			wait(first)
			time.Sleep(150 * time.Millisecond)
			cost("enable")
			for range tc.wakes {
				s.probes.wakeUp()
				time.Sleep(15 * time.Millisecond)
			}
			if got := meter.Drain().Total; got.SQL != 0 || requests.Load() != first {
				t.Fatalf("not due: %d SQL, %d bytes, %d requests", got.SQL, got.Sent+got.Received, requests.Load())
			}
			input.ID = &id
			input.Groups[0].APIKey = "changed-fixture"
			if _, err := s.saveStation(input); err != nil {
				t.Fatal(err)
			}
			wait(first + round)
			if requests.Load() != first+round {
				t.Fatal("config update probed unrelated sites")
			}
			cost("change")
			// Move just the next five-minute boundary into this short window.
			var version int64
			due := time.Now().Add(400 * time.Millisecond)
			if err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
				e, err := s.readEgress(ctx, tx, id, true)
				if err != nil {
					return err
				}
				if d := time.Until(time.UnixMilli(e.Next)); d < 295*time.Second || d > 300*time.Second {
					return fmt.Errorf("period after change: %v", d)
				}
				version = e.Version
				e.Next = due.UnixMilli()
				return s.writeEgress(ctx, tx, e)
			}); err != nil {
				t.Fatal(err)
			}
			s.probes.invalidate(false)
			wait(first + 2*round)
			if late := time.Since(due); late < -time.Millisecond || late > time.Second || requests.Load() != first+2*round {
				t.Fatalf("periodic refresh: offset=%v requests=%d", late, requests.Load())
			}
			cost("due")
			s.observeTrip(trafficKey{station: id, version: version}, egressSnapshot{}, &routeTrip{status: 500}, false, 0)
			wait(first + 3*round)
			if requests.Load() != first+3*round {
				t.Fatal("early test should only affect failed station")
			}
			cost("early")
		})
	}
}

func TestBackgroundRankingMySQL(t *testing.T) {
	s, db := openRelayTestStore(t)
	rankingMigration(t, db, "install")
	drainRanking(t, db)
	s.rankingDB, s.rankingSummary = db, true
	r := responses.RequestRecord{ID: "rank-stages", Model: "gpt-5", Protocol: "responses", Status: "running", StartedAt: time.Now().UTC()}
	for _, stage := range []string{"accept", "route", "terminal"} {
		want := 0
		switch stage {
		case "route":
			r.GroupID, r.GroupName = 1, "fixture"
		case "terminal":
			r.Status, r.FinishedAt = "disconnected", time.Now().UTC()
			want = 1
		}
		if err := s.recordCodexRequest(r); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := db.QueryRow("SELECT COUNT(*) FROM group_ranking_dirty").Scan(&n); err != nil || n != want {
			t.Fatalf("%s: %d ranking events, want %d: %v", stage, n, want, err)
		}
	}
	s.group.Go(func() { s.runRanking(1500 * time.Millisecond) })
	time.Sleep(400 * time.Millisecond)
	start := time.Now().UTC()
	if err := s.recordCodexRequest(responses.RequestRecord{ID: "rank-wake", GroupID: 1, GroupName: "fixture", Model: "gpt-5", Protocol: "responses", Status: "success", StartedAt: start, FinishedAt: start.Add(time.Millisecond)}); err != nil {
		t.Fatal(err)
	}
	// Foreground rankings also overlay pending rows, so check the durable
	// publication boundary rather than accepting a correct fallback read.
	wait := func(id string, timeout time.Duration) {
		t.Helper()
		for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
			var published bool
			if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM group_ranking_facts WHERE request_id=?) AND NOT EXISTS(SELECT 1 FROM (`+rankingPendingSQL+`) p)`, id).Scan(&published); err != nil {
				t.Fatal(err)
			}
			if published {
				return
			}
		}
		t.Fatalf("ranking not published: %s", id)
	}
	wait("rank-wake", time.Second)
	// An older peer can commit a marker without any queue event or wake
	// after startup. Frequent local activity must not postpone discovery.
	if _, err := db.Exec(`INSERT INTO codex_relay_requests(id,model,group_id,group_name,started_at,status) VALUES ('rank-peer','gpt-5',1,'fixture',UTC_TIMESTAMP(6),'error')`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				signalBackground(s.rankingWake)
			}
		}
	}()
	wait("rank-peer", 2500*time.Millisecond)
}

func TestBackgroundRecoveryMySQL(t *testing.T) {
	s, meter := meteredScheduler(t)
	time.Sleep(300 * time.Millisecond)
	if err := s.db.PingContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	meter.Drain()
	_, n, err := s.recoverCodexBatch(t.Context(), nil)
	if err != nil || n != 0 {
		t.Fatalf("idle recovery %d: %v", n, err)
	}
	if got := meter.Drain().Total; got.SQL > 2 {
		t.Fatalf("idle recovery exceeded identity + candidate read: %d SQL", got.SQL)
	}
}

func TestBackgroundPriceDeadlineMySQL(t *testing.T) {
	s, db := openRelayTestStore(t)
	attempts := make(chan time.Time, 2)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case attempts <- time.Now():
		default:
		}
		w.WriteHeader(http.StatusProxyAuthRequired)
	}))
	defer proxy.Close()
	view, err := s.createProxyEndpoint(proxyEndpointInput{Name: "fixture", URL: proxy.URL})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.configurePrices(&view.Nodes[0].ID, false); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err = db.Exec(`UPDATE official_price_sync_runs SET next_at=UTC_TIMESTAMP(6)+INTERVAL 600000 MICROSECOND,attempt=0,lease_until=NULL WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	s.group.Add(1)
	go s.schedulePrices()
	select {
	case when := <-attempts:
		if when.Sub(start) < 590*time.Millisecond {
			t.Fatal("price claimed early")
		}
	case <-time.After(1600 * time.Millisecond):
		t.Fatal("missed scheduled check")
	}
	select {
	case <-attempts:
		t.Fatal("skipped price-specific retry delay")
	case <-time.After(350 * time.Millisecond):
	}
}

func TestBackgroundSubscriptionMySQL(t *testing.T) {
	s, db := openRelayTestStore(t)
	attempts := make(chan time.Time, 3)
	s.proxySubscriptionFetcher = func(context.Context, string) ([]byte, error) {
		select {
		case attempts <- time.Now():
		default:
		}
		return nil, io.ErrUnexpectedEOF
	}
	v, err := s.createProxySubscription(t.Context(), proxySubscriptionInput{Name: "fixture", URL: "https://proxy.example.test/sub"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-attempts:
	default:
		t.Fatal("missing initial fetch")
	}
	id := v.Subscriptions[0].ID
	start := time.Now()
	if _, err = db.Exec(`UPDATE proxy_subscriptions SET last_refresh_at=UTC_TIMESTAMP(3)-INTERVAL 6 HOUR+INTERVAL 500000 MICROSECOND WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if _, err = s.updateProxySubscription(t.Context(), id, proxySubscriptionInput{Name: "fixture", AutoRefreshHours: 6}); err != nil {
		t.Fatal(err)
	}
	select {
	case at := <-attempts:
		if at.Sub(start) < 490*time.Millisecond {
			t.Fatal("subscription refreshed early")
		}
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("missed new refresh deadline")
	}
	select {
	case <-attempts:
		t.Fatal("persisted failure should advance deadline")
	case <-time.After(250 * time.Millisecond):
	}
}

func TestBackgroundUnroutedRecoveryMySQL(t *testing.T) {
	s, meter := meteredScheduler(t)
	if _, err := s.db.Exec(`INSERT INTO pelican_recovery_plans(station_id,group_id,model,phase,due_at)
 VALUES(1,1,'gpt-5','waiting',UTC_TIMESTAMP(3))`); err != nil {
		t.Fatal(err)
	}
	autoSettingsAPI(t, s, `,"auto_pelican_enabled":true`)
	time.Sleep(500 * time.Millisecond)
	meter.Drain()
	time.Sleep(1500 * time.Millisecond)
	if got := meter.Drain().Total; got.SQL > 1 {
		t.Fatalf("unrouted plan repeatedly scanned: %d SQL", got.SQL)
	}
}
