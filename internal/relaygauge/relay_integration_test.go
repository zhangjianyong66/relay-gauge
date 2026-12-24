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
	"testing"
	"time"

	"relaygauge/internal/relayprotocol"
)

const fakeRelayAccess = "fixture-panel-session"

type relayScenario struct {
	t *testing.T

	groups        []relayprotocol.Group
	keys          map[string][]relayprotocol.Key
	models        map[string][]string
	revealFails   bool
	discoveryErr  error
	createDelayed bool
	pendingKey    relayprotocol.Key
	createIDs     []string
	refreshCalls  int
}

func (m *relayScenario) Login(_ context.Context, credentials relayprotocol.Credentials) (relayprotocol.LoginResult, error) {
	if credentials.Username != "tester@example.com" || credentials.Password != "fixture-login" {
		return relayprotocol.LoginResult{}, relayprotocol.ErrRejected
	}
	return relayprotocol.LoginResult{
		Session:              relayprotocol.Session{VerificationToken: "fixture-challenge"},
		VerificationRequired: true,
	}, nil
}

func (m *relayScenario) Verify(_ context.Context, session *relayprotocol.Session, code string) error {
	if session.VerificationToken != "fixture-challenge" || code != "000123" {
		return relayprotocol.ErrRejected
	}
	*session = relayprotocol.Session{
		AccountID:    "27",
		AccessToken:  "fixture-expired-session",
		RefreshToken: "fixture-refresh-session",
		ExpiresAt:    time.Now().Add(-time.Minute),
	}
	return nil
}

func (m *relayScenario) Refresh(_ context.Context, session *relayprotocol.Session) error {
	if session.RefreshToken != "fixture-refresh-session" {
		return relayprotocol.ErrUnauthorized
	}
	m.refreshCalls++
	session.AccessToken = fakeRelayAccess
	session.ExpiresAt = time.Now().Add(time.Hour)
	return nil
}

func (m *relayScenario) Groups(_ context.Context, session *relayprotocol.Session) ([]relayprotocol.Group, error) {
	if session.AccessToken != fakeRelayAccess {
		return nil, relayprotocol.ErrUnauthorized
	}
	return slices.Clone(m.groups), m.discoveryErr
}

func (m *relayScenario) Keys(_ context.Context, _ *relayprotocol.Session, groupID string) ([]relayprotocol.Key, error) {
	if groupID == "" {
		var keys []relayprotocol.Key
		for _, inGroup := range m.keys {
			keys = append(keys, inGroup...)
		}
		return keys, nil
	}
	return slices.Clone(m.keys[groupID]), nil
}

func (m *relayScenario) Reveal(_ context.Context, _ *relayprotocol.Session, groupID, keyID string) (string, error) {
	if !slices.ContainsFunc(m.keys[groupID], func(key relayprotocol.Key) bool { return key.ID == keyID }) {
		m.t.Fatal("attempted to reveal a key from another group")
	}
	if keyID == "owned-key" && m.revealFails {
		return "", relayprotocol.ErrUnavailable
	}
	return "fixture-secret-" + keyID, nil
}

func (m *relayScenario) Create(_ context.Context, _ *relayprotocol.Session, groupID, name, operationID string) (relayprotocol.Key, error) {
	if !relayprotocol.IsDedicatedKey(name) || operationID == "" || groupID != "11" {
		m.t.Fatalf("unexpected create operation for group %q with name %q", groupID, name)
	}
	m.createIDs = append(m.createIDs, operationID)
	key := relayprotocol.Key{ID: "new-key", GroupID: groupID, Name: name, Usable: true}
	if m.createDelayed {
		m.pendingKey = key
		return relayprotocol.Key{}, relayprotocol.ErrCreateUnknown
	}
	m.keys[groupID] = append(m.keys[groupID], key)
	return key, nil
}

func (m *relayScenario) Models(_ context.Context, apiKey string) ([]string, error) {
	models, ok := m.models[apiKey]
	if !ok {
		m.t.Fatal("model query did not use a matching test key")
	}
	return slices.Clone(models), nil
}

func openRelayTestStore(t *testing.T) (*store, *sql.DB) {
	t.Helper()
	db := newTestDatabase(t)
	key := bytes.Repeat([]byte{73}, 32)
	expectedDB := enrollTestDatabase(t, db, key)
	s, err := startTestStore(t, db, expectedDB, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	return s, db
}

func TestRelayImportWorkflowMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	s, db := openRelayTestStore(t)
	relay := &relayScenario{
		t: t,
		groups: []relayprotocol.Group{
			{ID: "11", Name: "基础组", Multiplier: 1.2},
			{ID: "22", Name: "已有测试密钥", Multiplier: 0.5},
		},
		keys: map[string][]relayprotocol.Key{
			"11": {
				{ID: "production-key", GroupID: "11", Name: "production", Usable: true},
				{ID: "obsolete-key", GroupID: "11", Name: "model-check", Usable: true},
			},
			"22": {{ID: "owned-key", GroupID: "22", Name: "model-check-local", Usable: true}},
		},
		models: map[string][]string{
			"fixture-secret-new-key":   {"gpt-5-mini"},
			"fixture-secret-owned-key": {"gpt-5"},
		},
		revealFails: true, createDelayed: true,
	}
	h := newTestHandler(t, s, "fixture-access-password", false)
	h.relay.factory = func(platform, _ string) (relayprotocol.Protocol, error) {
		if platform != "sub2api" {
			t.Fatalf("platform = %q, want sub2api", platform)
		}
		return relay, nil
	}
	var cookie *http.Cookie
	call := func(method, path string, payload any, status int, destination any) *httptest.ResponseRecorder {
		t.Helper()
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(method, path, bytes.NewReader(body))
		if cookie != nil {
			r.AddCookie(cookie)
		}
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		// Exercise the retired adapter directly. The workbench exposes only browser import.
		if action, ok := strings.CutPrefix(path, "/api/relay/"); ok {
			data, valid := readRequestJSON(w, r, maxJSONBytes)
			if valid {
				h.handleRelay(w, r, action, data)
			}
		} else {
			h.ServeHTTP(w, r)
		}
		if w.Code != status {
			t.Fatalf("%s %s returned %d, want %d: %s", method, path, w.Code, status, w.Body.String())
		}
		for _, secret := range []string{"fixture-secret-", "fixture-panel-session", "fixture-expired-session", "fixture-refresh-session", "fixture-challenge", "fixture-login"} {
			if bytes.Contains(w.Body.Bytes(), []byte(secret)) {
				t.Fatalf("%s %s exposed relay credentials", method, path)
			}
		}
		if destination != nil {
			if err := json.Unmarshal(w.Body.Bytes(), destination); err != nil {
				t.Fatalf("decode %s: %v", path, err)
			}
		}
		return w
	}
	login := call(http.MethodPost, "/api/login", map[string]string{"password": "fixture-access-password"}, http.StatusOK, nil)
	cookies := login.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatal("workbench did not provide a session cookie")
	}
	cookie = cookies[0]
	var challenge struct {
		ID string `json:"challenge_id"`
	}
	call(http.MethodPost, "/api/relay/login", relayRequest{
		Platform: "sub2api", BaseURL: "https://relay.example/v1", StationName: "中转站",
		Username: "tester@example.com", Password: "fixture-login",
	}, http.StatusOK, &challenge)
	if challenge.ID == "" {
		t.Fatal("relay login did not require configured TOTP")
	}
	var connected struct {
		Connection struct {
			ID        int64
			StationID int64 `json:"station_id"`
			Status    string
		}
	}
	call(http.MethodPost, "/api/relay/totp", relayRequest{ChallengeID: challenge.ID, Code: "000123"}, http.StatusOK, &connected)
	connID := connected.Connection.ID
	if connID <= 0 || connected.Connection.StationID != 0 || connected.Connection.Status != "connected" {
		t.Fatalf("unexpected connection before import: %+v", connected.Connection)
	}
	var preview struct {
		Groups []struct {
			ID        string
			KeyStatus string `json:"key_status"`
		}
	}
	call(http.MethodPost, "/api/relay/preview", relayRequest{ConnectionID: connID}, http.StatusOK, &preview)
	if len(preview.Groups) != 2 || preview.Groups[0].ID != "11" || preview.Groups[0].KeyStatus != "create" || preview.Groups[1].KeyStatus != "reuse" {
		t.Fatalf("unexpected preview: %+v", preview.Groups)
	}
	if relay.refreshCalls != 1 || len(relay.createIDs) != 0 {
		t.Fatal("preview should refresh the session once without creating any key")
	}
	getState := func() benchmarkState {
		t.Helper()
		var state benchmarkState
		call(http.MethodGet, "/api/state", nil, http.StatusOK, &state)
		return state
	}
	if state := getState(); len(state.Stations) != 0 || len(state.Runs) != 0 {
		t.Fatal("preview saved configurations or created generation tasks")
	}

	type groupResult struct {
		GroupID string `json:"group_id"`
		OK      bool
		Error   string
	}
	importGroups := func(refresh bool, groups ...relaySelection) []groupResult {
		t.Helper()
		var result struct{ Results []groupResult }
		call(http.MethodPost, "/api/relay/import", relayRequest{
			ConnectionID: connID, Refresh: refresh, Groups: groups,
		}, http.StatusOK, &result)
		return result.Results
	}
	results := importGroups(false, relaySelection{GroupID: "11"})
	if len(results) != 1 || results[0].OK || results[0].Error == "" || len(relay.createIDs) != 1 {
		t.Fatalf("timed-out create should leave a failed group with a pending operation: %+v", results)
	}
	if state := getState(); len(state.Stations) != 0 || len(state.Runs) != 0 {
		t.Fatal("an unconfirmed key creation wrote configurations or created generation tasks")
	}
	results = importGroups(false, relaySelection{GroupID: "11"})
	if len(results) != 1 || results[0].OK || len(relay.createIDs) != 1 {
		t.Fatalf("retry while the creation result was unknown should not create another key: %+v", results)
	}
	relay.keys["11"] = append(relay.keys["11"], relay.pendingKey)
	relay.createDelayed = false
	results = importGroups(false, relaySelection{GroupID: "11"}, relaySelection{GroupID: "22"})
	if len(results) != 2 || results[0].GroupID != "11" || !results[0].OK || results[1].GroupID != "22" || results[1].OK || results[1].Error == "" {
		t.Fatalf("unexpected partial import results: %+v", results)
	}
	state := getState()
	if len(state.Stations) != 1 || len(state.Stations[0].Groups) != 1 || len(state.Runs) != 0 {
		t.Fatalf("partial import state: %+v", state)
	}
	station, first := state.Stations[0], state.Stations[0].Groups[0]
	if first.Name != "基础组" || first.Model != "gpt-5-mini" || first.Multiplier != 1.2 {
		t.Fatalf("unexpected imported group: %+v", first)
	}
	if key, useRelayTransport, err := s.lookupGroupCredentials(station.ID, first.ID, station.BaseURL); err != nil || !useRelayTransport || key != "fixture-secret-new-key" {
		t.Fatalf("imported group did not load credentials through the relay policy: %v", err)
	}
	relay.revealFails = false
	results = importGroups(false, relaySelection{GroupID: "22"})
	if len(results) != 1 || !results[0].OK || len(relay.createIDs) != 1 {
		t.Fatalf("retry did not save only the remaining group: %+v", results)
	}
	state = getState()
	if len(state.Stations) != 1 || len(state.Stations[0].Groups) != 2 || len(state.Runs) != 0 {
		t.Fatalf("unexpected state after retry: %+v", state)
	}
	if relay.refreshCalls != 1 {
		t.Fatal("refreshed session was not reused")
	}
	second := state.Stations[0].Groups[1]
	const backupURL = "https://direct.example.com/tenant"
	setGenerationURL := func(value string, status int) {
		t.Helper()
		call(http.MethodPost, "/api/station-generation-url", map[string]any{
			"station_id": station.ID, "generation_base_url": value,
		}, status, nil)
	}
	setGenerationURL(backupURL, http.StatusOK)
	for _, invalid := range []string{"http://direct.example.com", "https://127.0.0.1", backupURL + "?token=test"} {
		setGenerationURL(invalid, http.StatusBadRequest)
	}
	if saved := getState().Stations[0]; !saved.Imported || saved.GenerationBaseURL != backupURL || saved.BaseURL != station.BaseURL {
		t.Fatalf("saved station addresses = %+v", saved)
	}
	requestURLs := make(chan string, 1)
	originalTransport := safeRelayTransport
	safeRelayTransport = relayTestTransport(func(r *http.Request) (*http.Response, error) {
		requestURLs <- r.URL.String()
		var payload generationResponsesRequest
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || r.Method != http.MethodPost || !payload.valid() || payload.Model != first.Model ||
			r.Header.Get("Authorization") != "Bearer fixture-secret-new-key" {
			t.Error("generation did not use the imported model and group credentials")
		}
		response := httptest.NewRecorder()
		response.Header().Set("X-Request-Id", "common-id")
		response.Header().Set("X-Client-Request-Id", "sub2api-id")
		writeGenerationStream(response, "<!doctype html><html><body><svg></svg></body></html>")
		return response.Result(), nil
	})
	t.Cleanup(func() { s.close(); safeRelayTransport = originalTransport })
	generateAt := func(wantBaseURL, wantEndpoint string) int64 {
		t.Helper()
		var started struct{ IDs []int64 }
		call(http.MethodPost, "/api/runs", map[string][]RunTarget{"targets": {{StationID: station.ID, GroupID: first.ID}}}, http.StatusAccepted, &started)
		if len(started.IDs) != 1 {
			t.Fatalf("expected one generation task, got %v", started.IDs)
		}
		id := started.IDs[0]
		for deadline := time.Now().Add(5 * time.Second); ; {
			runs := getState().Runs
			if len(runs) > 0 && runs[0].ID == id && runs[0].Status == "success" {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("imported group did not produce a preview: %+v", runs)
			}
			time.Sleep(10 * time.Millisecond)
		}
		select {
		case got := <-requestURLs:
			if got != wantEndpoint {
				t.Fatalf("generation request = %q, want %q", got, wantEndpoint)
			}
		default:
			t.Fatal("generation did not use the relay transport")
		}
		var snapshot string
		if err := db.QueryRow("SELECT base_url FROM runs WHERE id = ?", id).Scan(&snapshot); err != nil || snapshot != wantBaseURL {
			t.Fatalf("generation URL snapshot = %q, %v; want %q", snapshot, err, wantBaseURL)
		}
		return id
	}
	runID := generateAt(backupURL, backupURL+"/responses")
	var detail struct {
		RequestID string `json:"upstream_request_id"`
	}
	call(http.MethodGet, fmt.Sprintf("/api/runs/%d/details", runID), nil, http.StatusOK, &detail)
	if detail.RequestID != "sub2api-id" {
		t.Error("imported station did not select the Sub2API response header")
	}

	relay.groups = relay.groups[:1]
	relay.groups[0].Name = "基础组新名称"
	relay.models["fixture-secret-new-key"] = []string{"gpt-6.2-astra"}
	relay.discoveryErr = relayprotocol.ErrUnavailable
	call(http.MethodPost, "/api/relay/preview", relayRequest{ConnectionID: connID, Refresh: true}, http.StatusBadGateway, nil)
	if group := getState().Stations[0].Groups[1]; group.RelayUnavailable {
		t.Fatal("a temporary failure disabled a previously imported group")
	}
	relay.discoveryErr = nil
	call(http.MethodPost, "/api/relay/preview", relayRequest{ConnectionID: connID, Refresh: true}, http.StatusOK, nil)
	results = importGroups(true, relaySelection{GroupID: "11", LocalGroupID: first.ID, ExpectedModel: first.Model, Model: first.Model})
	if len(results) != 1 || !results[0].OK || len(relay.createIDs) != 1 {
		t.Fatalf("manual update failed or created a duplicate key: %+v", results)
	}
	state = getState()
	if len(state.Stations) != 1 || len(state.Stations[0].Groups) != 2 || len(state.Runs) != 1 {
		t.Fatalf("unexpected state after update: %+v", state)
	}
	updated, revoked := state.Stations[0].Groups[0], state.Stations[0].Groups[1]
	if updated.ID != first.ID || updated.Model != first.Model || !slices.Equal(updated.Models, []string{"gpt-6.2-astra"}) {
		t.Fatalf("update did not preserve identity/model and refresh candidates: %+v", updated)
	}
	if revoked.ID != second.ID || !revoked.RelayUnavailable {
		t.Fatalf("revoked group should remain visible and unavailable: %+v", revoked)
	}
	call(http.MethodPost, "/api/models", modelsRequest{
		StationID: station.ID, GroupID: revoked.ID, BaseURL: station.BaseURL,
	}, http.StatusBadRequest, nil)
	if history := state.Runs[0]; history.ID != runID || history.GroupID == nil || *history.GroupID != first.ID {
		t.Fatalf("historical animation lost its group: %+v", history)
	}
	call(http.MethodPost, "/api/runs", map[string][]RunTarget{
		"targets": {{StationID: station.ID, GroupID: revoked.ID}},
	}, http.StatusBadRequest, nil)
	call(http.MethodGet, fmt.Sprintf("/api/runs/%d/preview", runID), nil, http.StatusOK, nil)
	call(http.MethodPost, "/api/relay/disconnect", relayRequest{ConnectionID: connID}, http.StatusOK, nil)
	call(http.MethodPost, "/api/relay/preview", relayRequest{ConnectionID: connID, Refresh: true}, http.StatusConflict, nil)
	if state := getState(); len(state.Stations[0].Groups) != 2 || len(state.Runs) != 1 {
		t.Fatal("disconnect removed imported configurations or historical animations")
	}
	setGenerationURL("", http.StatusOK)
	if saved := getState().Stations[0]; saved.GenerationBaseURL != "" {
		t.Fatalf("cleared generation URL = %q", saved.GenerationBaseURL)
	}
	generateAt(station.BaseURL, "https://relay.example/v1/responses")
}
