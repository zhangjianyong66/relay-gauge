package relaygauge

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"relaygauge/internal/testupstream"
)

const parityModel = "gpt-5.5"

type parityRelay struct {
	group, other        int64
	proxy, key          string
	handler             *benchmarkHandler
	ordinary, automatic atomic.Int32
}

func newParityRelay(t *testing.T, owner *store, db *sql.DB) *parityRelay {
	t.Helper()
	relay := &parityRelay{group: saveCodexFixtureGroup(t, owner, "parity", parityModel)}
	connections, err := owner.listRelayConnections()
	if err != nil || len(connections) != 1 {
		t.Fatal("expected one relay connection")
	}
	relay.other = saveCodexFixtureGroup(t, owner, "other", parityModel)
	saveCodexRoutePassingWork(t, owner, db, relay.group, parityModel)
	if err := owner.saveCodexModelRoute(parityModel, relay.group); err != nil {
		t.Fatal(err)
	}
	relay.key, _, err = owner.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var body struct {
			Input any
			Model string
		}
		if request.Host != "parity.fixture.example" || request.URL.Path != "/v1/responses" || request.Method != "POST" ||
			json.NewDecoder(request.Body).Decode(&body) != nil || body.Model != parityModel {
			t.Error("unexpected ordinary relay target")
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		if body.Input == "parity" {
			relay.ordinary.Add(1)
		} else {
			relay.automatic.Add(1)
		}
		writer.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(writer, `data: {"type":"response.output_text.delta","delta":"<html><svg>pelican</svg></html>"}`)
		fmt.Fprintln(writer)
		fmt.Fprintln(writer, `data: {"type":"response.completed","response":{"status":"completed","model":"gpt-5.5","usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":40},"output_tokens":50,"total_tokens":150}}}`)
		fmt.Fprintln(writer)
	}))
	t.Cleanup(proxy.Close)
	nodes, err := owner.createProxyEndpoint(proxyEndpointInput{Name: "controlled", URL: proxy.URL})
	if err != nil {
		t.Fatal(err)
	}
	relay.proxy = nodes.Nodes[0].ID
	if err := owner.configureEgress(egressInput{StationID: connections[0].StationID, Mode: "fixed", ProxyID: relay.proxy}); err != nil {
		t.Fatal(err)
	}
	cacheKey := "node:" + relay.proxy + ":relay"
	if _, err := stationProxyTransports.getOrCreate(cacheKey, func() (http.RoundTripper, error) {
		return testupstream.NewLoopbackTransport(proxy.URL)
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stationProxyTransports.mu.Lock()
		defer stationProxyTransports.mu.Unlock()
		if element := stationProxyTransports.entries[cacheKey]; element != nil {
			stationProxyTransports.lru.Remove(element)
			delete(stationProxyTransports.entries, cacheKey)
		}
	})
	relay.handler = newHandler(owner, false)
	owner.setCodexBillingRunner(nil)
	return relay
}

func (relay *parityRelay) send(t *testing.T) {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5.5","input":"parity","stream":true}`))
	request.Header.Set("Authorization", "Bearer "+relay.key)
	request.Header.Set("Originator", "codex_cli_rs")
	request.Header.Set("User-Agent", "codex_cli_rs/0.100.0")
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	relay.handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "response.completed") {
		t.Fatalf("ordinary response did not complete: %d", response.Code)
	}
}

func (relay *parityRelay) check(t *testing.T, owner *store, db *sql.DB, sampleGroup int64) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), `UPDATE auto_pelican_settings SET enabled=1,next_check_ms=?`, time.Now().Add(20*time.Second).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := owner.processAutoPelican(time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(6 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		data, err := owner.state()
		if err != nil {
			t.Fatal(err)
		}
		state := data.(benchmarkState)
		if len(state.Runs) == 3 && state.Runs[0].Status == "success" {
			auto := state.Runs[0]
			if auto.GroupID == nil || *auto.GroupID != relay.group || auto.Automatic == nil || !*auto.Automatic || auto.Model != parityModel || relay.automatic.Load() != 1 || relay.ordinary.Load() != 2 {
				t.Fatal("unexpected auto generation or additional ordinary traffic")
			}
			want := map[int64]string{relay.group: "pass", sampleGroup: "fail"}
			for _, conclusion := range state.DetectionConclusions {
				if valueOrEmpty(conclusion.Judgment) != want[conclusion.GroupID] {
					t.Fatal("manual judgment changed")
				}
				delete(want, conclusion.GroupID)
			}
			if len(want) != 0 {
				t.Fatal("manual judgment missing")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("automatic generation missing: runs=%d calls=%d", len(state.Runs), relay.automatic.Load())
		}
	}
	requests, err := owner.listCodexRequests()
	if err != nil || len(requests) != 2 {
		t.Fatalf("ordinary requests %d: %v", len(requests), err)
	}
	for _, record := range requests {
		if record.GroupID != relay.group || record.Status != "success" || record.RoutePosition == nil || *record.RoutePosition != 1 || record.EgressMode != "proxy" || valueOrEmpty(record.ProxyNodeID) != relay.proxy || record.Estimate == nil || valueOrEmpty(record.Estimate.Amount) != "0.00033" {
			t.Fatal("ordinary route, proxy or estimate changed")
		}
	}
	stats, err := owner.listCodexChannelStats(t.Context(), codexChannelFilter{})
	if err != nil || len(stats.Channels) != 1 {
		t.Fatalf("unexpected channels %d: %v", len(stats.Channels), err)
	}
	channel := stats.Channels[0]
	if channel.GroupID != relay.group || channel.Requests != 2 || channel.Success != 2 || channel.CacheSamples != 2 || channel.CacheRate == nil || *channel.CacheRate != 0.4 {
		t.Fatal("ordinary statistics changed")
	}
	ranks, err := owner.listGroupRankings(t.Context(), time.Time{}, parityModel, false)
	if err != nil || len(ranks.Groups) != 2 || ranks.Groups[0].GroupID != relay.other || ranks.Groups[0].Total != 0 || ranks.Groups[0].SortSource != "declared" ||
		ranks.Groups[1].GroupID != relay.group || ranks.Groups[1].Total != 2 || ranks.Groups[1].SortSource != "estimated" || ranks.Groups[1].sortRate() != 33.0/31 {
		t.Fatalf("unexpected rankings %d: %v", len(ranks.Groups), err)
	}
}

func queueParitySamples(upstream *fingerprintUpstream) {
	for index, count := range []int{296, 311, 327} {
		upstream.steps <- fingerprintReply{question: index + 1, count: count, model: "gpt-5-mini"}
	}
}

func (relay *parityRelay) duringScore(t *testing.T, peer *store, work, id int64, dir, mode string) {
	t.Helper()
	var pid int
	for deadline := time.Now().Add(8 * time.Second); pid <= 1; time.Sleep(10 * time.Millisecond) {
		data, _ := os.ReadFile(dir + ".pid")
		pid, _ = strconv.Atoi(string(data))
		if time.Now().After(deadline) {
			t.Fatal("scorer not started")
		}
	}
	relay.send(t)
	if syscall.Kill(pid, 0) != nil {
		t.Fatal("scorer ended before ordinary traffic")
	}
	want := "error"
	if mode == "cancel" {
		want = "cancelled"
		if err := peer.cancelFingerprintRun(work, id); err != nil {
			t.Fatal(err)
		}
	} else if err := os.WriteFile(dir+".release", nil, 0600); err != nil {
		t.Fatal(err)
	}
	run, result := fingerprintHistoryAt(t, peer, work, want)
	data, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	checkFingerprintPrivacy(t, data)
	if valueOrEmpty(result.EstimateUSD) != "0.00198" || len(result.Ranking) != 0 || syscall.Kill(pid, 0) != syscall.ESRCH {
		t.Fatal("unexpected score, cost or child lifecycle")
	}
	if mode == "memory" {
		data, _ := os.ReadFile(dir + ".peak")
		peak, _ := strconv.Atoi(string(data))
		if peak <= 0 {
			t.Fatal("memory limit evidence missing")
		}
		t.Logf("child RLIMIT_AS=64 MiB, peak RSS=%d KiB", peak)
	}
}

func TestGenerationFingerprintRelayParityMySQL(t *testing.T) {
	for _, mode := range []string{"disabled", "healthy", "hang", "cancel", "crash", "nonzero", "overflow", "broken", "memory", "wrong-package", "missing", "duplicate"} {
		t.Run(mode, func(t *testing.T) {
			owner, peer, db := testNodePair(t)
			const prices = `{"version":"synthetic","active":{"input":"1","cached":"0.5","output":"5"}}`
			if _, err := db.ExecContext(t.Context(), `REPLACE INTO official_model_prices(model,data) VALUES ('gpt-5-mini',?),(?,?)`, prices, parityModel, prices); err != nil {
				t.Fatal(err)
			}
			relay := newParityRelay(t, owner, db)
			upstream := &fingerprintUpstream{steps: make(chan fingerprintReply, 3)}
			samples := httptest.NewServer(upstream.serve(t))
			defer samples.Close()
			saved, err := owner.saveStation(StationInput{Name: "sampling", BaseURL: samples.URL, Groups: []GroupInput{{Name: "sample", Model: "gpt-5-mini", APIKey: "fixture-key", Multiplier: 2}}})
			if err != nil {
				t.Fatal(err)
			}
			station := saved.(stationView)
			group := station.Groups[0].ID
			work := insertReviewableWork(t, db, station.ID, group, "direct")
			if err := owner.saveDetectionJudgment(work, "fail"); err != nil {
				t.Fatal(err)
			}
			pkg := releaseFixtureWithCalibration(t, "parity", false)
			for _, entry := range []*store{owner, peer} {
				configureReleases(t, entry, pkg)
				if mode != "disabled" {
					if err := entry.switchFingerprintPackage(pkg); err != nil {
						t.Fatal(err)
					}
				}
			}
			queueParitySamples(upstream)
			dir := pkg.Directory
			fault := mode != "disabled" && mode != "healthy"
			if fault {
				if err := os.WriteFile(dir+".fault", []byte(mode), 0600); err != nil {
					t.Fatal(err)
				}
			}
			id, err := owner.startFingerprintRun(work, "fe5a5aa6-9047-4b22-9c30-c340d5710262")
			switch {
			case mode == "disabled":
				if !errors.Is(err, errFingerprintDisabled) || upstream.calls.Load() != 0 {
					t.Fatal("disabled submission not blocked")
				}
				relay.send(t)
			case err != nil:
				t.Fatal(err)
			case fault:
				relay.duringScore(t, peer, work, id, dir, mode)
			case mode == "healthy":
				relay.send(t)
				run, result := fingerprintHistoryAt(t, peer, work, "success")
				checkFingerprintPrivacy(t, run.Result)
				if valueOrEmpty(result.EstimateUSD) != "0.00198" || len(result.Ranking) != 89 {
					t.Fatal("unexpected score or cost")
				}
			}
			relay.send(t)
			relay.check(t, owner, db, group)
			if mode != "disabled" && upstream.calls.Load() != 3 {
				t.Fatal("unexpected sample count")
			}
			if fault {
				if err := os.Rename(dir+".fault", dir+".done"); err != nil {
					t.Fatal(err)
				}
				queueParitySamples(upstream)
				next, err := owner.startFingerprintRun(work, "fe5a5aa6-9047-4b22-9c30-c340d5710263")
				if err != nil {
					t.Fatal(err)
				}
				waitFingerprintStatus(t, db, next, "success")
				if upstream.calls.Load() != 6 {
					t.Fatal("unexpected recovery sample count")
				}
			}
		})
	}
}
