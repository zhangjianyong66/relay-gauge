package modelcheck

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"modelcheck/internal/responses"
)

func saveCodexRouteTestWork(t *testing.T, db *sql.DB, groupID int64, model, createdAt string) int64 {
	t.Helper()
	result, err := db.ExecContext(t.Context(), `INSERT INTO runs (station_id, station_name, base_url, model, created_at, status, html)
		SELECT s.id, s.name, s.base_url, ?, ?, 'success', '<svg/>'
		FROM station_groups g JOIN stations s ON s.id = g.station_id WHERE g.id = ?`, model, createdAt, groupID)
	if err != nil {
		t.Fatal(err)
	}
	runID, err := result.LastInsertId()
	if err != nil || runID <= 0 {
		t.Fatalf("failed to insert a successful detection run for group %d: %d, %v", groupID, runID, err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO run_groups (run_id, group_id, group_name)
		SELECT ?, id, name FROM station_groups WHERE id = ?`, runID, groupID); err != nil {
		t.Fatal(err)
	}
	return runID
}

func saveCodexRoutePassingWork(t *testing.T, s *store, db *sql.DB, groupID int64, model string) {
	t.Helper()
	runID := saveCodexRouteTestWork(t, db, groupID, model, "2026-12-07T00:00:00Z")
	if err := s.saveDetectionJudgment(runID, "pass"); err != nil {
		t.Fatal(err)
	}
}

func resetCodexRouteHealth(t *testing.T, db *sql.DB, model string, groupIDs ...int64) {
	t.Helper()
	for _, groupID := range groupIDs {
		if _, err := db.ExecContext(t.Context(),
			"DELETE FROM codex_model_route_health WHERE model = ? AND group_id = ?", model, groupID); err != nil {
			t.Fatalf("reset route health for %s/%d: %v", model, groupID, err)
		}
	}
}

func TestCodexRouteReviewAndAvailabilityMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	s, db := openRelayTestStore(t)
	const model = "gpt-6.3-astra"
	const otherModel = "gpt-5.5"
	first := saveCodexFixtureGroup(t, s, "route-first", model, otherModel)
	second := saveCodexFixtureGroup(t, s, "route-second", model)
	h := newHandler(s, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}

	call := func(req *http.Request, status int, message string) []byte {
		t.Helper()
		res := callWeb(h, req, cookie)
		if res.Code != status || !strings.Contains(res.Body.String(), message) {
			t.Fatalf("%s %s = %d %s, want %d containing %q", req.Method, req.URL, res.Code, res.Body, status, message)
		}
		return res.Body.Bytes()
	}
	save := func(path, model string, groupID int64, status int, message string) {
		t.Helper()
		call(newWebJSON(path, fmt.Sprintf(`{"model":%q,"group_id":%d}`, model, groupID)), status, message)
	}
	judge := func(runID int64, verdict string) {
		t.Helper()
		call(newWebJSON(fmt.Sprintf("/api/runs/%d/judgment", runID), fmt.Sprintf(`{"judgment":%q}`, verdict)), http.StatusOK, "")
	}
	requireSaved := func(groupID int64) {
		t.Helper()
		body := call(httptest.NewRequest(http.MethodGet, "/api/codex/routes", nil), http.StatusOK, "")
		var result struct {
			Routes []responsesRoute `json:"routes"`
		}
		if err := json.Unmarshal(body, &result); err != nil {
			t.Fatal(err)
		}
		if groupID == 0 {
			if result.Routes == nil || len(result.Routes) != 0 {
				t.Fatalf("empty routes = %s", body)
			}
		} else if len(result.Routes) != 1 || result.Routes[0].Model != model || result.Routes[0].GroupID != groupID {
			t.Fatalf("saved routes = %s, want %s at group %d", body, model, groupID)
		}
	}

	const reviewRequired = "检测并判定过关"
	// A review from another model or group cannot authorize this route.
	saveCodexRoutePassingWork(t, s, db, first, otherModel)
	saveCodexRoutePassingWork(t, s, db, second, model)
	save("/api/codex/routes", model, first, http.StatusBadRequest, reviewRequired)
	save("/api/codex/relay-group", model, first, http.StatusBadRequest, reviewRequired)
	// The legacy group-wide endpoint must not partially apply an unreviewed model.
	call(newWebJSON("/api/codex/relay-group", fmt.Sprintf(`{"group_id":%d}`, first)), http.StatusBadRequest, reviewRequired)
	requireSaved(0)

	older := saveCodexRouteTestWork(t, db, first, model, "2026-12-07T02:00:00+02:00")
	judge(older, "pass")
	newer := saveCodexRouteTestWork(t, db, first, model, "2026-12-07T00:00:01Z")
	save("/api/codex/routes", model, first, http.StatusOK, "")
	requireSaved(first)
	judge(newer, "fail")
	judge(older, "pass")
	save("/api/codex/routes", model, first, http.StatusBadRequest, reviewRequired)

	key, _, err := s.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	upstream, err := s.responsesUpstream(key, model)
	if err != nil || upstream.GroupID != first {
		t.Fatalf("forwarding after a failed review used group %d, error %v", upstream.GroupID, err)
	}
	catalog, err := s.responsesUpstream(key, "")
	if err != nil || len(catalog.Models) != 1 || catalog.Models[0] != model {
		t.Fatalf("catalog after a failed review = %v, error %v", catalog.Models, err)
	}

	unsupported := saveCodexRouteTestWork(t, db, second, otherModel, "2026-12-07T00:00:02Z")
	judge(unsupported, "pass")
	save("/api/codex/routes", otherModel, second, http.StatusBadRequest, "不支持该模型")
	save("/api/codex/routes", model, second, http.StatusOK, "")
	requireSaved(second)

	if _, err := db.ExecContext(t.Context(), "UPDATE station_group_secrets SET ciphertext = '' WHERE group_id = ?", second); err != nil {
		t.Fatal(err)
	}
	save("/api/codex/routes", model, second, http.StatusBadRequest, "专用 Key 不可用")
	settings := requireCodexRoutes(t, s, map[string]int64{model: second})
	if len(settings.Groups) != 1 || settings.Groups[0].ID != first {
		t.Fatalf("group catalog with invalid credentials = %+v", settings.Groups)
	}
	if _, err := s.responsesUpstream(key, model); !errors.Is(err, responses.ErrUnavailable) {
		t.Fatalf("forwarding with an invalid group credential returned %v", err)
	}
	requireSaved(second)

	del := newWebJSON("/api/codex/routes", fmt.Sprintf(`{"model":%q}`, model))
	del.Method = http.MethodDelete
	call(del, http.StatusOK, "")
	requireSaved(0)
	if err := s.authorizeCodexKey(key); err != nil {
		t.Fatal("route changes invalidated the client key", err)
	}
}

// Clearing the last migrated route must also survive a restart with the old group still configured.
func TestResponsesLegacyGroupAfterRouteRemoval(t *testing.T) {
	s, db := openRelayTestStore(t)
	const model = "gpt-6.3-astra"
	group := saveCodexFixtureGroup(t, s, "original", model)
	key, _, err := s.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE codex_relay_settings SET group_id = ? WHERE id = 1", group); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := s.bootstrapCodexRelay(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := s.responsesUpstream(key, model); err != nil {
		t.Fatal(err)
	}
	if err := s.saveCodexModelRoute("gpt-5-not-in-group", group); err == nil || !strings.Contains(err.Error(), "Codex CLI 目录元数据") {
		t.Fatal("accepted model missing from group")
	}
	if err := s.deleteResponsesRoute(model); err != nil {
		t.Fatal(err)
	}
	if err := s.bootstrapCodexRelay(dir); err != nil {
		t.Fatal(err)
	}
	items, err := s.listResponsesRoutes()
	if err != nil || len(items) != 0 {
		t.Fatalf("routes after removal = %v, %v", items, err)
	}
	if _, err := s.responsesUpstream(key, model); !errors.Is(err, responses.ErrUnconfigured) {
		t.Fatalf("reactivated legacy group after removal: %v", err)
	}
}

func TestCodexRouteCredentials(t *testing.T) {
	h := newTestHandler(t, nil, "admin", false)
	h.responses = &responses.Proxy{}
	cookie := webLoginCookie(t, callWeb(h, newWebJSON("/api/login", `{"password":"admin"}`), nil))
	if res := callWeb(h, httptest.NewRequest(http.MethodGet, "/v1/models", nil), cookie); res.Code != http.StatusUnauthorized {
		t.Fatalf("workbench session read catalog: %d", res.Code)
	}
	req := newWebJSON("/api/codex/routes", `{"model":"gpt-5","group_id":1}`)
	req.Header.Set("Authorization", "Bearer client")
	if res := callWeb(h, req, nil); res.Code != http.StatusUnauthorized {
		t.Fatalf("client key wrote a route: %d", res.Code)
	}
	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		req := newWebJSON("/api/codex/routes", `{"model":"gpt-5","group_id":1}`)
		req.Method = method
		req.Header.Set("Origin", "https://other.example")
		if res := callWeb(h, req, cookie); res.Code != http.StatusForbidden {
			t.Fatalf("cross-origin %s: %d", method, res.Code)
		}
	}
}

func TestCodexOrderedChannelsSkipFrozenPrimary(t *testing.T) {
	parallelDatabaseTest(t)
	s, db := openRelayTestStore(t)
	const model = "gpt-6.3-astra"
	first := saveCodexFixtureGroup(t, s, "ordered-first", model)
	second := saveCodexFixtureGroup(t, s, "ordered-second", model)
	for _, groupID := range []int64{first, second} {
		saveCodexRoutePassingWork(t, s, db, groupID, model)
	}
	key, _, err := s.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	h := newHandler(s, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	resp := callWeb(h, newWebJSON("/api/codex/routes", fmt.Sprintf(`{"model":%q,"channels":[%d,%d]}`, model, first, second)), cookie)
	if resp.Code != http.StatusOK {
		t.Fatalf("save ordered channels = %d %s", resp.Code, resp.Body)
	}
	resp = callWeb(h, httptest.NewRequest(http.MethodGet, "/api/codex/routes", nil), cookie)
	if resp.Code != http.StatusOK || !strings.Contains(resp.Body.String(), `"channels"`) {
		t.Fatalf("ordered route response = %d %s", resp.Code, resp.Body)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO codex_model_route_health
		(model, group_id, failure_count, frozen_at, frozen_until, freeze_reason, updated_at)
		VALUES (?, ?, 0, UTC_TIMESTAMP(6), DATE_ADD(UTC_TIMESTAMP(6), INTERVAL 5 MINUTE), 'connect', UTC_TIMESTAMP(6))`, model, first); err != nil {
		t.Fatal(err)
	}
	upstream, err := s.responsesUpstream(key, model)
	if err != nil || upstream.GroupID != second || upstream.RoutePosition != 2 || !upstream.RouteSwitched {
		t.Fatalf("ordered selection = group %d position %d switched %t error %v", upstream.GroupID, upstream.RoutePosition, upstream.RouteSwitched, err)
	}
	if _, err := db.ExecContext(t.Context(), "DELETE FROM codex_model_route_health WHERE model=? AND group_id=?", model, first); err != nil {
		t.Fatal(err)
	}
	upstream, err = s.responsesUpstream(key, model)
	if err != nil || upstream.GroupID != first || upstream.Health == nil {
		t.Fatalf("primary selection before health failures = group %d, callback %v, error %v", upstream.GroupID, upstream.Health != nil, err)
	}
	for range 3 {
		upstream.Health(responses.HealthResult{Outcome: "error", Kind: "connect"})
	}
	var frozenUntil sql.NullTime
	if err := db.QueryRowContext(t.Context(), "SELECT frozen_until FROM codex_model_route_health WHERE model=? AND group_id=?", model, first).Scan(&frozenUntil); err != nil || !frozenUntil.Valid {
		t.Fatalf("health threshold did not freeze primary: valid=%v error=%v", frozenUntil.Valid, err)
	}
	// A successful request clears the rolling counter but cannot shorten an active cooldown.
	upstream.Health(responses.HealthResult{Outcome: "success"})
	var stillFrozen sql.NullTime
	if err := db.QueryRowContext(t.Context(), "SELECT frozen_until FROM codex_model_route_health WHERE model=? AND group_id=?", model, first).Scan(&stillFrozen); err != nil || !stillFrozen.Valid {
		t.Fatalf("success cleared active cooldown: valid=%v error=%v", stillFrozen.Valid, err)
	}
	if err := s.saveCodexModelChannels(model, []int64{second}); err != nil {
		t.Fatal(err)
	}
	var healthRows int
	if err := db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM codex_model_route_health WHERE model=? AND group_id=?", model, first).Scan(&healthRows); err != nil || healthRows != 0 {
		t.Fatalf("deleted channel health remained: rows=%d error=%v", healthRows, err)
	}
	upstream.Health(responses.HealthResult{Outcome: "error", Kind: "connect"})
	if err := db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM codex_model_route_health WHERE model=? AND group_id=?", model, first).Scan(&healthRows); err != nil || healthRows != 0 {
		t.Fatalf("in-flight callback recreated deleted channel health: rows=%d error=%v", healthRows, err)
	}
}
