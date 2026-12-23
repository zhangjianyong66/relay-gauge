package modelcheck

import (
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"modelcheck/internal/responses"
)

func TestCodexChatCompletionsMySQL(t *testing.T) {
	store, db := openRelayTestStore(t)
	const (
		textModel   = "gpt-5.5"
		streamModel = "gpt-6.3-astra"
		chatPath    = "/v1/chat/completions"
		reply       = `{"id":"chatcmpl-fixture","object":"chat.completion","model":"gpt-5.5","choices":[{"index":0,"message":{"role":"assistant","content":"modelcheck-ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":2,"total_tokens":4}}`
		first       = `data: {"id":"chatcmpl-fixture","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"modelcheck-"}}]}` + "\n\n"
		second      = `data: {"id":"chatcmpl-fixture","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"ok"}}]}` + "\n\n"
		terminal    = `data: {"id":"chatcmpl-fixture","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"
	)
	firstGroup := saveCodexFixtureGroup(t, store, "chat-first", textModel, streamModel)
	secondGroup := saveCodexFixtureGroup(t, store, "chat-second", streamModel)
	saveCodexRoutePassingWork(t, store, db, firstGroup, textModel)
	saveCodexRoutePassingWork(t, store, db, secondGroup, streamModel)
	if err := store.saveCodexModelRoute(textModel, firstGroup); err != nil {
		t.Fatal(err)
	}
	if err := store.saveCodexModelRoute(streamModel, secondGroup); err != nil {
		t.Fatal(err)
	}
	clientKey, _, err := store.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}

	releaseStream := make(chan struct{})
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		var request struct {
			Model    string
			Stream   bool
			Messages []struct{ Role, Content string }
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || len(request.Messages) != 1 || request.Messages[0].Role != "user" {
			t.Errorf("upstream received invalid chat messages: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		prompt := request.Messages[0].Content
		wantStream := prompt == "stream" || prompt == "cut"
		wantModel, wantGroup, wantAccept := textModel, "chat-first", "application/json"
		if wantStream {
			wantModel, wantGroup, wantAccept = streamModel, "chat-second", "text/event-stream"
		}
		if r.Method != http.MethodPost || r.URL.Path != chatPath || r.Host != wantGroup+".fixture.example" ||
			request.Model != wantModel || request.Stream != wantStream || r.Header.Get("Accept") != wantAccept ||
			r.Header.Get("Authorization") != "Bearer "+wantGroup+"-secret" {
			t.Errorf("unexpected upstream request for %q: %s %s%s, model %q, stream %t", prompt, r.Method, r.Host, r.URL.Path, request.Model, request.Stream)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch prompt {
		case "reply":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, reply)
		case "stream", "cut":
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, first)
			w.(http.Flusher).Flush()
			if prompt == "cut" {
				return
			}
			select {
			case <-releaseStream:
			case <-r.Context().Done():
				return
			}
			io.WriteString(w, second+terminal)
		case "rate limit":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprintf(w, `{"error":{"message":"gateway-private-error %s-secret"}}`, wantGroup)
		case "server error":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprintf(w, `{"error":{"message":"gateway-private-error %s-secret"}}`, wantGroup)
		case "bad response":
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, "<html>gateway-private-error</html>")
		case "incomplete JSON":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"error":"gateway-private-error"`)
		default:
			t.Errorf("unrecognized upstream prompt %q", prompt)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer upstream.Close()

	h := newHandler(store, false)
	// Keep the selected host visible to the fixture while routing test traffic to loopback.
	transport := relayTestTransport(func(r *http.Request) (*http.Response, error) {
		out := r.Clone(r.Context())
		out.Host = r.URL.Host
		out.URL.Scheme = "http"
		out.URL.Host = strings.TrimPrefix(upstream.URL, "http://")
		return upstream.Client().Transport.RoundTrip(out)
	})
	h.responses = responses.NewProxy(store.authorizeCodexKey, store.responsesUpstream, transport)
	h.responses.SetTransportOverride(transport)
	proxy := httptest.NewServer(h)
	defer proxy.Close()
	client := proxy.Client()
	client.Timeout = 5 * time.Second
	post := func(t *testing.T, key, body string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, proxy.URL+chatPath, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { res.Body.Close() })
		return res
	}
	read := func(t *testing.T, res *http.Response, status int, mediaType string) string {
		t.Helper()
		body, err := io.ReadAll(res.Body)
		gotType, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))
		if err != nil || res.StatusCode != status || gotType != mediaType {
			t.Fatalf("HTTP %d %q, want %d %q, read error %v, body %s", res.StatusCode, gotType, status, mediaType, err, body)
		}
		return string(body)
	}
	requestBody := func(model, prompt string, stream bool) string {
		return fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}],"stream":%t}`, model, prompt, stream)
	}

	t.Run("complete JSON", func(t *testing.T) {
		body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"reply"}]}`, textModel)
		if result := read(t, post(t, clientKey, body), http.StatusOK, "application/json"); result != reply {
			t.Fatalf("unexpected complete reply %s", result)
		}
	})

	t.Run("incremental SSE", func(t *testing.T) {
		res := post(t, clientKey, requestBody(streamModel, "stream", true))
		if res.StatusCode != http.StatusOK || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
			t.Fatalf("stream started with HTTP %d and content type %q", res.StatusCode, res.Header.Get("Content-Type"))
		}
		chunk := make([]byte, len(first))
		n, err := io.ReadFull(res.Body, chunk)
		if err != nil || string(chunk) != first {
			t.Fatalf("first chunk while upstream is still open = %q, read error %v", chunk[:n], err)
		}
		close(releaseStream)
		rest, err := io.ReadAll(res.Body)
		if err != nil || string(rest) != second+terminal {
			t.Fatalf("remaining chunks and end marker = %q, read error %v", rest, err)
		}
	})

	t.Run("cut SSE", func(t *testing.T) {
		res := post(t, clientKey, requestBody(streamModel, "cut", true))
		body, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != http.StatusOK || !strings.HasPrefix(string(body), first) || strings.Contains(string(body), "data: [DONE]") {
			t.Fatalf("incomplete stream HTTP %d, body %q, read error %v", res.StatusCode, body, err)
		}
	})

	t.Run("structured errors", func(t *testing.T) {
		if _, err := db.Exec("UPDATE relay_group_bindings SET unavailable = 1 WHERE group_id = ?", secondGroup); err != nil {
			t.Fatal(err)
		}
		valid := requestBody(textModel, "reply", false)
		for _, tc := range []struct {
			name, key, body, code string
			status                int
			upstream              bool
		}{
			{"missing client key", "", valid, "invalid_api_key", http.StatusUnauthorized, false},
			{"wrong client key", "wrong", valid, "invalid_api_key", http.StatusUnauthorized, false},
			{"missing model", clientKey, `{"messages":[{"role":"user","content":"reply"}]}`, "invalid_request", http.StatusBadRequest, false},
			{"unconfigured model", clientKey, requestBody("gpt-5-unconfigured", "reply", false), "model_not_configured", http.StatusServiceUnavailable, false},
			{"unavailable group", clientKey, requestBody(streamModel, "stream", true), "model_route_unavailable", http.StatusServiceUnavailable, false},
			{"upstream HTTP error", clientKey, requestBody(textModel, "rate limit", false), "upstream_error", http.StatusTooManyRequests, true},
			{"upstream 5xx error", clientKey, requestBody(textModel, "server error", false), "upstream_error", http.StatusServiceUnavailable, true},
			{"invalid upstream response type", clientKey, requestBody(textModel, "bad response", false), "upstream_error", http.StatusBadGateway, true},
			{"incomplete upstream JSON", clientKey, requestBody(textModel, "incomplete JSON", false), "upstream_error", http.StatusBadGateway, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// Keep structured error cases independent. A previous 429 or 5xx
				// must not freeze the route before format validation runs.
				resetCodexRouteHealth(t, db, textModel, firstGroup)
				before := upstreamCalls.Load()
				res := post(t, tc.key, tc.body)
				body := read(t, res, tc.status, "application/json")
				var failure struct {
					Error struct{ Code, Message string }
				}
				if err := json.Unmarshal([]byte(body), &failure); err != nil || failure.Error.Code != tc.code || strings.TrimSpace(failure.Error.Message) == "" {
					t.Fatalf("invalid API error %q; want code %q and a message", body, tc.code)
				}
				if tc.code == "model_not_configured" && failure.Error.Message != "模型 gpt-5-unconfigured 尚未配置上游渠道和分组。" {
					t.Fatalf("unconfigured model message = %q", failure.Error.Message)
				}
				if strings.Contains(body, "gateway-private-error") || strings.Contains(body, "chat-first-secret") {
					t.Fatal("response exposed upstream error details")
				}
				if res.StatusCode == http.StatusUnauthorized && res.Header.Get("WWW-Authenticate") == "" {
					t.Fatal("authorization challenge is missing")
				}
				wantCalls := int32(0)
				if tc.upstream {
					wantCalls = 1
				}
				if gotCalls := upstreamCalls.Load() - before; gotCalls != wantCalls {
					t.Fatalf("upstream calls = %d, want %d", gotCalls, wantCalls)
				}
			})
		}
	})
}
