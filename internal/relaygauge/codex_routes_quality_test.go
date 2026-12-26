package relaygauge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func qualityAdmin(t *testing.T, workspace *store, update string, status int) string {
	t.Helper()
	return qualityAdminSettings(t, workspace, update, status).Policy
}

func qualityAdminSettings(t *testing.T, workspace *store, update string, status int) codexQualitySettings {
	t.Helper()
	handler := newHandler(nil, false)
	handler.workspace = workspace
	cookie := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	const path = "/api/codex/quality"
	request := httptest.NewRequest(http.MethodGet, path, nil)
	if update != "" {
		request = newWebJSON(path, fmt.Sprintf(`{"policy":%q}`, update))
	}
	response := callWeb(handler, request, cookie)
	if response.Code != status {
		t.Fatalf("quality policy %s: HTTP %d, want %d", request.Method, response.Code, status)
	}
	var result codexQualitySettings
	if status == http.StatusOK {
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
	}
	return result
}

const qualityModel = "gpt-5.5"

func qualityRelay(t *testing.T, workspace *store, observed func(string)) func() *httptest.ResponseRecorder {
	t.Helper()
	key, _, err := workspace.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	handler := newHandler(workspace, false)
	useQualityUpstream(handler, observed)
	return func() *httptest.ResponseRecorder {
		request := newWebJSON("/v1/chat/completions", `{"model":"gpt-5.5","messages":[{"role":"user","content":"fixture"}]}`)
		request.Header.Set("Authorization", "Bearer "+key)
		return callWeb(handler, request, nil)
	}
}

func useQualityUpstream(handler *benchmarkHandler, observed func(string)) {
	handler.responses.SetTransportOverride(relayTestTransport(func(request *http.Request) (*http.Response, error) {
		observed(strings.TrimSuffix(request.URL.Host, ".fixture.example"))
		reply := `{"id":"chatcmpl-fixture","object":"chat.completion","model":"gpt-5.5","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(reply))}, nil
	}))
}

func TestCodexRouteQualityInterpolatedOverviewMySQL(t *testing.T) {
	t.Setenv("RELAYGAUGE_TEST_INTERPOLATE", "1")
	admin, db := openRelayTestStore(t)
	backup := saveCodexFixtureGroup(t, admin, "backup", qualityModel)
	primary := saveCodexFixtureGroup(t, admin, "primary", qualityModel)
	order := []int64{primary, backup}
	for _, group := range order {
		saveCodexRoutePassingWork(t, admin, db, group, qualityModel)
	}
	if err := admin.saveCodexModelChannels(qualityModel, order); err != nil {
		t.Fatal(err)
	}
	handler := newHandler(admin, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	response := callWeb(handler, httptest.NewRequest(http.MethodGet, "/api/codex/routes", nil), cookie)
	var view struct {
		Routes []responsesRoute `json:"routes"`
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &view) != nil || len(view.Routes) != 1 {
		t.Fatalf("expected one saved route with interpolation, HTTP %d, routes %d", response.Code, len(view.Routes))
	}
	route := view.Routes[0]
	if route.Model != qualityModel || route.QualityStatus != "pass" || route.SelectedGroupID != primary ||
		len(route.Channels) != 2 || route.Channels[0].GroupID != primary || route.Channels[1].GroupID != backup {
		t.Fatalf("expected saved channel order and first passing group, got %+v", route)
	}
}

func TestCodexRouteQualityMySQL(t *testing.T) {
	admin, relay, db := testNodePair(t)
	primary := saveCodexFixtureGroup(t, admin, "primary", qualityModel)
	backup := saveCodexFixtureGroup(t, admin, "backup", qualityModel)
	order := []int64{primary, backup}
	for _, group := range order {
		saveCodexRoutePassingWork(t, admin, db, group, qualityModel)
	}
	if err := admin.saveCodexModelChannels(qualityModel, order); err != nil {
		t.Fatal(err)
	}
	var calls []string
	post := qualityRelay(t, relay, func(host string) { calls = append(calls, host) })
	check := func(want string) {
		t.Helper()
		calls = nil
		result := post()
		if want == "primary" || want == "backup" {
			if result.Code != 200 || !slices.Equal(calls, []string{want}) {
				t.Fatalf("expected %s, got HTTP %d and %v", want, result.Code, calls)
			}
			return
		}
		if result.Code != 503 || len(calls) != 0 || !strings.Contains(result.Body.String(), `"`+want+`"`) {
			t.Fatalf("expected %s without forwarding; HTTP %d, calls %v", want, result.Code, calls)
		}
		if want == "relay_quality_unavailable" && !strings.Contains(result.Body.String(), "复测") {
			t.Fatal("missing recovery instructions")
		}
	}
	check("primary")
	if _, err := db.Exec(`INSERT INTO station_egress_settings
		(node_id,station_id,mode,blocked,config_version,sequence_no,fingerprint,snapshot,due_at)
		SELECT ?,station_id,'auto',1,1,0,'','{}',0 FROM station_groups WHERE id=?`, relay.nodeID, primary); err != nil {
		t.Fatal(err)
	}
	check("backup")
	if _, err := db.Exec(`DELETE FROM station_egress_settings WHERE node_id=?`, relay.nodeID); err != nil {
		t.Fatal(err)
	}
	fail := func(group int64) {
		t.Helper()
		work := saveCodexRouteTestWork(t, db, group, qualityModel, "2026-12-08T01:00:00Z")
		if err := admin.saveDetectionJudgment(work, "fail"); err != nil {
			t.Fatal(err)
		}
	}
	fail(primary)
	saveCodexRouteTestWork(t, db, primary, qualityModel, "2026-12-09T00:00:00Z")
	saveCodexRoutePassingWork(t, admin, db, primary, "gpt-6.3-astra")
	check("backup")
	qualityAdmin(t, admin, "notify_only", 200)
	check("primary")
	qualityAdmin(t, admin, "prefer_pass", 200)
	check("backup")
	freezeCodexRouteForTest(t, db, qualityModel, backup)
	check("primary")
	qualityAdmin(t, admin, "strict", 200)
	check("relay_quality_unavailable")
	resetCodexRouteHealth(t, db, qualityModel, backup)
	fail(backup)
	check("relay_quality_unavailable")
	freezeCodexRouteForTest(t, db, qualityModel, primary)
	freezeCodexRouteForTest(t, db, qualityModel, backup)
	check("relay_unavailable")
	resetCodexRouteHealth(t, db, qualityModel, primary, backup)
	recovered := saveCodexRouteTestWork(t, db, backup, qualityModel, "2026-12-10T00:00:00Z")
	if err := admin.saveDetectionJudgment(recovered, "pass"); err != nil {
		t.Fatal(err)
	}
	check("backup")
	settings := requireCodexRoutes(t, admin, map[string]int64{qualityModel: primary})
	if !slices.Equal(settings.RouteChannels[qualityModel], order) {
		t.Fatal("quality routing changed the saved order")
	}
}

func TestCodexRouteQualityHistoryMySQL(t *testing.T) {
	admin, relay, db := testNodePair(t)
	group := saveCodexFixtureGroup(t, admin, "legacy", qualityModel)
	if _, err := db.Exec(`INSERT INTO codex_model_routes (id,routes_json) VALUES (1,?)`, fmt.Sprintf(`{"gpt-5.5":%d}`, group)); err != nil {
		t.Fatal(err)
	}
	started, release := make(chan string, 1), make(chan struct{})
	post := qualityRelay(t, relay, func(host string) {
		started <- host
		<-release
	})
	checkStatus := func(want string, strictPaused bool) {
		t.Helper()
		handler := newHandler(nil, false)
		handler.workspace = admin
		cookie := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
		response := callWeb(handler, httptest.NewRequest(http.MethodGet, "/api/codex/routes", nil), cookie)
		var result struct {
			Routes []struct {
				Status       string `json:"quality_status"`
				StrictPaused bool   `json:"strict_paused"`
			} `json:"routes"`
		}
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &result) != nil || len(result.Routes) != 1 ||
			result.Routes[0].Status != want || result.Routes[0].StrictPaused != strictPaused {
			t.Fatalf("route view should show %q, strict pause %t, got %+v", want, strictPaused, result.Routes)
		}
	}
	checkStatus("unreviewed", false)
	done := make(chan int, 1)
	go func() { done <- post().Code }()
	func() {
		defer close(release)
		select {
		case host := <-started:
			if host != "legacy" {
				t.Fatal("wrong historical route")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("unreviewed historical route did not forward")
		}
		work := saveCodexRouteTestWork(t, db, group, qualityModel, "2026-12-08T00:00:00Z")
		if err := admin.saveDetectionJudgment(work, "fail"); err != nil {
			t.Fatal(err)
		}
		failed, err := db.Exec(`INSERT INTO runs (station_id,station_name,base_url,model,created_at,status)
			SELECT station_id,station_name,base_url,model,'2026-12-09T00:00:00Z','error' FROM runs WHERE id=?`, work)
		if err != nil {
			t.Fatal(err)
		}
		failedID, err := failed.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO run_groups (run_id,group_id,group_name) VALUES (?,?,'legacy')`, failedID, group); err != nil {
			t.Fatal(err)
		}
		checkStatus("paused", true)
	}()
	if <-done != 200 || post().Code != 503 {
		t.Fatal("only new requests should be paused")
	}
	qualityAdmin(t, admin, "notify_only", 200)
	checkStatus("fail", true)
}

func TestCodexRouteQualitySharedPauseMySQL(t *testing.T) {
	admin, relay, database := testNodePair(t)
	primary := saveCodexFixtureGroup(t, admin, "primary", qualityModel)
	backup := saveCodexFixtureGroup(t, admin, "backup", qualityModel)
	order := []int64{primary, backup}
	for _, group := range order {
		saveCodexRoutePassingWork(t, admin, database, group, qualityModel)
	}
	if err := admin.saveCodexModelChannels(qualityModel, order); err != nil {
		t.Fatal(err)
	}
	judge := func(group int64, day int, verdict string) {
		t.Helper()
		work := saveCodexRouteTestWork(t, database, group, qualityModel, fmt.Sprintf("2026-12-%02dT01:00:00Z", day))
		if err := admin.saveDetectionJudgment(work, verdict); err != nil {
			t.Fatal(err)
		}
	}
	judge(primary, 8, "fail")
	judge(backup, 9, "fail")
	var target detectionTarget
	if err := database.QueryRow(`SELECT station_id FROM station_groups WHERE id=?`, backup).Scan(&target.StationID); err != nil {
		t.Fatal(err)
	}
	blockPelicanExit(t, database, relay, target)
	paused := func(entry *store, want int) {
		t.Helper()
		post := qualityRelay(t, entry, func(string) { t.Error("paused request reached upstream") })
		if response := post(); response.Code != 503 || !strings.Contains(response.Body.String(), "relay_quality_unavailable") {
			t.Fatal("expected quality pause")
		}
		page, err := admin.notificationFeed(0, 0, "exceptions")
		if err != nil || len(page.Items) != want {
			t.Fatalf("got %d alerts for %d pause periods: %v", len(page.Items), want, err)
		}
	}
	paused(admin, 1)
	paused(relay, 1)
	judge(primary, 10, "fail")
	paused(admin, 1)
	judge(primary, 11, "pass")
	judge(primary, 12, "fail")
	paused(relay, 2)
}

func TestCodexRouteQualityPauseNotificationMySQL(t *testing.T) {
	admin, relay, db := testNodePair(t)
	group := saveCodexFixtureGroup(t, admin, "primary", qualityModel)
	saveCodexRoutePassingWork(t, admin, db, group, qualityModel)
	if err := admin.saveCodexModelChannels(qualityModel, []int64{group}); err != nil {
		t.Fatal(err)
	}
	work := saveCodexRouteTestWork(t, db, group, qualityModel, "2026-12-08T01:00:00Z")
	if err := admin.saveDetectionJudgment(work, "fail"); err != nil {
		t.Fatal(err)
	}
	saveCodexRouteTestWork(t, db, group, qualityModel, "2026-12-09T01:00:00Z")
	handler := newHandler(admin, false)
	session := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	alerts := func() []notification {
		t.Helper()
		response := callWeb(handler, httptest.NewRequest(http.MethodGet, "/api/notifications?view=exceptions", nil), session)
		var page notificationPage
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &page) != nil {
			t.Fatalf("exceptions: HTTP %d", response.Code)
		}
		return page.Items
	}
	preview := callWeb(handler, httptest.NewRequest(http.MethodGet, "/api/codex/routes", nil), session)
	if preview.Code != 200 || len(alerts()) != 0 {
		t.Fatal("preview should not issue pause notifications")
	}
	for _, entry := range []*store{relay, admin} {
		post := qualityRelay(t, entry, func(string) { t.Error("paused request reached upstream") })
		for range 2 {
			if response := post(); response.Code != 503 || !strings.Contains(response.Body.String(), "relay_quality_unavailable") {
				t.Fatal("expected quality pause")
			}
		}
		if items := alerts(); len(items) != 1 || items[0].Event != "quality_paused" || items[0].Run.ID != work {
			t.Fatal("expected one shared pause notification linking the judged work")
		}
	}
}

func TestCodexRouteQualityPolicyMySQL(t *testing.T) {
	first, second, db := testNodePair(t)
	if got := qualityAdmin(t, first, "", 200); got != "strict" {
		t.Fatalf("new installation policy = %q", got)
	}
	qualityAdmin(t, second, "prefer_pass", 200)
	qualityAdmin(t, first, "invalid", 400)
	if got := qualityAdmin(t, first, "", 200); got != "prefer_pass" {
		t.Fatalf("shared policy = %q", got)
	}
	if got := qualityAdmin(t, secondRelayTestStore(t, db), "", 200); got != "prefer_pass" {
		t.Fatalf("policy after startup = %q", got)
	}
}

func TestCodexRouteQualityUpgradeMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := bytes.Repeat([]byte{73}, 32)
	target := enrollTestDatabase(t, db, key)
	if _, err := db.Exec(`CREATE TABLE auto_pelican_settings (id TINYINT PRIMARY KEY,
		enabled BOOLEAN DEFAULT FALSE, interval_minutes INT DEFAULT 5, next_check_ms BIGINT DEFAULT 0)`); err != nil {
		t.Fatal(err)
	}
	first, err := startTestStore(t, db, target, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(first.close)
	second := secondRelayTestStore(t, db)
	if got := qualityAdmin(t, second, "", 200); got != "notify_only" {
		t.Fatalf("upgraded policy = %q", got)
	}
	qualityAdmin(t, first, "strict", 200)
	if got := qualityAdmin(t, second, "", 200); got != "strict" {
		t.Fatalf("confirmed policy = %q", got)
	}
}
