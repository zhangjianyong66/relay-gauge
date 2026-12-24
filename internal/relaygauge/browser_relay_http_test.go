package relaygauge

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestBrowserRelaySyncUsesProductionProtocolWithoutFactory(t *testing.T) {
	db, _ := openRelayTestStore(t)
	handler := newTestHandler(t, db, "test password", false)
	cookie := webLoginCookie(t, callWeb(handler, newWebJSON("/api/login", `{"password":"test password"}`), nil))

	previousTransport := safeRelayTransport
	apiKey := ""
	modelRequests := 0
	safeRelayTransport = relayTestTransport(func(request *http.Request) (*http.Response, error) {
		modelRequests++
		if request.Method != http.MethodGet || request.URL.String() != browserRelayGateway+"/models" ||
			request.Header.Get("Authorization") != "Bearer "+apiKey {
			t.Errorf("model lookup = %s %s with authorization %q", request.Method, request.URL,
				request.Header.Get("Authorization"))
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-5"},{"id":"gpt-6.2-astra"}]}`)),
			Request:    request,
		}, nil
	})
	t.Cleanup(func() { safeRelayTransport = previousTransport })

	server := httptest.NewServer(handler)
	defer server.Close()
	post := func(path string, value any) (int, []byte) {
		t.Helper()
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		request, err := http.NewRequest(http.MethodPost, server.URL+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Origin", server.URL)
		request.AddCookie(cookie)
		response, err := server.Client().Do(request)
		if err != nil {
			t.Fatalf("POST %s failed before returning an HTTP response: %v", path, err)
		}
		defer response.Body.Close()
		responseBody, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		return response.StatusCode, responseBody
	}

	multiplier := 0.12
	input := browserRelayRequest{
		AccountID:   "browser:aff:" + strings.Repeat("a", 64),
		StationName: browserRelayName,
		Groups:      []browserRelayGroup{{ID: "pro-a", Name: "pro-a", Multiplier: &multiplier}},
		Keys:        []browserRelayKey{},
	}
	status, body := post("/api/relay/browser/prepare", input)
	if status != http.StatusOK {
		t.Fatalf("prepare returned %d: %s", status, body)
	}
	var prepared browserRelayResponse
	if err := json.Unmarshal(body, &prepared); err != nil {
		t.Fatal(err)
	}
	if prepared.ConnectionID == 0 || len(prepared.Create) != 1 {
		t.Fatalf("prepare result = %+v", prepared)
	}
	apiKey = prepared.Create[0].APIKey
	input.ConnectionID = prepared.ConnectionID
	input.GroupIDs = []string{"pro-a"}
	input.Keys = []browserRelayKey{{ID: "11", Name: prepared.Create[0].Name, GroupID: "pro-a"}}

	status, body = post("/api/relay/browser/sync", input)
	if status != http.StatusOK {
		t.Fatalf("sync returned %d: %s", status, body)
	}
	var synced browserRelayResponse
	if err := json.Unmarshal(body, &synced); err != nil {
		t.Fatal(err)
	}
	if synced.StationID == 0 || len(synced.Results) != 1 || !synced.Results[0].OK ||
		!slices.Equal(synced.Results[0].Models, []string{"gpt-5", "gpt-6.2-astra"}) {
		t.Fatalf("sync result = %+v", synced)
	}
	if modelRequests != 1 {
		t.Fatalf("model lookup count = %d, want 1", modelRequests)
	}

	// Site synchronization has no selected-model context and must stay direct,
	// even when the station's fixed model egress points at a proxy.
	proxyRequests := make(chan string, 1)
	proxy := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		proxyRequests <- request.Method + " " + request.Host
		response.WriteHeader(http.StatusForbidden)
	}))
	defer proxy.Close()
	proxyView, err := db.createProxyEndpoint(proxyEndpointInput{Name: "browser sync proxy fixture", URL: proxy.URL})
	if err != nil || len(proxyView.Nodes) != 1 {
		t.Fatalf("create sync proxy: %+v %v", proxyView, err)
	}
	if err := db.configureEgress(egressInput{StationID: synced.StationID, Mode: "fixed", ProxyID: proxyView.Nodes[0].ID}); err != nil {
		t.Fatal(err)
	}
	status, body = post("/api/relay/browser/sync", input)
	if status != http.StatusOK {
		t.Fatalf("direct sync returned %d: %s", status, body)
	}
	var directSync browserRelayResponse
	if err := json.Unmarshal(body, &directSync); err != nil {
		t.Fatal(err)
	}
	if len(directSync.Results) != 1 || !directSync.Results[0].OK || modelRequests != 2 {
		t.Fatalf("sync did not use the direct management path: %+v, requests=%d", directSync.Results, modelRequests)
	}
	select {
	case target := <-proxyRequests:
		t.Fatalf("sync reached station proxy: %q", target)
	default:
	}

	stateRequest, err := http.NewRequest(http.MethodGet, server.URL+"/api/state", nil)
	if err != nil {
		t.Fatal(err)
	}
	stateRequest.AddCookie(cookie)
	stateResponse, err := server.Client().Do(stateRequest)
	if err != nil {
		t.Fatal(err)
	}
	defer stateResponse.Body.Close()
	if stateResponse.StatusCode != http.StatusOK {
		stateBody, _ := io.ReadAll(stateResponse.Body)
		t.Fatalf("GET /api/state returned %d: %s", stateResponse.StatusCode, stateBody)
	}
	var state benchmarkState
	if err := json.NewDecoder(stateResponse.Body).Decode(&state); err != nil {
		t.Fatal(err)
	}
	for _, station := range state.Stations {
		if station.ID != synced.StationID {
			continue
		}
		for _, group := range station.Groups {
			if group.Name == "pro-a" && group.Multiplier == multiplier &&
				slices.Equal(group.Models, []string{"gpt-5", "gpt-6.2-astra"}) {
				return
			}
		}
	}
	t.Fatalf("synced station and group were not visible through /api/state: %+v", state.Stations)
}
