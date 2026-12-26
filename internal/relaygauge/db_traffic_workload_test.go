package relaygauge

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/dbtraffic"
	"relaygauge/internal/relayprotocol"
	"relaygauge/internal/responses"
	"relaygauge/internal/testupstream"
)

type trafficOperations struct {
	Started, Completed, Errors int
	P95MS                      float64
}

type trafficWork struct {
	Contract                                   string
	BillingCalls                               int64
	Relay, Workspace, Subscriptions            trafficOperations
	StartWrite, RouteWrite, FinishWrite        trafficOperations
	History, Terminal, TerminalErrors          int
	Queued, Matched                            int
	Due, Generated, GenerationErrors           int
	BacklogBefore, BacklogAtStop, BacklogAfter int
	Drained                                    bool
	DrainMS, WatchMS                           int64
}

type trafficWorkload struct {
	t            *testing.T
	checkMeter   *dbtraffic.Meter
	check        *sql.DB
	nodes        [2]*benchmarkHandler
	cookies      [2]*http.Cookie
	clientKey    string
	trafficGroup int64
	seedTime     time.Time
	generation   detectionTarget
	upstream     *httptest.Server
	closeOnce    sync.Once
	billingCalls atomic.Int64
}

type trafficTimings struct {
	mu      sync.Mutex
	started int
	samples []time.Duration
	errors  int
}

func (times *trafficTimings) begin() time.Time {
	times.mu.Lock()
	times.started++
	times.mu.Unlock()
	return time.Now()
}

func (times *trafficTimings) record(start time.Time, ok bool) {
	elapsed := time.Since(start)
	times.mu.Lock()
	defer times.mu.Unlock()
	times.samples = append(times.samples, elapsed)
	if !ok {
		times.errors++
	}
}

func (times *trafficTimings) summary() trafficOperations {
	count := len(times.samples)
	stats := trafficOperations{Started: times.started, Completed: count - times.errors, Errors: times.errors}
	if count > 0 {
		slices.Sort(times.samples)
		stats.P95MS = float64(times.samples[(95*count-1)/100]) / float64(time.Millisecond)
	}
	return stats
}

const (
	trafficModel = "gpt-5.5"
	trafficSlow  = "gpt-6.2-astra"
)

func newTrafficWorkload(t *testing.T, meters [2]*dbtraffic.Meter) *trafficWorkload {
	t.Helper()
	return newTrafficWorkloadWithPools(t, meters, defaultTrafficPolicy(t), nil)
}

func defaultTrafficPolicy(t *testing.T) connectionPolicy {
	t.Helper()
	policy, err := connectionPolicyFromEnv()
	defaults := connectionPolicy{Interpolate: true, BulkCompress: "ranking", SummaryRead: true, SummaryWorker: true,
		MainIdle: 2, RankingOpen: 4, RankingIdle: 2}
	if err != nil || policy != defaults {
		t.Fatal("expected default runtime policy")
	}
	return policy
}

func newTrafficWorkloadWithPools(t *testing.T, meters [2]*dbtraffic.Meter, policy connectionPolicy, waits *[2]poolWaits) *trafficWorkload {
	t.Helper()
	db := newTestDatabase(t)
	key := bytes.Repeat([]byte{73}, 32)
	config := preflightTestTarget(t, db)
	config.Target = enrollTestDatabase(t, db, key)
	work := &trafficWorkload{t: t, checkMeter: new(dbtraffic.Meter)}
	t.Cleanup(work.close)
	config.meter = work.checkMeter
	var err error
	work.check, err = config.openPool(false, true)
	if err != nil {
		t.Fatal(err)
	}
	work.check.SetMaxOpenConns(1)
	usage := testupstream.Usage{InputTokens: 128, OutputTokens: 16, TotalTokens: 144}
	upstream, err := testupstream.NewHandler(testupstream.Config{
		APIKeys:         []string{"traffic-secret", "fixture"},
		DefaultScenario: "stream",
		Models: []testupstream.ModelRoute{
			{ID: trafficModel, Scenario: "stream"}, {ID: trafficSlow, Scenario: "stall"}, {ID: "gpt-5", Scenario: "generation"},
		},
		Scenarios: map[string]testupstream.Scenario{
			"stream":     {Chunks: []string{"one", "two", "three", "four"}, DelayMS: 125, Usage: usage},
			"stall":      {Text: "done", InitialDelayMS: 600, DelayMS: 350, Usage: usage},
			"generation": {Text: "<html><svg>pelican</svg></html>", Usage: usage},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	work.upstream = httptest.NewServer(upstream)
	loopback, err := testupstream.NewLoopbackTransport(work.upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := relayTestTransport(func(req *http.Request) (*http.Response, error) {
		response, err := loopback.RoundTrip(req)
		if err == nil {
			response.Header.Set(responses.NewAPIRequestIDHeader, response.Header.Get("X-Request-Id"))
		}
		return response, err
	})
	for index, label := range []string{"node-a", "node-b"} {
		config.meter = meters[index]
		if waits != nil {
			config.waitObserver = waits[index].observe
		}
		pool, err := config.openRuntimePool(policy, key)
		if err != nil {
			t.Fatal(err)
		}
		storage, err := connectStore(t.Context(), pool, key)
		if err != nil {
			pool.Close()
			t.Fatal(err)
		}
		storage.nodeID = label
		if err = storage.verifyDatabase(t.Context(), config.Target); err == nil {
			err = storage.configureRanking(t.Context(), config, policy)
		}
		if err == nil && (storage.rankingDB == nil || storage.rankingDB == pool) {
			err = fmt.Errorf("expected independent ranking pool")
		}
		if err == nil {
			done := measureTestPhase(t, "store_start")
			err = storage.start(t.Context(), config.Target.Database)
			done()
		}
		if err != nil {
			discardConnection(storage.conn)
			if storage.rankingDB != nil {
				storage.rankingDB.Close()
			}
			pool.Close()
			t.Fatal(err)
		}
		storage.node = label
		storage.startRankingWorker()
		handler := newHandler(storage, false)
		work.nodes[index] = handler
		handler.responses.SetTransportOverride(transport)
		// 本场景无导入、同步或核价。两节点的管理端请求一律计入并在模拟边界拒绝。
		mockPersonal(t, handler.relay, func(*http.Request) (int, string) {
			work.billingCalls.Add(1)
			return http.StatusForbidden, ""
		})
		work.cookies[index] = &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	}
	work.seed(db)
	for _, handler := range work.nodes {
		storage := handler.workspace
		storage.group.Add(2)
		go storage.schedulePrices()
		go storage.recoverCodexRequests()
	}
	return work
}

func (work *trafficWorkload) close() {
	work.closeOnce.Do(func() {
		for _, handler := range work.nodes {
			if handler != nil {
				storage := handler.workspace
				storage.close()
				if storage.rankingDB != nil {
					storage.rankingDB.Close()
				}
				storage.db.Close()
			}
		}
		if work.billingCalls.Load() != 0 {
			work.t.Error("unexpected management requests after traffic sampling")
		}
		if work.upstream != nil {
			work.upstream.Close()
		}
		if work.check != nil {
			work.check.Close()
		}
	})
}

func (work *trafficWorkload) seed(db *sql.DB) {
	t := work.t
	storage := work.nodes[0].workspace
	models := []string{trafficModel, trafficSlow}
	groupID := saveCodexFixtureGroup(t, storage, "traffic", models...)
	work.trafficGroup = groupID
	connections, err := storage.listRelayConnections()
	if err != nil || len(connections) != 1 {
		t.Fatal("expected one fixture connection")
	}
	connection := connections[0]
	session, err := json.Marshal(relayprotocol.Session{AccountID: connection.AccountID, AccessToken: fakeRelayAccess})
	if err != nil {
		t.Fatal(err)
	}
	if err := storage.updateRelaySession(t.Context(), connection.ID, connection.Revision, session); err != nil {
		t.Fatal(err)
	}
	for _, model := range models {
		saveCodexRoutePassingWork(t, storage, db, groupID, model)
		if err := storage.saveCodexModelRoute(model, groupID); err != nil {
			t.Fatal(err)
		}
	}
	work.clientKey, _, err = storage.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	const size = 15999
	now := time.Now().UTC().Truncate(time.Second)
	work.seedTime = now
	for first := 0; first < size; first += 1000 {
		exec(`INSERT INTO codex_relay_requests(id,model,group_id,group_name,started_at,finished_at,status)
 WITH RECURSIVE nums AS (SELECT ? AS n UNION ALL SELECT n+1 FROM nums WHERE n<?)
 SELECT CONCAT('history-',LPAD(n,8,'0')),?,?,'traffic',
 TIMESTAMPADD(SECOND,-2-n*37,?),TIMESTAMPADD(SECOND,-1-n*37,?),'success' FROM nums`,
			first, min(size, first+1000)-1, trafficModel, groupID, now, now)
	}
	exec(`INSERT INTO codex_relay_request_stations(request_id,station_id,station_name)
 SELECT id,?,'traffic' FROM codex_relay_requests`, connection.StationID)
	exec(`INSERT INTO codex_relay_request_details(request_id,protocol,node,first_byte_at,input_tokens,output_tokens,cached_tokens)
 SELECT id,'responses',IF(MOD(RIGHT(id,1),2)=0,'node-a','node-b'),started_at,1000,100,0 FROM codex_relay_requests`)
	// These synthetic rows are created with known ownership, unlike legacy history.
	exec(`INSERT INTO codex_relay_request_nodes(request_id,node_id)
 SELECT id,IF(MOD(RIGHT(id,1),2)=0,?,?) FROM codex_relay_requests`, work.nodes[0].workspace.nodeID, work.nodes[1].workspace.nodeID)
	exec(`INSERT INTO codex_relay_request_costs(request_id,currency,input_price_per_million,output_price_per_million,group_multiplier,standard_amount,estimate_amount,estimate_recorded)
 SELECT id,'USD',5,30,1,'0.008','0.008',1 FROM codex_relay_requests`)
	exec(`INSERT INTO codex_cache_estimates(request_id,basis,calculated_at)
 SELECT id,'{"version":2,"cached_price":"0.5"}',finished_at FROM codex_relay_requests`)
	saved, err := storage.saveStation(StationInput{Name: "generation", BaseURL: work.upstream.URL + "/v1", Model: "gpt-5", APIKey: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	work.generation = detectionTarget{station.ID, station.Groups[0].ID, "gpt-5"}
	setPelicanTestRoutes(t, storage, work.generation, detectionTarget{connection.StationID, groupID, trafficModel}, detectionTarget{connection.StationID, groupID, trafficSlow})
	if err := storage.recordCodexRequest(responses.RequestRecord{
		ID: "generation-source", CodexCLI: true, StationID: station.ID, GroupID: station.Groups[0].ID,
		Model: "gpt-5", Protocol: "responses", StartedAt: now.Add(-2 * time.Second), FinishedAt: now.Add(-time.Second), Status: "success",
	}); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE official_price_sync_runs SET next_at=UTC_TIMESTAMP(6)+INTERVAL 1 DAY,fill=0 WHERE id=1`)
}

type trafficSnapshot struct {
	terminal, failed, queued, matched, generated, generationErrors int
}

func (work *trafficWorkload) snapshot() trafficSnapshot {
	var snapshot trafficSnapshot
	err := work.check.QueryRowContext(work.t.Context(), `SELECT
 (SELECT COUNT(*) FROM codex_relay_requests WHERE status<>'running' AND finished_at IS NOT NULL),
 (SELECT COUNT(*) FROM codex_relay_requests WHERE status IN ('error','disconnected')),
 (SELECT COUNT(*) FROM codex_relay_billing),
 (SELECT COUNT(*) FROM codex_relay_billing WHERE status='matched'),
 (SELECT COUNT(*) FROM runs WHERE status='success'),
 (SELECT COUNT(*) FROM runs WHERE status='error')`).Scan(
		&snapshot.terminal, &snapshot.failed, &snapshot.queued, &snapshot.matched, &snapshot.generated, &snapshot.generationErrors)
	if err != nil {
		work.t.Fatal(err)
	}
	return snapshot
}

func (work *trafficWorkload) backlog() int {
	var count int
	err := work.check.QueryRowContext(work.t.Context(), `SELECT
 (SELECT COUNT(*) FROM codex_relay_requests WHERE status='running') +
 (SELECT COUNT(*) FROM codex_relay_active_progress p WHERE NOT EXISTS
   (SELECT 1 FROM codex_relay_requests r WHERE r.id=p.request_id AND r.status='running')) +
 (SELECT COUNT(*) FROM codex_relay_billing WHERE status IN ('pending','retrying')) +
 (SELECT COUNT(*) FROM generation_jobs WHERE phase<>'finished') +
 (SELECT COUNT(*) FROM auto_pelican_targets WHERE run_id IS NULL)`).Scan(&count)
	if err != nil {
		work.t.Fatal(err)
	}
	return count
}

func (work *trafficWorkload) relay(index int, model string) bool {
	request := httptest.NewRequestWithContext(work.t.Context(), http.MethodPost, "/v1/responses",
		strings.NewReader(`{"model":"`+model+`","input":"synthetic prompt","stream":true}`))
	request.Header.Set("Authorization", "Bearer "+work.clientKey)
	request.Header.Set("Content-Type", "application/json")
	response := callWeb(work.nodes[index], request, nil)
	return response.Code == http.StatusOK && bytes.Contains(response.Body.Bytes(), []byte(`"response.completed"`))
}

func (work *trafficWorkload) read(ctx context.Context, index int, path string) bool {
	request := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
	response := callWeb(work.nodes[index], request, work.cookies[index])
	if response.Code != http.StatusOK {
		return false
	}
	node := work.nodes[index].workspace.node
	if strings.HasPrefix(path, "/api/codex/active-requests/events") {
		return ctx.Err() == context.DeadlineExceeded && response.Flushed && validTrafficStream(response.Body.Bytes(), node)
	}
	return work.validRead(request.URL.Path, response.Body.Bytes(), index)
}

func validTrafficStream(data []byte, node string) bool {
	active := make(map[string]bool)
	accept := func(request codexRelayRequestView) bool {
		if request.Node == nil || *request.Node != node || request.ID == "" {
			return false
		}
		active[request.ID] = true
		return true
	}
	snapshot := false
	for len(data) > 0 {
		frame, rest, ok := bytes.Cut(data, []byte("\n\n"))
		if !ok {
			return false
		}
		data = rest
		if bytes.HasPrefix(frame, []byte(":")) {
			continue
		}
		kind, payload, ok := bytes.Cut(frame, []byte("\ndata: "))
		if !ok || !snapshot && string(kind) != "event: snapshot" {
			return false
		}
		switch string(kind) {
		case "event: snapshot":
			var list codexActiveRequestList
			if snapshot || json.Unmarshal(payload, &list) != nil || list.Requests == nil {
				return false
			}
			snapshot = true
			for _, request := range list.Requests {
				if !accept(request) {
					return false
				}
			}
		case "event: upsert":
			var request codexRelayRequestView
			if json.Unmarshal(payload, &request) != nil || !accept(request) {
				return false
			}
		case "event: remove":
			var event activeRequestEvent
			if json.Unmarshal(payload, &event) != nil || !active[event.ID] {
				return false
			}
			delete(active, event.ID)
		default:
			return false
		}
	}
	return snapshot
}

// The first forty minutes predate both warmup and measurement. In that
// interval the seed has exactly one success every 37 seconds, alternating
// owners. Verify the precise per-node buckets rather than just a nonempty chart.
func (work *trafficWorkload) validTrend(data []byte, index int) bool {
	var result codexOverview
	if json.Unmarshal(data, &result) != nil || result.AsOf.IsZero() || len(result.Trend) != 60 {
		return false
	}
	first := result.AsOf.Truncate(time.Minute).Add(-59 * time.Minute)
	var expected [40]int64
	for i := index; ; i += 2 {
		at := work.seedTime.Add(-time.Duration(1+37*i) * time.Second)
		if at.Before(first) {
			break
		}
		if bucket := int(at.Sub(first) / time.Minute); bucket < len(expected) {
			expected[bucket]++
		}
	}
	for i, rpm := range expected {
		minute := result.Trend[i]
		if !minute.Minute.Equal(first.Add(time.Duration(i)*time.Minute)) || minute.RPM != rpm {
			return false
		}
	}
	return true
}

func (work *trafficWorkload) validRead(path string, data []byte, index int) bool {
	switch path {
	case "/api/codex/overview/live":
		var live codexLiveSummary
		return json.Unmarshal(data, &live) == nil && !live.AsOf.IsZero() && live.RPM >= 0 && live.TPM != "" &&
			(live.Duration.Samples == 0) == (live.Duration.Average == nil) && (live.Output.Samples == 0) == (live.Output.Average == nil)
	case "/api/codex/overview/trend":
		return work.validTrend(data, index)
	case "/api/codex/overview/period":
		var period codexPeriodResult
		return json.Unmarshal(data, &period) == nil && period.Period == "today" && period.From != nil && period.To != nil &&
			period.From.Before(*period.To) && len(period.Trend) > 0 && period.Estimated+period.Unestimated == period.Requests.Total
	case "/api/codex/requests":
		var page struct {
			Total    int
			Snapshot string
			Requests []struct{ ID, Status string }
		}
		return json.Unmarshal(data, &page) == nil && page.Total >= 16000 && page.Snapshot != "" && len(page.Requests) == 10 &&
			!slices.ContainsFunc(page.Requests, func(row struct{ ID, Status string }) bool { return row.ID == "" || row.Status != "success" })
	case "/api/workbench/changes":
		var state struct {
			Config, Works, Reviews, Revision *uint64
			Runs                             []runView
		}
		return json.Unmarshal(data, &state) == nil && state.Config != nil && state.Works != nil && state.Reviews != nil && state.Revision != nil && state.Runs != nil
	case "/api/workbench/config":
		var state benchmarkState
		return json.Unmarshal(data, &state) == nil && len(state.Stations) == 2 && state.Prompt != ""
	case "/api/workbench/filter":
		var filter struct {
			Models           []string
			Failed, Archived []json.RawMessage
		}
		return json.Unmarshal(data, &filter) == nil && slices.Contains(filter.Models, trafficModel) && slices.Contains(filter.Models, trafficSlow) && filter.Failed != nil && filter.Archived != nil
	case "/api/workbench/summary":
		var summary struct {
			Runs   []runView
			Groups []detectionConclusion
		}
		return json.Unmarshal(data, &summary) == nil && len(summary.Groups) > 0 && slices.ContainsFunc(summary.Runs, func(run runView) bool { return run.GroupID != nil && *run.GroupID == work.trafficGroup })
	case "/api/codex/channel-stats":
		var stats codexChannelStatsResult
		return json.Unmarshal(data, &stats) == nil && slices.ContainsFunc(stats.Channels, func(channel codexChannelView) bool { return channel.Requests > 0 && channel.Success > 0 })
	case "/api/group-rankings":
		var ranking groupRankings
		return json.Unmarshal(data, &ranking) == nil && slices.ContainsFunc(ranking.Groups, func(group groupRanking) bool { return group.GroupID == work.trafficGroup && group.Total >= 15999 })
	}
	return false
}

func (work *trafficWorkload) visits(tick int) [][]string {
	// The home viewer keeps the trend open. Every fifth second users open
	// the groups, history and channel pages, alternating service nodes.
	pages := [][]string{
		{"/api/group-rankings?period=7d&page=1&page_size=10", "/api/workbench/changes", "/api/workbench/config", "/api/workbench/filter",
			fmt.Sprintf("/api/workbench/summary?groups=%d,%d", work.trafficGroup, work.generation.GroupID)},
		{"/api/codex/requests?summary=1&page=1&page_size=10"},
		{"/api/codex/channel-stats?minutes=30&page=1&page_size=10"},
	}
	if tick%15 == 0 {
		pages = append(pages, []string{"/api/codex/overview/live?scope=current&minutes=5", "/api/codex/overview/trend?scope=current", "/api/codex/overview/period?scope=all&period=today&granularity=auto"})
	}
	return pages
}

func TestTrafficReadRejectsEmptyData(t *testing.T) {
	var work trafficWorkload
	for _, paths := range work.visits(0) {
		for _, path := range paths {
			name, _, _ := strings.Cut(path, "?")
			if work.validRead(name, []byte(`{}`), 0) {
				t.Fatalf("empty data accepted: %s", name)
			}
		}
	}
}

func (work *trafficWorkload) watch(start, end time.Time, reads, subscriptions *trafficTimings) {
	ctx, cancel := context.WithDeadline(work.t.Context(), end)
	defer cancel()
	var viewers sync.WaitGroup
	for index := range work.nodes {
		viewers.Go(func() {
			began := subscriptions.begin()
			subscriptions.record(began, work.read(ctx, index, "/api/codex/active-requests/events?scope=current"))
		})
	}
	for tick := 0; time.Duration(tick)*time.Second < end.Sub(start); tick += 5 {
		time.Sleep(time.Until(start.Add(time.Duration(tick) * time.Second)))
		for index, paths := range work.visits(tick) {
			for _, path := range paths {
				viewers.Go(func() {
					began := reads.begin()
					reads.record(began, work.read(work.t.Context(), (index+tick)%2, path))
				})
			}
		}
	}
	viewers.Wait()
}

func (work *trafficWorkload) run(scenario string, duration time.Duration) trafficWork {
	watch := scenario == "workspace" || scenario == "mixed"
	relay := scenario == "relay" || scenario == "mixed"
	if (!watch && !relay && scenario != "idle") || duration <= 0 {
		work.t.Fatal("invalid traffic scenario or duration")
	}
	var relayTimes, reads, subscriptions, starts, routes, finishes trafficTimings
	for _, handler := range work.nodes {
		handler.responses.SetRecorder(func(record responses.RequestRecord) error {
			phase := &starts
			if record.Status != "running" {
				phase = &finishes
			} else if record.Model != "" {
				phase = &routes
			}
			start := phase.begin()
			err := handler.workspace.recordCodexRequest(record)
			phase.record(start, err == nil)
			return err
		})
	}
	before := work.snapshot()
	if before.queued != 0 {
		work.t.Fatal("unexpected billing jobs before traffic phase")
	}
	result := trafficWork{Contract: "workbench", History: before.terminal, BacklogBefore: work.backlog()}
	if scenario == "mixed" {
		if _, err := work.check.ExecContext(work.t.Context(), `UPDATE auto_pelican_settings SET enabled=1 WHERE id=1`); err != nil {
			work.t.Fatal(err)
		}
		target := work.generation
		if _, err := work.check.ExecContext(work.t.Context(), `INSERT INTO pelican_progress(station_id,group_id,model,last_success_ms)
			VALUES(?,?,?,UNIX_TIMESTAMP(CURRENT_TIMESTAMP - INTERVAL 2 HOUR)*1000)
			ON DUPLICATE KEY UPDATE last_success_ms=VALUES(last_success_ms)`, target.StationID, target.GroupID, target.Model); err != nil {
			work.t.Fatal(err)
		}
		if err := work.nodes[0].workspace.pelicanChannelSelected(target); err != nil {
			work.t.Fatal(err)
		}
		result.Due = 1
	}
	var active, viewers sync.WaitGroup
	start := time.Now()
	end := start.Add(duration)
	if watch {
		result.WatchMS = duration.Milliseconds()
		viewers.Go(func() { work.watch(start, end, &reads, &subscriptions) })
	}
	stop := end
	if relay {
		const drainReserve = 4 * time.Second
		stop = start.Add(max(duration-drainReserve, min(duration, time.Second)))
		for at := start; at.Before(stop); at = at.Add(time.Second) {
			time.Sleep(time.Until(at))
			for index, model := range []string{trafficModel, trafficSlow} {
				active.Go(func() {
					began := relayTimes.begin()
					relayTimes.record(began, work.relay(index, model))
				})
			}
		}
	}
	time.Sleep(time.Until(stop))
	result.BacklogAtStop = work.backlog()
	if relay || result.BacklogAtStop != 0 {
		active.Wait()
		for work.backlog() > 0 && time.Since(end) < 15*time.Second {
			time.Sleep(100 * time.Millisecond)
		}
		result.DrainMS = time.Since(stop).Milliseconds()
	}
	time.Sleep(time.Until(end))
	viewers.Wait()
	result.BacklogAfter = work.backlog()
	result.Drained = result.BacklogAfter == 0
	for _, handler := range work.nodes {
		select {
		case <-handler.workspace.lost():
			work.t.Fatal("traffic node lost its working session")
		default:
		}
	}
	after := work.snapshot()
	result.Terminal, result.TerminalErrors = after.terminal-before.terminal, after.failed-before.failed
	// 阶段结束才清零，启动和预热后至正式采样之间的调用也不能漏掉。
	result.BillingCalls = work.billingCalls.Swap(0)
	result.Queued, result.Matched = after.queued-before.queued, after.matched-before.matched
	result.Generated, result.GenerationErrors = after.generated-before.generated, after.generationErrors-before.generationErrors
	result.Relay, result.Workspace, result.Subscriptions = relayTimes.summary(), reads.summary(), subscriptions.summary()
	result.StartWrite, result.RouteWrite, result.FinishWrite = starts.summary(), routes.summary(), finishes.summary()
	return result
}

func TestTrafficViewerRejectsIncompleteOrForeignStream(t *testing.T) {
	const snapshot = "event: snapshot\ndata: {\"requests\":[]}\n\n"
	const update = "event: upsert\ndata: {\"id\":\"r\",\"node\":\"node-a\"}\n\n"
	const remove = "event: remove\ndata: {\"id\":\"r\"}\n\n"
	if !validTrafficStream([]byte(snapshot+update+": keep-alive\n\n"+remove), "node-a") {
		t.Fatal("local stream rejected")
	}
	for _, stream := range []string{update, snapshot + remove, snapshot + strings.Replace(update, "node-a", "node-b", 1), strings.Replace(snapshot, "[]", `[{"id":"r","node":"node-b"}]`, 1), snapshot + "event: upsert\n"} {
		if validTrafficStream([]byte(stream), "node-a") {
			t.Fatal("incomplete or cross-node stream accepted")
		}
	}
}
