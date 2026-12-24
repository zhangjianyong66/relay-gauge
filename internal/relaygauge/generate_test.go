package relaygauge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/openai"
)

type generationResponsesRequest struct {
	Model             string         `json:"model"`
	Input             any            `json:"input"`
	Stream            bool           `json:"stream"`
	Store             *bool          `json:"store"`
	Tools             []any          `json:"tools"`
	ToolChoice        string         `json:"tool_choice"`
	ParallelToolCalls *bool          `json:"parallel_tool_calls"`
	Reasoning         map[string]any `json:"reasoning"`
}

func (r generationResponsesRequest) valid() bool {
	var input []struct {
		Role    string `json:"role"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	raw, err := json.Marshal(r.Input)
	return r.Model != "" && r.Stream && r.Store != nil && !*r.Store && err == nil &&
		json.Unmarshal(raw, &input) == nil && len(input) == 1 && input[0].Role == "user" && len(input[0].Content) == 1 &&
		input[0].Content[0].Type == "input_text" && input[0].Content[0].Text == fixedPrompt
}

func (r generationResponsesRequest) codexResponsesBaseShape() bool {
	return r.valid() && r.Tools != nil && len(r.Tools) == 0 && r.ToolChoice == "auto" && r.ParallelToolCalls != nil &&
		*r.ParallelToolCalls && r.Reasoning["summary"] == "auto"
}

func generationStream(parts ...string) string {
	var body strings.Builder
	for _, part := range parts {
		quoted, _ := json.Marshal(part)
		fmt.Fprintf(&body, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":%s}\n\n", quoted)
	}
	body.WriteString("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_generation\",\"status\":\"completed\"}}\n\n")
	return body.String()
}

func writeGenerationStream(w http.ResponseWriter, parts ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = io.WriteString(w, generationStream(parts...))
}

func TestGenerateRequest(t *testing.T) {
	const head = "<!DOCTYPE HTML>\r\n<html lang='zh'><body><svg viewBox='0 0 100 100'>"
	const tail = "<title>鹈鹕</title></svg></body></html>"
	const doc = head + tail
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost || req.URL.Path != "/tenant/responses" {
			t.Errorf("API request = %s %s", req.Method, req.URL.Path)
		}
		if req.Header.Get("Authorization") != "Bearer sample-secret" || req.Header.Get("Content-Type") != "application/json" {
			t.Error("API request is missing authorization or JSON content type")
		}
		var body map[string]any
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Errorf("invalid request JSON: %v", err)
		}
		var compatible generationResponsesRequest
		encoded, err := json.Marshal(body)
		if err != nil || json.Unmarshal(encoded, &compatible) != nil || !compatible.codexResponsesBaseShape() {
			t.Errorf("API request does not match the Codex Responses base shape: %#v", body)
			return
		}
		input, ok := body["input"].([]any)
		if body["model"] != "gpt-5" || body["stream"] != true || body["store"] != false || !ok || len(input) != 1 {
			t.Errorf("API request body = %#v", body)
			return
		}
		message := input[0].(map[string]any)
		content := message["content"].([]any)
		if message["type"] != "message" || message["role"] != "user" || content[0].(map[string]any)["text"] != fixedPrompt {
			t.Errorf("API request input = %#v", input)
		}
		writeGenerationStream(w, "以下是作品：\n```html\n"+head, tail+"\n```")
	}))
	defer upstream.Close()

	got, metrics, err := generate(context.Background(), runTask{baseURL: upstream.URL + "/tenant/", model: "gpt-5", apiKey: "sample-secret"}, nil)
	if metrics.UpstreamRequestID != "" {
		t.Error("response object ID is not a request ID")
	}
	if got != doc || err != nil {
		t.Fatalf("generate() = %q, %v; want %q", got, err, doc)
	}
}

func TestGenerateRequestIDHeaders(t *testing.T) {
	multiple := http.Header{"X-Oneapi-Request-Id": {"new-id"}, "X-Client-Request-Id": {"sub-id"}, "X-Request-Id": {"common-id"}}
	for _, tc := range []struct {
		name, provider string
		headers        http.Header
		want           string
	}{
		{"New API", browserNewAPIProvider, multiple, "new-id"},
		{"Sub2API", browserSub2APIProvider, multiple, "sub-id"},
		{"unknown provider with competing IDs", "", multiple, ""},
		{"missing header", "newapi", nil, ""},
		{"common header only", "sub2api", http.Header{"X-Request-Id": {"common-id"}}, "common-id"},
		{"duplicate protocol header", "newapi", http.Header{"X-Oneapi-Request-Id": {"one", "two"}}, ""},
		{"reflected group key", "sub2api", http.Header{"X-Client-Request-Id": {"fixture-group-key"}, "X-Request-Id": {"common-id"}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				for name, values := range tc.headers {
					w.Header()[name] = values
				}
				writeGenerationStream(w, "<html><svg></svg></html>")
			}))
			defer upstream.Close()
			_, metrics, err := generate(t.Context(), runTask{
				baseURL: upstream.URL, model: "gpt-5", apiKey: "fixture-group-key", requestIDHeader: billingRequestIDHeader(tc.provider),
			}, nil)
			if err != nil || metrics.UpstreamRequestID != tc.want {
				t.Fatalf("unexpected upstream request ID selection, generation error: %v", err)
			}
		})
	}
}

func TestRelayGenerationAndModelsRejectLocalUpstream(t *testing.T) {
	var requests atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests.Add(1)
	}))
	defer upstream.Close()
	ctx := context.Background()
	for _, baseURL := range []string{upstream.URL, strings.Replace(upstream.URL, "https://", "http://", 1)} {
		if models, err := fetchRelayModels(ctx, baseURL, "sample-secret"); models != nil || !errors.Is(err, errRelayAddress) {
			t.Errorf("fetchRelayModels(%q) = %v, %v; want relay address error", baseURL, models, err)
		}
		if doc, _, err := generate(ctx, runTask{baseURL: baseURL, model: "gpt-5", apiKey: "sample-secret", relay: true}, nil); doc != "" || !errors.Is(err, errRelayAddress) {
			t.Errorf("relay generation at %q = %q, %v; want relay address error", baseURL, doc, err)
		}
	}
	if requests.Load() != 0 {
		t.Fatal("local upstream received a relay request")
	}
}

func TestGenerateResponseErrors(t *testing.T) {
	const delta = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"<html><svg>\"}\n\n"
	const incomplete = "data: {\"type\":\"response.incomplete\",\"response\":{\"status\":\"incomplete\",\"incomplete_details\":{\"reason\":\"max_output_tokens\"}}}\n\n"
	tests := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"http error", http.StatusUnauthorized, "upstream-secret", "API 请求失败（HTTP 401）。"},
		{"too large", http.StatusOK, ": " + strings.Repeat("x", openai.MaxResponseBytes+1), "API 响应超出大小限制。"},
		{"missing terminal event", http.StatusOK, delta, "API 事件流在完成前中断。"},
		{"truncated response", http.StatusOK, delta + incomplete, "模型达到输出长度限制，生成未完成。"},
		{"invalid document", http.StatusOK, generationStream("<html><svg>"), "模型正文里没有包含完整内联 SVG 的 HTML 文档。"},
		{"empty content", http.StatusOK, generationStream(), "模型返回的正文为空。"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(test.status)
				_, _ = io.WriteString(w, test.body)
			}))
			defer upstream.Close()

			if got, _, err := generate(context.Background(), runTask{baseURL: upstream.URL, model: "gpt-5", apiKey: "sample-secret"}, nil); got != "" || err == nil || err.Error() != test.want {
				t.Fatalf("generate() = %q, %v; want %q", got, err, test.want)
			}
		})
	}
}

func TestCompleteHTML(t *testing.T) {
	const document = "<HTML><body><svg><svg></svg></svg></body></HTML>"
	tests := []struct {
		name   string
		source string
		want   string
	}{
		{"leading text and fences", "title\n```html\n" + document + "\n```", document},
		{"doctype and comments", "intro\n<!doctype HTML>\n<!-- intro -->\n" + document + "\ntrailing text", "<!doctype HTML>\n<!-- intro -->\n" + document},
		{"unrelated doctype", "<!doctype HTML>\nunrelated\n" + document, document},
		{"later valid document", "<html></html>\n" + document, document},
		{"nested template", "<html><template><template><svg></svg></template></template></html>", ""},
		{"comment", "<html><!-- <svg></svg> --></html>", ""},
		{"script", "<html><script>const text = '<svg></svg>';</script></html>", ""},
		{"raw text", "<html><textarea><svg></svg></textarea><noscript><svg></svg></noscript></html>", ""},
		{"attribute", `<html><body data-template="<svg></svg>"></body></html>`, ""},
		{"escaped markup", "<html>&lt;svg&gt;&lt;/svg&gt;</html>", ""},
		{"missing SVG close", "<html><svg><svg></svg></html>", ""},
		{"missing HTML close", "<html><svg></svg>", ""},
		{"self-closing SVG", "<html><svg/></html>", ""},
		{"quoted delimiter", `<html lang="zh>en"><svg aria-label="x>y"></svg></html>`, `<html lang="zh>en"><svg aria-label="x>y"></svg></html>`},
		{"foreign self-closing title", "<html><svg><title/></svg></html>", "<html><svg><title/></svg></html>"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := completeHTML(test.source); got != test.want {
				t.Errorf("completeHTML() = %q; want %q", got, test.want)
			}
		})
	}
}

func TestGenerateUsesTimeoutsCapturedOnRunTask(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
				_, _ = io.WriteString(w, ": heartbeat\n\n")
				w.(http.Flusher).Flush()
			}
		}
	}))
	defer upstream.Close()

	const totalLimit, idleLimit = 150 * time.Millisecond, 75 * time.Millisecond
	started := time.Now()
	_, metrics, err := generate(context.Background(), runTask{
		baseURL: upstream.URL, model: "gpt-5", apiKey: "sample-secret",
		totalTimeout: totalLimit, idleTimeout: idleLimit,
	}, nil)
	if err == nil || metrics.FailureKind != "timeout" || time.Since(started) < totalLimit {
		t.Fatalf("generate() timeout = %v, metrics = %+v, elapsed = %v", err, metrics, time.Since(started))
	}
}
