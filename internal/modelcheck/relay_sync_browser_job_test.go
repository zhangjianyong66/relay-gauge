package modelcheck

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"modelcheck/internal/relayprotocol"
)

func browserSyncTestJob() (*relayService, *relaySyncJob) {
	work := &relaySyncBrowserWork{task: relaySyncBrowserTask{ConnectionID: 12, StationID: 34, StationName: "已导入站点",
		SiteID: "newapi", Origin: "https://panel.example.com"}}
	job := &relaySyncJob{ID: "browser-job", Status: "running", Total: 1, Results: []relaySyncResult{},
		active:  []relaySyncStation{{ConnectionID: 12, StationName: "已导入站点"}},
		browser: map[int64]*relaySyncBrowserWork{12: work}}
	job.startBrowserWork(work, time.Minute)
	return &relayService{syncJob: job}, job
}

func stopRelaySyncBrowserTimers(job *relaySyncJob) {
	job.mu.Lock()
	defer job.mu.Unlock()
	for _, work := range job.browser {
		work.timer.Stop()
	}
}

func TestRelaySyncBrowserTasksRequireImportedConnection(t *testing.T) {
	for _, connection := range []relayConnection{
		{ID: 1, StationID: 2, Provider: browserRelayProvider, PanelURL: browserRelayOrigin, BaseURL: browserRelayGateway},
		{ID: 3, StationID: 4, Provider: "sub2api", PanelURL: browserRelayOrigin, BaseURL: browserRelayLegacyGateway},
		{ID: 5, StationID: 6, Provider: shuaiRelayProvider, PanelURL: shuaiRelayOrigin, BaseURL: shuaiRelayGateway},
		{ID: 7, StationID: 8, Provider: browserNewAPIProvider, PanelURL: "https://panel.example.com", BaseURL: "https://panel.example.com/v1"},
	} {
		task, ok := relaySyncBrowserTaskForConnection(connection)
		if !ok || task.ConnectionID != connection.ID || task.StationID != connection.StationID || task.Gateway != connection.BaseURL {
			t.Fatalf("task for %+v = %+v, %v", connection, task, ok)
		}
		connection.StationID = 0
		if _, ok := relaySyncBrowserTaskForConnection(connection); ok {
			t.Fatal("unimported browser connection received a task")
		}
	}
}

func TestRelaySyncBrowserClaimOwnershipAndHeartbeat(t *testing.T) {
	service, job := browserSyncTestJob()
	t.Cleanup(func() { stopRelaySyncBrowserTimers(job) })
	var wg sync.WaitGroup
	claimed := make(chan string, 2)
	for _, owner := range []string{"page-a", "page-b"} {
		wg.Go(func() {
			result, err := service.claimBrowserSync(relaySyncBrowserClaim{JobID: job.ID, Owner: owner})
			if err != nil {
				t.Error(err)
				return
			}
			if result["task"] != nil {
				claimed <- owner
			}
		})
	}
	wg.Wait()
	close(claimed)
	var winners []string
	for owner := range claimed {
		winners = append(winners, owner)
	}
	if len(winners) != 1 {
		t.Fatalf("claim winners = %v", winners)
	}
	owner := winners[0]
	job.mu.Lock()
	firstLease := job.browser[12].lease
	job.mu.Unlock()
	result, err := service.claimBrowserSync(relaySyncBrowserClaim{JobID: job.ID, Owner: owner})
	if err != nil || result["task"] == nil {
		t.Fatalf("heartbeat = %v, %v", result, err)
	}
	job.mu.RLock()
	if job.browser[12].lease <= firstLease {
		t.Error("heartbeat did not renew lease")
	}
	job.mu.RUnlock()
	if err := service.validateBrowserSyncTask(job.ID, owner, 12, "基础组"); err != nil {
		t.Fatal(err)
	}
	if job.view()["current_group"] != "基础组" {
		t.Fatal("current browser group is missing from the shared batch status")
	}
	if active := job.view()["active_stations"].([]relaySyncStation); len(active) != 1 || active[0].ConnectionID != 12 || active[0].GroupName != "基础组" {
		t.Fatalf("browser station progress = %+v", active)
	}
	if err := service.validateBrowserSyncTask(job.ID, "other-page", 12); err == nil {
		t.Fatal("another page validated the task")
	}
	if err := service.validateBrowserSyncTask(job.ID, owner, 13); err == nil {
		t.Fatal("another connection validated the task")
	}
}

func TestRelaySyncBrowserTimeoutAndManualResume(t *testing.T) {
	service, job := browserSyncTestJob()
	t.Cleanup(func() { stopRelaySyncBrowserTimers(job) })
	job.mu.Lock()
	job.Results = append(job.Results, relaySyncResult{StationName: "已完成站点", Status: "updated"})
	job.Processed = 1
	job.Total = 3
	job.active = append(job.active, relaySyncStation{ConnectionID: 15, StationName: "继续运行的管理站点"})
	job.browser[12].owner = "old-page"
	job.startBrowserWork(job.browser[12], time.Millisecond)
	job.mu.Unlock()
	deadline := time.Now().Add(time.Second)
	for job.view()["status"] != "paused" && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	paused := job.view()
	if active := paused["active_stations"].([]relaySyncStation); paused["status"] != "paused" || len(active) != 1 || active[0].ConnectionID != 15 {
		t.Fatalf("paused batch progress = %v", paused)
	}
	result, err := service.claimBrowserSync(relaySyncBrowserClaim{JobID: job.ID, Owner: "new-page"})
	if err != nil || result["task"] != nil {
		t.Fatalf("claim resumed paused job = %v, %v", result, err)
	}
	state, err := service.startRelaySync(relaySyncStart{})
	if err != nil || state["job_id"] != job.ID || state["status"] != "running" || state["processed"] != 1 || len(state["results"].([]relaySyncResult)) != 1 {
		t.Fatalf("manual resume lost progress = %v, %v", state, err)
	}
	if active := state["active_stations"].([]relaySyncStation); len(active) != 2 || active[0].ConnectionID != 12 || active[1].ConnectionID != 15 {
		t.Fatalf("resumed batch progress = %v", state)
	}
	result, err = service.claimBrowserSync(relaySyncBrowserClaim{JobID: job.ID, Owner: "new-page"})
	if err != nil || result["task"] == nil {
		t.Fatalf("new page could not claim resumed job = %v, %v", result, err)
	}
	if err := service.validateBrowserSyncTask(job.ID, "old-page", 12); err == nil {
		t.Fatal("abandoned page retained ownership")
	}
}

func TestRelaySyncBrowserFinishIsIdempotentAndContinues(t *testing.T) {
	service, job := browserSyncTestJob()
	second := relayConnection{ID: 13, StationID: 35, Name: "下一站", Provider: shuaiRelayProvider,
		PanelURL: shuaiRelayOrigin, BaseURL: shuaiRelayGateway}
	job.mu.Lock()
	job.Total = 2
	job.pending = []relayConnection{second}
	job.mu.Unlock()
	_, _ = service.claimBrowserSync(relaySyncBrowserClaim{JobID: job.ID, Owner: "page-a"})
	input := relaySyncBrowserFinish{JobID: job.ID, Owner: "page-a", ConnectionID: 12,
		Results: []relaySyncResult{{StationName: "不能覆盖站点名", GroupName: "基础组", Status: "multiplier_changed", OldValue: "1×", NewValue: "2×"}}}
	wrong := input
	wrong.Owner = "page-b"
	if _, err := service.finishBrowserSync(wrong); err == nil {
		t.Fatal("another owner finished work")
	}
	for range 2 {
		if _, err := service.finishBrowserSync(input); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(time.Second)
	for {
		job.mu.RLock()
		ready := job.browser[second.ID] != nil
		job.mu.RUnlock()
		if ready || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	result, err := service.claimBrowserSync(relaySyncBrowserClaim{JobID: job.ID, Owner: "page-b"})
	if err != nil || result["task"] == nil || result["task"].(relaySyncBrowserTask).ConnectionID != second.ID {
		t.Fatalf("next station did not continue = %v, %v", result, err)
	}
	job.mu.RLock()
	if job.Processed != 1 || len(job.Results) != 1 || job.Results[0].StationName != "已导入站点" || job.Results[0].Kind != "group" {
		t.Errorf("duplicate finish or untrusted station name = %+v", job.Results)
	}
	job.mu.RUnlock()
	if _, err := service.finishBrowserSync(relaySyncBrowserFinish{JobID: job.ID, Owner: "page-b", ConnectionID: second.ID,
		Results: []relaySyncResult{
			{Status: "disconnected", Code: "login_required", Message: "官网未登录"},
			{Status: "failed", Code: "site_api_unavailable", LoginPath: "/sign-in"},
		}}); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(time.Second)
	for job.view()["status"] != "completed" && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	state := job.view()
	if state["status"] != "completed" || state["processed"] != 2 || state["browser_pending"] != false {
		t.Fatalf("completion = %v", state)
	}
	results := state["results"].([]relaySyncResult)
	if len(results) != 3 {
		t.Fatalf("results = %+v", results)
	}
	if result := results[1]; result.Code != "login_required" || result.Origin != shuaiRelayOrigin || result.LoginPath != "/sign-in" {
		t.Errorf("Shuai login result without an extension-supplied path = %+v", result)
	}
	if result := results[2]; result.Code != "" || result.Origin != "" || result.LoginPath != "" {
		t.Errorf("unrelated Shuai error contains recovery details = %+v", result)
	}
}

func TestRelaySyncBrowserCooldownIsScopedToOwnedStation(t *testing.T) {
	service, job := browserSyncTestJob()
	job.mu.Lock()
	job.browserParallel = true
	job.browserOwner = "page-a"
	job.mu.Unlock()
	claim := relaySyncBrowserClaim{JobID: job.ID, Owner: "page-a", BrowserParallel: true}
	if result, err := service.claimBrowserSync(claim); err != nil || result["task"] == nil {
		t.Fatalf("initial station claim = %v, %v", result, err)
	}
	claim.ConnectionID = 12
	until := time.Now().Add(time.Minute).UnixMilli()
	claim.Cooldown = &relaySyncCooldown{RetryUntil: until, ProcessedGroups: 4, TotalGroups: 36, Recoveries: 1}
	if result, err := service.claimBrowserSync(claim); err != nil || result["task"] == nil || result["cooldown"] == nil {
		t.Fatalf("cooldown claim = %v, %v", result, err)
	}
	state := job.view()
	active := state["active_stations"].([]relaySyncStation)
	if len(active) != 1 || active[0].Cooldown == nil || active[0].Cooldown.ProcessedGroups != 4 {
		t.Fatalf("active cooldown state = %+v", active)
	}
	claim.Cooldown = nil
	if result, err := service.claimBrowserSync(claim); err != nil || result["task"] == nil || result["cooldown"] != nil {
		t.Fatalf("cleared cooldown claim = %v, %v", result, err)
	}
	if _, err := service.claimBrowserSync(relaySyncBrowserClaim{JobID: job.ID, Owner: "page-a", BrowserParallel: true,
		ConnectionID: 12, Cooldown: &relaySyncCooldown{RetryUntil: until, ProcessedGroups: 4, TotalGroups: 36, Recoveries: 4}}); err == nil {
		t.Fatal("accepted invalid cooldown metadata")
	}
}

func TestValidBrowserSyncResultAcceptsRateLimitedState(t *testing.T) {
	if !validBrowserSyncResult(relaySyncResult{Status: "rate_limited", Code: "site_rate_limited", RetryUntil: time.Now().Add(time.Minute).UnixMilli(),
		ProcessedGroups: 4, TotalGroups: 36, Recoveries: 1}) {
		t.Fatal("rejected valid rate-limited result")
	}
	if validBrowserSyncResult(relaySyncResult{Status: "rate_limited", Code: "failed"}) {
		t.Fatal("accepted rate-limited result with unrelated code")
	}
}

func TestRelayRateLimitCarriesRetryAfter(t *testing.T) {
	limited, retryUntil := relayRateLimit(&relayprotocol.HTTPError{StatusCode: http.StatusTooManyRequests, RetryAfter: time.Second})
	if !limited || retryUntil <= time.Now().UnixMilli() {
		t.Fatalf("rate limit = %v, retry until %d", limited, retryUntil)
	}
	limited, retryUntil = relayRateLimit(&relayprotocol.HTTPError{StatusCode: http.StatusTooManyRequests})
	if !limited || retryUntil != 0 {
		t.Fatalf("rate limit without Retry-After = %v, %d", limited, retryUntil)
	}
	if limited, _ = relayRateLimit(&relayprotocol.HTTPError{StatusCode: http.StatusServiceUnavailable}); limited {
		t.Fatal("classified 503 as rate limit")
	}
}

func TestRelaySyncBrowserCooldownPersistsInSharedJobSnapshot(t *testing.T) {
	_, job := browserSyncTestJob()
	defer stopRelaySyncBrowserTimers(job)
	job.shared = true
	job.clock = time.Now()
	job.browser[12].cooldown = &relaySyncCooldown{RetryUntil: job.clock.Add(time.Minute).UnixMilli(), ProcessedGroups: 4, TotalGroups: 36, Recoveries: 2}
	encoded, err := job.encodeShared()
	if err != nil {
		t.Fatal(err)
	}
	restored, err := loadSharedRelaySync(encoded, job.clock)
	if err != nil {
		t.Fatal(err)
	}
	if got := restored.view()["active_stations"].([]relaySyncStation)[0].Cooldown; got == nil ||
		got.ProcessedGroups != 4 || got.Recoveries != 2 {
		t.Fatalf("restored cooldown = %+v", got)
	}
}

func TestRelaySyncBrowserParallelClaimsAndTimeout(t *testing.T) {
	job := &relaySyncJob{ID: "parallel-browser-job", Status: "running", Total: 4, Results: []relaySyncResult{},
		browserParallel: true, browserOwner: "first-page"}
	service := &relayService{syncJob: job}
	for id := int64(1); id <= 4; id++ {
		origin := fmt.Sprintf("https://panel-%d.example.com", id)
		job.pending = append(job.pending, relayConnection{ID: id, StationID: id, Name: fmt.Sprintf("站点 %d", id),
			Provider: browserNewAPIProvider, PanelURL: origin, BaseURL: origin + "/v1"})
	}
	job.mu.Lock()
	service.startQueuedRelaySync(job)
	job.mu.Unlock()
	t.Cleanup(func() { stopRelaySyncBrowserTimers(job) })

	claim := func(owner string, parallel bool, connectionID int64) any {
		t.Helper()
		result, err := service.claimBrowserSync(relaySyncBrowserClaim{JobID: job.ID, Owner: owner,
			BrowserParallel: parallel, ConnectionID: connectionID})
		if err != nil {
			t.Error(err)
		}
		return result["task"]
	}
	if got := claim("other-page", true, 0); got != nil {
		t.Fatalf("other page claimed %+v", got)
	}
	if got := claim("first-page", false, 0); got != nil {
		t.Fatalf("legacy claim received parallel work: %+v", got)
	}
	if got := claim("first-page", true, 1); got != nil {
		t.Fatalf("heartbeat claimed unowned work: %+v", got)
	}
	var wg sync.WaitGroup
	claims := make(chan int64, 4)
	for range 4 {
		wg.Go(func() {
			if task, ok := claim("first-page", true, 0).(relaySyncBrowserTask); ok {
				claims <- task.ConnectionID
			}
		})
	}
	wg.Wait()
	close(claims)
	claimed := make(map[int64]int)
	for id := range claims {
		claimed[id]++
	}
	if len(claimed) != 3 || claimed[1] != 1 || claimed[2] != 1 || claimed[3] != 1 {
		t.Fatalf("parallel claims = %v", claimed)
	}
	job.mu.RLock()
	firstLease, secondLease := job.browser[1].lease, job.browser[2].lease
	job.mu.RUnlock()
	if task, ok := claim("first-page", true, 2).(relaySyncBrowserTask); !ok || task.ConnectionID != 2 {
		t.Fatalf("station 2 heartbeat returned %+v", task)
	}
	job.mu.RLock()
	leasesMatch := job.browser[1].lease == firstLease && job.browser[2].lease > secondLease
	job.mu.RUnlock()
	if !leasesMatch {
		t.Fatal("heartbeat changed the wrong station lease")
	}
	finish := func(owner string, connectionID int64, status string) (map[string]any, error) {
		return service.finishBrowserSync(relaySyncBrowserFinish{JobID: job.ID, Owner: owner, ConnectionID: connectionID,
			Results: []relaySyncResult{{Status: status}}})
	}
	if _, err := finish("first-page", 2, "failed"); err != nil {
		t.Fatal(err)
	}
	if task, ok := claim("first-page", true, 0).(relaySyncBrowserTask); !ok || task.ConnectionID != 4 {
		t.Fatalf("next station did not fill the free slot: %+v", task)
	}
	if _, err := finish("first-page", 2, "updated"); err != nil {
		t.Fatal(err)
	}
	job.mu.Lock()
	job.startBrowserWork(job.browser[1], time.Millisecond)
	job.mu.Unlock()
	deadline := time.Now().Add(time.Second)
	for len(job.view()["active_stations"].([]relaySyncStation)) == 3 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if state := job.view(); state["status"] != "running" || len(state["active_stations"].([]relaySyncStation)) != 2 {
		t.Fatalf("one expired browser lease interrupted the others: %v", state)
	}
	if got := claim("first-page", true, 1); got != nil {
		t.Fatalf("expired station heartbeat returned %+v", got)
	}
	if _, err := finish("first-page", 1, "updated"); err == nil {
		t.Fatal("expired station submitted a result while other stations were active")
	}
	if task, ok := claim("first-page", true, 3).(relaySyncBrowserTask); !ok || task.ConnectionID != 3 {
		t.Fatalf("healthy station heartbeat returned %+v", task)
	}
	if state, err := finish("first-page", 3, "updated"); err != nil || state["status"] != "running" || state["processed"] != 2 {
		t.Fatalf("healthy station could not finish: %v, %v", state, err)
	}
	job.mu.Lock()
	job.startBrowserWork(job.browser[4], time.Millisecond)
	job.mu.Unlock()
	deadline = time.Now().Add(time.Second)
	for job.view()["status"] != "paused" && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	paused := job.view()
	results := paused["results"].([]relaySyncResult)
	if paused["status"] != "paused" || paused["processed"] != 2 || len(paused["active_stations"].([]relaySyncStation)) != 0 ||
		len(results) != 2 || results[0].StationName != "站点 2" || results[0].Status != "failed" || results[1].StationName != "站点 3" {
		t.Fatalf("paused state lost or reused work: %v", paused)
	}
	if _, err := service.startRelaySync(relaySyncStart{BrowserParallel: true, Owner: "first-page"}); err == nil {
		t.Fatal("expired page resumed its browser tasks")
	}
	state, err := service.startRelaySync(relaySyncStart{})
	if err != nil || state["job_id"] != job.ID || state["browser_parallel"] != false || state["browser_owned"] != true ||
		state["processed"] != 2 || len(state["active_stations"].([]relaySyncStation)) != 1 {
		t.Fatalf("legacy continuation = %v, %v", state, err)
	}
	if got := claim("first-page", false, 0); got != nil {
		t.Fatalf("expired page claimed resumed work: %+v", got)
	}
	if task, ok := claim("legacy-page", false, 0).(relaySyncBrowserTask); !ok || task.ConnectionID != 1 {
		t.Fatalf("legacy page resumed the wrong task: %+v", task)
	}
	job.mu.Lock()
	job.startBrowserWork(job.browser[1], time.Millisecond)
	job.mu.Unlock()
	deadline = time.Now().Add(time.Second)
	for job.view()["status"] != "paused" && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	state, err = service.startRelaySync(relaySyncStart{BrowserParallel: true, Owner: "next-page"})
	if err != nil || state["job_id"] != job.ID || state["browser_parallel"] != true || state["browser_owned"] != true ||
		state["processed"] != 2 || len(state["active_stations"].([]relaySyncStation)) != 2 {
		t.Fatalf("parallel continuation = %v, %v", state, err)
	}
	for _, id := range []int64{1, 4} {
		if task, ok := claim("next-page", true, 0).(relaySyncBrowserTask); !ok || task.ConnectionID != id {
			t.Fatalf("parallel continuation for %d claimed %+v", id, task)
		}
		if _, err := finish("first-page", id, "failed"); err == nil {
			t.Fatalf("expired result for station %d was accepted", id)
		}
		state, err = finish("next-page", id, "updated")
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := finish("first-page", 1, "failed"); err == nil {
		t.Fatal("expired result was accepted after a newer page finished the station")
	}
	if state["status"] != "completed" || state["processed"] != 4 || len(state["results"].([]relaySyncResult)) != 4 {
		t.Fatalf("resumed batch = %v", state)
	}
}

func TestRelaySyncBrowserHTTPValidation(t *testing.T) {
	service, job := browserSyncTestJob()
	t.Cleanup(func() { stopRelaySyncBrowserTimers(job) })
	handler := &benchmarkHandler{relay: service, sessions: map[string]time.Time{"session": time.Now().Add(time.Hour)}}
	cookie := &http.Cookie{Name: sessionCookie, Value: "session"}
	for _, body := range []string{`{}`, `{"job_id":"browser-job","owner":""}`, `{"job_id":"other-job","owner":"page"}`, `{"job_id":"browser-job","owner":"page","extra":true}`} {
		response := callWeb(handler, newWebJSON("/api/relay/sync/browser/claim", body), cookie)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("invalid claim %s = %d %s", body, response.Code, response.Body)
		}
	}
	response := callWeb(handler, newWebJSON("/api/relay/sync/browser/claim", `{"job_id":"browser-job","owner":"page"}`), cookie)
	var result map[string]json.RawMessage
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &result) != nil || !strings.Contains(string(result["task"]), `"connection_id":12`) {
		t.Fatalf("claim = %d %s", response.Code, response.Body)
	}
	response = callWeb(handler, newWebJSON("/api/relay/sync/browser/finish", `{"job_id":"browser-job","owner":"page","connection_id":12,"results":[{"status":"invented"}]}`), cookie)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("invalid finish = %d %s", response.Code, response.Body)
	}
	response = callWeb(handler, newWebJSON("/api/relay/sync/browser/claim", `{"job_id":"browser-job","owner":"page"}`), nil)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated claim = %d", response.Code)
	}
	// Keep the normal JSON limit from blocking a legitimate report for a large station.
	results := make([]relaySyncResult, 250)
	for i := range results {
		results[i] = relaySyncResult{Status: "failed", GroupName: "官网测试分组", Message: strings.Repeat("此分组同步失败。", 20)}
	}
	body, err := json.Marshal(relaySyncBrowserFinish{JobID: job.ID, Owner: "page", ConnectionID: 12, Results: results})
	if err != nil || len(body) <= maxJSONBytes {
		t.Fatalf("large browser finish fixture = %d bytes, %v", len(body), err)
	}
	response = callWeb(handler, newWebJSON("/api/relay/sync/browser/finish", string(body)), cookie)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"processed":1`) {
		t.Fatalf("finish = %d %s", response.Code, response.Body)
	}
}

func TestRelaySyncBrowserHTTPReportsRecoveryForClaimedSite(t *testing.T) {
	service, job := browserSyncTestJob()
	t.Cleanup(func() { stopRelaySyncBrowserTimers(job) })
	handler := &benchmarkHandler{relay: service, sessions: map[string]time.Time{"session": time.Now().Add(time.Hour)}}
	cookie := &http.Cookie{Name: sessionCookie, Value: "session"}
	response := callWeb(handler, newWebJSON("/api/relay/sync/browser/claim", `{"job_id":"browser-job","owner":"page"}`), cookie)
	if response.Code != http.StatusOK {
		t.Fatalf("claim = %d %s", response.Code, response.Body)
	}
	response = callWeb(handler, newWebJSON("/api/relay/sync/browser/finish", `{
		"job_id":"browser-job","owner":"page","connection_id":12,"results":[
			{"status":"disconnected","code":"login_required","station_id":90,"site_id":"shuai","origin":"https://wrong.example.com","login_path":"/sign-in"},
			{"status":"failed","code":"permission_required","kind":"station","login_path":"/sign-in"},
			{"status":"failed","code":"login_required","kind":"group","group_name":"示例组"},
			{"status":"updated","code":"permission_required","station_id":90},
			{"status":"failed","code":"site_permission_denied","origin":"https://wrong.example.com"},
			{"status":"models_pending","kind":"group","group_name":"另一个示例组"},
			{"status":"disconnected","code":"login_required","site_id":"shuai","origin":"https://api.shuaiapi.com"}
		]}`), cookie)
	if response.Code != http.StatusOK {
		t.Fatalf("finish = %d %s", response.Code, response.Body)
	}
	response = callWeb(handler, httptest.NewRequest(http.MethodGet, "/api/relay/sync/status?job_id=browser-job", nil), cookie)
	var state struct{ Results []relaySyncResult }
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &state) != nil || len(state.Results) != 7 {
		t.Fatalf("status = %d %s", response.Code, response.Body)
	}
	for i, code := range []string{"login_required", "permission_required"} {
		result := state.Results[i]
		if result.Code != code || result.StationID != 34 || result.SiteID != "newapi" || result.Origin != "https://panel.example.com" {
			t.Errorf("recovery result = %+v", result)
		}
	}
	for _, result := range state.Results[2:6] {
		if result.Code != "" || result.StationID != 34 || result.SiteID != "" || result.Origin != "" {
			t.Errorf("unexpected recovery result = %+v", result)
		}
	}
	if state.Results[0].LoginPath != "/sign-in" || state.Results[1].LoginPath != "" {
		t.Fatalf("unexpected login paths: %q, %q", state.Results[0].LoginPath, state.Results[1].LoginPath)
	}
	if state.Results[5].Status != "models_pending" {
		t.Errorf("pending status was lost = %+v", state.Results[5])
	}
	if result := state.Results[6]; result.Code != "login_required" || result.SiteID != "newapi" ||
		result.Origin != "https://panel.example.com" || result.LoginPath != "" {
		t.Errorf("generic site does not inherit another site's login path = %+v", result)
	}
}

func TestRelaySyncBrowserAndManagementConnectionsShareBatchMySQL(t *testing.T) {
	db, _ := openRelayTestStore(t)
	saveConnection := func(name, panelURL, gateway, account string) relayConnection {
		t.Helper()
		connection, err := db.saveRelayConnection(relayConnection{Name: name, Provider: "sub2api",
			PanelURL: panelURL, BaseURL: gateway, AccountID: account, Session: []byte(`{"account_id":"42"}`)})
		if err != nil {
			t.Fatal(err)
		}
		return connection
	}
	importGroup := func(connection relayConnection) {
		t.Helper()
		if _, err := db.saveRelayGroup(t.Context(), relayGroupInput{ConnectionID: connection.ID, Revision: connection.Revision,
			RemoteID: "21", RemoteKeyID: "314", Name: "已导入分组", Model: "gpt-5", APIKey: "fixture-key",
			Multiplier: 1, StableID: true}); err != nil {
			t.Fatal(err)
		}
	}
	legacy := saveConnection("旧猫肥", browserRelayOrigin, browserRelayLegacyGateway, "42")
	importGroup(legacy)
	saveConnection("仅建立面板连接", "https://prepared.example.com", "https://prepared.example.com/v1", "43")
	managed := saveConnection("已断开管理会话", "https://managed.example.com", "https://managed.example.com/v1", "44")
	importGroup(managed)
	if err := db.disconnectRelayConnection(t.Context(), managed.ID); err != nil {
		t.Fatal(err)
	}
	service := newRelayService(db)
	state, err := service.startRelaySync(relaySyncStart{})
	if err != nil {
		t.Fatal(err)
	}
	claim := relaySyncBrowserClaim{JobID: state["job_id"].(string), Owner: "page"}
	deadline := time.Now().Add(3 * time.Second)
	for {
		result, err := service.claimBrowserSync(claim)
		if err != nil {
			t.Fatal(err)
		}
		if task, ok := result["task"].(relaySyncBrowserTask); ok {
			if task.ConnectionID != legacy.ID || task.SiteID != "neko" {
				t.Fatalf("legacy task = %+v", task)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("legacy connection did not produce a browser task")
		}
		time.Sleep(5 * time.Millisecond)
	}
	deadline = time.Now().Add(3 * time.Second)
	for {
		state, err := service.relaySyncStatus(claim.JobID)
		if err != nil {
			t.Fatal(err)
		}
		if state["processed"] == 1 {
			results := state["results"].([]relaySyncResult)
			active := state["active_stations"].([]relaySyncStation)
			if state["status"] != "running" || state["total"] != 2 || state["browser_pending"] != true ||
				len(results) != 1 || results[0].StationName != managed.Name || results[0].Status != "disconnected" ||
				len(active) != 1 || active[0].ConnectionID != legacy.ID {
				t.Fatalf("mixed batch progress = %v", state)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("management station did not finish while the browser task was active = %v", state)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := service.finishBrowserSync(relaySyncBrowserFinish{JobID: claim.JobID, Owner: claim.Owner, ConnectionID: legacy.ID,
		Results: []relaySyncResult{{Status: "disconnected", Message: "官网未登录"}}}); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for {
		state, err := service.relaySyncStatus(claim.JobID)
		if err != nil {
			t.Fatal(err)
		}
		if state["status"] == "completed" {
			results := state["results"].([]relaySyncResult)
			if state["total"] != 2 || state["processed"] != 2 || len(results) != 2 ||
				results[1].StationName != legacy.Name || results[1].Status != "disconnected" {
				t.Fatalf("batch = %v", state)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("management station did not continue = %v", state)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestRelaySyncParallelBrowserAndManagementSlotsMySQL(t *testing.T) {
	db, _ := openRelayTestStore(t)
	inputs := []relayConnection{
		{Name: "慢浏览器站点", Provider: "sub2api", PanelURL: browserRelayOrigin, BaseURL: browserRelayLegacyGateway},
		{Name: "快浏览器站点", Provider: shuaiRelayProvider, PanelURL: shuaiRelayOrigin, BaseURL: shuaiRelayGateway},
		{Name: "管理站点", Provider: "sub2api", PanelURL: "https://managed.example.com", BaseURL: "https://managed.example.com/v1"},
		{Name: "候补浏览器站点", Provider: browserNewAPIProvider, PanelURL: "https://next.example.com", BaseURL: "https://next.example.com/v1"},
	}
	for i, input := range inputs {
		input.AccountID, input.Session = "1", []byte(`{"AccountID":"1"}`)
		connection, err := db.saveRelayConnection(input)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.saveRelayGroup(t.Context(), relayGroupInput{ConnectionID: connection.ID, Revision: connection.Revision,
			RemoteID: "22", RemoteKeyID: "owned-key", Name: "基础组", Model: "gpt-5", APIKey: "fixture-key",
			Multiplier: 1, StableID: true}); err != nil {
			t.Fatal(err)
		}
		inputs[i] = connection
	}
	service := newRelayService(db)
	managedStarted := make(chan int, 1)
	managedRelease := make(chan struct{})
	service.factory = func(_, address string) (relayprotocol.Protocol, error) {
		if address != inputs[2].PanelURL {
			return nil, fmt.Errorf("unexpected panel %s", address)
		}
		return &relaySyncTestProtocol{
			relayScenario: &relayScenario{t: t, groups: []relayprotocol.Group{{ID: "22", Name: "基础组", Multiplier: 2}},
				keys:   map[string][]relayprotocol.Key{"22": {{ID: "owned-key", GroupID: "22", Name: "model-check-local", Usable: true}}},
				models: map[string][]string{"fixture-secret-owned-key": {"gpt-5-mini"}}},
			started: managedStarted, release: managedRelease, done: t.Context().Done(),
		}, nil
	}
	handler := &benchmarkHandler{relay: service, sessions: map[string]time.Time{"session": time.Now().Add(time.Hour)}}
	cookie := &http.Cookie{Name: sessionCookie, Value: "session"}
	post := func(path, body string, status int, target any) {
		t.Helper()
		response := callWeb(handler, newWebJSON("/api/relay/sync/"+path, body), cookie)
		if response.Code != status || (target != nil && json.Unmarshal(response.Body.Bytes(), target) != nil) {
			t.Fatalf("%s = %d %s", path, response.Code, response.Body)
		}
	}
	type batchState struct {
		ID             string             `json:"job_id"`
		Status         string             `json:"status"`
		BrowserOwned   bool               `json:"browser_owned"`
		Parallel       bool               `json:"browser_parallel"`
		ActiveStations []relaySyncStation `json:"active_stations"`
		Processed      int                `json:"processed"`
		Results        []relaySyncResult  `json:"results"`
	}
	var initial batchState
	post("start", `{"browser_parallel":true}`, http.StatusBadRequest, nil)
	post("start", `{"browser_parallel":true,"owner":"page"}`, http.StatusAccepted, &initial)
	if !initial.BrowserOwned || !initial.Parallel || initial.ID == "" {
		t.Fatalf("parallel start = %+v", initial)
	}
	select {
	case <-managedStarted:
	case <-time.After(5 * time.Second):
		state, _ := service.relaySyncStatus(initial.ID)
		t.Fatalf("management station did not reach its model query: %v", state)
	}
	var other batchState
	post("start", `{"browser_parallel":true,"owner":"other-page"}`, http.StatusAccepted, &other)
	if other.ID != initial.ID || other.BrowserOwned || !other.Parallel || len(other.ActiveStations) != 3 {
		t.Fatalf("other page start = %+v", other)
	}
	claim := func(connectionID int64) *relaySyncBrowserTask {
		t.Helper()
		var response struct{ Task *relaySyncBrowserTask }
		body := fmt.Sprintf(`{"job_id":%q,"owner":"page","browser_parallel":true`, initial.ID)
		if connectionID != 0 {
			body += fmt.Sprintf(`,"connection_id":%d`, connectionID)
		}
		post("browser/claim", body+"}", http.StatusOK, &response)
		return response.Task
	}
	for _, connection := range inputs[:2] {
		if task := claim(0); task == nil || task.ConnectionID != connection.ID || task.Origin != connection.PanelURL || task.Gateway != connection.BaseURL {
			t.Fatalf("browser task for %+v = %+v", connection, task)
		}
	}
	if task := claim(0); task != nil {
		t.Fatalf("claimed a fourth active station: %+v", task)
	}
	if task := claim(inputs[0].ID); task == nil || task.ConnectionID != inputs[0].ID {
		t.Fatalf("first station heartbeat = %+v", task)
	}
	finish := func(connection relayConnection, status string) batchState {
		t.Helper()
		var state batchState
		post("browser/finish", fmt.Sprintf(`{"job_id":%q,"owner":"page","connection_id":%d,"results":[{"status":%q}]}`,
			initial.ID, connection.ID, status), http.StatusOK, &state)
		return state
	}
	if state := finish(inputs[1], "failed"); state.Status != "running" || state.Processed != 1 || len(state.ActiveStations) != 3 ||
		len(state.Results) != 1 || state.Results[0].StationName != inputs[1].Name {
		t.Fatalf("fast browser station did not finish independently: %+v", state)
	}
	if task := claim(0); task == nil || task.ConnectionID != inputs[3].ID {
		t.Fatalf("queued browser station did not fill a free slot: %+v", task)
	}
	close(managedRelease)
	deadline := time.Now().Add(5 * time.Second)
	for {
		state, err := service.relaySyncStatus(initial.ID)
		if err != nil {
			t.Fatal(err)
		}
		if state["processed"] == 2 {
			results := state["results"].([]relaySyncResult)
			if len(results) != 2 || results[1].StationName != inputs[2].Name || results[1].Status != "multiplier_changed" {
				t.Fatalf("management station result = %+v", results)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("management station did not finish while the first browser station remained active: %v", state)
		}
		time.Sleep(5 * time.Millisecond)
	}
	finish(inputs[3], "updated")
	if state := finish(inputs[0], "updated"); state.Status != "completed" || state.Processed != 4 || len(state.Results) != 4 {
		t.Fatalf("completed batch = %+v", state)
	}
}

func TestRelaySyncRetrySeedsOnlyTargetFromCompletedBatch(t *testing.T) {
	previous := &relaySyncJob{ID: "old", Status: "completed", Total: 2, Processed: 2, Results: []relaySyncResult{
		{StationName: "保留站", Kind: "group", Status: "updated", GroupName: "文本"},
		{StationName: "待重试站", Kind: "group", Status: "failed", GroupName: "文本"},
	}}
	connections := []relayConnection{{ID: 11, StationID: 1, Name: "保留站"}, {ID: 22, StationID: 2, Name: "待重试站"}}
	next := &relaySyncJob{}
	if err := next.seedRetry(relaySyncStart{StationID: 2, JobID: "old"}, previous, connections); err != nil {
		t.Fatal(err)
	}
	if next.Total != 2 || next.Processed != 1 || next.RetryStationID != 2 || len(next.pending) != 1 || next.pending[0].ID != 22 {
		t.Fatalf("retry state = %+v, pending %+v", next, next.pending)
	}
	if len(next.Results) != 2 || next.Results[0].StationID != 1 || next.Results[1].StationID != 2 {
		t.Fatalf("preserved results = %+v", next.Results)
	}
}

func TestRelaySyncRetryRejectsStaleBatchAndAmbiguousLegacyNames(t *testing.T) {
	connections := []relayConnection{{ID: 22, StationID: 2, Name: "重复站"}, {ID: 33, StationID: 3, Name: "重复站"}}
	cases := []struct {
		name     string
		input    relaySyncStart
		previous *relaySyncJob
	}{
		{"stale batch", relaySyncStart{StationID: 2, JobID: "stale"}, &relaySyncJob{ID: "current", Status: "completed", Total: 1, Results: []relaySyncResult{{StationName: "重复站"}}}},
		{"ambiguous legacy result", relaySyncStart{StationID: 2, JobID: "current"}, &relaySyncJob{ID: "current", Status: "completed", Total: 1, Results: []relaySyncResult{{StationName: "重复站"}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := (&relaySyncJob{}).seedRetry(tc.input, tc.previous, connections); err == nil {
				t.Fatal("expected retry validation failure")
			}
		})
	}
}

func TestRelaySyncRetryReplacesOnlyTargetResults(t *testing.T) {
	job := &relaySyncJob{ID: "retry", Status: "running", Total: 2, Processed: 1, RetryStationID: 2,
		Results: []relaySyncResult{{StationID: 1, StationName: "保留站", Status: "updated"}, {StationID: 2, StationName: "目标站", Status: "failed"}},
		active:  []relaySyncStation{{ConnectionID: 22, StationID: 2, StationName: "目标站"}}}
	(&relayService{}).finishRelaySyncStation(job, 22, []relaySyncResult{{StationName: "目标站", GroupName: "文本", Kind: "group", Status: "updated"}})
	if job.RetryStationID != 0 || len(job.Results) != 2 || job.Results[0].StationID != 1 || job.Results[1].StationID != 2 || job.Results[1].Status != "updated" {
		t.Fatalf("retry results = %+v", job.Results)
	}
}
