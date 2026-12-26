package relaygauge

import (
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func checkQualityOverrideBrowser(t *testing.T) {
	var attempts atomic.Int32
	received := make(chan string, 8)
	mockRecoveryGeneration(t, func(response http.ResponseWriter, request *http.Request) {
		if request.URL.String() == robotURL && request.Method == http.MethodPost {
			text := robotText(t, request, true)
			received <- text
			if strings.Contains(text, "通知测试") {
				fmt.Fprint(response, `{"code":19021,"msg":"fixture-signature"}`)
			} else {
				fmt.Fprint(response, `{"code":0}`)
			}
			return
		}
		if request.URL.Host != "primary.fixture.example" {
			t.Error("unexpected recovery upstream")
		}
		attempts.Add(1)
		response.WriteHeader(http.StatusBadGateway)
	})
	admin, relay, db := testNodePair(t)
	plan := recoveryScenario{first: admin, second: relay, start: time.Now().UTC().Truncate(time.Second)}
	setPelicanTestClock(t, plan.start, admin, relay)
	pausedQualityTarget(t, admin, db)
	setCountThreshold(t, admin, 200)
	for index, minute := range []int{30, 35, 50} {
		plan.tick(t, minute)
		waitPelicanWorks(t, relay, 3+index, "error")
	}
	plan.expect(t, "exhausted", 0, 0)
	password := rand.Text()
	handler := newTestHandler(t, relay, password, false)
	var calls atomic.Int32
	useQualityUpstream(handler, func(host string) {
		if host != "primary" {
			t.Error("unexpected upstream")
		}
		calls.Add(1)
	})
	server := httptest.NewServer(handler)
	defer server.Close()
	cmd := exec.CommandContext(t.Context(), os.Getenv("RELAYGAUGE_TEST_PYTHON"), "scripts/accept-quality-override.py", server.URL)
	cmd.Dir = "../.."
	cmd.Env = workbenchEnvironment()
	cmd.Stdin = strings.NewReader(password + "\n" + robotConfig)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil || calls.Load() != 1 {
		t.Fatalf("quality override browser: %v, upstream calls: %d", err, calls.Load())
	}
	plan.expect(t, "waiting", 3, 80)
	if attempts.Load() != 3 {
		t.Fatalf("unexpected recovery attempts: %d", attempts.Load())
	}
	if !strings.Contains(nextRobotText(t, received), "通知测试") {
		t.Fatal("expected a test message before enabling the subscription")
	}
	alert := nextRobotText(t, received)
	feed := reminderFeed(t, admin, 0)
	last := feed[len(feed)-1]
	if last.Event != "quality_paused" || !strings.Contains(alert, "因质量暂停转发") || !strings.HasSuffix(alert, server.URL+last.Link) || len(received) != 0 {
		t.Fatal("expected one signed robot message linking the same quality pause")
	}
}

func qualityOverrideRequest(t *testing.T, workspace *store, target detectionTarget, method, minutes string, want int) {
	t.Helper()
	handler := newHandler(nil, false)
	handler.workspace = workspace
	cookie := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	if minutes != "" {
		minutes = `,"minutes":` + minutes
	}
	body := fmt.Sprintf(`{"model":%q,"station_id":%d,"group_id":%d%s}`, target.Model, target.StationID, target.GroupID, minutes)
	request := newWebJSON("/api/codex/quality/override", body)
	request.Method = method
	if response := callWeb(handler, request, cookie); response.Code != want {
		t.Fatalf("%s override %s: HTTP %d, want %d", method, minutes, response.Code, want)
	}
}

func qualityOverrideClock(t *testing.T, workspace *store, now time.Time) {
	t.Helper()
	setPelicanTestClock(t, now, workspace)
}

func pausedQualityTarget(t *testing.T, admin *store, db *sql.DB) detectionTarget {
	t.Helper()
	group := saveCodexFixtureGroup(t, admin, "primary", qualityModel)
	saveCodexRoutePassingWork(t, admin, db, group, qualityModel)
	if err := admin.saveCodexModelChannels(qualityModel, []int64{group}); err != nil {
		t.Fatal(err)
	}
	work := saveCodexRouteTestWork(t, db, group, qualityModel, "2026-12-08T01:00:00Z")
	if err := admin.saveDetectionJudgment(work, "fail"); err != nil {
		t.Fatal(err)
	}
	routes, err := admin.listResponsesRoutes()
	if err != nil || len(routes) != 1 || routes[0].QualityStatus != "paused" {
		t.Fatalf("expected quality pause: %v", err)
	}
	return detectionTarget{routes[0].Channels[0].StationID, group, qualityModel}
}

func TestCodexRouteQualityOverrideMySQL(t *testing.T) {
	admin, relay, db := testNodePair(t)
	target := pausedQualityTarget(t, admin, db)
	start := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	qualityOverrideClock(t, admin, start)
	qualityOverrideRequest(t, admin, target, "POST", "", 200)
	qualityOverrideClock(t, relay, start.Add(29*time.Minute+59*time.Second))
	handler := newHandler(nil, false)
	handler.workspace = relay
	cookie := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	view := callWeb(handler, httptest.NewRequest("GET", "/api/codex/routes", nil), cookie)
	var result struct {
		Routes []struct {
			Status   string `json:"quality_status"`
			Channels []struct {
				Until    string `json:"override_until"`
				Judgment string `json:"judgment"`
			} `json:"channels"`
		} `json:"routes"`
	}
	if view.Code != 200 || json.Unmarshal(view.Body.Bytes(), &result) != nil || len(result.Routes) != 1 ||
		result.Routes[0].Status != "override" || len(result.Routes[0].Channels) != 1 ||
		result.Routes[0].Channels[0].Until != "2026-12-10T09:30:00Z" || result.Routes[0].Channels[0].Judgment != "fail" {
		t.Fatal("default override must be shared for 30 minutes without changing the review")
	}
	var hosts []string
	post := qualityRelay(t, relay, func(host string) { hosts = append(hosts, host) })
	if response := post(); response.Code != 200 || len(hosts) != 1 || hosts[0] != "primary" {
		t.Fatal("override should forward before expiry")
	}
	qualityOverrideClock(t, relay, start.Add(30*time.Minute))
	if response := post(); response.Code != 503 || !strings.Contains(response.Body.String(), "relay_quality_unavailable") || len(hosts) != 1 {
		t.Fatal("strict policy should pause at the exact deadline")
	}
}

func TestCodexRouteQualityOverrideDurationsMySQL(t *testing.T) {
	admin, relay, db := testNodePair(t)
	start := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	qualityOverrideClock(t, admin, start)
	target := pausedQualityTarget(t, admin, db)
	plan := recoveryScenario{first: admin, start: start}
	plan.expect(t, "waiting", 3, 30)
	for _, invalid := range []string{"null", "0", "-15", "31", "120.5", `"60"`, "121"} {
		qualityOverrideRequest(t, admin, target, "POST", invalid, 400)
	}
	wrong := target
	wrong.StationID++
	qualityOverrideRequest(t, admin, wrong, "POST", "30", 400)
	post := qualityRelay(t, relay, func(string) {})
	for _, minutes := range []int{15, 30, 60, 120} {
		qualityOverrideClock(t, admin, start)
		qualityOverrideRequest(t, admin, target, "POST", fmt.Sprint(minutes), 200)
		deadline := start.Add(time.Duration(minutes) * time.Minute)
		qualityOverrideClock(t, relay, deadline.Add(-time.Second))
		if post().Code != 200 {
			t.Fatalf("%d-minute override expired early", minutes)
		}
		qualityOverrideClock(t, relay, deadline)
		if post().Code != 503 {
			t.Fatalf("%d-minute override outlived its deadline", minutes)
		}
		plan.expect(t, "waiting", 3, 30)
		start = deadline
	}
}

func TestCodexRouteQualityOverrideRevokeMySQL(t *testing.T) {
	admin, relay, db := testNodePair(t)
	target := pausedQualityTarget(t, admin, db)
	start := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	qualityOverrideClock(t, admin, start)
	qualityOverrideRequest(t, admin, target, "POST", "15", 200)
	qualityOverrideClock(t, relay, start.Add(10*time.Minute))
	qualityOverrideRequest(t, relay, target, "POST", "15", 200)
	qualityOverrideRequest(t, relay, target, "DELETE", "15", 400)
	reopened := secondRelayTestStore(t, db)
	qualityOverrideClock(t, reopened, start.Add(12*time.Minute))
	routes, err := reopened.listResponsesRoutes()
	if err != nil || len(routes) != 1 || routes[0].Channels[0].OverrideUntil != "2026-12-10T09:15:00Z" {
		t.Fatalf("restart must preserve original deadline: %v", err)
	}
	started, release := make(chan struct{}, 1), make(chan struct{})
	post := qualityRelay(t, reopened, func(string) { started <- struct{}{}; <-release })
	done := make(chan int, 1)
	go func() { done <- post().Code }()
	func() {
		defer close(release)
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("override did not reach upstream")
		}
		qualityOverrideRequest(t, relay, target, "DELETE", "", 200)
	}()
	if <-done != 200 || post().Code != 503 {
		t.Fatal("revoking an override must only pause new requests")
	}
}

func TestCodexRouteQualityOverridePriorityMySQL(t *testing.T) {
	admin, relay, db := testNodePair(t)
	const other = "gpt-6.3-astra"
	primary := saveCodexFixtureGroup(t, admin, "primary", qualityModel)
	backup := saveCodexFixtureGroup(t, admin, "backup", qualityModel, other)
	legacy := saveCodexFixtureGroup(t, admin, "legacy", qualityModel)
	order := []int64{primary, backup, legacy}
	for _, group := range order {
		saveCodexRoutePassingWork(t, admin, db, group, qualityModel)
	}
	saveCodexRoutePassingWork(t, admin, db, backup, other)
	if err := admin.saveCodexModelChannels(qualityModel, order); err != nil {
		t.Fatal(err)
	}
	if err := admin.saveCodexModelChannels(other, []int64{backup}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE d FROM run_detection d JOIN run_groups g ON g.run_id=d.run_id WHERE g.group_id=?`, legacy); err != nil {
		t.Fatal(err)
	}
	fail := func(group int64, model string) {
		t.Helper()
		work := saveCodexRouteTestWork(t, db, group, model, "2026-12-08T01:00:00Z")
		if err := admin.saveDetectionJudgment(work, "fail"); err != nil {
			t.Fatal(err)
		}
	}
	fail(primary, qualityModel)
	fail(backup, qualityModel)
	fail(backup, other)
	routes, err := admin.listResponsesRoutes()
	if err != nil || len(routes) != 2 || routes[0].Model != qualityModel {
		t.Fatalf("missing routes: %v", err)
	}
	target := detectionTarget{routes[0].Channels[1].StationID, backup, qualityModel}
	qualityOverrideRequest(t, admin, target, "POST", "30", 200)
	var calls []string
	post := qualityRelay(t, relay, func(host string) { calls = append(calls, host) })
	check := func(want string) {
		t.Helper()
		calls = nil
		response := post()
		if strings.HasPrefix(want, "relay_") {
			if response.Code != 503 || len(calls) != 0 || !strings.Contains(response.Body.String(), want) {
				t.Fatalf("expected %s, got HTTP %d, calls %v", want, response.Code, calls)
			}
		} else if response.Code != 200 || !slices.Equal(calls, []string{want}) {
			t.Fatalf("expected %s, got HTTP %d, calls %v", want, response.Code, calls)
		}
	}
	check("legacy")
	fail(legacy, qualityModel)
	check("backup")
	requests, err := relay.listCodexRequests()
	if err != nil || len(requests) < 2 || requests[0].RouteReason == nil || !strings.Contains(*requests[0].RouteReason, "临时放行") {
		t.Fatal("request history should identify a temporary override, not a pass")
	}
	routes, err = relay.listResponsesRoutes()
	if err != nil || routes[1].QualityStatus != "paused" || routes[0].GroupID != primary || routes[0].SelectedGroupID != backup {
		t.Fatal("override changed the saved order or affected another model")
	}
	freezeCodexRouteForTest(t, db, qualityModel, backup)
	check("relay_quality_unavailable")
	resetCodexRouteHealth(t, db, qualityModel, backup)
	if _, err := db.Exec(`UPDATE station_groups SET active=0 WHERE id=?`, backup); err != nil {
		t.Fatal(err)
	}
	check("relay_quality_unavailable")
	if _, err := db.Exec(`UPDATE station_groups SET active=1 WHERE id=?`, backup); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE relay_group_bindings SET unavailable=1 WHERE group_id=?`, backup); err != nil {
		t.Fatal(err)
	}
	check("relay_quality_unavailable")
	freezeCodexRouteForTest(t, db, qualityModel, primary)
	freezeCodexRouteForTest(t, db, qualityModel, legacy)
	check("relay_unavailable")
	if _, err := db.Exec(`UPDATE relay_group_bindings SET unavailable=0 WHERE group_id=?`, backup); err != nil {
		t.Fatal(err)
	}
	check("backup")
	resetCodexRouteHealth(t, db, qualityModel, legacy)
	recovered := saveCodexRouteTestWork(t, db, legacy, qualityModel, "2026-12-10T01:00:00Z")
	if err := admin.saveDetectionJudgment(recovered, "pass"); err != nil {
		t.Fatal(err)
	}
	check("legacy")
}
