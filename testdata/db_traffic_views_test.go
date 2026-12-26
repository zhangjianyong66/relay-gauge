// Injected by db-traffic --views and race, never linked into the service.
package relaygauge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/dbtraffic"
)

func TestTrafficPageEvidence(t *testing.T) {
	var live pageLive
	const good = `{"as_of":"2026-01-01T00:00:00Z","rpm":2,"tpm":0,"cache_rate":0,"output_tps":{"samples":5,"average_tps":100},"duration":{"samples":6,"average_ms":1000}}`
	if json.Unmarshal([]byte(good), &live) != nil || !live.valid(2, 5, 6) || live.valid(1, 4, 4) {
		t.Fatal("wrong node scope for rolling metrics")
	}
	for _, bad := range []string{`{}`, strings.Replace(good, `"tpm":0,`, "", 1), strings.Replace(good, `"cache_rate":0`, `"cache_rate":null`, 1), strings.Replace(good, `"average_ms":1000`, `"average_ms":null`, 1)} {
		var missing pageLive
		if json.Unmarshal([]byte(bad), &missing) == nil && missing.valid(2, 5, 6) {
			t.Fatal("incomplete live metrics accepted")
		}
	}
	var first pageBoundary
	if json.Unmarshal([]byte(`{"as_of":"2026-01-01T00:00:00Z","page":1,"page_size":10,"total":16000,"snapshot":"fixture"}`), &first) != nil || !first.valid(16000) || first.valid(15999) {
		t.Fatal("first page must bind exact total")
	}
	first.Snapshot = ""
	if first.valid(16000) {
		t.Fatal("missing snapshot accepted")
	}
	group := int64(2)
	target := detectionTarget{StationID: 1, GroupID: group, Model: "gpt-5"}
	active := runView{ID: 11, StationID: 1, GroupID: &group, Model: target.Model, Status: "running"}
	if !pageRun(active, target, 11, "running") || pageRun(active, target, 12, "running") || pageRun(active, target, 11, "success") {
		t.Fatal("progress must belong to the submitted run")
	}
	if !pageSnapshot("event: snapshot\ndata: {\"as_of\":\"2026-01-01T00:00:00Z\",\"requests\":[]}") {
		t.Fatal("complete idle snapshot rejected")
	}
	for _, frame := range []string{`event: change`, "event: snapshot\ndata: {}", "event: snapshot\ndata: {\"as_of\":\"2026-01-01T00:00:00Z\",\"requests\":[],\"partial\":true}"} {
		if pageSnapshot(frame) {
			t.Fatal("incomplete snapshot accepted")
		}
	}
}

func TestTrafficPageAPI(t *testing.T) {
	// Exercise the actual browser paths with in-process HTTP, without MySQL.
	at := time.Date(2026, 1, 1, 16, 0, 10, 0, time.UTC)
	p := &pageReplay{trafficWorkload: &trafficWorkload{t: t}, newest: at.Add(-2 * time.Second), trafficGroup: 1, target: detectionTarget{GroupID: 2, Model: "gpt-5"}}
	const first = `"page":1,"page_size":10,"snapshot":"fixture","as_of":"2026-01-01T16:00:10Z"`
	calls := map[string]int{}
	v := &pageViewer{pageReplay: p, manual: true, live: true, paged: true}
	v.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls[r.URL.Path]++
		if r.Header.Get("Cache-Control") != "no-cache" {
			t.Error("short windows must not reuse warmup reads")
		}
		switch r.URL.RequestURI() {
		case "/api/codex/overview/live?scope=current&minutes=5":
			fmt.Fprint(w, `{"as_of":"2026-01-01T16:00:10Z","rpm":2,"tpm":0,"cache_rate":0,"duration":{"samples":6,"average_ms":1000},"output_tps":{"samples":5,"average_tps":100}}`)
		case "/api/codex/overview/period?scope=all&period=today&granularity=auto":
			fmt.Fprint(w, `{"as_of":"2026-01-01T16:00:10Z","from":"2026-01-01T16:00:00Z","to":"2026-01-01T16:00:10Z","period":"today","requests":{"total":2,"success":2},"estimated_requests":1,"unestimated_requests":1,"trend":[{"requests":2}]}`)
		case "/api/group-rankings?period=7d&exclude_failed=true&page=1&page_size=10":
			fmt.Fprint(w, `{`+first+`,"total":2,"groups":[{"group_id":1,"total":15999,"snapshot":"rank"},{"group_id":2,"directory_only":true}]}`)
		case "/api/codex/channel-stats?minutes=30&page=1&page_size=10":
			fmt.Fprint(w, `{`+first+`,"total":2,"from":"2026-01-01T15:30:10Z","to":"2026-01-01T16:00:10Z","models":["gpt-5.5","gpt-5"],"options":[{"group_id":1},{"group_id":2}],"channels":[{"group_id":1,"requests":49,"success":49,"snapshot":"a"},{"group_id":2,"requests":1,"success":1,"snapshot":"b"}]}`)
		case "/api/codex/requests?page=1&page_size=10&summary=1":
			fmt.Fprint(w, `{`+first+`,"total":16000,"requests":[{"id":"history-00000000","model":"gpt-5.5","group_id":1,"status":"success","summary":true},{"id":"generation-source","model":"gpt-5","group_id":2,"status":"success","summary":true}`)
			for i := 1; i <= 8; i++ {
				fmt.Fprintf(w, `,{"id":"history-%08d","model":"gpt-5.5","group_id":1,"status":"success","summary":true}`, i)
			}
			fmt.Fprint(w, `]}`)
		default:
			t.Error("unexpected page read")
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	if !v.home() || len(calls) != 2 {
		t.Error("default home must read only live and period")
	}
	if !v.ranking() || !v.history() || !v.channels(at) {
		t.Error("incomplete paged round")
	}
	for _, n := range calls {
		if n != 1 {
			t.Error("duplicate read")
		}
	}
}

func TestTrafficPageToday(t *testing.T) {
	v := &pageViewer{live: true, pageReplay: &pageReplay{trafficWorkload: &trafficWorkload{t: t}, newest: time.Date(2026, 1, 1, 16, 0, 8, 0, time.UTC)}}
	v.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/codex/overview/live" {
			fmt.Fprint(w, `{"as_of":"2026-01-01T16:00:10Z","rpm":2,"tpm":0,"cache_rate":0,"duration":{"samples":6,"average_ms":1000},"output_tps":{"samples":5,"average_tps":100}}`)
			return
		}
		fmt.Fprint(w, `{"as_of":"2026-01-01T16:00:10Z","from":"2026-01-01T16:00:01Z","to":"2026-01-01T16:00:10Z","period":"today","requests":{"total":2,"success":2},"estimated_requests":1,"unestimated_requests":1,"trend":[{"requests":2}]}`)
	})
	if v.home() {
		t.Error("accepted partial Beijing day with matching totals")
	}
}

func TestTrafficPageLegacyMetrics(t *testing.T) {
	// Node B finished its last request 46s ago, then every 74s going back.
	at := time.Now().UTC()
	v := &pageViewer{index: 1, pageReplay: &pageReplay{trafficWorkload: &trafficWorkload{t: t}, newest: at.Add(-10 * time.Second)}}
	v.nodes[1] = &benchmarkHandler{workspace: &store{node: "node-b"}}
	missing := ""
	v.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var response any
		switch r.URL.Path {
		case "/api/codex/overview":
			minute := map[string]any{"minute": at, "rpm": 1}
			response = map[string]any{"as_of": at, "total": 7999, "rpm": 1, "tpm": 0,
				"requests": slices.Repeat([]map[string]string{{"node": "node-b"}}, 10), "trend": slices.Repeat([]any{minute}, 60)}
		case "/api/codex/overview/latency":
			kind := r.URL.Query().Get("kind")
			metrics := map[string]any{"minutes": 5, "kind": kind, "requests": []any{}, "samples": 0}
			if kind != missing {
				metrics["samples"], metrics["requests"] = 4, make([]struct{}, 4)
				metrics["average_ms"], metrics["average_tps"] = 1000, 100
			}
			response = metrics
		case "/api/codex/overview/cache":
			response = map[string]any{"as_of": at, "trend": make([]struct{}, 16), "summary": map[string]int{"requests": 12, "cache_rate": 0}}
		default:
			t.Error("unexpected legacy read")
		}
		json.NewEncoder(w).Encode(response)
	})
	if !v.legacyHome() {
		t.Fatal("complete legacy metrics rejected")
	}
	for _, missing = range []string{"duration", "output_tps"} {
		if v.legacyHome() {
			t.Error("accepted missing legacy samples:", missing)
		}
	}
}

func TestTrafficPageIncompleteDirectory(t *testing.T) {
	at := time.Date(2026, 1, 1, 16, 0, 10, 0, time.UTC)
	v := &pageViewer{paged: true, pageReplay: &pageReplay{trafficWorkload: &trafficWorkload{t: t}, newest: at.Add(-2 * time.Second), trafficGroup: 1, target: detectionTarget{GroupID: 2, Model: "gpt-5"}}}
	const response = `{"page":1,"page_size":10,"snapshot":"fixture","as_of":"2026-01-01T16:00:10Z","total":2,"from":"2026-01-01T15:30:10Z","to":"2026-01-01T16:00:10Z","models":["gpt-5.5","gpt-5"],"options":[{"group_id":1},{"group_id":2}],"channels":[{"group_id":1,"requests":49,"success":49,"snapshot":"a"},{"group_id":2,"requests":1,"success":1,"snapshot":"b"}]}`
	for _, bad := range []string{strings.Replace(response, `"group_id":2`, `"group_id":1`, 1), strings.Replace(response, `,"snapshot":"a"`, "", 1)} {
		v.handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, bad) })
		if v.channels(at) {
			t.Fatal("accepted channels without both options and drill-down snapshots")
		}
	}
}

func TestTrafficPageEvents(t *testing.T) {
	s := &pageEvents{ResponseRecorder: httptest.NewRecorder(), changes: make(chan uint64, 1)}
	for _, event := range []struct {
		name     string
		revision uint64
	}{{"ready", 4}, {"heartbeat", 4}, {"change", 5}} {
		if err := writeActiveRequestEvent(s, s, event.name, event.revision); err != nil {
			t.Fatal(err)
		}
	}
	if !s.ready || s.invalid || !s.changed || len(s.changes) != 1 || <-s.changes != 5 {
		t.Fatal("missed workbench refresh")
	}
	if err := writeActiveRequestEvent(s, s, "change", 4); err != nil || !s.invalid {
		t.Fatal("accepted revision rollback")
	}
}

func pageRun(run runView, target detectionTarget, id int64, status string) bool {
	return run.ID == id && run.StationID == target.StationID && run.GroupID != nil && *run.GroupID == target.GroupID && run.Model == target.Model && run.Status == status
}

func pageSnapshot(frame string) bool {
	data, ok := strings.CutPrefix(frame, "event: snapshot\ndata: ")
	var snapshot struct {
		codexActiveRequestList
		Partial bool `json:"partial"`
	}
	return ok && json.Unmarshal([]byte(data), &snapshot) == nil && !snapshot.AsOf.IsZero() && !snapshot.Partial && snapshot.Requests != nil && len(snapshot.Requests) == 0
}

// Count completed business actions, not how many endpoints a particular
// client needed to render them. A task is submitted once, observed twice.
type pageWork struct {
	trafficWork
	Page struct {
		Client, Overview, History, Fixture      string
		Works, Calls, Visible, Progress         int
		Home, Groups, Lists, Channels, Rankings int
		MaxLagMS                                int64
	}
}

type pageReplay struct {
	*trafficWorkload
	target               detectionTarget
	trafficGroup, latest int64
	newest               time.Time
	delay, calls         atomic.Int64
}

func TestTrafficPageSlowRankingMySQL(t *testing.T) {
	p := &pageReplay{trafficWorkload: newTrafficWorkload(t, [2]*dbtraffic.Meter{{}, {}})}
	defer p.close()
	p.seedPages()
	var handlers [2]http.Handler
	for i, node := range p.nodes {
		handlers[i] = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/group-rankings" {
				// Return after the progress poll and the simulated stream have ended.
				time.Sleep(1800 * time.Millisecond)
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			node.ServeHTTP(w, r)
		})
	}
	work := p.watchPage("group-generating", 2*time.Second, handlers)
	if work.Page.Progress != 2 || work.Page.Visible != 2 || work.Page.Groups != 6 {
		t.Errorf("ranking blocked generation: progress=%d visible=%d groups=%d", work.Page.Progress, work.Page.Visible, work.Page.Groups)
	}
	if work.Page.Rankings != 0 || work.Workspace.Started != 6 || work.Workspace.Completed != 4 || work.Workspace.Errors != 2 || work.Workspace.P95MS < 1800 {
		t.Errorf("lost ranking failures or latency: %+v", work.Workspace)
	}
}

func TestTrafficPageMixedSlowFailureMySQL(t *testing.T) {
	p := &pageReplay{trafficWorkload: newTrafficWorkload(t, [2]*dbtraffic.Meter{{}, {}})}
	defer p.close()
	p.seedPages()
	// Hold one viewer's group read until the other independent views start.
	// A slow failed channel read must outlive the watch deadline, not escape it.
	started := make(chan struct{}, 3)
	slow := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/state", "/api/workbench/changes":
			timeout := time.After(2 * time.Second)
			for range 3 {
				select {
				case <-started:
				case <-timeout:
					t.Error("group read blocked independent mixed views")
					w.WriteHeader(http.StatusGatewayTimeout)
					return
				}
			}
		case "/api/codex/overview", "/api/codex/overview/live", "/api/codex/requests":
			started <- struct{}{}
		case "/api/codex/channel-stats":
			started <- struct{}{}
			time.Sleep(3100 * time.Millisecond)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		p.nodes[0].ServeHTTP(w, r)
	})
	work := p.watchPage("view-mix", 2*time.Second, [2]http.Handler{slow, p.nodes[1]})
	page := work.Page
	if page.Groups != 2 || page.Home != 2 || page.Rankings != 2 || page.Lists != 2 || page.Channels != 1 {
		t.Errorf("lost mixed reads: %+v", page)
	}
	if work.Workspace.Started != 2 || work.Workspace.Completed != 1 || work.Workspace.Errors != 1 || work.Workspace.P95MS < 3100 || work.WatchMS < 3100 {
		t.Errorf("lost slow failure: watch=%dms rounds=%+v", work.WatchMS, work.Workspace)
	}
}

func TestTrafficPageMixedRankingMySQL(t *testing.T) {
	p := &pageReplay{trafficWorkload: newTrafficWorkload(t, [2]*dbtraffic.Meter{{}, {}})}
	defer p.close()
	p.seedPages()
	// Ranking starts independently of state. Only a server-paged directory
	// needs the ranking result to identify the visible groups for summary.
	ranking := make(chan struct{})
	failed := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/state", "/api/workbench/changes":
			select {
			case <-ranking:
			case <-time.After(2 * time.Second):
				t.Error("ranking blocked on group state")
			}
		case "/api/group-rankings":
			close(ranking)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		case "/api/workbench/summary":
			if pageHistory == "paged" {
				t.Error("read summary without a valid server page")
			}
		}
		p.nodes[0].ServeHTTP(w, r)
	})
	work := p.watchPage("view-mix", 2*time.Second, [2]http.Handler{failed, p.nodes[1]})
	groups := 2
	if pageClient == "workbench" && pageHistory == "paged" {
		groups = 1
	}
	page := work.Page
	if page.Rankings != 1 || page.Groups != groups || page.Home != 2 || page.Lists != 2 || page.Channels != 2 ||
		work.Workspace.Started != 2 || work.Workspace.Completed != 1 || work.Workspace.Errors != 1 {
		t.Errorf("wrong ranking failure accounting: %+v rounds=%+v", page, work.Workspace)
	}
}

func TestDBTrafficViewsMySQL(t *testing.T) {
	scenario := os.Getenv("RELAYGAUGE_TEST_TRAFFIC")
	switch scenario {
	case "":
		t.Skip("use db-traffic --views")
	case "group-idle", "group-generating", "home", "view-mix":
	default:
		t.Fatal("invalid view scenario")
	}
	warmup, duration := 120*time.Second, 300*time.Second
	if os.Getenv("RELAYGAUGE_TEST_TRAFFIC_SMOKE") == "1" {
		warmup, duration = 2*time.Second, 5*time.Second
	}
	meters := [2]*dbtraffic.Meter{{}, {}}
	observer := newTrafficObserver(t)
	p := &pageReplay{trafficWorkload: newTrafficWorkload(t, meters)}
	defer p.close()
	p.seedPages()
	var checkID uint64
	if err := p.check.QueryRowContext(t.Context(), "SELECT CONNECTION_ID()").Scan(&checkID); err != nil {
		t.Fatal(err)
	}
	// The earliest P0 observer predates waitForCheckIdle.
	wait := func() {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		for {
			var idle bool
			if err := observer.QueryRowContext(ctx, `SELECT PROCESSLIST_COMMAND='Sleep' FROM performance_schema.threads WHERE PROCESSLIST_ID=?`, checkID).Scan(&idle); err != nil {
				t.Fatal("check session unavailable")
			}
			if idle {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}
	var window struct {
		databaseTrafficWindow
		MainReady    [2]bool
		Warmup, Work pageWork
	}
	handlers := [2]http.Handler{p.nodes[0], p.nodes[1]}
	window.Warmup = p.watchPage(scenario, warmup, handlers)
	time.Sleep(50 * time.Millisecond)
	wait()
	p.checkMeter.Drain()
	window.Before = observer.snapshot(t)
	for index, meter := range meters {
		for _, row := range meter.Drain().Rows {
			if row.Pool == "main" && row.SQL > 0 && row.Sent > 0 && row.Received > 0 {
				window.MainReady[index] = true
			}
		}
	}
	window.Start = time.Now()
	window.Work = p.watchPage(scenario, duration, handlers)
	wait()
	window.Seconds = time.Since(window.Start).Seconds()
	for index, meter := range meters {
		window.Nodes[index] = meter.Drain()
	}
	window.Checks = p.checkMeter.Drain().Total
	window.After = observer.snapshot(t)
	data, err := json.Marshal(window)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("DB_TRAFFIC %s", data)
}

func (p *pageReplay) seedPages() {
	t := p.t
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.calls.Add(1)
		if r.Method != "POST" || r.URL.Path != "/v1/responses" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		head, tail, _ := strings.Cut(generationStream("<html><svg>pelican</svg></html>"), "event: response.completed")
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, head)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			return
		case <-time.After(time.Duration(p.delay.Load())):
		}
		fmt.Fprint(w, "event: response.completed", tail)
	}))
	t.Cleanup(upstream.Close)
	p.target.Model = "gpt-5"
	if err := p.check.QueryRowContext(t.Context(), `SELECT station_id,group_id FROM codex_relay_request_stations s JOIN codex_relay_requests r ON r.id=s.request_id WHERE r.id='generation-source'`).Scan(&p.target.StationID, &p.target.GroupID); err != nil {
		t.Fatal(err)
	}
	var stamp string
	if err := p.check.QueryRowContext(t.Context(), `SELECT group_id,DATE_FORMAT(started_at,'%Y-%m-%dT%H:%i:%sZ') FROM codex_relay_requests WHERE id='history-00000000'`).Scan(&p.trafficGroup, &stamp); err != nil {
		t.Fatal(err)
	}
	var err error
	if p.newest, err = time.Parse(time.RFC3339, stamp); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := p.check.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE stations SET base_url=? WHERE id=? AND name='generation'`, upstream.URL+"/v1", p.target.StationID)
	exec(`UPDATE station_group_models SET base_url=? WHERE group_id=?`, upstream.URL+"/v1", p.target.GroupID)
	exec(`INSERT INTO runs(station_id,station_name,base_url,model,created_at,status,html)
 WITH RECURSIVE seq AS (SELECT 1 AS n UNION ALL SELECT n+1 FROM seq WHERE n<1000)
 SELECT s.id,s.name,s.base_url,?,'2020-01-01T00:00:00Z','success','<svg/>' FROM stations s CROSS JOIN seq WHERE s.id=?`, p.target.Model, p.target.StationID)
	exec(`INSERT INTO run_groups(run_id,group_id,group_name) SELECT r.id,g.id,g.name FROM runs r JOIN station_groups g ON g.station_id=r.station_id WHERE g.id=?`, p.target.GroupID)
	if err := p.check.QueryRowContext(t.Context(), "SELECT MAX(id) FROM runs WHERE station_id=?", p.target.StationID).Scan(&p.latest); err != nil {
		t.Fatal(err)
	}
}

type pageVersions struct {
	Config, Works, Reviews, Revision *uint64
	Runs                             []runView
}

type pageViewer struct {
	*pageReplay
	index               int
	handler             http.Handler
	manual, live, paged bool
	state               benchmarkState
	versions            pageVersions
	active              []runView
	groups              []detectionConclusion
	changes             chan uint64
}

func (v *pageViewer) get(path string, dest any) bool {
	r := httptest.NewRequestWithContext(v.t.Context(), http.MethodGet, path, nil)
	// Only the two diagnostic phases are shorter than the page cache TTL.
	// Use the browser's explicit refresh on both arms to exercise the pools.
	if v.manual {
		r.Header.Set("Cache-Control", "no-cache")
	}
	response := callWeb(v.handler, r, v.cookies[v.index])
	return response.Code == http.StatusOK && json.Unmarshal(response.Body.Bytes(), dest) == nil
}

func (v *pageViewer) configuration(version *uint64) bool {
	if pageClient == "workbench" {
		var config struct {
			Stations []stationView
			Prompt   string
			Config   *uint64
		}
		if !v.get("/api/workbench/config", &config) || config.Config == nil || version != nil && *config.Config != *version {
			return false
		}
		v.state.Stations, v.state.Prompt = config.Stations, config.Prompt
	}
	ids := map[int64]bool{}
	for _, station := range v.state.Stations {
		for _, group := range station.Groups {
			ids[group.ID] = true
		}
	}
	return v.state.Prompt != "" && len(v.state.Stations) == 2 && ids[v.trafficGroup] && ids[v.target.GroupID]
}

func (v *pageViewer) refresh(force bool, ranking <-chan bool) bool {
	if pageClient == "state" {
		v.state = benchmarkState{}
		return v.get("/api/state", &v.state) && v.configuration(nil)
	}
	prev := v.versions
	var cur pageVersions
	if !v.get("/api/workbench/changes", &cur) {
		return false
	}
	if cur.Config == nil || cur.Reviews == nil || cur.Works == nil || cur.Revision == nil || cur.Runs == nil {
		return false
	}
	v.versions, v.active = cur, cur.Runs
	if force || prev.Config == nil || *prev.Config != *cur.Config {
		if !v.configuration(cur.Config) {
			return false
		}
	} else if *prev.Works == *cur.Works && *prev.Reviews == *cur.Reviews {
		return true
	}
	var filter struct {
		Failed, Archived []json.RawMessage
		Models           []string
	}
	if !v.get("/api/workbench/filter", &filter) || filter.Failed == nil || len(filter.Failed) != 0 || filter.Archived == nil || len(filter.Archived) != 0 {
		return false
	}
	for _, model := range []string{trafficModel, trafficSlow, v.target.Model} {
		if !slices.Contains(filter.Models, model) {
			return false
		}
	}
	// On paged entry the browser waits for both the workbench filters and
	// the ranking directory before requesting the visible groups' works.
	if v.paged && ranking != nil && !<-ranking {
		return false
	}
	var summary struct {
		benchmarkState
		Groups []detectionConclusion
	}
	if !v.get(fmt.Sprintf("/api/workbench/summary?groups=%d,%d", v.trafficGroup, v.target.GroupID), &summary) || len(summary.Runs) != 2 || len(summary.Groups) != 2 {
		return false
	}
	v.state.Runs, v.state.DetectionConclusions, v.groups = summary.Runs, summary.DetectionConclusions, summary.Groups
	return true
}

func (v *pageViewer) render(works int, latest, task int64) (progress, visible, ok bool) {
	active := v.active
	if pageClient == "state" {
		if len(v.state.Runs) != works {
			return
		}
		for _, run := range v.state.Runs {
			if run.Status != "success" {
				active = append(active, run)
			}
		}
	}
	if len(active) > 0 {
		if len(active) != 1 || task == 0 {
			return
		}
		run := active[0]
		if pageRun(run, v.target, task, "running") {
			progress = run.Metrics != nil && run.Metrics.Characters > 0
		} else if !pageRun(run, v.target, task, "queued") {
			return
		}
	} else if task != 0 {
		latest = task
		visible = true
	}
	if !slices.ContainsFunc(v.state.Runs, func(run runView) bool { return pageRun(run, v.target, latest, "success") }) {
		return
	}
	pending := func(c detectionConclusion) bool {
		return c.GroupID == v.target.GroupID && c.LatestWorkID == latest && c.Pending && c.Judgment == nil
	}
	if pageClient == "workbench" && !slices.ContainsFunc(v.groups, pending) {
		return
	}
	cs := v.state.DetectionConclusions
	if len(cs) != 3 || !slices.ContainsFunc(cs, func(c detectionConclusion) bool { return c.detectionTarget == v.target && pending(c) }) {
		return
	}
	for _, model := range []string{trafficModel, trafficSlow} {
		if !slices.ContainsFunc(cs, func(c detectionConclusion) bool {
			return c.GroupID == v.trafficGroup && c.Model == model && c.Judgment != nil && *c.Judgment == "pass" && !c.Pending
		}) {
			return
		}
	}
	return progress, visible, true
}

// The workload seeds 15,999 successful requests 37 seconds apart and a
// simultaneous generation-source on A. Match moving cutoffs, including a
// Beijing midnight or the last sample aging out during a long window.
func (p *pageReplay) historySince(from time.Time) int64 {
	if from.After(p.newest) {
		return 0
	}
	return min(15999, 1+int64(p.newest.Sub(from)/(37*time.Second)))
}

func (v *pageViewer) completedSince(from time.Time) (samples, withOutput int64) {
	n := v.historySince(from.Add(-time.Second))
	withOutput = (n + 1 - int64(v.index)) / 2
	samples = withOutput
	if n > 0 && v.index == 0 {
		samples++
	}
	return
}

type pageLive struct {
	AsOf      time.Time `json:"as_of"`
	RPM, TPM  *int64
	CacheRate *float64 `json:"cache_rate"`
	Output    struct {
		Samples *int64
		Average json.RawMessage `json:"average_tps"`
	} `json:"output_tps"`
	Duration struct {
		Samples *int64
		Average json.RawMessage `json:"average_ms"`
	}
}

func (l pageLive) valid(rpm, speed, duration int64) bool {
	metric := func(count *int64, raw json.RawMessage, samples int64, want float64) bool {
		var value *float64
		return count != nil && *count == samples && json.Unmarshal(raw, &value) == nil &&
			(samples == 0 && value == nil || samples > 0 && value != nil && *value == want)
	}
	return !l.AsOf.IsZero() && l.RPM != nil && *l.RPM == rpm && l.TPM != nil && *l.TPM == 0 &&
		l.CacheRate != nil && *l.CacheRate == 0 && metric(l.Output.Samples, l.Output.Average, speed, 100) &&
		metric(l.Duration.Samples, l.Duration.Average, duration, 1000)
}

func (v *pageViewer) home() bool {
	if v.live {
		// Trend, latency samples and cache analysis are dialog-only reads.
		var live pageLive
		if !v.get("/api/codex/overview/live?scope=current&minutes=5", &live) {
			return false
		}
		rpm, _ := v.completedSince(live.AsOf.Add(-time.Minute))
		duration, speed := v.completedSince(live.AsOf.Add(-5 * time.Minute))
		if !live.valid(rpm, speed, duration) {
			return false
		}
	} else if !v.legacyHome() {
		return false
	}
	var period struct {
		codexPeriodResult
		AsOf time.Time `json:"as_of"`
	}
	if !v.get("/api/codex/overview/period?scope=all&period=today&granularity=auto", &period) || period.Period != "today" || period.From == nil || period.To == nil || !period.From.Before(*period.To) || len(period.Trend) == 0 || v.live && !period.AsOf.Equal(*period.To) {
		return false
	}
	beijing := period.To.In(time.FixedZone("UTC+8", 8*60*60))
	if !period.From.Equal(time.Date(beijing.Year(), beijing.Month(), beijing.Day(), 0, 0, 0, 0, beijing.Location())) {
		return false
	}
	var total int64
	for _, bucket := range period.Trend {
		total += bucket.Requests
	}
	want := v.historySince(*period.From)
	if want > 0 {
		want++
	}
	return total == want && total == period.Requests.Total && total == period.Requests.Success && total == period.Estimated+period.Unestimated
}

func (v *pageViewer) legacyHome() bool {
	var overview codexOverview
	if !v.get("/api/codex/overview?scope=current", &overview) || overview.AsOf.IsZero() || overview.Total != [2]int64{8001, 7999}[v.index] || len(overview.Requests) != 10 || len(overview.Trend) != 60 {
		return false
	}
	for _, request := range overview.Requests {
		if request.Node == nil || *request.Node != v.nodes[v.index].workspace.node {
			return false
		}
	}
	var rpm int64
	for _, minute := range overview.Trend {
		if minute.Minute.IsZero() {
			return false
		}
		rpm += minute.RPM
	}
	rolling, _ := v.completedSince(overview.AsOf.Add(-time.Minute))
	if rpm == 0 || overview.RPM != rolling || overview.TPM != "0" {
		return false
	}
	for _, kind := range []string{"duration", "output_tps"} {
		var latency codexLatencyResult
		if !v.get("/api/codex/overview/latency?scope=current&minutes=5&kind="+kind, &latency) || latency.Minutes != 5 || latency.Kind != kind || latency.Requests == nil || latency.Samples != int64(len(latency.Requests)) {
			return false
		}
		// Legacy latency has no as_of. The five-minute cutoff can cross a
		// completion between the overview snapshot and this response.
		upper, upperSpeed := v.completedSince(overview.AsOf.Add(-5 * time.Minute))
		lower, lowerSpeed := v.completedSince(time.Now().Add(-5 * time.Minute))
		avg, want := latency.Average, 1000.0
		if kind == "output_tps" {
			avg, want = latency.AverageTPS, 100
			lower, upper = lowerSpeed, upperSpeed
		}
		if latency.Samples < lower || latency.Samples > upper || (avg == nil) != (latency.Samples == 0) || avg != nil && *avg != want {
			return false
		}
	}
	var cache codexCacheResult
	if !v.get("/api/codex/overview/cache?scope=current&minutes=15&page=1&page_size=3", &cache) || cache.AsOf.IsZero() || len(cache.Trend) != 16 {
		return false
	}
	requests, _ := v.completedSince(cache.AsOf.Add(-15 * time.Minute))
	return requests > 0 && cache.Summary.Requests == requests && cache.Summary.CacheRate != nil && *cache.Summary.CacheRate == 0
}

type pageBoundary struct {
	Page     int
	Size     int `json:"page_size"`
	Total    int64
	Snapshot string
	AsOf     time.Time `json:"as_of"`
}

func (p pageBoundary) valid(total int64) bool {
	return p.Page == 1 && p.Size == 10 && p.Total == total && p.Snapshot != "" && !p.AsOf.IsZero()
}

func (v *pageViewer) ranking() bool {
	path := "/api/group-rankings?period=7d&exclude_failed=true"
	if v.paged {
		path += "&page=1&page_size=10"
	}
	var ranking struct {
		pageBoundary
		Groups []struct {
			GroupID       int64 `json:"group_id"`
			Total         int64
			DirectoryOnly bool `json:"directory_only"`
			Snapshot      string
		}
	}
	if !v.get(path, &ranking) {
		return false
	}
	// The original client appends the configured non-relay group itself.
	if v.paged && (!ranking.valid(2) || len(ranking.Groups) != 2) || !v.paged && len(ranking.Groups) != 1 {
		return false
	}
	var ranked, directory bool
	for _, g := range ranking.Groups {
		if g.GroupID == v.trafficGroup && g.Total == 15999 && !g.DirectoryOnly && (!v.paged || g.Snapshot != "") {
			ranked = true
		}
		if g.GroupID == v.target.GroupID && g.DirectoryOnly {
			directory = true
		}
	}
	return ranked && directory == v.paged
}

func (v *pageViewer) history() bool {
	path := "/api/codex/requests?page=1&page_size=10"
	if v.paged {
		path += "&summary=1"
	}
	var list struct {
		pageBoundary
		Requests []struct {
			ID, Status, Model string
			Node              *string
			Summary           bool
			GroupID           int64 `json:"group_id"`
		}
	}
	if !v.get(path, &list) || list.Page != 1 || list.Size != 10 || list.Total != 16000 || len(list.Requests) != 10 || v.paged && !list.valid(16000) {
		return false
	}
	// Summaries need not expose a hostname. The ordered IDs prove both nodes
	// are present even when the detail projection is deliberately omitted.
	for i, r := range list.Requests {
		n := max(0, i-1)
		id, group, model := fmt.Sprintf("history-%08d", n), v.trafficGroup, trafficModel
		if i == 1 {
			id, group, model = "generation-source", v.target.GroupID, v.target.Model
		}
		if r.ID != id || r.GroupID != group || r.Model != model || r.Status != "success" || r.Summary != v.paged ||
			(!v.paged || r.Node != nil) && (r.Node == nil || *r.Node != v.nodes[n%2].workspace.node) {
			return false
		}
	}
	return true
}

type pageChannel struct {
	GroupID           int64 `json:"group_id"`
	Requests, Success int64
	Snapshot          string
}

func (v *pageViewer) channels(at time.Time) bool {
	at = at.UTC().Truncate(time.Millisecond)
	from := at.Add(-30 * time.Minute)
	path := "/api/codex/channel-stats?from=" + from.Format(time.RFC3339Nano) + "&to=" + at.Format(time.RFC3339Nano)
	if v.paged {
		path = "/api/codex/channel-stats?minutes=30&page=1&page_size=10"
	}
	var stats struct {
		pageBoundary
		From, To time.Time
		Options  []pageChannel
		Channels []pageChannel
		Models   []string
	}
	if !v.get(path, &stats) || len(stats.Channels) != 2 || !slices.Contains(stats.Models, trafficModel) || !slices.Contains(stats.Models, v.target.Model) {
		return false
	}
	if v.paged {
		if !stats.valid(2) || len(stats.Options) != 2 || stats.To.Sub(stats.From) != 30*time.Minute || !stats.To.Equal(stats.AsOf) {
			return false
		}
		from = stats.From
	}
	matches := func(group, requests int64) bool {
		if v.paged && !slices.ContainsFunc(stats.Options, func(c pageChannel) bool { return c.GroupID == group }) {
			return false
		}
		return slices.ContainsFunc(stats.Channels, func(c pageChannel) bool {
			return c.GroupID == group && c.Requests == requests && c.Success == c.Requests && (!v.paged || c.Snapshot != "")
		})
	}
	return matches(v.trafficGroup, v.historySince(from)) && matches(v.target.GroupID, 1)
}

// Consume SSE in-process. A change schedules a real incremental refresh; the
// planned cross-node checks are never replaced by local notifications.
type pageEvents struct {
	*httptest.ResponseRecorder
	changes                 chan uint64
	ready, changed, invalid bool
	revision                uint64
}

func (s *pageEvents) Flush() {
	s.ResponseRecorder.Flush()
	frame, complete := strings.CutSuffix(s.Body.String(), "\n\n")
	s.Body.Reset()
	if !complete {
		s.invalid = true
		return
	}
	if s.changes == nil {
		if !s.ready {
			s.ready = pageSnapshot(frame)
			s.invalid = !s.ready
		} else if !strings.HasPrefix(frame, ":") {
			s.invalid = true
		}
		return
	}
	name, data, ok := strings.Cut(frame, "\ndata: ")
	var rev uint64
	if !ok || data == "null" || json.Unmarshal([]byte(data), &rev) != nil || rev < s.revision {
		s.invalid = true
		return
	}
	switch {
	case !s.ready && name == "event: ready":
		s.ready = true
	case s.ready && name == "event: heartbeat":
	case s.ready && name == "event: change" && rev > s.revision:
		s.changed = true
		select {
		case s.changes <- rev:
		default:
			s.invalid = true
		}
	default:
		s.invalid = true
	}
	s.revision = rev
}

func (v *pageViewer) subscribe(begin, end time.Time, groups, generating bool, times *trafficTimings) {
	start := times.begin()
	ctx, cancel := context.WithDeadline(v.t.Context(), end)
	defer cancel()
	s := &pageEvents{ResponseRecorder: httptest.NewRecorder()}
	path := "/api/codex/active-requests/events?scope=current"
	if groups {
		path = "/api/workbench/events"
		s.changes = v.changes
	}
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
	r.AddCookie(v.cookies[v.index])
	v.nodes[v.index].ServeHTTP(s, r)
	ok := start.Sub(begin) <= 100*time.Millisecond && ctx.Err() == context.DeadlineExceeded &&
		s.Code == http.StatusOK && s.ready && !s.invalid && s.Body.Len() == 0
	times.record(start, ok && (!generating || v.index != 0 || s.changed))
}

func (p *pageReplay) submit() int64 {
	data, _ := json.Marshal(p.target)
	response := callWeb(p.nodes[0], newWebJSON("/api/detection/runs", string(data)), p.cookies[0])
	id, err := acceptedGenerationID(response.Body.Bytes())
	if response.Code != http.StatusAccepted || err != nil || id <= p.latest {
		p.t.Fatal("generation was not accepted exactly once")
	}
	return id
}

// Mixed views share a schedule, not a navigation sequence. Only the group
// refresh mutates viewer state. Join every read, including after a failure.
func (v *pageViewer) mixedRound(at time.Time, work *pageWork, count func(*int, bool) bool) bool {
	page := &work.Page
	var components sync.WaitGroup
	var ranked, home, list, channels bool
	directory := make(chan bool, 1) // Legacy state and failed refreshes need not receive.
	components.Go(func() {
		ranked = count(&page.Rankings, v.ranking())
		directory <- ranked
	})
	components.Go(func() { home = count(&page.Home, v.home()) })
	components.Go(func() { list = count(&page.Lists, v.history()) })
	components.Go(func() { channels = count(&page.Channels, v.channels(at)) })
	groups := v.refresh(true, directory)
	if groups {
		_, _, groups = v.render(page.Works, v.latest, 0)
		count(&page.Groups, groups)
	}
	components.Wait()
	return groups && ranked && home && list && channels
}

func (p *pageReplay) watchPage(scenario string, duration time.Duration, handlers [2]http.Handler) pageWork {
	mix := scenario == "view-mix"
	home, groups := scenario == "home" || mix, scenario != "home"
	generating := scenario == "group-generating"
	smoke := duration < 10*time.Second
	interval := 5 * time.Second
	if pageClient == "workbench" {
		interval = 30 * time.Second
	}
	if home {
		interval = 15 * time.Second
	}
	if generating {
		interval = 2 * time.Second
	}
	delay := 7 * time.Second
	if smoke {
		delay = duration - 2*time.Second
		if duration == 2*time.Second {
			delay = 1500 * time.Millisecond
		}
	}
	p.delay.Store(int64(delay))
	before := p.snapshot()
	if before.queued != 0 {
		p.t.Fatal("unexpected billing jobs before page replay")
	}
	var result pageWork
	page := &result.Page
	page.Client, page.Overview, page.History = pageClient, pageOverview, pageHistory
	page.Fixture, page.Works = pageFixture, before.generated
	result.History, result.BacklogBefore = before.terminal, p.backlog()
	var reads, streams trafficTimings
	var subscriptions sync.WaitGroup
	var viewers [2]*pageViewer
	start := time.Now()
	end := start.Add(duration)
	for index := range viewers {
		v := &pageViewer{pageReplay: p, index: index, handler: handlers[index], manual: smoke,
			live: pageOverview == "live", paged: pageHistory == "paged"}
		viewers[index] = v
		if groups && pageClient == "workbench" {
			v.changes = make(chan uint64, 64)
			subscriptions.Go(func() { v.subscribe(start, end, true, generating, &streams) })
		}
		if home {
			subscriptions.Go(func() { v.subscribe(start, end, false, false, &streams) })
		}
	}
	waitUntil := func(at time.Time) {
		for time.Now().Before(at) {
			var index int
			var revision uint64
			select {
			case <-time.After(time.Until(at)):
				return
			case revision = <-viewers[0].changes:
				index = 0
			case revision = <-viewers[1].changes:
				index = 1
			}
			time.Sleep(min(100*time.Millisecond, time.Until(at)))
			v := viewers[index]
			if v.versions.Revision == nil || *v.versions.Revision < revision {
				if !v.refresh(false, nil) || *v.versions.Revision < revision {
					p.t.Fatal("workbench event did not refresh")
				}
			}
		}
	}
	var task int64
	var progress, visible [2]bool
	var rounds []time.Time
	for at := start; at.Before(end); at = at.Add(interval) {
		rounds = append(rounds, at)
	}
	if generating && duration == 2*time.Second {
		// Observe the one-second progress flush and then the terminal card,
		// even in the shortest phase. A mere running flag is not progress.
		rounds = append(rounds, start.Add(1250*time.Millisecond), start.Add(1850*time.Millisecond))
	}
	var rankings sync.WaitGroup
	defer rankings.Wait() // Also join before closing nodes on a failed submit or event refresh.
	var mu sync.Mutex
	for tick, at := range rounds {
		waitUntil(at)
		if generating && tick%5 == 0 {
			page.MaxLagMS = max(page.MaxLagMS, time.Since(at).Milliseconds())
			if task != 0 {
				p.latest = task
			}
			task = p.submit()
			result.Due++
			progress, visible = [2]bool{}, [2]bool{}
			atCheck := at.Add(350 * time.Millisecond)
			waitUntil(atCheck)
		}
		var round sync.WaitGroup
		for index, v := range viewers {
			round.Go(func() {
				began := reads.begin()
				count := func(n *int, ok bool) bool {
					if ok {
						mu.Lock()
						*n++
						mu.Unlock()
					}
					return ok
				}
				mu.Lock()
				page.MaxLagMS = max(page.MaxLagMS, began.Sub(at).Milliseconds())
				mu.Unlock()
				if mix {
					reads.record(began, v.mixedRound(at, &result, count))
					return
				}
				ok := true
				if groups || tick == 0 {
					if groups || pageClient == "state" {
						ok = v.refresh(false, nil) && (groups || len(v.state.Runs) == page.Works)
					} else {
						ok = v.configuration(nil)
					}
				}
				if groups && ok {
					seen, done, valid := v.render(page.Works+result.Due, p.latest, task)
					ok = count(&page.Groups, valid)
					if seen && !progress[index] {
						progress[index] = count(&page.Progress, true)
					}
					if done && !visible[index] {
						visible[index] = count(&page.Visible, true)
					}
				}
				if home {
					ok = count(&page.Home, v.home()) && ok
				}
				if generating && tick == 0 {
					// The browser does not block progress polls on the initial ranking.
					// Its result and latency still belong to this first round.
					rankings.Go(func() {
						reads.record(began, count(&page.Rankings, v.ranking()) && ok)
					})
					return
				}
				if groups && tick == 0 {
					ok = count(&page.Rankings, v.ranking()) && ok
				}
				reads.record(began, ok)
			})
		}
		round.Wait()
	}
	if task != 0 {
		p.latest = task
	}
	waitUntil(end)
	rankings.Wait()
	result.WatchMS = time.Since(start).Milliseconds()
	stop := time.Now()
	result.BacklogAtStop = p.backlog()
	subscriptions.Wait()
	result.BacklogAfter = p.backlog()
	result.Drained = result.BacklogAfter == 0
	result.DrainMS = time.Since(stop).Milliseconds()
	for _, node := range p.nodes {
		select {
		case <-node.workspace.lost():
			p.t.Fatal("page node lost working session")
		default:
		}
	}
	after := p.snapshot()
	result.Terminal, result.TerminalErrors = after.terminal-before.terminal, after.failed-before.failed
	result.Generated, result.GenerationErrors = after.generated-before.generated, after.generationErrors-before.generationErrors
	result.Queued, result.Matched = after.queued-before.queued, after.matched-before.matched
	page.Calls = int(p.calls.Swap(0))
	result.Workspace, result.Subscriptions = reads.summary(), streams.summary()
	finishPageBilling(p.trafficWorkload, &result.trafficWork)
	return result
}
