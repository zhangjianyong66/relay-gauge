package relaygauge

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"relaygauge/internal/dbtraffic"
)

func TestWorkbenchMySQL(t *testing.T) {
	s, db := openRelayTestStore(t)
	var inputs []GroupInput
	for i := 1; i <= 10; i++ {
		inputs = append(inputs, GroupInput{Name: fmt.Sprintf("组合 %d", i), Model: "gpt-5", APIKey: "synthetic"})
	}
	saved, err := s.saveStation(StationInput{Name: "演示", BaseURL: "https://fixture.example/v1", Groups: inputs})
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	group, other := station.Groups[0].ID, station.Groups[1].ID
	h := newHandler(s, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	get := func(path string, status int, out any) {
		t.Helper()
		resp := callWeb(h, httptest.NewRequest(http.MethodGet, path, nil), cookie)
		if resp.Code != status {
			t.Fatalf("%s: status %d, want %d", path, resp.Code, status)
		}
		if out != nil {
			if err := json.Unmarshal(resp.Body.Bytes(), out); err != nil {
				t.Fatal(err)
			}
		}
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	var filter struct {
		Failed   []int64
		Models   []string
		Archived []groupRanking
	}
	get("/api/workbench/filter", 200, &filter)
	if filter.Failed == nil || filter.Models == nil || filter.Archived == nil || len(filter.Failed)+len(filter.Models)+len(filter.Archived) != 0 {
		t.Fatal("empty catalog must return three empty arrays")
	}
	for id := 1; id <= 10; id++ {
		gid := group
		if id == 10 {
			gid = other
		}
		created := "2026-01-01T00:00:00.100Z"
		if id == 9 {
			created = "2026-01-01T01:00:00+08:00"
		}
		exec(`INSERT INTO runs(id,station_id,station_name,base_url,model,created_at,status,html) VALUES(?,?,'演示','',?,?,'success','synthetic')`, id, station.ID, fmt.Sprintf("gpt-5.%d", id%2), created)
		exec(`INSERT INTO run_groups(run_id,group_id,group_name) VALUES(?,?,'组')`, id, gid)
	}
	exec(`INSERT INTO run_detection(run_id,judgment) VALUES (5,'pass'),(6,'fail'),(9,'pass')`)
	var legacy, config benchmarkState
	get("/api/state", 200, &legacy)
	if len(legacy.Runs) != 10 || len(legacy.DetectionConclusions) != 3 || legacy.Runs[0].ID != 10 || legacy.Runs[9].ID != 1 || legacy.Prompt == "" {
		t.Fatal("legacy history was truncated")
	}
	get("/api/workbench/config", 200, &config)
	if len(config.Stations) != 1 || len(config.Stations[0].Groups) != 10 || config.Prompt == "" || config.Runs != nil || config.DetectionConclusions != nil {
		t.Fatal("configuration must not fetch works")
	}
	var detail runView
	get("/api/runs/5/details", 200, &detail)
	if detail.ID != 5 || detail.Judgment == nil || *detail.Judgment != "pass" {
		t.Fatal("missing historical details")
	}
	get("/api/runs/999/details", 404, nil)
	get("/api/runs/999/preview", 404, nil)
	for _, endpoint := range []string{"changes", "review?id=7", "summary?groups=1", "config", "history?group_id=1", "events", "filter"} {
		if status := callWeb(h, httptest.NewRequest(http.MethodGet, "/api/workbench/"+endpoint, nil), nil).Code; status != 401 {
			t.Fatalf("unauthenticated %s: %d", endpoint, status)
		}
	}

	var summary struct {
		benchmarkState
		Groups []detectionConclusion `json:"groups"`
	}
	summaryPath := fmt.Sprintf("/api/workbench/summary?groups=%d", group)
	get(summaryPath, 200, &summary)
	if len(summary.Runs) != 1 || summary.Runs[0].ID != 8 || len(summary.DetectionConclusions) != 2 || len(summary.Groups) != 1 {
		t.Fatal("expected one current-page thumbnail and separate model conclusions")
	}
	c := summary.Groups[0]
	if c.GroupID != group || c.Judgment == nil || *c.Judgment != "fail" || !c.Pending || c.LatestWorkID != 8 {
		t.Fatal("group must retain latest manual result across models and offsets")
	}
	get("/api/workbench/summary?groups=0", 400, nil)
	get("/api/workbench/filter", 200, &filter)
	if len(filter.Failed) != 1 || filter.Failed[0] != group {
		t.Fatal("exclude only the group with latest failure")
	}

	type page struct {
		Runs   []runView `json:"runs"`
		Cursor string    `json:"cursor"`
	}
	path := fmt.Sprintf("/api/workbench/history?group_id=%d", group)
	var first, second, last, linked page
	get(path, 200, &first)
	if len(first.Runs) != 4 || first.Runs[0].ID != 8 || first.Runs[3].ID != 5 || first.Cursor == "" {
		t.Fatal("wrong first four works")
	}
	get(path+"&cursor="+first.Cursor, 200, &second)
	if len(second.Runs) != 4 || second.Runs[0].ID != 4 || second.Runs[3].ID != 1 || second.Cursor == "" {
		t.Fatal("wrong continuation across a timestamp tie")
	}
	get(path+"&cursor="+second.Cursor, 200, &last)
	if len(last.Runs) != 1 || last.Runs[0].ID != 9 || last.Cursor != "" {
		t.Fatal("incorrect UTC ordering or end cursor")
	}
	get(path+"&anchor=1", 200, &linked)
	if len(linked.Runs) != 2 || linked.Runs[0].ID != 1 {
		t.Fatal("did not locate old notification")
	}
	get(fmt.Sprintf("/api/workbench/history?group_id=%d&cursor=%s", other, first.Cursor), 400, nil)
	get(path+"&cursor=invalid", 400, nil)
	var nav struct{ Previous, Next, Pending *runView }
	get("/api/workbench/review?id=7", 200, &nav)
	if nav.Previous == nil || nav.Previous.ID != 8 || nav.Next == nil || nav.Next.ID != 6 || nav.Pending == nil || nav.Pending.ID != 4 {
		t.Fatal("cross-page review targets missing")
	}

	type change struct {
		Config, Works, Reviews int64
		Runs                   []runView
		Notifications          notificationSummary
	}
	var before, after change
	get("/api/workbench/changes", 200, &before)
	if before.Config == 0 || len(before.Runs) != 0 || before.Notifications.Judged != 3 {
		t.Fatal("expected configuration marker, no finished works in progress")
	}
	// Meter only the HTTP reader, not fixture writes or background maintenance.
	settings := preflightTestTarget(t, db)
	settings.meter = new(dbtraffic.Meter)
	pool, err := settings.openPool(false, true)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ranking, err := settings.openPool(true, true)
	if err != nil {
		t.Fatal(err)
	}
	defer ranking.Close()
	reader := &store{db: pool, rankingDB: ranking, ctx: s.ctx, target: s.target, cipher: s.cipher, nodeID: s.nodeID, instanceID: s.instanceID, leaseConnectionID: s.leaseConnectionID}
	measured := newHandler(nil, false)
	measured.workspace = reader
	session := &http.Cookie{Name: sessionCookie, Value: measured.createSession()}
	measure := func(name string, limit int64, paths ...string) int64 {
		t.Helper()
		settings.meter.Drain()
		start := time.Now()
		for _, path := range paths {
			resp := callWeb(measured, httptest.NewRequest(http.MethodGet, path, nil), session)
			if resp.Code != 200 {
				t.Fatalf("%s: HTTP %d", name, resp.Code)
			}
		}
		counts := settings.meter.Drain().Total
		size := counts.Sent + counts.Received
		t.Logf("%s: SQL=%d sent=%d received=%d elapsed=%v", name, counts.SQL, counts.Sent, counts.Received, time.Since(start))
		if counts.SQL == 0 || size <= 0 || size > limit {
			t.Errorf("%s: unexpected database traffic: %d bytes", name, size)
		}
		return size
	}
	changes := "/api/workbench/changes"
	var groupIDs []string
	for _, g := range station.Groups {
		groupIDs = append(groupIDs, fmt.Sprint(g.ID))
	}
	pageReads := []string{changes, "/api/workbench/config", "/api/workbench/filter", "/api/workbench/summary?groups=" + strings.Join(groupIDs, ","), "/api/group-rankings?period=7d&exclude_failed=true", "/api/runs/8/preview", "/api/runs/10/preview"}
	measure("cold page", 100000, pageReads...)
	measure("unchanged", 5000, changes)
	baseline := measure("warm page", 100000, pageReads...)

	server := httptest.NewServer(h)
	defer server.Close()
	req, err := http.NewRequest(http.MethodGet, server.URL+"/api/workbench/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(cookie)
	client := http.Client{Timeout: 4 * time.Second}
	response, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatal("event stream not available")
	}
	scanner := bufio.NewScanner(response.Body)
	if !scanner.Scan() {
		t.Fatal("stream did not open")
	}
	if err := s.saveDetectionJudgment(7, "pass"); err != nil {
		t.Fatal(err)
	}
	for scanner.Scan() && !strings.HasPrefix(scanner.Text(), "event: change") {
	}
	if !strings.HasPrefix(scanner.Text(), "event: change") {
		t.Fatal("no local review event")
	}
	get(path+"&cursor="+first.Cursor, 409, nil)
	get("/api/workbench/changes", 200, &after)
	if after.Reviews <= before.Reviews || after.Config != before.Config || after.Notifications.Judged != 4 {
		t.Fatal("review change not isolated")
	}
	get("/api/workbench/filter", 200, &filter)
	if len(filter.Failed) != 0 {
		t.Fatal("new review must be visible immediately")
	}
	exec(`UPDATE runs SET status='running' WHERE id=10`)
	exec(`INSERT INTO generation_jobs(group_id,run_id,instance_id,phase) VALUES(?,10,?,'running')`, other, s.instanceID)
	exec(`INSERT INTO run_generation_metrics(run_id,started_at_ms,character_count,failure_kind) VALUES(10,1,32,'')`)
	get("/api/workbench/changes", 200, &after)
	if len(after.Runs) != 1 || after.Runs[0].ID != 10 || after.Runs[0].Metrics == nil || after.Runs[0].Metrics.Characters != 32 {
		t.Fatal("missing progress")
	}

	measure("progress", 10000, changes)
	exec(`INSERT INTO runs(id,station_id,station_name,base_url,model,created_at,status,html)
 WITH RECURSIVE n AS (SELECT 11 AS i UNION ALL SELECT i+1 FROM n WHERE i<310)
 SELECT i,?,'演示','','gpt-5.0','2025-12-01T00:00:00Z','success',REPEAT('x',4096) FROM n`, station.ID)
	exec(`INSERT INTO run_groups(run_id,group_id,group_name) SELECT id,?,'组' FROM runs WHERE id>10`, group)
	get(path, 200, &first)
	get(summaryPath, 200, &summary)
	get("/api/state", 200, &legacy)
	if len(first.Runs) != 4 || len(summary.Runs) != 1 || summary.Runs[0].ID != 8 || len(legacy.Runs) != 310 {
		t.Fatal("history growth changed page bounds or truncated legacy works")
	}

	exec(`UPDATE runs SET status='success' WHERE id=10`)
	exec(`UPDATE generation_jobs SET phase='finished' WHERE run_id=10`)
	measure("grown page", baseline*12/10, pageReads...)
	measure("grown history", 20000, path)

	// Overlap two authenticated readers on a saturated isolated pool. The
	// first leaving must not cancel the second or duplicate database work.
	pool.SetMaxOpenConns(1)
	blocker, err := pool.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	sharedCtx, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	firstCtx, drop := context.WithCancel(sharedCtx)
	defer drop()
	settings.meter.Drain()
	startRead := func(ctx context.Context) <-chan int {
		ch := make(chan int, 1)
		go func() {
			ch <- callWeb(measured, httptest.NewRequestWithContext(ctx, http.MethodGet, changes, nil), session).Code
		}()
		return ch
	}
	firstRead, secondRead := startRead(firstCtx), startRead(sharedCtx)
	for {
		reader.workbench.mu.Lock()
		joined := false
		for _, f := range reader.workbench.reads {
			joined = joined || f.waiters == 2
		}
		reader.workbench.mu.Unlock()
		if joined {
			break
		}
		if sharedCtx.Err() != nil {
			t.Fatal("concurrent HTTP reads did not join")
		}
		time.Sleep(time.Millisecond)
	}
	drop()
	if <-firstRead != 503 {
		t.Fatal("cancelled reader was not released")
	}
	blocker.Close()
	if <-secondRead != 200 {
		t.Fatal("one cancellation terminated another reader")
	}
	if counts := settings.meter.Drain().Total; counts.SQL != 2 {
		t.Fatalf("shared change read used %d statements", counts.SQL)
	}

	// Block the pool, not the work session. Canceling HTTP must unblock the
	// reader without losing the lease or stopping future reads.
	maxOpen := db.Stats().MaxOpenConnections
	db.SetMaxIdleConns(0)
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	done := make(chan int, 1)
	go func() {
		done <- callWeb(h, httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx), cookie).Code
	}()
	select {
	case status := <-done:
		if status != 503 || ctx.Err() == nil {
			t.Fatal("request deadline not respected")
		}
	case <-time.After(time.Second):
		t.Fatal("request cancellation did not release reader")
	}
	db.SetMaxOpenConns(maxOpen)
	get(path, 200, &first)

	// Only an archived group with both a binding and history belongs to the
	// directory. Keep case and accent variants distinct despite the default collation.
	empty, hidden := station.Groups[2].ID, station.Groups[3].ID
	exec(`UPDATE station_groups SET active=0 WHERE id IN (?,?,?)`, other, empty, hidden)
	exec(`INSERT INTO relay_group_bindings(group_id,connection_id,remote_id,remote_key_id,stable_id) VALUES (?,1,'a','a',1),(?,1,'b','b',1)`, other, empty)
	exec(`UPDATE run_groups SET group_id=? WHERE run_id=1`, hidden)
	exec(`UPDATE runs SET model='hidden' WHERE id=1`)
	exec(`UPDATE runs SET model='GPT-5.0' WHERE id=10`)
	exec(`UPDATE runs SET model='gṕt-5.0' WHERE id=2`)
	exec(`UPDATE run_detection SET judgment='fail' WHERE run_id=7`)
	exec(`INSERT INTO run_detection(run_id,judgment) VALUES (10,'fail')`)
	get("/api/workbench/filter", 200, &filter)
	slices.Sort(filter.Models)
	if !slices.Equal(filter.Failed, []int64{group, other}) || !slices.Equal(filter.Models, []string{"GPT-5.0", "gpt-5.0", "gpt-5.1", "gṕt-5.0"}) || len(filter.Archived) != 1 {
		t.Fatal("wrong failure order, visible models or archived groups")
	}
	if a := filter.Archived[0]; a.StationID != station.ID || a.GroupID != other || a.StationName != station.Name || a.GroupName != station.Groups[1].Name {
		t.Fatal("archive must use current station and group names")
	}
	measure("warm filter", 5000, "/api/workbench/filter")

	// The measured pool is limited to one connection. Each read must
	// discard it when autocommit is disabled, even if the read fails.
	disableAutocommit := func() {
		t.Helper()
		if _, err := pool.Exec("SET autocommit=0"); err != nil {
			t.Fatal(err)
		}
	}
	// Pin a snapshot, then advance the version on a separate connection.
	disableAutocommit()
	var old int64
	if err := pool.QueryRow("SELECT works FROM workbench_versions WHERE id=1").Scan(&old); err != nil {
		t.Fatal(err)
	}
	exec(worksChanged)
	resp := callWeb(measured, httptest.NewRequest(http.MethodGet, changes, nil), session)
	var latest change
	if resp.Code != 200 || json.Unmarshal(resp.Body.Bytes(), &latest) != nil || latest.Works != old+1 {
		t.Errorf("changes: HTTP %d, got works=%d, want committed %d", resp.Code, latest.Works, old+1)
	}
	if pool.Stats().OpenConnections != 0 {
		t.Error("changes retained a session with autocommit disabled")
	}

	// The identity SELECT itself starts an implicit transaction on these
	// sessions. The reader must still be able to start its own snapshot.
	for _, endpoint := range []string{"/api/workbench/config", path, "/api/workbench/review?id=7"} {
		disableAutocommit()
		resp := callWeb(measured, httptest.NewRequest(http.MethodGet, endpoint, nil), session)
		if resp.Code != 200 || pool.Stats().OpenConnections != 0 {
			t.Errorf("%s: HTTP %d, want success and no retained session", endpoint, resp.Code)
		}
	}

	// A failed bulk connection must not let a stale main-pool snapshot
	// authorize a read after the database identity changed.
	settings.Socket = t.TempDir() + "/missing"
	offline, err := settings.openPool(true, true)
	if err != nil {
		t.Fatal(err)
	}
	defer offline.Close()
	reader.rankingDB, reader.selectiveReads, reader.allowPoolFallback = offline, true, true
	for _, endpoint := range []string{summaryPath, "/api/workbench/filter", "/api/workbench/config"} {
		reader.fallbackUntil.Store(0)
		disableAutocommit()
		var original []byte
		if err := pool.QueryRow("SELECT key_check FROM relaygauge_database_identity").Scan(&original); err != nil {
			t.Fatal(err)
		}
		exec(`UPDATE relaygauge_database_identity SET key_check='invalid'`)
		resp := callWeb(measured, httptest.NewRequest(http.MethodGet, endpoint, nil), session)
		if resp.Code != 503 || reader.fallbackUntil.Load() == 0 {
			t.Fatalf("%s: expected identity rejection on pool fallback, HTTP %d", endpoint, resp.Code)
		}
		if pool.Stats().OpenConnections != 0 {
			t.Fatalf("%s: retained the session with autocommit disabled", endpoint)
		}
		get(endpoint, 503, nil)
		get(path, 503, nil)
		exec(`UPDATE relaygauge_database_identity SET key_check=?`, original)
	}
	if err := s.withConnection(func(ctx context.Context, conn *sql.Conn) error {
		return releaseLock(ctx, conn, instanceLockPrefix+s.instanceID)
	}); err != nil {
		t.Fatal(err)
	}
	get("/api/workbench/filter", 503, nil)
	get(summaryPath, 503, nil)
	get("/api/workbench/changes", 503, nil)
	select {
	case <-s.lost():
	case <-time.After(time.Second):
		t.Fatal("lost work lease must stop the instance")
	}
}

func TestWorkbenchSummarySnapshotMySQL(t *testing.T) {
	b := newReadBenchmark(t, 200)
	h, closeHandler := b.handler(t, "node-a")
	defer closeHandler()
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	// Keep a version bump, review and multiplier change uncommitted while the
	// authenticated reader uses a separate, warmed session.
	writer, err := b.main.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	b.main.SetMaxIdleConns(1)
	read := func(scene string, fallback bool) []byte {
		t.Helper()
		b.config.meter.Drain()
		resp := callWeb(h, httptest.NewRequest(http.MethodGet, b.path(scene, 0), nil), cookie)
		if resp.Code != http.StatusOK || !b.matches(scene, 0, resp.Body.Bytes()) {
			t.Fatalf("%s: expected committed data, HTTP %d", scene, resp.Code)
		}
		sample := b.config.meter.Drain()
		t.Logf("%s: SQL=%d sent=%d received=%d", scene, sample.Total.SQL, sample.Total.Sent, sample.Total.Received)
		multi := scene == "works"
		transaction := multi || fallback
		if !transaction && sample.Total.SQL != 2 {
			t.Errorf("%s: expected only session check and one snapshot query, got %d statements", scene, sample.Total.SQL)
		}
		if scene == "unchanged" && sample.Total.Sent+sample.Total.Received > 5000 {
			t.Error("unchanged check exceeded 5 KB")
		}
		if multi && !fallback && sample.Total.SQL > 7 {
			t.Errorf("%s: expected at most 7 statements on a normal session, got %d", scene, sample.Total.SQL)
		}
		var controls int64
		for _, row := range sample.Rows {
			if row.Business == "transaction" {
				controls += row.SQL
			}
		}
		if transaction && controls < 2 || !transaction && controls != 0 {
			t.Errorf("%s: %d transaction statements, want explicit transaction = %t", scene, controls, transaction)
		}
		return resp.Body.Bytes()
	}
	if err := b.main.PingContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	scenes := []string{"summary", "filter", "unchanged", "config", "works"}
	committed := make(map[string][]byte)
	for _, scene := range scenes {
		committed[scene] = read(scene, false)
	}
	if _, err := writer.Exec(configChanged); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Exec(worksChanged); err != nil {
		t.Fatal(err)
	}
	// Include the latest work in the first group, the one history reads.
	if _, err := writer.Exec(`UPDATE run_detection d JOIN run_groups g ON g.run_id=d.run_id SET d.judgment='fail',g.multiplier=9 WHERE d.run_id IN (?,?)`, b.works, b.works-9); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		setting  string
		fallback bool
	}{
		{"SET SESSION TRANSACTION ISOLATION LEVEL READ COMMITTED", false},
		{"SET SESSION TRANSACTION ISOLATION LEVEL READ UNCOMMITTED", true},
		{"SET SESSION TRANSACTION ISOLATION LEVEL SERIALIZABLE", true},
		{"SET SESSION TRANSACTION ISOLATION LEVEL REPEATABLE READ", false},
		{"SET autocommit=0", true},
	} {
		for _, scene := range scenes {
			if _, err := b.main.Exec(tc.setting); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(read(scene, tc.fallback), committed[scene]) {
				t.Fatalf("%s changed the %s", tc.setting, scene)
			}
		}
	}
}

func TestWorkbenchConfigMySQL(t *testing.T) {
	s, db := openRelayTestStore(t)
	h := newHandler(s, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	type response struct {
		benchmarkState
		Config *int64
	}
	get := func(path string, status int) response {
		t.Helper()
		resp := callWeb(h, httptest.NewRequest(http.MethodGet, path, nil), cookie)
		if resp.Code != status {
			t.Fatalf("%s: HTTP %d, want %d", path, resp.Code, status)
		}
		var result response
		if status == http.StatusOK {
			if err := json.Unmarshal(resp.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
		}
		return result
	}
	const path = "/api/workbench/config"
	empty := get(path, 200)
	if empty.Config == nil || *empty.Config != 0 || empty.Stations == nil || len(empty.Stations) != 0 || empty.Prompt != fixedPrompt {
		t.Fatal("empty catalog must still have a version, stations array and prompt")
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO stations(id,name,base_url,model,api_key) VALUES
 (2,'空站','https://empty.example','gpt-5',''),(1,'导入','https://api.example','old','')`)
	exec(`INSERT INTO relay_connections(id,station_id,identity_hash,name,provider,panel_url,base_url,account_id)
 VALUES(1,1,REPEAT('x',32),'演示','newapi','https://panel.example/login','https://api.example','demo')`)
	exec(`INSERT INTO station_generation_settings VALUES(1,'https://generate.example')`)
	exec(`INSERT INTO proxy_nodes(id,node_id,name,type,server,port) VALUES('local',?,'本节点','http','proxy.example',80)`, s.nodeID)
	exec(`INSERT INTO station_egress_settings(node_id,station_id,mode,current_proxy_node_id,blocked,config_version,sequence_no,due_at,fingerprint,snapshot)
 VALUES(?,1,'fixed','local',0,1,0,0,'','{}'),('other',1,'direct',NULL,0,1,0,0,'','{}')`, s.nodeID)
	exec(`INSERT INTO station_groups(id,station_id,position,name,model,multiplier,active) VALUES
 (1,1,2,'撤销','gpt-5',10,1),(3,1,1,'过期','gpt-5',0,1),(2,1,1,'首组','gpt-5.1',0.12345678,1),(4,2,0,'归档','gpt-5',1,0)`)
	exec(`INSERT INTO station_group_models VALUES (2,'https://api.example','["other","GPT-5.1","gpt-5-image"]'),
 (3,'https://API.example','["gpt-5"]'),(1,'https://api.example','["gpt-5"]')`)
	exec(`INSERT INTO station_group_generation_settings VALUES(2,'GPT-5.1')`)
	exec(`INSERT INTO relay_group_bindings(group_id,connection_id,remote_id,remote_key_id,stable_id,unavailable)
 VALUES(1,1,'a','a',1,1),(2,1,'b','b',1,0),(3,1,'c','c',1,0)`)
	exec(`INSERT INTO station_group_secrets VALUES (1,'synthetic'),(2,'synthetic'),(3,'synthetic')`)
	exec(`UPDATE workbench_versions SET config=42 WHERE id=1`)
	want := []stationView{
		{ID: 1, Name: "导入", BaseURL: "https://api.example", Model: "gpt-5.1", Imported: true, OfficialURL: "https://panel.example",
			GenerationBaseURL: "https://generate.example", UseUpstreamProxy: true, EgressMode: "fixed", EgressNode: "本节点",
			Groups: []groupView{
				{ID: 2, Name: "首组", Model: "gpt-5.1", Models: []string{"GPT-5.1"}, DefaultGenerationModel: "GPT-5.1", Multiplier: 0.12345678, CodexRoutable: true},
				{ID: 3, Name: "过期", Model: "gpt-5", Models: []string{}, Multiplier: 0},
				{ID: 1, Name: "撤销", Model: "gpt-5", Models: []string{"gpt-5"}, Multiplier: 10, RelayUnavailable: true},
			}},
		{ID: 2, Name: "空站", BaseURL: "https://empty.example", Model: "gpt-5", EgressMode: "direct", Groups: []groupView{}},
	}
	config := get(path, 200)
	if config.Config == nil || *config.Config != 42 || !reflect.DeepEqual(config.Stations, want) {
		t.Fatal("configuration changed station metadata, group order or model eligibility")
	}
	exec(`UPDATE station_group_models SET models_json='["other"]' WHERE group_id=2`)
	want[0].Groups[0].Models = []string{}
	want[0].Groups[0].CodexRoutable = false
	if !reflect.DeepEqual(get(path, 200).Stations, want) {
		t.Fatal("a bound group without a supported model must not be routable")
	}
	exec(`DELETE FROM workbench_versions WHERE id=1`)
	get(path, 503)
	if legacy := get("/api/state", 200); !reflect.DeepEqual(legacy.Stations, want) {
		t.Fatal("legacy state must retain the full catalog without a version row")
	}
}
