package relaygauge

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"testing/synctest"
	"time"
)

func historyReader(t *testing.T, s *store) func(string, bool, int, any) {
	t.Helper()
	h := newHandler(s, false)
	admin := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	return func(path string, refresh bool, code int, out any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if refresh {
			req.Header.Set("Cache-Control", "no-cache")
		}
		w := callWeb(h, req, admin)
		if w.Code != code {
			t.Fatalf("%s: status %d, want %d", req.URL.Path, w.Code, code)
		}
		if out != nil {
			if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestHistorySummarySnapshotMySQL(t *testing.T) {
	s, db := openRelayTestStore(t)
	at := time.Now().UTC().Add(-time.Minute)
	if _, err := db.Exec(`INSERT INTO codex_relay_requests(id,model,group_name,started_at,status,error) VALUES
 ('a','m','g',?,'running',NULL),('b','m','g',?,'success',NULL),('z','m','g',?,'error','diagnosis')`, at, at, at); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO codex_relay_request_costs(request_id,estimate_amount,currency) VALUES('z','0','USD')`); err != nil {
		t.Fatal(err)
	}
	get := historyReader(t, s)
	const path = "/api/codex/requests?summary=1&page_size=1"
	var page struct {
		Snapshot string
		Total    int
		Requests []map[string]any
	}
	get(path, false, 200, &page)
	if page.Total != 2 || page.Snapshot == "" || len(page.Requests) != 1 || page.Requests[0]["id"] != "z" {
		t.Fatal("missing bounded first page")
	}
	if _, ok := page.Requests[0]["error"]; ok || page.Requests[0]["estimate"].(map[string]any)["amount"] != "0" {
		t.Fatal("summary must omit diagnostics but retain valid zero")
	}
	var detail codexRelayRequestView
	get("/api/codex/requests?id=z", false, 200, &detail)
	if detail.Error != "diagnosis" {
		t.Fatal("detail unavailable")
	}
	get("/api/codex/requests?id=z&scope=current", false, 404, nil)
	get("/api/codex/requests?id=a", false, 404, nil)
	s.nodeID = "local-test-node"
	if _, err := db.Exec(`INSERT INTO codex_relay_request_nodes(request_id,node_id) VALUES('b',?)`, s.nodeID); err != nil {
		t.Fatal(err)
	}
	var local struct {
		Total    int
		Requests []requestSummary
	}
	get(path+"&scope=current", false, 200, &local)
	if local.Total != 1 || len(local.Requests) != 1 || local.Requests[0].ID != "b" || local.Requests[0].InputStatus == nil || *local.Requests[0].InputStatus != "missing" {
		t.Fatal("node-scoped history must preserve missing usage and exclude unknown owners")
	}
	next := path + "&page=2&snapshot=" + url.QueryEscape(page.Snapshot)
	get(next, false, 200, &page)
	if page.Requests[0]["id"] != "b" {
		t.Fatal("unstable tie")
	}
	get(next+"&status=error", false, 409, nil)
	if _, err := db.Exec(`UPDATE codex_relay_requests SET status='disconnected' WHERE id='a'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO codex_relay_interruptions(request_id) VALUES ('a')`); err != nil {
		t.Fatal(err)
	}
	get(next, false, 409, nil)
	get(path, false, 200, &page)
	if page.Total != 2 {
		t.Fatal("ordinary re-read missed short cache")
	}
	get(path, true, 200, &page)
	if page.Total != 3 {
		t.Fatal("refresh missed recovered interruption")
	}
}

func TestHistoryInterruptionSnapshotMySQL(t *testing.T) {
	s, db := openRelayTestStore(t)
	if _, err := db.Exec(`INSERT INTO codex_relay_requests(id,model,group_name,started_at,status) VALUES
 ('a','m','g',UTC_TIMESTAMP(6),'disconnected'),('b','m','g',UTC_TIMESTAMP(6),'disconnected')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO codex_relay_interruptions(request_id) VALUES ('b')`); err != nil {
		t.Fatal(err)
	}
	get := historyReader(t, s)
	const path = "/api/codex/requests?summary=1&page_size=1"
	var page struct {
		Snapshot string
		Requests []requestSummary
	}
	get(path, false, 200, &page)
	if len(page.Requests) != 1 || page.Requests[0].Status != "interrupted" {
		t.Fatal("missing interruption on first page")
	}
	next := path + "&page=2&snapshot=" + url.QueryEscape(page.Snapshot)
	get(next, false, 200, nil)
	// A late terminal can replace a recovery while another interruption
	// becomes visible. Both status counts stay the same, but not the members.
	if _, err := db.Exec(`UPDATE codex_relay_interruptions SET request_id='a' WHERE request_id='b'`); err != nil {
		t.Fatal(err)
	}
	get(next, false, 409, nil)
}

func TestChannelPageSnapshotMySQL(t *testing.T) {
	s, db := openRelayTestStore(t)
	at := time.Now().UTC().Add(-time.Minute)
	if _, err := db.Exec(`INSERT INTO codex_relay_requests(id,model,group_id,group_name,started_at,status) VALUES
 ('a','m',1,'one',?,'running'),('b','m',1,'one',?,'success'),('z','m',1,'one',?,'error'),('y','m',1,'one',?,'success'),('c','m',2,'two',?,'error'),('old','m',3,'old',?,'success')`, at, at, at, at, at, at.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO codex_relay_request_costs(request_id,estimate_amount,currency) VALUES('z','0','USD'),('y','0.000000000000000000000000000001','CNY')`); err != nil {
		t.Fatal(err)
	}
	get := historyReader(t, s)
	const path = "/api/codex/channel-stats?minutes=30&page_size=1"
	var page struct {
		Snapshot, From, To string
		Total              int
		Channels           []struct {
			Snapshot    string
			Estimates   []codexPeriodEstimate
			Unestimated int `json:"unestimated_requests"`
			Group       int `json:"group_id"`
		}
	}
	get(path, false, 200, &page)
	if page.Total != 2 || len(page.Channels) != 1 || page.Channels[0].Group != 1 || page.Snapshot == "" || page.Channels[0].Snapshot == "" {
		t.Fatal("missing bounded channel page")
	}
	one := page.Channels[0]
	if one.Unestimated != 1 || len(one.Estimates) != 2 || one.Estimates[0].Amount != "0.000000000000000000000000000001" || one.Estimates[1].Amount != "0" {
		t.Fatal("currency totals lost precision or mixed zero and missing")
	}
	q := url.Values{"from": {page.From}, "to": {page.To}, "snapshot": {one.Snapshot}, "station_id": {"0"}, "group_id": {"1"}, "summary": {"1"}, "page_size": {"1"}}
	next := path + "&page=2&snapshot=" + url.QueryEscape(page.Snapshot)
	get(next, false, 200, &page)
	if len(page.Channels) != 1 || page.Channels[0].Group != 2 {
		t.Fatal("wrong second channel")
	}
	const drill = "/api/codex/channel-requests?"
	var items codexChannelRequestsResult
	get(drill+q.Encode(), false, 200, &items)
	if !items.HasMore || len(items.Requests) != 1 || items.Requests[0].ID != "z" {
		t.Fatal("wrong cursor page")
	}
	q.Set("before_id", "z")
	q.Set("before_time", items.Requests[0].StartedAt)
	get(drill+q.Encode(), false, 200, &items)
	if items.Requests[0].ID != "y" {
		t.Fatal("unstable tie")
	}
	if _, err := db.Exec(`INSERT INTO codex_cache_estimates(request_id,basis,calculated_at) VALUES('y','{"version":2,"amount":"0.0123"}',UTC_TIMESTAMP(6))`); err != nil {
		t.Fatal(err)
	}
	get(drill+q.Encode(), false, 409, nil)
	get(next, false, 409, nil)
	get(path, true, 200, &page)
	if page.Channels[0].Estimates[0].Amount != "0.0123" || page.Channels[0].Unestimated != 1 {
		t.Fatal("backfill must replace the estimate exactly once")
	}
	q.Set("snapshot", page.Channels[0].Snapshot)
	q.Set("from", page.From)
	q.Set("to", page.To)
	next = path + "&page=2&snapshot=" + url.QueryEscape(page.Snapshot)
	get(drill+q.Encode(), false, 200, &items)
	if _, err := db.Exec(`UPDATE codex_relay_requests SET status='success' WHERE id='a'`); err != nil {
		t.Fatal(err)
	}
	get(drill+q.Encode(), false, 409, nil)
	get(next, false, 409, nil)
}

func TestHistoryRankingPageMySQL(t *testing.T) {
	s, db := openRelayTestStore(t)
	expensive := saveCodexFixtureGroup(t, s, "expensive", "gpt-5")
	cheap := saveCodexFixtureGroup(t, s, "cheap", "gpt-5")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("UPDATE relay_group_quotes SET multiplier=2 WHERE group_id=?", expensive)
	at := time.Now().UTC().Add(-time.Hour)
	exec(`INSERT INTO codex_relay_requests(id,model,group_id,group_name,started_at,status) VALUES
 ('a','gpt-5',?,'cheap',?,'running'),('z','gpt-5',?,'cheap',?,'success'),('old','past',?,'cheap',?,'error')`, cheap, at, cheap, at, cheap, at.AddDate(0, 0, -9))
	get := historyReader(t, s)
	const path = "/api/group-rankings?period=7d&page_size=1"
	var page struct {
		Snapshot, From, To string
		Total              int
		Models             []string
		Groups             []struct {
			Station  int64 `json:"station_id"`
			Group    int64 `json:"group_id"`
			Total    int
			Snapshot string
		}
	}
	get(path, false, 200, &page)
	if page.Total != 2 || len(page.Groups) != 1 || page.Groups[0].Group != cheap || page.Groups[0].Total != 1 || page.Snapshot == "" || len(page.Models) != 2 {
		t.Fatal("ranking must sort all eligible groups before slicing and exclude running/older samples")
	}
	next := path + "&page=2&snapshot=" + page.Snapshot
	row := page.Groups[0]
	q := url.Values{"station_id": {strconv.FormatInt(row.Station, 10)}, "group_id": {strconv.FormatInt(cheap, 10)}, "from": {page.From}, "to": {page.To}, "summary": {"1"}, "snapshot": {row.Snapshot}}
	drill := "/api/group-rankings/requests?" + q.Encode()
	var items channelSummaryPage
	get(drill, false, 200, &items)
	if len(items.Requests) != 1 || items.Requests[0].ID != "z" {
		t.Fatal("drill must match ranked population")
	}
	get(path+"&locate_group="+strconv.FormatInt(expensive, 10), false, 200, &page)
	if page.Groups[0].Group != expensive {
		t.Fatal("missed off-page work target")
	}
	get(path+"&group_ids="+strconv.FormatInt(expensive, 10), false, 200, &page)
	if page.Total != 1 || page.Groups[0].Group != expensive {
		t.Fatal("target subset not applied before paging")
	}
	get(next, false, 200, &page)
	if len(page.Groups) != 1 || page.Groups[0].Group != expensive {
		t.Fatal("wrong second group")
	}
	exec(`UPDATE codex_relay_requests SET status='success' WHERE id='a'`)
	get(next, false, 409, nil)
	get(drill, false, 409, nil)
	get(path, false, 200, &page)
	if page.Groups[0].Total != 2 {
		t.Fatal("stale ranking")
	}
	exec("UPDATE relay_group_quotes SET multiplier=0 WHERE group_id=?", expensive)
	get(path+"&snapshot="+page.Snapshot, false, 409, nil)
	get(path, false, 200, &page)
	if page.Groups[0].Group != expensive {
		t.Fatal("stale quote")
	}
	judged := saveCodexRouteTestWork(t, db, cheap, "gpt-4.1", "2026-01-01T00:00:00Z")
	if err := s.saveDetectionJudgment(judged, "fail"); err != nil {
		t.Fatal(err)
	}
	get(path+"&exclude_failed=true", false, 200, &page)
	if page.Total != 1 || page.Groups[0].Group != expensive {
		t.Fatal("latest cross-model judgment must control group visibility before paging")
	}
}

func TestHistoryReadCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cache workspaceReadCache
		for path, ttl := range map[string]time.Duration{"/api/codex/requests?summary=1&page=1": 5 * time.Second, "/api/codex/channel-stats?minutes=30&page=1": 15 * time.Second} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			release := make(chan struct{})
			first := pendingOverviewRead(&cache, req, func(w http.ResponseWriter, r *http.Request) { <-release; overviewSample(1)(w, r) })
			peer := pendingOverviewRead(&cache, req, overviewSample(2))
			close(release)
			requireSample(t, <-first, 1)
			requireSample(t, <-peer, 1)
			read := func(path string, n int) *httptest.ResponseRecorder {
				return overviewRead(&cache, httptest.NewRequest(http.MethodGet, path, nil), overviewSample(n))
			}
			requireSample(t, read(path, 3), 1)
			requireSample(t, read(path+"&page_size=20", 4), 4)
			time.Sleep(ttl)
			requireSample(t, read(path, 5), 5)
			req.Header.Set("Cache-Control", "no-cache")
			requireSample(t, overviewRead(&cache, req, overviewSample(6)), 6)
			requireSample(t, read(path, 7), 6)
		}
		for _, path := range []string{"/api/codex/requests?summary=1&id=x", "/api/codex/requests?summary=1&snapshot=x", "/api/codex/channel-stats?page=2&snapshot=x", "/api/group-rankings?page=1"} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			requireSample(t, overviewRead(&cache, req, overviewSample(1)), 1)
			requireSample(t, overviewRead(&cache, req, overviewSample(2)), 2)
		}
	})
}

func TestHistoryRankingIncrementalMySQL(t *testing.T) {
	s, db := openRelayTestStore(t)
	group := saveCodexFixtureGroup(t, s, "incremental", "gpt-5", "gpt-4.1")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	to := time.Now().UTC().Truncate(time.Hour).Add(-time.Minute)
	since := to.AddDate(0, 0, -7)
	exec(`INSERT INTO codex_relay_requests(id,model,group_id,group_name,started_at,status) VALUES
 ('early','past',?,'g',?,'success'),('end','gpt-5',?,'g',?,'success'),('start','gpt-4.1',?,'g',?,'success'),('pending','gpt-5',?,'g',?,'running'),('full','gpt-5',?,'g',?,'error')`, group, since.Add(-time.Hour), group, to, group, since, group, since.Add(time.Hour), group, since.Add(2*time.Hour))
	// Identical economic inputs count twice; a different cache price is a
	// separate tier, and an inconsistent standard amount must stay excluded.
	for _, id := range []string{"repeat-a", "repeat-b", "tier", "invalid"} {
		exec(`INSERT INTO codex_relay_requests(id,model,group_id,group_name,started_at,status) VALUES (?, 'gpt-5', ?, 'g', ?, 'success')`, id, group, since.Add(2*time.Hour))
		exec(`INSERT INTO codex_relay_request_details(request_id,protocol,node,input_tokens,output_tokens,cached_tokens) VALUES (?,'responses','test',1000,100,200)`, id)
		exec(`INSERT INTO codex_relay_request_costs(request_id,currency,input_price_per_million,output_price_per_million,standard_amount) VALUES (?,'USD',5,30,IF(?='invalid','9','0.008'))`, id, id)
		exec(`INSERT INTO codex_cache_estimates(request_id,basis,calculated_at) VALUES (?,JSON_OBJECT('version',2,'cached_price',IF(?='tier','2','0.5')),UTC_TIMESTAMP(6))`, id, id)
	}
	rankingMigration(t, db, "install")
	drainRanking(t, db)
	exec("UPDATE group_ranking_meta SET serving=1")
	filter := rankingFilter{codexChannelFilter: codexChannelFilter{from: since, to: to, page: &HistoryPage{Page: 1, PageSize: 10}, inferStationFromGroup: true}}
	read := func(want int64) {
		t.Helper()
		fast, err := queryRankings(t.Context(), db, filter, true)
		if err != nil {
			t.Fatal(err)
		}
		slow, err := queryRankings(t.Context(), db, filter, false)
		if err != nil || !sameRankings(slow, fast) || len(fast.Models) != 3 || len(fast.Groups) != 1 || fast.Groups[0].Total != want || fast.Groups[0].EstimatedCount != 3 || slow.Groups[0].EstimatedCount != 3 {
			t.Fatalf("inconsistent boundary or overlay: %v", err)
		}
	}
	read(6)
	// The partial first hour still has its facts. A missing hourly key must
	// not silently drop that model when the remaining keys are merged.
	first := since.Truncate(time.Hour)
	move := "UPDATE group_ranking_hourly SET bucket=? WHERE bucket=?"
	exec(move, first.Add(-24*time.Hour), first)
	if _, err := queryRankings(t.Context(), db, filter, true); !errors.Is(err, errRankingPending) {
		t.Fatalf("missing first hour must not omit the boundary model: %v", err)
	}
	exec(move, first, first.Add(-24*time.Hour))
	exec("UPDATE codex_relay_requests SET status='disconnected' WHERE id='pending'")
	exec("INSERT INTO codex_relay_interruptions(request_id) VALUES ('pending')")
	read(7)
	drainRanking(t, db)
	read(7)
	exec("DELETE FROM group_ranking_hourly WHERE bucket=?", since.Add(2*time.Hour).Truncate(time.Hour))
	if _, err := queryRankings(t.Context(), db, filter, true); !errors.Is(err, errRankingPending) {
		t.Fatalf("missing hour must not rank as zero: %v", err)
	}
	s.rankingSummary = true
	got, err := s.rankings(t.Context(), filter)
	if err != nil || len(got.Groups) != 1 || got.Groups[0].Total != 7 || got.Groups[0].EstimatedCount != 3 {
		t.Fatal("detail fallback lost samples")
	}
}

func TestHistoryRankingSnapshotMySQL(t *testing.T) {
	s, db := openRelayTestStore(t)
	group := saveCodexFixtureGroup(t, s, "ranked", "gpt-5")
	other := saveCodexFixtureGroup(t, s, "other", "gpt-5")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO codex_relay_requests(id,model,group_id,group_name,started_at,status) VALUES
 ('a','gpt-5',?,'ranked',UTC_TIMESTAMP(6),'error'),('b','gpt-5',?,'ranked',UTC_TIMESTAMP(6),'running'),
 ('z','gpt-5',?,'ranked',UTC_TIMESTAMP(6),'success'),('pending','gpt-5',?,'other',UTC_TIMESTAMP(6),'running')`, group, group, group, other)
	exec(`INSERT INTO codex_relay_request_costs(request_id,estimate_amount,currency) VALUES ('z','0','USD')`)
	rankingMigration(t, db, "install")
	drainRanking(t, db)
	exec("UPDATE group_ranking_meta SET serving=1")
	s.rankingSummary = true
	get := historyReader(t, s)
	const path = "/api/group-rankings?period=7d&page_size=1&exclude_failed=true"
	var next, drill string
	read := func(last string) {
		t.Helper()
		var page groupRankings
		get(path+"&locate_group="+strconv.FormatInt(group, 10), false, 200, &page)
		if page.Total != 2 || len(page.Groups) != 1 || page.Groups[0].GroupID != group || page.Groups[0].Total != 2 {
			t.Fatal("wrong ranked population")
		}
		row := page.Groups[0]
		next = path + "&page=" + strconv.Itoa(3-page.Page) + "&snapshot=" + page.Snapshot
		var second groupRankings
		get(next, false, 200, &second)
		if len(second.Groups) != 1 || second.Groups[0].GroupID != other || second.Groups[0].Total != 0 {
			t.Fatal("in-flight request leaked into ranking")
		}
		params := func(g groupRanking) url.Values {
			return url.Values{
				"station_id": {strconv.FormatInt(g.StationID, 10)}, "group_id": {strconv.FormatInt(g.GroupID, 10)},
				"from": {page.From}, "to": {page.To}, "snapshot": {g.Snapshot},
				"summary": {"1"}, "page_size": {"1"}, "exclude_failed": {"true"},
			}
		}
		const requests = "/api/group-rankings/requests?"
		var items channelSummaryPage
		get(requests+params(second.Groups[0]).Encode(), false, 200, &items)
		if len(items.Requests) != 0 {
			t.Fatal("in-flight request leaked into drill-down")
		}
		q := params(row)
		get(requests+q.Encode(), false, 200, &items)
		if !items.HasMore || len(items.Requests) != 1 || items.Requests[0].ID != "z" {
			t.Fatal("wrong first ranked request")
		}
		q.Set("before_id", "z")
		q.Set("before_time", items.Requests[0].StartedAt)
		drill = requests + q.Encode()
		get(drill, false, 200, &items)
		if items.HasMore || len(items.Requests) != 1 || items.Requests[0].ID != last {
			t.Fatal("wrong last ranked request")
		}
	}
	read("a")
	// Same total, status distribution and newest request, different member.
	exec(`DELETE FROM codex_relay_requests WHERE id='a'`)
	exec(`UPDATE codex_relay_requests SET status='error' WHERE id='b'`)
	get(next, false, 409, nil)
	get(drill, false, 409, nil)
	read("b")
	// A backfill can change the pricing basis without changing the amount.
	exec(`INSERT INTO codex_cache_estimates(request_id,basis,calculated_at) VALUES ('z','{"version":2,"amount":"0"}',UTC_TIMESTAMP(6))`)
	get(next, false, 409, nil)
	get(drill, false, 409, nil)
	read("b")
	drainRanking(t, db)
	get(next, false, 200, nil)
	get(drill, false, 200, nil)

	// A pre-upgrade v2 worker can rewrite an hour without row digests.
	// Switching to live verification must keep the current snapshot valid.
	exec(`UPDATE group_ranking_hourly SET data=JSON_OBJECT(
 CONCAT('{"Group":',?,',"Station":0,"HasStation":false,"Model":"gpt-5"}'),JSON_OBJECT('Total',2,'Success',1,'Failed',1),
 CONCAT('{"Group":',?,',"Station":0,"HasStation":false,"Model":"gpt-5"}'),JSON_OBJECT('Total',1))`, group, other)
	get(next, false, 200, nil)
	get(drill, false, 200, nil)

	// Rebuild with the current worker. An interruption can be marked
	// separately from the request table even after the queue drains.
	exec("UPDATE group_ranking_meta SET price_epoch=price_epoch+1")
	exec(`UPDATE codex_relay_requests SET status='disconnected' WHERE id='b'`)
	drainRanking(t, db)
	read("b")
	exec(`INSERT INTO codex_relay_interruptions(request_id) VALUES ('b')`)
	get(next, false, 409, nil)
	get(drill, false, 409, nil)
	read("b")
}
