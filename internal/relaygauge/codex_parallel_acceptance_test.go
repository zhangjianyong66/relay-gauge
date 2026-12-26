package relaygauge

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"relaygauge/internal/relayprotocol"
	"relaygauge/internal/responses"
)

func TestCodexParallelAcceptanceMySQL(t *testing.T) {
	first, second, db := testNodePair(t)
	nodes := []string{"fixture-local", "fixture-cloud"}
	first.node, second.node = nodes[0], nodes[1]
	const (
		modelM = "gpt-6.3-astra"
		modelN = "gpt-5.5"
		aOld   = "a-old"
		aNew   = "a-new"
		bKey   = "b"
		admin  = "fixture-workbench-password"
	)
	groupIDs := make(map[string]int64)
	stationIDs := make(map[string]int64)
	stationNames := make(map[string]string)
	panels := make(map[string]relayprotocol.Protocol)
	gateways := make(map[string]string)
	type upstreamCall struct{ label, model, gateway, keyID string }
	var upstreamMu sync.Mutex
	var calls []upstreamCall
	holds := make(map[string]chan struct{})
	for _, group := range []struct {
		name, remoteID, before, after string
		models                        []string
	}{
		{"A", "11", aOld, aNew, []string{modelM, modelN}},
		{"B", "22", bKey, bKey, []string{modelM, modelN}},
	} {
		gateway := strings.ToLower(group.name) + ".fixture.example"
		panel := "https://" + gateway
		stationName := "站点 " + group.name
		const account = "42"
		session, err := json.Marshal(relayprotocol.Session{AccountID: account, AccessToken: fakeRelayAccess})
		if err != nil {
			t.Fatal(err)
		}
		connection, err := first.saveRelayConnection(relayConnection{
			Provider: "sub2api", Name: stationName, PanelURL: panel, BaseURL: panel + "/v1", AccountID: account, Session: session,
		})
		if err != nil {
			t.Fatal(err)
		}
		saved, err := first.saveRelayGroup(t.Context(), relayGroupInput{
			ConnectionID: connection.ID, Revision: connection.Revision, RemoteID: group.remoteID, RemoteKeyID: group.before,
			Name: group.name, Model: group.models[0], Models: group.models, APIKey: "fixture-secret-" + group.before, Multiplier: 1, StableID: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		groupIDs[group.name] = saved.ID
		for _, model := range group.models {
			saveCodexRoutePassingWork(t, first, db, saved.ID, model)
		}
		imported, err := first.loadRelayConnection(connection.ID)
		if err != nil || imported.StationID <= 0 {
			t.Fatalf("read station for connection %d: station %d, error %v", connection.ID, imported.StationID, err)
		}
		stationIDs[group.name] = imported.StationID
		stationNames[group.name] = stationName
		panels[panel] = &relayScenario{
			t:      t,
			groups: []relayprotocol.Group{{ID: group.remoteID, Name: group.name, Multiplier: 1}},
			keys: map[string][]relayprotocol.Key{
				group.remoteID: {{ID: group.after, GroupID: group.remoteID, Name: "relaygauge-local", Usable: true}},
			},
			models: map[string][]string{"fixture-secret-" + group.after: group.models},
		}
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var input struct {
				Model, Label, Outcome string
				Stream                bool
			}
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.Label == "" || !input.Stream ||
				r.Method != http.MethodPost || r.URL.Path != "/v1/responses" || r.Host != gateway {
				t.Error("invalid request to the upstream fixture")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			keyID := "unknown"
			for _, id := range []string{group.before, group.after} {
				if r.Header.Get("Authorization") == "Bearer fixture-secret-"+id {
					keyID = id
					break
				}
			}
			upstreamMu.Lock()
			calls = append(calls, upstreamCall{input.Label, input.Model, group.name, keyID})
			release := holds[input.Label]
			upstreamMu.Unlock()
			switch input.Outcome {
			case "rate limit":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				io.WriteString(w, `{"error":{"message":"rate limited"}}`)
				return
			case "server error":
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			case "timeout":
				<-r.Context().Done()
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":%q}\n\n", input.Label)
			w.(http.Flusher).Flush()
			if input.Outcome == "cut" {
				return
			}
			if release != nil {
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
			}
			if input.Outcome == "tool" {
				fmt.Fprintf(w, "data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"name\":\"test_tool\",\"call_id\":%q,\"arguments\":\"{}\"}}\n\n", input.Label)
			}
			fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":%q}}\n\n", "done-"+input.Label)
		}))
		t.Cleanup(upstream.Close)
		gateways[gateway] = strings.TrimPrefix(upstream.URL, "http://")
	}
	upstreamTransport := &http.Transport{ResponseHeaderTimeout: time.Second}
	t.Cleanup(upstreamTransport.CloseIdleConnections)
	transport := relayTestTransport(func(r *http.Request) (*http.Response, error) {
		address, ok := gateways[r.URL.Host]
		if r.URL.Scheme != "https" || !ok {
			return nil, fmt.Errorf("unexpected fixture upstream address %q", r.URL.Host)
		}
		out := r.Clone(r.Context())
		out.Host = r.URL.Host
		out.URL.Scheme, out.URL.Host = "http", address
		return upstreamTransport.RoundTrip(out)
	})
	var benches []sharedWorkbench
	for i, s := range []*store{first, second} {
		handler := newTestHandler(t, s, admin, false)
		handler.responses = responses.NewProxy(s.authorizeCodexKey, s.responsesUpstream, transport)
		handler.responses.SetTransportOverride(transport)
		handler.responses.SetRecorder(s.recordCodexRequest)
		handler.responses.SetLiveObserver(handler.activeRequests.update)
		handler.relay.factory = func(_, panel string) (relayprotocol.Protocol, error) {
			protocol, ok := panels[panel]
			if !ok {
				return nil, fmt.Errorf("unexpected fixture panel %q", panel)
			}
			return protocol, nil
		}
		server := httptest.NewServer(handler)
		t.Cleanup(server.Close)
		jar, err := cookiejar.New(nil)
		if err != nil {
			t.Fatal(err)
		}
		client := server.Client()
		client.Jar, client.Timeout = jar, 5*time.Second
		bench := sharedWorkbench{testWorkbench: testWorkbench{baseURL: server.URL}, source: fmt.Sprint(i + 1), client: client}
		bench.call(t, http.MethodPost, "/api/login", map[string]string{"password": admin}, http.StatusOK)
		benches = append(benches, bench)
	}
	choose := func(t *testing.T, model, group string) {
		t.Helper()
		benches[0].call(t, http.MethodPost, "/api/codex/routes", map[string]any{"model": model, "group_id": groupIDs[group]}, http.StatusOK)
	}
	issue := func(t *testing.T, bench int) string {
		t.Helper()
		var data struct {
			Key string `json:"client_key"`
		}
		if err := json.Unmarshal(benches[bench].call(t, http.MethodPost, "/api/codex/key/issue", struct{}{}, http.StatusOK), &data); err != nil || data.Key == "" {
			t.Fatal("issuance did not return a client key")
		}
		return data.Key
	}
	listRecords := func(t *testing.T, bench int, path string) []codexRelayRequestView {
		t.Helper()
		var data struct{ Requests []codexRelayRequestView }
		if err := json.Unmarshal(benches[bench].call(t, http.MethodGet, path, nil, http.StatusOK), &data); err != nil {
			t.Fatal(err)
		}
		return data.Requests
	}
	assertActive := func(t *testing.T, bench int, scope string, want int64) {
		t.Helper()
		var data codexOverview
		body := benches[bench].call(t, http.MethodGet, "/api/codex/overview?scope="+scope, nil, http.StatusOK)
		if err := json.Unmarshal(body, &data); err != nil || data.Active != want {
			t.Fatalf("bench %d, scope %s: active=%d, want %d, err %v", bench, scope, data.Active, want, err)
		}
	}
	type relayRequest struct {
		entry                               int
		model, label, outcome, group, keyID string
		status                              int
		held, unavailable                   bool
		toolCallID                          string
		missingGroupID                      int64
	}
	matchesRoute := func(row codexRelayRequestView, attempt relayRequest) bool {
		if attempt.unavailable || attempt.missingGroupID != 0 {
			return row.Model == attempt.model && row.GroupID == 0 && row.GroupName == "" &&
				row.StationID == nil && row.StationName == nil
		}
		groupID := groupIDs[attempt.group]
		if attempt.missingGroupID != 0 {
			groupID = attempt.missingGroupID
		}
		if row.Model != attempt.model || row.GroupID != groupID || row.GroupName != attempt.group {
			return false
		}
		if attempt.group == "" {
			return row.StationID == nil && row.StationName == nil
		}
		return row.StationID != nil && *row.StationID == stationIDs[attempt.group] &&
			row.StationName != nil && *row.StationName == stationNames[attempt.group]
	}
	knownRequests := make(map[string]relayRequest)
	type relayResponse struct {
		reader  *bufio.Reader
		body    io.Closer
		id      string
		release func()
		cancel  context.CancelFunc
	}
	readBody := func(t *testing.T, relay relayResponse) string {
		t.Helper()
		defer relay.body.Close()
		data, err := io.ReadAll(relay.reader)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	start := func(t *testing.T, key string, attempt relayRequest) relayResponse {
		t.Helper()
		var release func()
		if attempt.held {
			gate := make(chan struct{})
			upstreamMu.Lock()
			holds[attempt.label] = gate
			upstreamMu.Unlock()
			release = sync.OnceFunc(func() { close(gate) })
			t.Cleanup(release)
		}
		body := fmt.Sprintf(`{"model":%q,"stream":true,"label":%q,"outcome":%q`, attempt.model, attempt.label, attempt.outcome)
		if attempt.toolCallID != "" {
			body += fmt.Sprintf(`,"input":[{"type":"function_call_output","call_id":%q,"output":"ok"}]`, attempt.toolCallID)
		}
		body += "}"
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		bench := benches[attempt.entry]
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, bench.baseURL+"/v1/responses", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer "+key)
		request.Header.Set("Content-Type", "application/json")
		startedAt := time.Now().UTC()
		response, err := bench.client.Do(request)
		if err != nil {
			t.Fatalf("%s: %v", attempt.label, err)
		}
		t.Cleanup(func() { response.Body.Close() })
		if response.StatusCode != attempt.status {
			t.Fatalf("%s: HTTP %d, want %d", attempt.label, response.StatusCode, attempt.status)
		}
		result := relayResponse{reader: bufio.NewReader(response.Body), body: response.Body, release: release, cancel: cancel}
		if attempt.status == http.StatusOK {
			first, err := result.reader.ReadString('\n')
			if err != nil || !strings.Contains(first, `"response.output_text.delta"`) || !strings.Contains(first, fmt.Sprintf("%q", attempt.label)) {
				t.Fatalf("%s did not receive its first event: %v", attempt.label, err)
			}
		}
		var captured []upstreamCall
		upstreamMu.Lock()
		for _, call := range calls {
			if call.label == attempt.label {
				captured = append(captured, call)
			}
		}
		upstreamMu.Unlock()
		var want []upstreamCall
		if attempt.group != "" && !attempt.unavailable {
			want = []upstreamCall{{attempt.label, attempt.model, attempt.group, attempt.keyID}}
		}
		if !slices.Equal(captured, want) {
			t.Fatalf("%s: captured upstream calls = %v, want %v", attempt.label, captured, want)
		}
		// Requests start one at a time, so the new workbench ID belongs to this labeled request.
		for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			rows := listRecords(t, attempt.entry, "/api/codex/active-requests")
			rows = append(rows, listRecords(t, 1-attempt.entry, "/api/codex/requests")...)
			for _, row := range rows {
				if _, known := knownRequests[row.ID]; known {
					continue
				}
				if result.id != "" || row.ID == "" || row.StartedAt == "" || !matchesRoute(row, attempt) ||
					row.Protocol == nil || *row.Protocol != "responses" || row.Node == nil || *row.Node != nodes[attempt.entry] {
					t.Fatalf("%s: unexpected workbench record %+v", attempt.label, row)
				}
				knownRequests[row.ID], result.id = attempt, row.ID
			}
			if result.id != "" || attempt.status == http.StatusUnauthorized || time.Now().After(deadline) {
				break
			}
		}
		if (result.id == "") != (attempt.status == http.StatusUnauthorized) {
			t.Fatalf("%s: workbench request ID %q for group %q", attempt.label, result.id, attempt.group)
		}
		if result.id == "" {
			t.Logf("request=%q entry=%s model=%s started=%s HTTP=%d upstream_calls=%d",
				attempt.label, bench.source, attempt.model, startedAt.Format(time.RFC3339Nano), response.StatusCode, len(captured))
		}
		return result
	}
	assertRecord := func(t *testing.T, id, status, reason string) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			bench, path := 0, "/api/codex/requests"
			if status == "running" {
				bench, path = knownRequests[id].entry, "/api/codex/active-requests"
			}
			for _, row := range listRecords(t, bench, path) {
				if row.ID != id || row.Status == "running" && status != "running" {
					continue
				}
				attempt := knownRequests[id]
				if !matchesRoute(row, attempt) {
					t.Fatalf("%s: workbench changed the original route snapshot for %s: %+v", attempt.label, id, row)
				}
				reasonMatches := row.Error == reason || reason != "" && strings.Contains(row.Error, reason)
				if row.Status != status || (row.FinishedAt == nil) != (status == "running") || !reasonMatches {
					t.Fatalf("workbench request %s: status %q, error %q, finished %t", id, row.Status, row.Error, row.FinishedAt != nil)
				}
				wantFirstByte := attempt.group != "" && !attempt.unavailable && attempt.outcome != "server error" && attempt.outcome != "timeout"
				if (row.FirstByteAt != nil) != wantFirstByte || (row.FirstByteMS != nil) != wantFirstByte {
					t.Fatalf("%s: unexpected first-byte data in %+v", attempt.label, row)
				}
				if row.FinishedAt != nil {
					if *row.FinishedAt < row.StartedAt {
						t.Fatalf("workbench request %s finished before it started", id)
					}
					t.Logf("request=%q entry=%s model=%s id=%s started=%s finished=%s group=%s key_id=%s HTTP=%d status=%s error=%q",
						attempt.label, benches[attempt.entry].source, row.Model, id, row.StartedAt, *row.FinishedAt, row.GroupName, attempt.keyID, attempt.status, row.Status, row.Error)
				}
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("workbench request %s did not reach %q", id, status)
			}
		}
	}
	finish := func(t *testing.T, relay relayResponse, label string) string {
		t.Helper()
		if relay.release != nil {
			relay.release()
		}
		body := readBody(t, relay)
		if !strings.Contains(body, `"type":"response.completed"`) || !strings.Contains(body, `"done-`+label+`"`) {
			t.Fatalf("%s did not receive its success terminal event", label)
		}
		assertRecord(t, relay.id, "success", "")
		return body
	}
	complete := func(t *testing.T, entry int, key, label, model, group, upstreamKeyID string) {
		t.Helper()
		finish(t, start(t, key, relayRequest{entry: entry, label: label, model: model, group: group, keyID: upstreamKeyID, status: http.StatusOK}), label)
	}
	t.Run("rebind during output", func(t *testing.T) {
		choose(t, modelM, "A")
		choose(t, modelN, "A")
		clientKey := issue(t, 0)
		old := start(t, clientKey, relayRequest{model: modelM, label: "rebind-old", group: "A", keyID: aOld, status: http.StatusOK, held: true})
		assertRecord(t, old.id, "running", "")
		choose(t, modelM, "B")
		for entry := range benches {
			complete(t, entry, clientKey, fmt.Sprintf("rebind-m-%d", entry), modelM, "B", bKey)
			complete(t, entry, clientKey, fmt.Sprintf("rebind-n-%d", entry), modelN, "A", aOld)
		}
		finish(t, old, "rebind-old")
	})
	currentAKeyID := aOld
	t.Run("sync a group key during output", func(t *testing.T) {
		choose(t, modelM, "A")
		clientKey := issue(t, 0)
		old := start(t, clientKey, relayRequest{model: modelM, label: "sync-old", group: "A", keyID: aOld, status: http.StatusOK, held: true})
		assertRecord(t, old.id, "running", "")
		type syncState struct {
			ID      string `json:"job_id"`
			Status  string
			Results []relaySyncResult
		}
		var job syncState
		if err := json.Unmarshal(benches[0].call(t, http.MethodPost, "/api/relay/sync/start", struct{}{}, http.StatusAccepted), &job); err != nil || job.ID == "" {
			t.Fatal("workbench did not start a group sync job")
		}
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			var state syncState
			if err := json.Unmarshal(benches[1].call(t, http.MethodGet, "/api/relay/sync/status?job_id="+job.ID, nil, http.StatusOK), &state); err != nil {
				t.Fatal(err)
			}
			if state.Status == "completed" {
				if len(state.Results) != 2 || !slices.ContainsFunc(state.Results, func(result relaySyncResult) bool {
					return result.GroupName == "A" && result.Status == "updated"
				}) || !slices.ContainsFunc(state.Results, func(result relaySyncResult) bool {
					return result.GroupName == "B" && result.Status == "updated"
				}) {
					t.Fatalf("workbench sync results: %+v", state.Results)
				}
				currentAKeyID = aNew
				break
			}
			if state.Status != "running" || time.Now().After(deadline) {
				t.Fatalf("group sync ended in state %q", state.Status)
			}
		}
		for entry := range benches {
			complete(t, entry, clientKey, fmt.Sprintf("sync-new-%d", entry), modelM, "A", aNew)
		}
		finish(t, old, "sync-old")
	})
	for _, operation := range []string{"rotate", "revoke"} {
		t.Run(operation+" a client key during output", func(t *testing.T) {
			choose(t, modelM, "A")
			choose(t, modelN, "B")
			clientKey := issue(t, 0)
			var active []relayResponse
			for entry := range benches {
				label := fmt.Sprintf("%s-tool-%d", operation, entry)
				active = append(active, start(t, clientKey, relayRequest{entry: entry, model: modelM, label: label, outcome: "tool", group: "A", keyID: currentAKeyID, status: http.StatusOK, held: true}))
				assertRecord(t, active[entry].id, "running", "")
			}
			assertActive(t, 0, "current", 1)
			assertActive(t, 1, "current", 1)
			old := clientKey
			if operation == "rotate" {
				clientKey = issue(t, 1)
				if clientKey == old {
					t.Fatal("rotation reused the old key")
				}
			} else {
				benches[0].call(t, http.MethodPost, "/api/codex/key/revoke", struct{}{}, http.StatusOK)
			}
			for entry := range benches {
				attempt := relayRequest{entry: entry, model: modelM, label: fmt.Sprintf("%s-fresh-%d", operation, entry), status: http.StatusUnauthorized}
				if body := readBody(t, start(t, old, attempt)); !strings.Contains(body, `"invalid_api_key"`) {
					t.Fatalf("%s did not report invalid client key", attempt.label)
				}
				if operation == "rotate" {
					complete(t, entry, clientKey, fmt.Sprintf("rotate-m-%d", entry), modelM, "A", currentAKeyID)
					complete(t, entry, clientKey, fmt.Sprintf("rotate-n-%d", entry), modelN, "B", bKey)
				}
			}
			for entry, relay := range active {
				callID := fmt.Sprintf("%s-tool-%d", operation, entry)
				if body := finish(t, relay, callID); !strings.Contains(body, `"call_id":"`+callID+`"`) {
					t.Fatalf("%s did not receive its tool call ID", callID)
				}
				assertActive(t, 1, "current", int64(len(active)-entry-1))
				attempt := relayRequest{entry: entry, model: modelM, label: fmt.Sprintf("%s-tool-output-%d", operation, entry), status: http.StatusUnauthorized, toolCallID: callID}
				if body := readBody(t, start(t, old, attempt)); !strings.Contains(body, `"invalid_api_key"`) {
					t.Fatalf("%s did not report invalid client key", attempt.label)
				}
			}
		})
	}
	t.Run("upstream failures and downstream cancellation", func(t *testing.T) {
		choose(t, modelM, "A")
		key := issue(t, 0)
		for _, tc := range []struct {
			outcome      string
			status       int
			code, reason string
		}{
			{"rate limit", http.StatusTooManyRequests, "upstream_error", "HTTP 429"},
			{"server error", http.StatusServiceUnavailable, "upstream_error", "HTTP 503"},
			{"timeout", http.StatusGatewayTimeout, "upstream_timeout", "等待上游响应超时"},
			{"cut", http.StatusOK, "", "上游在成功终态前结束"},
		} {
			t.Run(tc.outcome, func(t *testing.T) {
				// Each failure classification is an independent acceptance scenario.
				// Clear the rolling state so an earlier 429/5xx cannot make this
				// scenario fail before it reaches the controlled upstream.
				resetCodexRouteHealth(t, db, modelM, groupIDs["A"])
				attempt := relayRequest{entry: 1, model: modelM, label: tc.outcome, outcome: tc.outcome, group: "A", keyID: currentAKeyID, status: tc.status}
				relay := start(t, key, attempt)
				body := readBody(t, relay)
				if strings.Contains(body, `"response.completed"`) || tc.code != "" && !strings.Contains(body, `"`+tc.code+`"`) {
					t.Fatalf("%s: unexpected client response", attempt.label)
				}
				assertRecord(t, relay.id, "error", tc.reason)
				assertActive(t, 0, "current", 0)
			})
		}
		const unmatched = "gpt-5-codex-no-route"
		unrouted := start(t, key, relayRequest{entry: 1, model: unmatched, label: "no route", status: http.StatusServiceUnavailable})
		if body := readBody(t, unrouted); !strings.Contains(body, `"model_not_configured"`) {
			t.Fatal("unmatched model did not receive the routing failure")
		}
		assertRecord(t, unrouted.id, "error", "模型未配置")
		relay := start(t, key, relayRequest{model: modelM, label: "client disconnect", group: "A", keyID: currentAKeyID, status: http.StatusOK, held: true})
		assertRecord(t, relay.id, "running", "")
		relay.cancel()
		relay.body.Close()
		assertRecord(t, relay.id, "disconnected", "客户端")
		assertActive(t, 1, "current", 0)
	})
	t.Run("failed request keeps the station and group after rebinding", func(t *testing.T) {
		choose(t, modelM, "A")
		key := issue(t, 0)
		failed := start(t, key, relayRequest{entry: 1, model: modelM, label: "failed-before-rebind", outcome: "rate limit", group: "A", keyID: currentAKeyID, status: http.StatusTooManyRequests})
		readBody(t, failed)
		if _, err := db.ExecContext(t.Context(), "UPDATE relay_group_bindings SET unavailable = 1 WHERE group_id = ?", groupIDs["A"]); err != nil {
			t.Fatal(err)
		}
		unavailable := start(t, key, relayRequest{model: modelM, label: "unavailable-before-rebind", group: "A", status: http.StatusServiceUnavailable, unavailable: true})
		if body := readBody(t, unavailable); !strings.Contains(body, `"relay_unavailable"`) {
			t.Fatalf("unavailable route response = %q", body)
		}
		choose(t, modelM, "B")
		complete(t, 1, key, "success-after-rebind", modelM, "B", bKey)
		if _, err := db.ExecContext(t.Context(), "UPDATE stations SET name = 'renamed station' WHERE id = ?", stationIDs["A"]); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(t.Context(), "UPDATE station_groups SET name = 'renamed group' WHERE id = ?", groupIDs["A"]); err != nil {
			t.Fatal(err)
		}
		assertRecord(t, failed.id, "error", "HTTP 429")
		assertRecord(t, unavailable.id, "error", "不可用")

		unmatched := start(t, key, relayRequest{model: "gpt-unconfigured", label: "no-route", status: http.StatusServiceUnavailable})
		if body := readBody(t, unmatched); !strings.Contains(body, `"model_not_configured"`) {
			t.Fatalf("unconfigured route response = %q", body)
		}
		assertRecord(t, unmatched.id, "error", "未配置中转分组")
	})
	t.Run("missing group keeps the configured ID", func(t *testing.T) {
		const missingModel = "gpt-missing-group"
		const missingGroupID = 1000000
		// Emulate an orphaned route without removing either upstream fixture.
		err := first.transaction(func(ctx context.Context, tx *sql.Tx) error {
			data, err := lockCodexModelRoutes(ctx, tx)
			if err != nil {
				return err
			}
			routes, err := decodeCodexModelRoutes(data)
			if err != nil {
				return err
			}
			routes[missingModel] = missingGroupID
			return writeCodexModelRoutes(ctx, tx, routes)
		})
		if err != nil {
			t.Fatal(err)
		}
		key := issue(t, 0)
		missing := start(t, key, relayRequest{model: missingModel, label: "missing-group", missingGroupID: missingGroupID, status: http.StatusServiceUnavailable})
		if body := readBody(t, missing); !strings.Contains(body, `"relay_unavailable"`) {
			t.Fatalf("missing group response = %q", body)
		}
		assertRecord(t, missing.id, "error", "不可用")
	})
	t.Run("legacy records keep only the available snapshot", func(t *testing.T) {
		// Emulate the legacy writer, which supplies a group snapshot without a station snapshot.
		if _, err := db.ExecContext(t.Context(), `INSERT INTO codex_relay_requests
			(id, model, group_id, group_name, started_at, status)
			VALUES ('legacy-record', ?, ?, 'original group', UTC_TIMESTAMP(6), 'error')`, modelM, groupIDs["A"]); err != nil {
			t.Fatal(err)
		}
		var data struct{ Requests []map[string]any }
		if err := json.Unmarshal(benches[1].call(t, http.MethodGet, "/api/codex/requests", nil, http.StatusOK), &data); err != nil {
			t.Fatal(err)
		}
		for _, row := range data.Requests {
			if row["id"] != "legacy-record" {
				continue
			}
			_, hasStationID := row["station_id"]
			_, hasStationName := row["station_name"]
			if hasStationID || hasStationName || row["group_id"] != float64(groupIDs["A"]) || row["group_name"] != "original group" {
				t.Fatalf("legacy record fields = %v", row)
			}
			return
		}
		t.Fatal("legacy request is missing from the workbench")
	})
	t.Run("history returns the latest 100 requests", func(t *testing.T) {
		if _, err := db.ExecContext(t.Context(), `INSERT INTO codex_relay_requests (id, model, group_name, started_at, status)
			WITH RECURSIVE requests(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM requests WHERE n < 101)
			SELECT CONCAT('recent-', n), ?, '', UTC_TIMESTAMP(6) + INTERVAL n SECOND, 'success' FROM requests`, modelM); err != nil {
			t.Fatal(err)
		}
		var data struct{ Requests []codexRelayRequestView }
		if err := json.Unmarshal(benches[1].call(t, http.MethodGet, "/api/codex/requests?page_size=100", nil, http.StatusOK), &data); err != nil {
			t.Fatal(err)
		}
		rows := data.Requests
		if len(rows) != 100 {
			t.Fatalf("history has %d requests, want 100", len(rows))
		}
		for i, row := range rows {
			if want := fmt.Sprintf("recent-%d", 101-i); row.ID != want {
				t.Fatalf("history request %d = %q, want %q", i, row.ID, want)
			}
		}
	})
	expectedCalls := 0
	for _, attempt := range knownRequests {
		if attempt.group != "" && !attempt.unavailable {
			expectedCalls++
		}
	}
	upstreamMu.Lock()
	defer upstreamMu.Unlock()
	if len(calls) != expectedCalls {
		t.Fatalf("upstreams received %d calls, want %d", len(calls), expectedCalls)
	}
}
