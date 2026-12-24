package relaygauge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"relaygauge/internal/relayprotocol"
)

type relaySyncTestProtocol struct {
	*relayScenario
	started chan<- int
	release <-chan struct{}
	done    <-chan struct{}
	index   int
}

func (p *relaySyncTestProtocol) Groups(_ context.Context, session *relayprotocol.Session) ([]relayprotocol.Group, error) {
	if session.AccountID != fmt.Sprint(p.index+1) {
		return nil, relayprotocol.ErrUnauthorized
	}
	return slices.Clone(p.groups), nil
}

func (p *relaySyncTestProtocol) Models(ctx context.Context, key string) ([]string, error) {
	p.started <- p.index
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.done:
		return nil, context.Canceled
	case <-p.release:
	}
	if p.index == 1 {
		return nil, relayprotocol.ErrUnavailable
	}
	return p.relayScenario.Models(ctx, key)
}

func TestRelaySyncManagementConcurrencyMySQL(t *testing.T) {
	db, sqlDB := openRelayTestStore(t)
	service := newRelayService(db)
	other := newRelayService(secondRelayTestStore(t, sqlDB))
	started := make(chan int, 4)
	var connections [4]relayConnection
	var releases [4]chan struct{}
	protocols := make(map[string]relayprotocol.Protocol)
	for i := range connections {
		panel := fmt.Sprintf("https://station-%d.example.com", i+1)
		account := fmt.Sprint(i + 1)
		session, err := json.Marshal(relayprotocol.Session{AccountID: account})
		if err != nil {
			t.Fatal(err)
		}
		connection, err := db.saveRelayConnection(relayConnection{Name: fmt.Sprintf("第 %d 站", i+1), Provider: "sub2api",
			PanelURL: panel, BaseURL: panel + "/v1", AccountID: account, Session: session})
		if err != nil {
			t.Fatal(err)
		}
		groupName := fmt.Sprintf("第 %d 站基础组", i+1)
		if _, err := db.saveRelayGroup(t.Context(), relayGroupInput{ConnectionID: connection.ID, Revision: connection.Revision,
			RemoteID: "22", RemoteKeyID: "owned-key", Name: groupName, Model: "gpt-5", APIKey: "fixture-original-key",
			Multiplier: 1, StableID: true}); err != nil {
			t.Fatal(err)
		}
		connections[i], err = db.loadRelayConnection(connection.ID)
		if err != nil {
			t.Fatal(err)
		}
		releases[i] = make(chan struct{})
		protocols[panel] = &relaySyncTestProtocol{
			relayScenario: &relayScenario{t: t, groups: []relayprotocol.Group{{ID: "22", Name: groupName, Multiplier: 2}},
				keys:   map[string][]relayprotocol.Key{"22": {{ID: "owned-key", GroupID: "22", Name: "model-check-local", Usable: true}}},
				models: map[string][]string{"fixture-secret-owned-key": {"gpt-5-mini"}}},
			started: started, release: releases[i], done: t.Context().Done(), index: i,
		}
	}
	service.factory = func(_, panel string) (relayprotocol.Protocol, error) {
		protocol := protocols[panel]
		if protocol == nil {
			return nil, fmt.Errorf("unexpected relay panel %q", panel)
		}
		return protocol, nil
	}
	other.factory = service.factory
	firstHandler := &benchmarkHandler{relay: service, sessions: map[string]time.Time{"first-tab": time.Now().Add(time.Hour)}}
	secondHandler := &benchmarkHandler{relay: other, sessions: map[string]time.Time{"second-tab": time.Now().Add(time.Hour)}}
	type syncStatus struct {
		ID             string             `json:"job_id"`
		Status         string             `json:"status"`
		Processed      int                `json:"processed"`
		Total          int                `json:"total"`
		Active         []relaySyncStation `json:"active_stations"`
		Results        []relaySyncResult  `json:"results"`
		CurrentStation string             `json:"current_station"`
		CurrentGroup   string             `json:"current_group"`
	}
	read := func(request *http.Request, session string) syncStatus {
		t.Helper()
		handler := firstHandler
		if session == "second-tab" {
			handler = secondHandler
		}
		response := callWeb(handler, request, &http.Cookie{Name: sessionCookie, Value: session})
		wantStatus := http.StatusOK
		if request.Method == http.MethodPost {
			wantStatus = http.StatusAccepted
		}
		var state syncStatus
		if response.Code != wantStatus || json.Unmarshal(response.Body.Bytes(), &state) != nil {
			t.Fatalf("sync response = %d %s", response.Code, response.Body)
		}
		return state
	}
	const statusURL = "/api/relay/sync/status"
	if state := read(httptest.NewRequest(http.MethodGet, statusURL, nil), "second-tab"); state.Status != "idle" || state.Active == nil || len(state.Active) != 0 {
		t.Fatalf("idle state = %+v", state)
	}
	start := func(session string) syncStatus {
		return read(newWebJSON("/api/relay/sync/start", `{}`), session)
	}
	job := start("first-tab")
	status := func() syncStatus {
		return read(httptest.NewRequest(http.MethodGet, statusURL+"?job_id="+job.ID, nil), "second-tab")
	}
	waitForStarted := func() int {
		t.Helper()
		select {
		case i := <-started:
			return i
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for a station to reach its model query, state = %+v", status())
			return -1
		}
	}
	first := []int{waitForStarted(), waitForStarted(), waitForStarted()}
	slices.Sort(first)
	if !slices.Equal(first, []int{0, 1, 2}) {
		t.Fatalf("first three stations = %v", first)
	}
	state := status()
	if state.ID != job.ID || state.Processed != 0 || len(state.Active) != 3 {
		t.Fatalf("observer did not discover job before clicking: %+v", state)
	}
	state = start("second-tab")
	if state.ID != job.ID || state.Status != "running" || state.Total != 4 || state.Processed != 0 || len(state.Active) != 3 || len(state.Results) != 0 {
		t.Fatalf("repeated start or active progress = %+v", state)
	}
	for i, active := range state.Active {
		if active.ConnectionID != connections[i].ID || active.StationName != connections[i].Name || active.GroupName != connections[i].Name+"基础组" {
			t.Fatalf("active station %d = %+v", i, active)
		}
	}
	if state.CurrentStation != state.Active[0].StationName || state.CurrentGroup != state.Active[0].GroupName {
		t.Fatalf("legacy progress fields = %q, %q", state.CurrentStation, state.CurrentGroup)
	}
	if lock, err := other.lockRelayStation(t.Context(), connections[0].ID, false); lock != nil || err != nil {
		if lock != nil {
			lock.release()
		}
		t.Fatalf("another instance acquired the active station lock: %v", err)
	}
	select {
	case next := <-started:
		t.Fatalf("station %d started before any slot was released", next)
	default:
	}
	close(releases[1])
	if next := waitForStarted(); next != 3 {
		t.Fatalf("station %d filled the open slot, want fourth station", next)
	}
	state = status()
	if state.ID != job.ID || state.Processed != 1 || len(state.Active) != 3 || len(state.Results) != 1 ||
		state.Results[0].StationName != connections[1].Name || state.Results[0].GroupName != connections[1].Name+"基础组" || state.Results[0].Status != "failed" ||
		state.Active[2].ConnectionID != connections[3].ID || state.Active[2].GroupName != connections[3].Name+"基础组" {
		t.Fatalf("progress after a failed station freed a slot = %+v", state)
	}
	awaitProcessed := func(processed int) syncStatus {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			state := status()
			if state.Processed == processed {
				return state
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %d processed stations, state = %+v", processed, state)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	close(releases[2])
	close(releases[3])
	state = awaitProcessed(3)
	if state.Status != "running" || len(state.Active) != 1 || state.Active[0].ConnectionID != connections[0].ID || len(state.Results) != 3 {
		t.Fatalf("other stations did not complete while the first station was slow: %+v", state)
	}
	close(releases[0])
	state = awaitProcessed(4)
	if state.Status != "completed" || state.Active == nil || len(state.Active) != 0 || len(state.Results) != 4 || state.CurrentStation != "" || state.CurrentGroup != "" {
		t.Fatalf("completed state = %+v", state)
	}
	for i, connection := range connections {
		groups, err := db.relayLocalGroups(connection.StationID)
		if err != nil || len(groups) != 1 {
			t.Fatalf("persisted groups for station %d = %+v, %v", i, groups, err)
		}
		key, err := db.lookupRelayKeySecret(connection.ID, "22", "owned-key")
		if err != nil {
			t.Fatal(err)
		}
		model, multiplier, wantKey, resultStatus := "gpt-5-mini", 2.0, "fixture-secret-owned-key", "multiplier_changed"
		if i == 1 {
			model, multiplier, wantKey, resultStatus = "gpt-5", 1, "fixture-original-key", "failed"
		}
		if groups[0].Model != model || groups[0].Multiplier != multiplier || key != wantKey {
			t.Errorf("persisted group for station %d = %+v, matching key = %v", i, groups[0], key == wantKey)
		}
		if !slices.ContainsFunc(state.Results, func(result relaySyncResult) bool {
			return result.StationName == connection.Name && result.Status == resultStatus
		}) {
			t.Errorf("missing %s result for station %d: %+v", resultStatus, i, state.Results)
		}
	}
}

func TestRelaySyncStationFailureLabelsConfirmedLoginExpiry(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantStatus string
		wantCode   string
	}{
		{
			name:       "plain unauthorized stays a generic failure",
			err:        relayprotocol.ErrUnauthorized,
			wantStatus: "failed",
		},
		{
			name:       "direct HTTP 401 is login required",
			err:        &relayprotocol.HTTPError{StatusCode: http.StatusUnauthorized},
			wantStatus: "disconnected",
			wantCode:   "login_required",
		},
		{
			name:       "HTTP 403 stays a generic failure",
			err:        &relayprotocol.HTTPError{StatusCode: http.StatusForbidden},
			wantStatus: "failed",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			status, code := relaySyncStationFailure(test.err, false)
			if status != test.wantStatus || code != test.wantCode {
				t.Fatalf("relaySyncStationFailure() = %q, %q, want %q, %q", status, code, test.wantStatus, test.wantCode)
			}
		})
	}
}

func TestRelaySyncManagementGroupEligibilityMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	db, sqlDB := openRelayTestStore(t)
	service := newRelayService(db)
	connection := saveRelaySyncTestStation(t, db, relayConnection{
		Name: "管理站点", Provider: "sub2api", AccountID: "42",
		PanelURL: "https://panel.example.com", BaseURL: "https://panel.example.com/v1",
		Session: []byte(`{"AccessToken":"fixture-panel-session"}`),
	}, "11")
	scenario := &relayScenario{
		t: t, groups: []relayprotocol.Group{{ID: "11", Name: "已导入组", Ineligible: true}},
		keys: make(map[string][]relayprotocol.Key), models: map[string][]string{"fixture-secret-new-key": {"gpt-image-1"}},
	}
	service.factory = func(string, string) (relayprotocol.Protocol, error) { return scenario, nil }
	check := func(status, model string, unavailable bool, created int) {
		t.Helper()
		results, err := service.syncRelayConnectionContext(t.Context(), &relaySyncJob{}, connection)
		if err != nil {
			t.Fatal(err)
		}
		if status == "" && len(results) != 0 || status != "" && (len(results) != 1 || results[0].Status != status) {
			t.Errorf("expected %q, got %+v", status, results)
		}
		if len(scenario.createIDs) != created {
			t.Fatalf("created %d keys, want %d", len(scenario.createIDs), created)
		}
		var saved string
		var rate float64
		var down bool
		err = sqlDB.QueryRow(`SELECT g.model, g.multiplier, b.unavailable FROM station_groups g
			JOIN relay_group_bindings b ON b.group_id = g.id WHERE b.connection_id = ? AND b.remote_id = '11'`, connection.ID).Scan(&saved, &rate, &down)
		if err != nil || saved != model || rate != 1 || down != unavailable {
			t.Fatalf("stored model=%q rate=%v unavailable=%v err=%v", saved, rate, down, err)
		}
	}
	check("", "gpt-5", false, 0)
	scenario.groups[0].Ineligible = false
	scenario.groups[0].MultiplierMissing = true
	check("skipped", "gpt-5", false, 1)
	scenario.models["fixture-secret-new-key"] = []string{"gpt-5-mini"}
	check("updated", "gpt-5-mini", false, 1)
	scenario.groups = []relayprotocol.Group{{ID: "22", Name: "其他组", Ineligible: true}}
	check("unavailable", "gpt-5-mini", true, 1)
}
