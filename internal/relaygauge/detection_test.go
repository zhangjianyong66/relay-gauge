package relaygauge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

func TestDetectionWorksAndJudgmentsMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := bytes.Repeat([]byte{61}, 32)
	target := enrollTestDatabase(t, db, key)
	openStore := func() *store {
		t.Helper()
		s, err := startTestStore(t, db, target, key)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.close)
		return s
	}
	first, second := openStore(), openStore()
	type generation struct {
		model  string
		result chan int
	}
	upstreamCalls := make(chan generation, 4)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input generationResponsesRequest
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil || !input.codexResponsesBaseShape() ||
			r.Method != http.MethodPost || r.URL.Path != "/v1/responses" ||
			r.Header.Get("Authorization") != "Bearer group-key" {
			t.Error("detection upstream did not receive the fixed prompt and saved group credential")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		call := generation{model: input.Model, result: make(chan int, 1)}
		upstreamCalls <- call
		select {
		case status := <-call.result:
			if status == http.StatusOK {
				writeGenerationStream(w, stubPreview)
			} else {
				w.WriteHeader(status)
			}
		case <-r.Context().Done():
		}
	}))
	defer upstream.Close()
	defer first.close()
	defer second.close()
	saved, err := first.saveStation(StationInput{Name: "检测站", BaseURL: upstream.URL, Groups: []GroupInput{
		{Name: "第一组", Model: "gpt-5-mini", APIKey: "group-key"},
		{Name: "第二组", Model: "gpt-5-mini", APIKey: "group-key"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	left, right := station.Groups[0].ID, station.Groups[1].ID
	a, b := newHandler(first, false), newHandler(second, false)
	sessionA := &http.Cookie{Name: sessionCookie, Value: a.createSession()}
	sessionB := &http.Cookie{Name: sessionCookie, Value: b.createSession()}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO codex_model_routes (id, routes_json) VALUES (1, ?)`, fmt.Sprintf(`{"gpt-5":%d}`, left))
	defaultRequest := func(stationID, groupID int64, model string) *http.Request {
		return newWebJSON("/api/detection/default-model", fmt.Sprintf(`{"station_id":%d,"group_id":%d,"model":%q}`, stationID, groupID, model))
	}
	startRequest := func(groupID int64, model string) *http.Request {
		return newWebJSON("/api/detection/runs", fmt.Sprintf(`{"station_id":%d,"group_id":%d,"model":%q}`, station.ID, groupID, model))
	}
	start := func(h *benchmarkHandler, session *http.Cookie, groupID int64) int64 {
		t.Helper()
		response := callWeb(h, startRequest(groupID, "gpt-5"), session)
		if response.Code != http.StatusAccepted {
			t.Fatalf("submit generation: %d %s", response.Code, response.Body)
		}
		id, err := acceptedGenerationID(response.Body.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	waitForUpstream := func() generation {
		t.Helper()
		select {
		case call := <-upstreamCalls:
			if call.model != "gpt-5" {
				t.Fatalf("upstream model = %q", call.model)
			}
			return call
		case <-time.After(5 * time.Second):
			t.Fatal("generation did not reach upstream")
			return generation{}
		}
	}
	readState := func() benchmarkState {
		t.Helper()
		response := callWeb(b, httptest.NewRequest(http.MethodGet, "/api/state", nil), sessionB)
		var state benchmarkState
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &state) != nil {
			t.Fatalf("state: %d %s", response.Code, response.Body)
		}
		return state
	}
	waitStatus := func(id int64, status string) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(15 * time.Millisecond) {
			state := readState()
			if slices.ContainsFunc(state.Runs, func(run runView) bool { return run.ID == id && run.Status == status }) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("run %d did not become %q: %+v", id, status, state.Runs)
			}
		}
	}
	judgeRequest := func(id int64, judgment string) *http.Request {
		return newWebJSON(fmt.Sprintf("/api/runs/%d/judgment", id), fmt.Sprintf(`{"judgment":%q}`, judgment))
	}
	requireStatus := func(response *httptest.ResponseRecorder, want int) {
		t.Helper()
		if response.Code != want {
			t.Fatalf("response = %d, want %d: %s", response.Code, want, response.Body)
		}
	}
	requireConclusion := func(judged, latest int64, judgment string, pending bool) {
		t.Helper()
		state := readState()
		index := slices.IndexFunc(state.DetectionConclusions, func(c detectionConclusion) bool {
			return c.StationID == station.ID && c.GroupID == left && c.Model == "gpt-5"
		})
		if index < 0 {
			t.Fatal("state did not include the detection conclusion")
		}
		conclusion := state.DetectionConclusions[index]
		if conclusion.Pending != pending || conclusion.LatestWorkID != latest ||
			conclusion.Judgment == nil || *conclusion.Judgment != judgment ||
			conclusion.JudgedRunID == nil || *conclusion.JudgedRunID != judged {
			t.Fatalf("unexpected conclusion: %+v", conclusion)
		}
	}

	requireStatus(callWeb(a, startRequest(left, "gpt-5"), nil), http.StatusUnauthorized)
	requireStatus(callWeb(a, startRequest(left, "claude"), sessionA), http.StatusBadRequest)
	if state := readState(); len(state.DetectionConclusions) != 0 || state.Stations[0].Groups[0].DefaultGenerationModel != "" {
		t.Fatalf("unexpected initial detection state: %+v", state)
	}
	requireStatus(callWeb(a, defaultRequest(station.ID, left, "gpt-5"), nil), http.StatusUnauthorized)
	foreignDefault := defaultRequest(station.ID, left, "gpt-5")
	foreignDefault.Header.Set("Origin", "null")
	requireStatus(callWeb(a, foreignDefault, sessionA), http.StatusForbidden)
	requireStatus(callWeb(a, defaultRequest(station.ID+1, left, "gpt-5"), sessionA), http.StatusBadRequest)
	requireStatus(callWeb(a, defaultRequest(station.ID, left, "gpt-4o-transcribe"), sessionA), http.StatusBadRequest)
	requireStatus(callWeb(a, defaultRequest(station.ID, left, "gpt-5"), sessionA), http.StatusOK)
	const defaultGenerationModel = "openai/GPT-5-Mini-Custom"
	response := callWeb(a, defaultRequest(station.ID, left, defaultGenerationModel), sessionA)
	requireStatus(response, http.StatusOK)
	var setting map[string]string
	if err := json.Unmarshal(response.Body.Bytes(), &setting); err != nil || setting["default_generation_model"] != defaultGenerationModel {
		t.Fatalf("unexpected saved default generation model: %s", response.Body)
	}
	if state := readState(); state.Stations[0].Groups[0].DefaultGenerationModel != defaultGenerationModel ||
		state.Stations[0].Groups[1].DefaultGenerationModel != "" || len(state.Runs) != 0 {
		t.Fatalf("saving a default affected the wrong group or started a run: %+v", state)
	}
	if model, err := second.loadDefaultGPTModel(); err != nil || model != initialDefaultGPTModel {
		t.Fatalf("global model after saving a group default = %q, %v", model, err)
	}
	oldID := start(a, sessionA, left)
	old := waitForUpstream()
	conflict := callWeb(b, startRequest(left, "gpt-5-mini"), sessionB)
	requireStatus(conflict, http.StatusConflict)
	if !bytes.Contains(conflict.Body.Bytes(), []byte(`"code":"group_run_active"`)) {
		t.Fatalf("missing busy code: %s", conflict.Body)
	}
	requireStatus(callWeb(b, judgeRequest(oldID, "pass"), sessionB), http.StatusNotFound)
	rightID := start(b, sessionB, right)
	waitForUpstream().result <- http.StatusOK
	old.result <- http.StatusOK
	waitStatus(oldID, "success")
	waitStatus(rightID, "success")

	requireStatus(callWeb(a, judgeRequest(oldID, "pass"), nil), http.StatusUnauthorized)
	crossOrigin := judgeRequest(oldID, "pass")
	crossOrigin.Header.Set("Origin", "null")
	requireStatus(callWeb(a, crossOrigin, sessionA), http.StatusForbidden)
	requireStatus(callWeb(a, judgeRequest(oldID, "unknown"), sessionA), http.StatusBadRequest)
	requireStatus(callWeb(a, judgeRequest(oldID, "pass"), sessionA), http.StatusOK)
	requireConclusion(oldID, oldID, "pass", false)

	newID := start(a, sessionA, left)
	waitForUpstream().result <- http.StatusOK
	waitStatus(newID, "success")
	requireConclusion(oldID, newID, "pass", true)
	requireStatus(callWeb(a, judgeRequest(newID, "fail"), sessionA), http.StatusOK)
	requireStatus(callWeb(a, judgeRequest(oldID, "fail"), sessionA), http.StatusOK)
	requireStatus(callWeb(a, judgeRequest(oldID, "pass"), sessionA), http.StatusOK)
	requireConclusion(newID, newID, "fail", false)

	timeoutID := start(a, sessionA, left)
	waitForUpstream().result <- http.StatusGatewayTimeout
	waitStatus(timeoutID, "timeout")
	var persistedTimeout bool
	if err := db.QueryRowContext(t.Context(), "SELECT timed_out FROM run_detection WHERE run_id = ?", timeoutID).Scan(&persistedTimeout); err != nil || !persistedTimeout {
		t.Fatalf("new timeout was not persisted: %v, %v", persistedTimeout, err)
	}
	requireStatus(callWeb(a, judgeRequest(timeoutID, "pass"), sessionA), http.StatusNotFound)
	requireConclusion(newID, newID, "fail", false)
	retryID := start(a, sessionA, left)
	waitForUpstream().result <- http.StatusOK
	waitStatus(retryID, "success")
	requireConclusion(newID, retryID, "fail", true)

	routes, err := second.listResponsesRoutes()
	if err != nil || len(routes) != 1 || routes[0].GroupID != left {
		t.Fatalf("generating and judging changed routes: %v, %v", routes, err)
	}
	exec("UPDATE codex_model_routes SET routes_json = ? WHERE id = 1", fmt.Sprintf(`{"gpt-5":%d}`, right))
	state := readState()
	if state.Stations[0].Groups[0].Model != "gpt-5-mini" || state.Stations[0].Groups[0].DefaultGenerationModel != defaultGenerationModel ||
		!slices.ContainsFunc(state.Runs, func(run runView) bool {
			return run.ID == oldID && run.StationID == station.ID && run.GroupID != nil && *run.GroupID == left && run.Model == "gpt-5"
		}) {
		t.Fatalf("route rebinding or explicit generation changed work ownership: %+v", state)
	}
	preview := callWeb(b, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/runs/%d/preview", oldID), nil), sessionB)
	requireStatus(preview, http.StatusOK)
	if preview.Body.String() != stubPreview || preview.Header().Get("Content-Security-Policy") != previewPolicy {
		t.Fatal("old work lost its sandboxed preview")
	}

	legacy, err := db.ExecContext(t.Context(), `INSERT INTO runs (station_id, station_name, base_url, model, created_at, status, error)
		VALUES (?, ?, ?, 'gpt-5', '2026-12-07T00:00:00.000+00:00', 'error', '等待 API 响应超时。')`, station.ID, station.Name, upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	legacyID, err := legacy.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	exec("INSERT INTO run_groups (run_id, group_id, group_name) VALUES (?, ?, '第一组')", legacyID, left)
	waitStatus(legacyID, "timeout")

	getNotifications := func(path string) *httptest.ResponseRecorder {
		return callWeb(b, httptest.NewRequest(http.MethodGet, "/api/notifications"+path, nil), sessionB)
	}
	requireStatus(callWeb(a, httptest.NewRequest(http.MethodGet, "/api/notifications", nil), nil), http.StatusUnauthorized)
	requireStatus(getNotifications("?before=1&after=0"), http.StatusBadRequest)
	requireStatus(getNotifications("?after=-1"), http.StatusBadRequest)
	response = getNotifications("")
	requireStatus(response, http.StatusOK)
	var page notificationPage
	if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil || len(page.Items) != 3 ||
		page.Items[0].Run.ID != retryID || page.Items[1].Run.Status != "timeout" ||
		page.Items[1].Run.ID != timeoutID || page.Items[0].Created == 0 || page.Items[0].Duration == nil {
		t.Fatalf("notification history = %s (%v)", response.Body, err)
	}
	newest := page.Items[0].ID
	for i := 0; i < 2; i++ {
		requireStatus(callWeb(a, newWebJSON(fmt.Sprintf("/api/notifications/%d/read", page.Items[1].ID), "{}"), sessionA), http.StatusOK)
	}
	if summary, err := second.notificationSummary(); err != nil || summary.Unread != 2 || summary.Latest != newest {
		t.Fatalf("shared notification summary: %+v, %v", summary, err)
	}
	postAll := func() *http.Request {
		return newWebJSON("/api/notifications/read-all", fmt.Sprintf(`{"through_id":%d}`, page.Items[1].ID))
	}
	foreign := postAll()
	foreign.Header.Set("Origin", "null")
	requireStatus(callWeb(a, foreign, sessionA), http.StatusForbidden)
	requireStatus(callWeb(a, postAll(), sessionA), http.StatusOK)
	if summary, err := second.notificationSummary(); err != nil || summary.Unread != 1 {
		t.Fatalf("bulk read included newer notification: %+v, %v", summary, err)
	}
	if older, err := second.notifications(newest, -1); err != nil || len(older.Items) != 1 || !older.Items[0].Read {
		t.Fatalf("older page: %+v, %v", older, err)
	}
	if newer, err := second.notifications(0, page.Items[1].ID); err != nil || len(newer.Items) != 1 || newer.Items[0].Read {
		t.Fatalf("incremental page: %+v, %v", newer, err)
	}
	requireConclusion(newID, retryID, "fail", true)
	reviewPage := func(view string) []notification {
		t.Helper()
		response := getNotifications("?view=" + view)
		requireStatus(response, http.StatusOK)
		var result notificationPage
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result.Items
	}
	if history := reviewPage("all"); len(history) != 5 {
		t.Fatalf("history lost reviewed works or read failures: %d", len(history))
	}
	if alerts := reviewPage("exceptions"); len(alerts) != 1 || alerts[0].Run.ID != timeoutID || !alerts[0].Read {
		t.Fatal("read timeout missing from exceptions")
	}
	requireStatus(callWeb(a, newWebJSON("/api/notifications/read-all", fmt.Sprintf(`{"through_id":%d}`, newest)), sessionA), http.StatusOK)
	if pending := reviewPage("pending"); len(pending) != 2 || pending[0].Run.ID != retryID || !pending[0].Read {
		t.Fatal("read is not a judgment")
	}
	latestID := start(a, sessionA, left)
	waitForUpstream().result <- http.StatusOK
	waitStatus(latestID, "success")
	if pending := reviewPage("pending"); len(pending) != 2 || pending[0].Run.ID != latestID {
		t.Fatal("new success did not replace pending work")
	}
	requireStatus(callWeb(a, judgeRequest(latestID, "pass"), sessionA), http.StatusOK)
	if pending := reviewPage("pending"); len(pending) != 1 || pending[0].Run.ID != rightID {
		t.Fatal("review resurrected an older work on the second device")
	}
	requireStatus(callWeb(a, judgeRequest(retryID, "fail"), sessionA), http.StatusOK)
	requireStatus(getNotifications("?view=unknown"), http.StatusBadRequest)
}

func TestDetectionConclusionUsesGeneratedTime(t *testing.T) {
	groupID, otherGroupID := int64(7), int64(8)
	pass, fail := "pass", "fail"
	runs := []runView{
		{ID: 6, StationID: 1, GroupID: &groupID, Model: "gpt-5", CreatedAt: "2026-12-07T07:59:00+08:00", Status: "success", Judgment: &fail},
		{ID: 5, StationID: 2, GroupID: &groupID, Model: "gpt-5", CreatedAt: "2026-12-07T00:00:00Z", Status: "success", Judgment: &fail},
		{ID: 4, StationID: 1, GroupID: &otherGroupID, Model: "gpt-5", CreatedAt: "2026-12-07T00:00:00Z", Status: "success", Judgment: &fail},
		{ID: 3, StationID: 1, GroupID: &groupID, Model: "gpt-5-mini", CreatedAt: "2026-12-07T00:00:00Z", Status: "success", Judgment: &fail},
		{ID: 2, StationID: 1, GroupID: &groupID, Model: "gpt-5", CreatedAt: "2026-12-07T00:00:00Z", Status: "success", Judgment: &pass},
		{ID: 1, StationID: 1, GroupID: &groupID, Model: "gpt-5", CreatedAt: "2026-12-07T00:00:01Z", Status: "success"},
	}
	conclusions := detectionConclusions(runs)
	if len(conclusions) != 4 {
		t.Fatalf("expected separate conclusions per site, group and model: %+v", conclusions)
	}
	conclusion := conclusions[0]
	if conclusion.LatestWorkID != 1 || !conclusion.Pending || conclusion.JudgedRunID == nil ||
		*conclusion.JudgedRunID != 2 || conclusion.Judgment == nil || *conclusion.Judgment != pass {
		t.Fatalf("conclusion did not use absolute generation time: %+v", conclusion)
	}
}
