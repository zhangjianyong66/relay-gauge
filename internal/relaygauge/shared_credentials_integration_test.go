package relaygauge

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"relaygauge/internal/responses"
)

func TestSharedWorkspaceLoginProcessesMySQL(t *testing.T) {
	binaries := sharedTestBinaries(t)
	db := newTestDatabase(t)
	key := bytes.Repeat([]byte{87}, 32)
	config := preflightTestTarget(t, db)
	enrollTestDatabase(t, db, key)

	start := func(binary, password string) sharedWorkbench {
		t.Helper()
		dir := writePreflightTestConfig(t, config, hex.EncodeToString(key))
		if err := os.WriteFile(filepath.Join(dir, "access-password"), []byte(password), 0600); err != nil {
			t.Fatal(err)
		}
		jar, err := cookiejar.New(nil)
		if err != nil {
			t.Fatal(err)
		}
		client := &http.Client{Timeout: 5 * time.Second, Jar: jar}
		t.Cleanup(client.CloseIdleConnections)
		return sharedWorkbench{testWorkbench: launchTestWorkbench(t, binary, dir, nil), client: client}
	}
	const initial = "shared-workbench-password"
	const updated = "updated-workbench-password"
	a, b := start(binaries[0], initial), start(binaries[1], "different-bootstrap-file")
	login := func(bench sharedWorkbench, password string, status int) {
		t.Helper()
		bench.call(t, http.MethodPost, "/api/login", map[string]string{"password": password}, status)
	}
	login(a, initial, http.StatusOK)
	b.call(t, http.MethodGet, "/api/state", nil, http.StatusUnauthorized)
	// Even supplying A's valid token directly cannot establish a session on B.
	sharedSession := b
	sharedSession.client = a.client
	sharedSession.call(t, http.MethodGet, "/api/state", nil, http.StatusUnauthorized)
	login(b, initial, http.StatusOK)
	b.call(t, http.MethodPost, "/api/workspace/password",
		map[string]string{"current_password": initial, "new_password": updated}, http.StatusOK)
	for _, bench := range []sharedWorkbench{a, b} {
		login(bench, initial, http.StatusUnauthorized)
		login(bench, updated, http.StatusOK)
	}
	for i := range loginLimit {
		login([]sharedWorkbench{a, b}[i%2], "wrong-password", http.StatusUnauthorized)
	}
	for _, bench := range []sharedWorkbench{a, b} {
		login(bench, updated, http.StatusTooManyRequests)
	}
	b.stop()
	b = start(binaries[1], initial)
	login(b, updated, http.StatusTooManyRequests)
}

func TestSharedCodexRelayMySQL(t *testing.T) {
	db := newTestDatabase(t)
	masterKey := bytes.Repeat([]byte{89}, 32)
	target := enrollTestDatabase(t, db, masterKey)
	open := func() *store {
		t.Helper()
		s, err := startTestStore(t, db, target, masterKey)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.close)
		return s
	}
	a, b := open(), open()
	const requestedA, requestedB = "gpt-6.3-astra", "gpt-5.5"
	seed := func(name, model, secret string) int64 {
		t.Helper()
		url := "https://" + name + ".fixture.example"
		conn, err := a.saveRelayConnection(relayConnection{
			Provider: "newapi", PanelURL: url, BaseURL: url + "/v1", Name: name, AccountID: "42", Session: []byte(`{}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		group, err := a.saveRelayGroup(t.Context(), relayGroupInput{
			ConnectionID: conn.ID, Revision: conn.Revision, RemoteID: name, RemoteKeyID: name + "-id",
			Name: name, Model: model, Models: []string{model},
			APIKey: secret, Multiplier: 1, StableID: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		return group.ID
	}
	groupA := seed("group-a", requestedA, "fixture-secret-a")
	groupB := seed("group-b", requestedB, "fixture-secret-b")
	saveCodexRoutePassingWork(t, a, db, groupA, requestedA)
	saveCodexRoutePassingWork(t, a, db, groupB, requestedB)

	type destination struct{ group, credential string }
	requests := make(chan destination, 10)
	release := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var id string
		switch r.Header.Get("Authorization") {
		case "Bearer fixture-secret-a":
			id = "a-id"
		case "Bearer fixture-secret-b":
			id = "b-id"
		default:
			t.Error("unexpected upstream credential")
		}
		requests <- destination{r.Host, id}
		w.Header().Set("Content-Type", "text/event-stream")
		if r.Header.Get("X-Fixture-Hold") == "yes" {
			fmt.Fprint(w, "data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"name\":\"exec_command\",\"call_id\":\"fixture-call\",\"arguments\":\"{}\"}}\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"done-tool\"}}\n\n")
			return
		}
		fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"first\"}\n\n")
		w.(http.Flusher).Flush()
		fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"done-%s\"}}\n\n", id)
	}))
	defer upstream.Close()

	transport := relayTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme != "https" || r.URL.Path != "/v1/responses" {
			return nil, errors.New("unexpected upstream endpoint")
		}
		out := r.Clone(r.Context())
		out.Host = r.URL.Hostname()
		out.URL.Scheme = "http"
		out.URL.Host = strings.TrimPrefix(upstream.URL, "http://")
		if r.ContentLength > 0 {
			data, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			out.Body = io.NopCloser(bytes.NewReader(data))
			if bytes.Contains(data, []byte(`"fixture_tool":true`)) {
				out.Header.Set("X-Fixture-Hold", "yes")
			}
		}
		return upstream.Client().Transport.RoundTrip(out)
	})
	handlerA := newTestHandler(t, a, "shared-admin", false)
	handlerB := newTestHandler(t, b, "shared-admin", false)
	for _, handler := range []*benchmarkHandler{handlerA, handlerB} {
		handler.responses = responses.NewProxy(handler.workspace.authorizeCodexKey, handler.workspace.responsesUpstream, transport)
		handler.responses.SetTransportOverride(transport)
	}
	setup := func(h *benchmarkHandler) (sharedWorkbench, *httptest.Server) {
		t.Helper()
		server := httptest.NewServer(h)
		t.Cleanup(server.Close)
		jar, err := cookiejar.New(nil)
		if err != nil {
			t.Fatal(err)
		}
		bench := sharedWorkbench{testWorkbench: testWorkbench{baseURL: server.URL}, client: &http.Client{Jar: jar, Timeout: 5 * time.Second}}
		bench.call(t, http.MethodPost, "/api/login", map[string]string{"password": "shared-admin"}, http.StatusOK)
		return bench, server
	}
	benchA, serverA := setup(handlerA)
	benchB, serverB := setup(handlerB)
	issue := func(bench sharedWorkbench) (key, id string) {
		t.Helper()
		body := bench.call(t, http.MethodPost, "/api/codex/key/issue", struct{}{}, http.StatusOK)
		var data map[string]string
		if err := json.Unmarshal(body, &data); err != nil || data["client_key"] == "" || data["key_id"] == "" {
			t.Fatal("issuance did not return key and identifier")
		}
		return data["client_key"], data["key_id"]
	}
	proxy := func(server *httptest.Server, key, payload, path string, status int) *http.Response {
		t.Helper()
		method := http.MethodGet
		if payload != "" {
			method = http.MethodPost
		}
		req, err := http.NewRequestWithContext(t.Context(), method, server.URL+path, strings.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != status {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			t.Fatalf("Codex request %s status = %s, want %d, body = %s", path, resp.Status, status, body)
		}
		return resp
	}
	verifyDestination := func(group, credential string) {
		t.Helper()
		select {
		case got := <-requests:
			if got != (destination{group + ".fixture.example", credential + "-id"}) {
				t.Fatalf("upstream destination and key identifier = %+v", got)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("upstream received no request")
		}
	}
	assertNoUpstreamRequest := func() {
		t.Helper()
		select {
		case got := <-requests:
			t.Fatalf("rejected client key reached upstream: %+v", got)
		default:
		}
	}
	choose := func(bench sharedWorkbench, model string, groupID int64) {
		t.Helper()
		bench.call(t, http.MethodPost, "/api/codex/routes", map[string]any{"model": model, "group_id": groupID}, http.StatusOK)
	}
	choose(benchA, requestedA, groupA)
	choose(benchA, requestedB, groupB)
	firstKey, firstID := issue(benchA)
	reveal := func(bench sharedWorkbench, key, id string) {
		t.Helper()
		body := bench.call(t, http.MethodPost, "/api/codex/key/reveal", struct{}{}, http.StatusOK)
		var data map[string]string
		if err := json.Unmarshal(body, &data); err != nil || data["client_key"] != key || data["key_id"] != id {
			t.Fatal("reveal did not return the current client key and identifier")
		}
	}
	reveal(benchB, firstKey, firstID)
	settings := benchB.call(t, http.MethodGet, "/api/codex/relay-settings", nil, http.StatusOK)
	if bytes.Contains(settings, []byte(firstKey)) || !bytes.Contains(settings, []byte(firstID)) {
		t.Fatal("settings did not expose only the credential identifier")
	}
	payloadFor := func(model string) string { return fmt.Sprintf(`{"model":%q,"stream":true}`, model) }
	for _, server := range []*httptest.Server{serverA, serverB} {
		for _, route := range []struct{ model, group, credential string }{
			{requestedA, "group-a", "a"}, {requestedB, "group-b", "b"},
		} {
			resp := proxy(server, firstKey, payloadFor(route.model), "/v1/responses", http.StatusOK)
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			verifyDestination(route.group, route.credential)
		}
	}
	for _, server := range []*httptest.Server{serverA, serverB} {
		catalog := proxy(server, firstKey, "", "/v1/models", http.StatusOK)
		var data struct {
			Models []struct{ Slug string } `json:"models"`
		}
		err := json.NewDecoder(catalog.Body).Decode(&data)
		catalog.Body.Close()
		if err != nil || len(data.Models) != 2 || data.Models[0].Slug != requestedB || data.Models[1].Slug != requestedA {
			t.Fatalf("model catalog did not contain both selected models: %+v, %v", data.Models, err)
		}
	}
	secondKey, secondID := issue(benchB)
	reveal(benchA, secondKey, secondID)
	if firstKey == secondKey || firstID == secondID {
		t.Fatal("rotation reused the old credential")
	}
	for _, server := range []*httptest.Server{serverA, serverB} {
		for _, route := range []struct{ model, group, credential string }{
			{requestedA, "group-a", "a"}, {requestedB, "group-b", "b"},
		} {
			proxy(server, firstKey, payloadFor(route.model), "/v1/responses", http.StatusUnauthorized).Body.Close()
			assertNoUpstreamRequest()
			proxy(server, secondKey, payloadFor(route.model), "/v1/responses", http.StatusOK).Body.Close()
			verifyDestination(route.group, route.credential)
		}
	}
	stream := proxy(serverA, secondKey, fmt.Sprintf(`{"model":%q,"stream":true,"fixture_tool":true}`, requestedA), "/v1/responses", http.StatusOK)
	defer stream.Body.Close()
	streamReader := bufio.NewReader(stream.Body)
	firstOutput, err := streamReader.ReadString('\n')
	if err != nil || !strings.Contains(firstOutput, `"type":"response.output_item.done"`) {
		t.Fatalf("tool-call stream did not produce its first output: %q, %v", firstOutput, err)
	}
	verifyDestination("group-a", "a")
	benchA.call(t, http.MethodPost, "/api/codex/key/revoke", struct{}{}, http.StatusOK)
	benchB.call(t, http.MethodPost, "/api/codex/key/reveal", struct{}{}, http.StatusBadRequest)
	close(release)
	data, err := io.ReadAll(streamReader)
	if err != nil || !bytes.Contains(data, []byte(`"type":"response.completed"`)) {
		t.Fatal("original tool-call stream did not complete after revocation")
	}
	for _, server := range []*httptest.Server{serverA, serverB} {
		proxy(server, secondKey, payloadFor(requestedA), "/v1/responses", http.StatusUnauthorized).Body.Close()
		assertNoUpstreamRequest()
	}
	toolResult := fmt.Sprintf(`{"model":%q,"stream":true,"input":[{"type":"function_call_output","call_id":"fixture-call","output":"ok"}]}`, requestedA)
	proxy(serverA, secondKey, toolResult, "/v1/responses", http.StatusUnauthorized).Body.Close()
	assertNoUpstreamRequest()
}
