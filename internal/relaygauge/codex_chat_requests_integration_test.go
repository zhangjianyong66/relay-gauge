package relaygauge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCodexChatRequestRecordsMySQL(t *testing.T) {
	store, db := openRelayTestStore(t)
	const (
		password      = "fixture-workbench-password"
		model         = "gpt-6.3-astra"
		groupName     = "chat-records"
		chatPath      = "/v1/chat/completions"
		responsesPath = "/v1/responses"
		chatProtocol  = "chat_completions"
		firstChunk    = "data: " + `{"choices":[{"delta":{"content":"relaygauge-ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2,"cost":1,"currency":"USD"}}` + "\n\n"
		lastChunk     = "data: " + `{"choices":[],"usage":{"prompt_tokens":16,"completion_tokens":8,"total_tokens":24,"prompt_tokens_details":{"cached_tokens":0},"cost":0,"cost_unit":"USD"}}` + "\n\ndata: [DONE]\n\n"
		jsonReply     = `{"choices":[{"message":{"content":"relaygauge-ok"}}],"usage":{"prompt_tokens":5,"completion_tokens":0,"total_tokens":5,"prompt_tokens_details":{"cached_tokens":0},"cost":0.000123,"currency":"CNY"}}`
		responsesBody = `{"status":"completed","output":[],"usage":{"input_tokens":7,"output_tokens":2,"total_tokens":9,"input_tokens_details":{"cached_tokens":0},"cost":0.75,"currency":"USD"}}`
	)
	groupID := saveCodexFixtureGroup(t, store, groupName, model)
	saveCodexRoutePassingWork(t, store, db, groupID, model)

	releaseStream := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			generationResponsesRequest
			Messages []struct{ Role, Content string }
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Model != model ||
			r.Host != groupName+".fixture.example" || r.Header.Get("Authorization") != "Bearer "+groupName+"-secret" {
			t.Errorf("unexpected upstream request: %s %s, model %q, decode error %v", r.Method, r.Host+r.URL.Path, request.Model, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == responsesPath {
			if request.Input != nil || request.Stream || request.Store != nil {
				if r.Method != http.MethodPost || !request.valid() {
					t.Error("upstream received an invalid detection generation request")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				writeGenerationStream(w, stubPreview)
				return
			}
			io.WriteString(w, responsesBody)
			return
		}
		if r.URL.Path != chatPath || len(request.Messages) != 1 || request.Messages[0].Role != "user" {
			t.Error("upstream received an invalid Chat Completions request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch request.Messages[0].Content {
		case "json":
			w.Header().Set("X-Oneapi-Request-Id", "202612140635518389582428268d9d6Gg8K3mWW")
			w.Header().Set("X-Request-Id", "inner-gateway")
			io.WriteString(w, jsonReply)
		case "no usage":
			io.WriteString(w, `{"choices":[{"message":{"content":"relaygauge-ok"}}],"usage":null}`)
		case "limit":
			w.Header().Set("X-Oneapi-Request-Id", "newapi-http-error-193")
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, `{"error":{"message":"fixture private error"}}`)
		case "stream", "cut", "cancel":
			w.Header().Set("X-Client-Request-ID", "sub2api-stream-193")
			if !request.Stream {
				t.Error("upstream did not receive stream=true")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, firstChunk)
			w.(http.Flusher).Flush()
			switch request.Messages[0].Content {
			case "stream":
				select {
				case <-releaseStream:
					io.WriteString(w, lastChunk)
				case <-r.Context().Done():
				}
			case "cancel":
				<-r.Context().Done()
			}
		default:
			t.Errorf("unexpected chat prompt %q", request.Messages[0].Content)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(upstream.Close)
	originalTransport := safeRelayTransport
	safeRelayTransport = relayTestTransport(func(r *http.Request) (*http.Response, error) {
		out := r.Clone(r.Context())
		out.Host = r.URL.Host
		out.URL.Scheme = "http"
		out.URL.Host = strings.TrimPrefix(upstream.URL, "http://")
		return upstream.Client().Transport.RoundTrip(out)
	})
	t.Cleanup(func() {
		store.close()
		safeRelayTransport = originalTransport
	})
	server := httptest.NewServer(newTestHandler(t, store, password, false))
	t.Cleanup(server.Close)
	client := server.Client()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client.Jar, client.Timeout = jar, 5*time.Second
	bench := sharedWorkbench{testWorkbench: testWorkbench{baseURL: server.URL}, source: "chat records", client: client}
	bench.call(t, http.MethodPost, "/api/login", map[string]string{"password": password}, http.StatusOK)
	bench.call(t, http.MethodPost, "/api/codex/routes", map[string]any{"model": model, "group_id": groupID}, http.StatusOK)
	var key struct {
		Value string `json:"client_key"`
	}
	if err := json.Unmarshal(bench.call(t, http.MethodPost, "/api/codex/key/issue", struct{}{}, http.StatusOK), &key); err != nil || key.Value == "" {
		t.Fatalf("workbench did not issue a client Key: %v", err)
	}
	state := bench.state(t)
	if len(state.Stations) != 1 {
		t.Fatalf("expected one imported station, got %+v", state.Stations)
	}
	station := state.Stations[0]

	post := func(ctx context.Context, path, body string, status int) *http.Response {
		t.Helper()
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer "+key.Value)
		request.Header.Set("Content-Type", "application/json")
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { response.Body.Close() })
		if response.StatusCode != status {
			t.Fatalf("%s returned HTTP %d, want %d", path, response.StatusCode, status)
		}
		return response
	}
	postChat := func(ctx context.Context, prompt string, stream bool, status int) *http.Response {
		t.Helper()
		return post(ctx, chatPath, fmt.Sprintf(`{"model":%q,"stream":%t,"messages":[{"role":"user","content":%q}]}`, model, stream, prompt), status)
	}
	read := func(response *http.Response) string {
		t.Helper()
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	requireFirstChunk := func(response *http.Response) {
		t.Helper()
		chunk := make([]byte, len(firstChunk))
		if n, err := io.ReadFull(response.Body, chunk); err != nil || string(chunk) != firstChunk {
			t.Fatalf("first SSE chunk = %q, read error %v", chunk[:n], err)
		}
	}
	listRecords := func(path string) []codexRelayRequestView {
		t.Helper()
		var data struct{ Requests []codexRelayRequestView }
		if err := json.Unmarshal(bench.call(t, http.MethodGet, path, nil, http.StatusOK), &data); err != nil {
			t.Fatal(err)
		}
		return data.Requests
	}
	requestIDs := make(map[string]bool)
	requireRecord := func(id, protocol, status string) codexRelayRequestView {
		t.Helper()
		count := len(requestIDs)
		if id == "" {
			count++
		}
		for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			path := "/api/codex/requests"
			if status == "running" {
				path = "/api/codex/active-requests"
			}
			rows := listRecords(path)
			if len(rows) > count {
				t.Fatalf("request list has %d rows, want %d after %s %s", len(rows), count, protocol, status)
			}
			for _, row := range rows {
				if id != "" && row.ID != id || id == "" && requestIDs[row.ID] {
					continue
				}
				if row.Status == "running" && status != "running" {
					continue
				}
				if row.ID == "" || row.Protocol == nil || *row.Protocol != protocol || row.Status != status ||
					row.Node == nil || *row.Node != store.node || row.Model != model ||
					row.GroupID != groupID || row.GroupName != groupName || row.StationID == nil || *row.StationID != station.ID ||
					row.StationName == nil || *row.StationName != station.Name {
					t.Fatalf("unexpected %s %s request record: %+v", protocol, status, row)
				}
				if status == "running" {
					if row.FirstByteAt == nil || row.FirstByteMS == nil || row.FinishedAt != nil || row.DurationMS != nil {
						t.Fatalf("invalid live timing: %+v", row)
					}
				} else if row.StartedAt == "" || row.FirstByteAt == nil || *row.FirstByteAt < row.StartedAt ||
					row.FirstByteMS == nil || *row.FirstByteMS < 0 {
					t.Fatalf("missing or invalid first-byte timing: %+v", row)
				} else if row.FinishedAt == nil || *row.FinishedAt < *row.FirstByteAt ||
					row.DurationMS == nil || *row.DurationMS < *row.FirstByteMS || (row.Error == "") != (status == "success") {
					t.Fatalf("invalid completion timing or reason: %+v", row)
				}
				requestIDs[row.ID] = true
				return row
			}
			if time.Now().After(deadline) {
				t.Fatalf("request list did not contain %s %s with ID %q: %+v", protocol, status, id, rows)
			}
		}
	}
	requireUsage := func(row codexRelayRequestView, tokens [4]int64, cost, unit string) {
		t.Helper()
		for i, value := range []*int64{row.InputTokens, row.OutputTokens, row.TotalTokens, row.CachedTokens} {
			if value == nil || *value != tokens[i] {
				got := [4]any{}
				for j, actual := range []*int64{row.InputTokens, row.OutputTokens, row.TotalTokens, row.CachedTokens} {
					if actual != nil {
						got[j] = *actual
					}
				}
				t.Fatalf("usage for %s: want input, output, total and cached tokens %v, got %v", row.ID, tokens, got)
			}
		}
		if row.CostAmount == nil || *row.CostAmount != cost || row.CostUnit == nil || *row.CostUnit != unit {
			t.Fatalf("usage for %s: want cost %s %s, got %+v", row.ID, cost, unit, row)
		}
		if row.OutputTPS == nil || math.Abs(*row.OutputTPS - float64(tokens[1])*1000 / *row.DurationMS) > 1e-9 {
			t.Fatalf("usage for %s: output speed must use the full duration, got %+v", row.ID, row)
		}
	}
	requireNoUsage := func(row codexRelayRequestView) {
		t.Helper()
		if row.InputTokens != nil || row.OutputTokens != nil || row.TotalTokens != nil || row.CachedTokens != nil ||
			row.CostAmount != nil || row.CostUnit != nil || row.OutputTPS != nil {
			t.Fatalf("unreported usage appeared in the request record: %+v", row)
		}
	}

	if body := read(postChat(t.Context(), "json", false, http.StatusOK)); body != jsonReply {
		t.Fatalf("non-streaming reply changed: %s", body)
	}
	requireUsage(requireRecord("", chatProtocol, "success"), [4]int64{5, 0, 5, 0}, "0.000123", "CNY")
	var requestResponse struct {
		Requests []struct {
			UpstreamRequest struct {
				ID         string `json:"id"`
				Source     string `json:"source"`
				IDStatus   string `json:"id_status"`
				Forwarding string `json:"forwarding"`
				HTTPStatus int    `json:"http_status"`
			} `json:"upstream_request"`
		} `json:"requests"`
	}
	if err := json.Unmarshal(bench.call(t, http.MethodGet, "/api/codex/requests", nil, http.StatusOK), &requestResponse); err != nil {
		t.Fatal(err)
	}
	upstreamRequest := requestResponse.Requests[0].UpstreamRequest
	if upstreamRequest.ID != "202612140635518389582428268d9d6Gg8K3mWW" || upstreamRequest.Source != "X-Oneapi-Request-Id" ||
		upstreamRequest.IDStatus != "protocol" || upstreamRequest.Forwarding != "forwarded" || upstreamRequest.HTTPStatus != http.StatusOK {
		t.Fatalf("Chat JSON request details did not preserve the New API request ID: %+v", upstreamRequest)
	}

	stream := postChat(t.Context(), "stream", true, http.StatusOK)
	requireFirstChunk(stream)
	running := requireRecord("", chatProtocol, "running")
	if body := read(post(t.Context(), responsesPath, fmt.Sprintf(`{"model":%q}`, model), http.StatusOK)); body != responsesBody {
		t.Fatalf("Responses reply changed: %s", body)
	}
	requireUsage(requireRecord("", "responses", "success"), [4]int64{7, 2, 9, 0}, "0.75", "USD")
	close(releaseStream)
	if rest := read(stream); rest != lastChunk {
		t.Fatalf("remaining SSE data changed: %q", rest)
	}
	completed := requireRecord(running.ID, chatProtocol, "success")
	if completed.UpstreamRequest == nil || completed.UpstreamRequest.ID != "sub2api-stream-193" || completed.UpstreamRequest.Source != "X-Client-Request-Id" ||
		completed.UpstreamRequest.IDStatus != "diagnostic" || completed.UpstreamRequest.Forwarding != "forwarded" || completed.UpstreamRequest.HTTPStatus != http.StatusOK {
		t.Fatalf("completed Chat SSE record did not preserve the upstream request ID: %+v", completed.UpstreamRequest)
	}
	if completed.FirstByteAt == nil || completed.FirstByteMS == nil || completed.DurationMS == nil || *completed.FirstByteAt < completed.StartedAt || *completed.DurationMS <= *completed.FirstByteMS {
		t.Fatalf("completion must preserve the first-byte time and include the rest of the stream: %+v", completed)
	}
	requireUsage(completed, [4]int64{16, 8, 24, 0}, "0", "USD")

	if body := read(postChat(t.Context(), "no usage", false, http.StatusOK)); !strings.Contains(body, "relaygauge-ok") {
		t.Fatalf("chat reply without usage = %s", body)
	}
	requireNoUsage(requireRecord("", chatProtocol, "success"))
	if body := read(postChat(t.Context(), "limit", false, http.StatusTooManyRequests)); !strings.Contains(body, "upstream_error") ||
		strings.Contains(body, "fixture private error") {
		t.Fatalf("chat rate limit reply = %s", body)
	}
	errorRecord := requireRecord("", chatProtocol, "error")
	if errorRecord.UpstreamRequest == nil || errorRecord.UpstreamRequest.ID != "newapi-http-error-193" || errorRecord.UpstreamRequest.IDStatus != "protocol" ||
		errorRecord.UpstreamRequest.HTTPStatus != http.StatusTooManyRequests {
		t.Fatalf("HTTP error request details did not preserve the upstream request ID: %+v", errorRecord.UpstreamRequest)
	}
	requireNoUsage(errorRecord)

	if body := read(postChat(t.Context(), "cut", true, http.StatusOK)); body != firstChunk {
		t.Fatalf("cut chat stream = %q", body)
	}
	requireRecord("", chatProtocol, "error")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	canceled := postChat(ctx, "cancel", true, http.StatusOK)
	requireFirstChunk(canceled)
	running = requireRecord("", chatProtocol, "running")
	cancel()
	canceled.Body.Close()
	requireRecord(running.ID, chatProtocol, "disconnected")

	id, err := acceptedGenerationID(bench.call(t, http.MethodPost, "/api/detection/runs", detectionTarget{
		StationID: station.ID, GroupID: groupID, Model: model,
	}, http.StatusAccepted))
	if err != nil {
		t.Fatal(err)
	}
	bench.waitForRun(t, id, "success")
	if rows := listRecords("/api/codex/requests"); len(rows) != len(requestIDs) {
		t.Fatalf("request list has %d rows after detection, want %d relay requests", len(rows), len(requestIDs))
	} else {
		for _, row := range rows {
			if !requestIDs[row.ID] {
				t.Fatalf("unexpected request record after detection: %+v", row)
			}
		}
	}
}
