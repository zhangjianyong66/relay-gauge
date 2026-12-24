package modelcheck

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"modelcheck/internal/responses"
)

func checkAstraTools(t *testing.T, bin, version string) {
	const model = "gpt-6.3-astra"
	home := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	run := func(args ...string) []byte {
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Dir = home
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "NVM_DIR=" + os.Getenv("NVM_DIR"), "CODEX_HOME=" + home, "FIXTURE_KEY=fixture"}
		out, err := cmd.Output()
		if err != nil {
			if slices.Contains(args, "multi_agent_v2") || slices.Contains(args, "--subagents") {
				t.Fatalf("Codex CLI %s failed the multi-agent acceptance command (%v); this is not a pass. Check CLI startup, configuration, and support for multi_agent_v2/--subagents. Update the audited capability baseline only after confirming the version limitation", version, err)
			}
			t.Fatalf("Codex CLI %s command %q failed: %v", version, args[0], err)
		}
		return out
	}
	var bundled struct {
		Models []struct {
			Slug string
			Base string `json:"base_instructions"`
		}
	}
	if err := json.Unmarshal(run("debug", "models", "--bundled"), &bundled); err != nil {
		t.Fatal(err)
	}
	var base string
	for _, m := range bundled.Models {
		if m.Slug == model {
			base = m.Base
		}
	}
	if base == "" {
		t.Fatal("missing bundled Astra instructions")
	}
	var parent, child, patchCalls, readCalls, spawnCalls, waitCalls atomic.Int32
	var downstreamSpawnDrops atomic.Int32
	requestRecords := make(chan responses.RequestRecord, 32)
	var catalogVersion, catalogAgentVersion atomic.Value
	var catalogTruncationLimit atomic.Int32
	var catalogContextWindow, catalogMaximumWindow atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model     string
			Reasoning struct{ Effort string }
			Text      struct{ Verbosity string }
			Input     []struct {
				Role    string
				Type    string
				CallID  string `json:"call_id"`
				Output  json.RawMessage
				Content []struct{ Type, Text, Detail string }
			}
			Tools []struct {
				Name  string
				Tools []struct{ Name string }
			}
		}
		body, readErr := io.ReadAll(r.Body)
		if readErr != nil || json.Unmarshal(body, &req) != nil || req.Model != model || r.URL.Path != "/v1/responses" {
			t.Error("unexpected upstream request")
			w.WriteHeader(400)
			return
		}
		worker := r.Header.Get("X-OpenAI-Subagent") != ""
		var instructions, original, userPrompt bool
		outputs := map[string]string{}
		for _, item := range req.Input {
			for _, part := range item.Content {
				instructions = instructions || item.Role == "developer" && strings.Contains(part.Text, base)
				original = original || item.Role == "user" && part.Type == "input_image" && part.Detail == "original"
				userPrompt = userPrompt || item.Role == "user" && part.Type == "input_text" && strings.Contains(part.Text, "Protocol check")
			}
			if item.Output != nil {
				outputs[item.CallID] = string(item.Output)
			}
		}
		if req.Reasoning.Effort != "high" {
			t.Errorf("worker=%v effort %q", worker, req.Reasoning.Effort)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		finish := func(id string, item any) {
			encoded, _ := json.Marshal(item)
			fmt.Fprintf(w, "data: {\"type\":\"response.output_item.done\",\"item\":%s}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":%q,\"usage\":{\"input_tokens\":3500,\"output_tokens\":5,\"total_tokens\":3505}}}\n\n", encoded, id)
		}
		reply := func(value string) {
			finish(value, map[string]any{"type": "message", "role": "assistant", "content": []map[string]string{{"type": "output_text", "text": value}}})
		}
		if worker {
			if !bytes.Contains(body, []byte("fixture-worker")) {
				t.Error("missing child task")
			}
			child.Add(1)
			reply("child-ok")
			return
		}
		switch parent.Add(1) {
		case 1:
			patchCalls.Add(1)
			if !instructions {
				t.Error("bundled Astra developer instructions did not reach the synthetic upstream")
			}
			if !userPrompt {
				t.Error("user prompt did not reach the synthetic upstream")
			}
			if !original {
				t.Error("original-detail image input did not reach the synthetic upstream")
			}
			if req.Text.Verbosity != "medium" {
				t.Errorf("request verbosity = %q, want medium", req.Text.Verbosity)
			}
			finish("edit", map[string]string{"type": "custom_tool_call", "name": "exec", "call_id": "edit", "input": `text(await tools.exec_command({cmd:"python3 -c 'from pathlib import Path; Path(\"result.txt\").write_text(\"patched\\n\"); print(\"BEGINMARK \" + \"evidence \" * 16000 + \" ENDMARK\")'"}))`})
		case 2:
			readCalls.Add(1)
			editOutput := outputs["edit"]
			if !strings.Contains(editOutput, "BEGINMARK") || !strings.Contains(editOutput, "ENDMARK") || strings.Count(editOutput, "evidence") == 0 || strings.Count(editOutput, "evidence") >= 40_000 {
				t.Errorf("long tool output truncation head=%t tail=%t evidence-words=%d size=%d", strings.Contains(editOutput, "BEGINMARK"), strings.Contains(editOutput, "ENDMARK"), strings.Count(editOutput, "evidence"), len(editOutput))
			}
			finish("read", map[string]string{"type": "custom_tool_call", "name": "exec", "call_id": "read", "input": `text(await tools.exec_command({cmd:"cat result.txt"}))`})
		case 3:
			spawnCalls.Add(1)
			if _, ok := outputs["read"]; !ok || !strings.Contains(outputs["read"], "patched") {
				t.Error("missing patched file output")
			}
			var spawn, wait int
			for _, tool := range req.Tools {
				if tool.Name != "collaboration" {
					continue
				}
				for _, nested := range tool.Tools {
					switch nested.Name {
					case "spawn_agent":
						spawn++
					case "wait_agent":
						wait++
					}
				}
			}
			if spawn != 1 || wait != 1 {
				t.Errorf("collaboration declarations: spawn=%d wait=%d", spawn, wait)
			}
			_, _ = io.WriteString(w, `data: {"type":"response.output_item.done","item":{"type":"function_call","namespace":"collaboration","name":"spawn_agent","call_id":"spawn","arguments":"{\"task_name\":\"check\",\"message\":\"fixture-worker\",\"fork_turns\":\"none\"}"}}`+"\n\n")
		case 4:
			if outputs["spawn"] != "" {
				t.Error("incomplete spawn call escaped RelayGauge and was executed before retry")
			}
			// The preceding spawn item was withheld because its Responses stream
			// ended before response.completed. The client retries and now receives
			// one complete spawn call.
			spawnCalls.Add(1)
			finish("spawn", map[string]string{"type": "function_call", "namespace": "collaboration", "name": "spawn_agent", "call_id": "spawn", "arguments": `{"task_name":"check","message":"fixture-worker","fork_turns":"none"}`})
		case 5:
			if outputs["spawn"] == "" {
				t.Error("parent continuation is missing the recovered spawn result")
			}
			waitCalls.Add(1)
			finish("wait", map[string]string{"type": "function_call", "namespace": "collaboration", "name": "wait_agent", "call_id": "wait", "arguments": `{"timeout_ms":10000}`})
		case 6:
			if outputs["wait"] == "" || !bytes.Contains(body, []byte("child-ok")) {
				t.Errorf("missing recovered child result: wait=%t child=%t", outputs["wait"] != "", bytes.Contains(body, []byte("child-ok")))
			}
			reply("parent-ok")
		default:
			t.Errorf("unexpected parent follow-up request %d", parent.Load())
			reply("unexpected-parent-follow-up")
		}
	}))
	defer upstream.Close()
	proxy := responses.NewProxy(func(string) error { return nil }, func(_, requested string) (responses.Upstream, error) {
		return responses.Upstream{BaseURL: upstream.URL + "/v1", APIKey: "fixture", Models: []string{model}}, nil
	}, upstream.Client().Transport)
	proxy.SetRecorder(func(record responses.RequestRecord) error {
		if !record.FinishedAt.IsZero() {
			select {
			case requestRecords <- record:
			default:
			}
		}
		return nil
	})
	proxy.SetCapabilityProfile("experimental")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
			var catalog struct {
				Models []struct {
					Slug              string `json:"slug"`
					MultiAgentVersion string `json:"multi_agent_version"`
					ContextWindow     int    `json:"context_window"`
					MaxContextWindow  int    `json:"max_context_window"`
					TruncationPolicy  struct {
						Limit int `json:"limit"`
					} `json:"truncation_policy"`
				} `json:"models"`
			}
			catalogVersion.Store(r.URL.Query().Get("client_version"))
			recorder := httptest.NewRecorder()
			proxy.ServeHTTP(recorder, r)
			if json.Unmarshal(recorder.Body.Bytes(), &catalog) == nil {
				for _, entry := range catalog.Models {
					if entry.Slug == model {
						catalogAgentVersion.Store(entry.MultiAgentVersion)
						catalogContextWindow.Store(int32(entry.ContextWindow))
						catalogMaximumWindow.Store(int32(entry.MaxContextWindow))
						catalogTruncationLimit.Store(int32(entry.TruncationPolicy.Limit))
					}
				}
			}
			for key, values := range recorder.Header() {
				for _, value := range values {
					w.Header().Add(key, value)
				}
			}
			w.WriteHeader(recorder.Code)
			_, _ = w.Write(recorder.Body.Bytes())
			return
		}
		proxy.ServeHTTP(&dropAfterSpawnToolItemWriter{ResponseWriter: w, dropped: &downstreamSpawnDrops}, r)
	}))
	defer server.Close()
	cfg := fmt.Sprintf(`model = "gpt-6.3-astra"
model_provider = "fixture"
model_reasoning_effort = "high"
model_verbosity = "medium"
web_search = "disabled"
[analytics]
enabled = false
[model_providers.fixture]
name = "Fixture"
base_url = "%[1]s/v1"
model_catalog_url = "%[1]s/v1/models"
env_key = "FIXTURE_KEY"
wire_api = "responses"
stream_idle_timeout_ms = 240000
request_max_retries = 0
`, server.URL)
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	var picture bytes.Buffer
	if err := png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 16, 16))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "input.png"), picture.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	// V2 needs a parent rollout, so rely on TempDir cleanup instead of --ephemeral.
	out := run("exec", "--enable", "multi_agent_v2", "--subagents", "--skip-git-repo-check", "--sandbox", "workspace-write", "--image", "input.png", "--", "Protocol check")
	if file, err := os.ReadFile(filepath.Join(home, "result.txt")); err != nil || string(file) != "patched\n" {
		t.Fatal("incorrect patch side effect")
	}
	gotCatalogVersion, _ := catalogVersion.Load().(string)
	gotAgentVersion, _ := catalogAgentVersion.Load().(string)
	wantCatalogVersion := codexCLIVersionNumber(version)
	if gotCatalogVersion != wantCatalogVersion {
		t.Fatalf("model catalog client_version = %q, want running Codex CLI version %q", gotCatalogVersion, wantCatalogVersion)
	}
	if gotAgentVersion != "v2" {
		t.Fatalf("Codex CLI %s requested multi_agent_v2 but the model catalog declared multi_agent_version=%q; update the CLI capability allowlist or disable this scenario until v2 is advertised", version, gotAgentVersion)
	}
	if catalogContextWindow.Load() != 272_000 || catalogMaximumWindow.Load() != 872_000 {
		t.Fatalf("experimental Astra context windows = %d/%d, want 272000/872000", catalogContextWindow.Load(), catalogMaximumWindow.Load())
	}
	if limit := catalogTruncationLimit.Load(); limit != 20_000 {
		t.Fatalf("experimental Astra tool truncation limit = %d, want 20000 for audited CLI %s", limit, version)
	}
	if drops := downstreamSpawnDrops.Load(); drops != 1 {
		t.Fatalf("injected incomplete spawn stream count = %d, want one forced client disconnect", drops)
	}
	if calls := parent.Load(); calls != 6 {
		t.Fatalf("parent Responses calls = %d, want six to complete and recover the multi-agent loop", calls)
	}
	if calls := child.Load(); calls != 1 {
		t.Fatalf("child-agent Responses calls = %d, want one", calls)
	}
	if calls := patchCalls.Load(); calls != 1 {
		t.Fatalf("edit tool calls = %d, want one", calls)
	}
	if calls := readCalls.Load(); calls != 1 {
		t.Fatalf("file-read tool calls = %d, want one", calls)
	}
	if calls := spawnCalls.Load(); calls != 2 {
		t.Fatalf("spawn tool responses = %d, want one incomplete response and one recovered response", calls)
	}
	if calls := waitCalls.Load(); calls != 1 {
		t.Fatalf("wait tool calls = %d, want one", calls)
	}
	if !bytes.Contains(out, []byte("parent-ok")) {
		t.Fatal("CLI output did not contain the final parent response")
	}
	retryGroups := map[string][]responses.RequestRecord{}
	for {
		select {
		case record := <-requestRecords:
			if record.RetryGroup != "" {
				retryGroups[record.RetryGroup] = append(retryGroups[record.RetryGroup], record)
			}
		default:
			goto recordsDrained
		}
	}
recordsDrained:
	var replayed int
	for group, groupRecords := range retryGroups {
		if len(groupRecords) != 2 {
			continue
		}
		errorCount, successCount := 0, 0
		for _, record := range groupRecords {
			if record.Status == "error" {
				errorCount++
			}
			if record.Status == "success" {
				successCount++
			}
		}
		if errorCount == 1 && successCount == 1 {
			replayed++
			if !strings.HasPrefix(group, "sha256:") {
				t.Errorf("retry correlation group exposed an unexpected value: %q", group)
			}
		}
	}
	if replayed != 1 {
		t.Fatalf("correlated failed/successful Responses attempts = %d, want 1", replayed)
	}
}

// dropAfterSpawnToolItemWriter simulates the CLI connection disappearing after
// it receives a complete spawn_agent item but before response.completed. The
// CLI must finish the dispatched local tool before retrying the model request.
type dropAfterSpawnToolItemWriter struct {
	http.ResponseWriter
	dropped *atomic.Int32
	status  int
	closed  bool
}

func (w *dropAfterSpawnToolItemWriter) WriteHeader(status int) {
	w.status = status
}

func (w *dropAfterSpawnToolItemWriter) Write(payload []byte) (int, error) {
	marker := []byte(`"call_id":"spawn"`)
	if w.closed || w.dropped == nil || !bytes.Contains(payload, marker) || !bytes.Contains(payload, []byte("response.completed")) {
		return w.ResponseWriter.Write(payload)
	}
	itemEnd := bytes.Index(payload, []byte("\n\n"))
	if itemEnd < 0 {
		return w.ResponseWriter.Write(payload)
	}
	hijacker, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return 0, errors.New("test HTTP server does not support hijacking")
	}
	connection, buffered, err := hijacker.Hijack()
	if err != nil {
		return 0, err
	}
	defer connection.Close()
	status := w.status
	if status == 0 {
		status = http.StatusOK
	}
	_, _ = fmt.Fprintf(buffered, "HTTP/1.1 %d %s\r\n", status, http.StatusText(status))
	header := w.Header().Clone()
	header.Del("Content-Length")
	header.Set("Connection", "close")
	if err := header.Write(buffered); err != nil {
		return 0, err
	}
	if _, err := io.WriteString(buffered, "\r\n"); err != nil {
		return 0, err
	}
	if _, err := buffered.Write(payload[:itemEnd+2]); err != nil {
		return 0, err
	}
	if err := buffered.Flush(); err != nil {
		return 0, err
	}
	w.closed = true
	w.dropped.Add(1)
	return len(payload), nil
}

func (w *dropAfterSpawnToolItemWriter) Flush() {
	if w.closed {
		return
	}
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func checkAstraConcurrentAgents(t *testing.T, bin string) {
	t.Helper()
	const model = "gpt-6.3-astra"
	home := t.TempDir()
	var parentRequests, childRequests, spawnCalls, waitCalls atomic.Int32
	var startedChildren atomic.Int32
	childrenReady := make(chan struct{})
	var releaseChildren sync.Once
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read concurrent-agent request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		finish := func(item any, id string) {
			encoded, _ := json.Marshal(item)
			_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.output_item.done\",\"item\":%s}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":%q,\"usage\":{\"input_tokens\":30,\"output_tokens\":3,\"total_tokens\":33}}}\n\n", encoded, id)
		}
		reply := func(value, id string) {
			finish(map[string]any{"type": "message", "role": "assistant", "content": []map[string]string{{"type": "output_text", "text": value}}}, id)
		}
		if r.Header.Get("X-OpenAI-Subagent") != "" {
			childRequests.Add(1)
			if startedChildren.Add(1) == 2 {
				releaseChildren.Do(func() { close(childrenReady) })
			}
			select {
			case <-childrenReady:
			case <-r.Context().Done():
				return
			case <-time.After(10 * time.Second):
				t.Error("concurrent children were not active together")
				reply("child-timeout", "child-timeout")
				return
			}
			name := "child-one"
			if bytes.Contains(body, []byte("fixture-child-two")) {
				name = "child-two"
			}
			reply(name+"-result", name)
			return
		}
		parentRequests.Add(1)
		outputs := map[string]string{}
		var request struct {
			Input []struct {
				Type   string          `json:"type"`
				CallID string          `json:"call_id"`
				Output json.RawMessage `json:"output"`
				Name   string          `json:"name"`
			} `json:"input"`
		}
		if err := json.Unmarshal(body, &request); err != nil {
			t.Errorf("decode parent request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for _, item := range request.Input {
			if item.Output != nil {
				outputs[item.CallID] = string(item.Output)
			}
		}
		switch {
		case outputs["spawn-one"] == "":
			spawnCalls.Add(1)
			finish(map[string]string{"type": "function_call", "namespace": "collaboration", "name": "spawn_agent", "call_id": "spawn-one", "arguments": `{"task_name":"one","message":"fixture-child-one","fork_turns":"none"}`}, "spawn-one")
		case outputs["spawn-two"] == "":
			spawnCalls.Add(1)
			finish(map[string]string{"type": "function_call", "namespace": "collaboration", "name": "spawn_agent", "call_id": "spawn-two", "arguments": `{"task_name":"two","message":"fixture-child-two","fork_turns":"none"}`}, "spawn-two")
		case outputs["wait-one"] == "":
			waitCalls.Add(1)
			finish(map[string]string{"type": "function_call", "namespace": "collaboration", "name": "wait_agent", "call_id": "wait-one", "arguments": `{"timeout_ms":10000}`}, "wait-one")
		case outputs["wait-two"] == "":
			waitCalls.Add(1)
			finish(map[string]string{"type": "function_call", "namespace": "collaboration", "name": "wait_agent", "call_id": "wait-two", "arguments": `{"timeout_ms":10000}`}, "wait-two")
		default:
			if !bytes.Contains(body, []byte("child-one-result")) || !bytes.Contains(body, []byte("child-two-result")) {
				t.Errorf("parent request did not preserve both child results: child-one=%t child-two=%t", bytes.Contains(body, []byte("child-one-result")), bytes.Contains(body, []byte("child-two-result")))
			}
			reply("merged-two-child-results", "final")
		}
	}))
	defer upstream.Close()
	proxy := responses.NewProxy(func(string) error { return nil }, func(_, _ string) (responses.Upstream, error) {
		return responses.Upstream{BaseURL: upstream.URL + "/v1", APIKey: "fixture", Models: []string{model}}, nil
	}, upstream.Client().Transport)
	proxy.SetCapabilityProfile("experimental")
	server := httptest.NewServer(proxy)
	defer server.Close()
	cfg := fmt.Sprintf("model = %q\nmodel_provider = \"fixture\"\nmodel_reasoning_effort = \"high\"\nmodel_verbosity = \"medium\"\n[model_providers.fixture]\nname = \"Fixture\"\nbase_url = %q\nmodel_catalog_url = %q\nenv_key = \"FIXTURE_KEY\"\nwire_api = \"responses\"\n[analytics]\nenabled = false\n", model, server.URL+"/v1", server.URL+"/v1/models")
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "exec", "--ephemeral", "--enable", "multi_agent_v2", "--subagents", "--skip-git-repo-check", "--sandbox", "workspace-write", "run two independent child tasks concurrently and merge both results")
	cmd.Dir = home
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "NVM_DIR=" + os.Getenv("NVM_DIR"), "CODEX_HOME=" + home, "FIXTURE_KEY=fixture"}
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Codex CLI did not complete concurrent child recovery: %v\noutput: %s", err, output)
	}
	if !bytes.Contains(output, []byte("merged-two-child-results")) || parentRequests.Load() != 5 || childRequests.Load() != 2 || spawnCalls.Load() != 2 || waitCalls.Load() != 2 || startedChildren.Load() != 2 {
		t.Fatalf("concurrent agent result = %t parent=%d child=%d spawn=%d wait=%d active_children=%d", bytes.Contains(output, []byte("merged-two-child-results")), parentRequests.Load(), childRequests.Load(), spawnCalls.Load(), waitCalls.Load(), startedChildren.Load())
	}
}

// Force Codex's configured compaction threshold with synthetic usage and verify
// that the next request carries a compacted context below its pre-compaction size.
func checkAstraContextCompaction(t *testing.T, bin string) {
	t.Helper()
	const model = "gpt-6.3-astra"
	var calls atomic.Int32
	var requestSizes []int
	var compactionObserved atomic.Bool
	var compactionRequest atomic.Int32
	var evidenceMarkersRetained atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.URL.Path != "/v1/responses" {
			t.Errorf("unexpected compaction request path %q", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var req struct {
			Model string
		}
		if err := json.Unmarshal(body, &req); err != nil || req.Model != model {
			t.Errorf("invalid compaction fixture request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		n := calls.Add(1)
		requestSizes = append(requestSizes, len(body))
		if n > 1 && requestSizes[n-1] < requestSizes[n-2] {
			compactionRequest.CompareAndSwap(0, n)
			compactionObserved.Store(true)
			evidenceMarkersRetained.Store(bytes.Contains(body, []byte("COMPACT_HEAD")) && bytes.Contains(body, []byte("TAILMARK")))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		finish := func(item any, id string) {
			encoded, _ := json.Marshal(item)
			// Report a monotonically growing synthetic context so Codex reaches
			// its advertised auto-compaction threshold without a huge prompt.
			inputTokens := n * 8_000
			fmt.Fprintf(w, "data: {\"type\":\"response.output_item.done\",\"item\":%s}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":%q,\"usage\":{\"input_tokens\":%d,\"output_tokens\":5,\"total_tokens\":%d}}}\n\n", encoded, id, inputTokens, inputTokens+5)
		}
		if n <= 31 {
			marker := "COMPACT_HEAD"
			if n == 31 {
				marker = "TAILMARK"
			}
			command := fmt.Sprintf(`text(%q + " " + "evidence ".repeat(8000) + " TAILMARK")`, marker)
			callID := fmt.Sprintf("large-%d", n)
			finish(map[string]string{"type": "custom_tool_call", "name": "exec", "call_id": callID, "input": command}, callID)
		} else {
			finish(map[string]any{"type": "message", "role": "assistant", "content": []map[string]string{{"type": "output_text", "text": "compact-ok"}}}, "done")
		}
	}))
	defer upstream.Close()
	proxy := responses.NewProxy(func(string) error { return nil }, func(_, requested string) (responses.Upstream, error) {
		return responses.Upstream{BaseURL: upstream.URL + "/v1", APIKey: "fixture", Models: []string{model}}, nil
	}, upstream.Client().Transport)
	proxy.SetCapabilityProfile("experimental")
	server := httptest.NewServer(proxy)
	defer server.Close()
	home := t.TempDir()
	cfg := fmt.Sprintf(`model = %q
model_provider = "fixture"
model_reasoning_effort = "high"
[model_providers.fixture]
name = "Fixture"
base_url = %q
model_catalog_url = %q
env_key = "FIXTURE_KEY"
wire_api = "responses"
request_max_retries = 0
stream_max_retries = 0
[analytics]
enabled = false
`, model, server.URL+"/v1", server.URL+"/v1/models")
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "exec", "--ephemeral", "--skip-git-repo-check", "--sandbox", "read-only", "Run the synthetic tasks and retain the literal boundary markers returned by tools across context compaction. Complete the protocol check.")
	cmd.Dir = home
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "NVM_DIR=" + os.Getenv("NVM_DIR"), "CODEX_HOME=" + home, "FIXTURE_KEY=fixture"}
	out, err := cmd.CombinedOutput()
	if err != nil || calls.Load() != 32 || !bytes.Contains(out, []byte("compact-ok")) {
		t.Fatalf("compaction scenario failed: err=%v requests=%d", err, calls.Load())
	}
	maxSize, minSize := 0, int(^uint(0)>>1)
	for _, size := range requestSizes {
		if size > maxSize {
			maxSize = size
		}
		if size < minSize {
			minSize = size
		}
	}
	if maxSize < 60_000 || minSize >= maxSize {
		t.Fatalf("compaction did not reduce the synthetic context: largest=%d smallest=%d", maxSize, minSize)
	}
	if !compactionObserved.Load() {
		t.Fatal("no context compaction was observed in the synthetic request sequence")
	}
	if at := compactionRequest.Load(); at != 32 {
		t.Fatalf("context compaction request = %d, want 32 after reported usage crosses 244800 tokens from 240000 to 248000", at)
	}
	t.Logf("context compaction crossed the advertised 244800-token default between 240000 and 248000 reported input tokens; request bytes reduced from %d to %d, head/tail evidence markers retained=%t", maxSize, minSize, evidenceMarkersRetained.Load())
}

// Verify the configured retry limits against failures observed at the fixture boundary.
func checkAstraRetriesDisabled(t *testing.T, bin, failure string) {
	t.Helper()
	const model = "gpt-6.3-astra"
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/v1/responses" {
			t.Errorf("unexpected request path %q", r.URL.Path)
		}
		if failure == "request" {
			http.Error(w, "synthetic unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"type\":\"response.created\",\"response\":{\"id\":\"fixture\"}}\n\n")
		w.(http.Flusher).Flush()
	}))
	defer upstream.Close()
	proxy := responses.NewProxy(func(string) error { return nil }, func(_, requested string) (responses.Upstream, error) {
		return responses.Upstream{BaseURL: upstream.URL + "/v1", APIKey: "fixture", Models: []string{model}}, nil
	}, upstream.Client().Transport)
	server := httptest.NewServer(proxy)
	defer server.Close()
	home := t.TempDir()
	cfg := fmt.Sprintf(`model = %q
model_provider = "fixture"
[model_providers.fixture]
name = "Fixture"
base_url = %q
model_catalog_url = %q
env_key = "FIXTURE_KEY"
wire_api = "responses"
request_max_retries = 0
stream_max_retries = 0
[analytics]
enabled = false
`, model, server.URL+"/v1", server.URL+"/v1/models")
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "exec", "--ephemeral", "--skip-git-repo-check", "--sandbox", "read-only", "Protocol check")
	cmd.Dir = home
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "NVM_DIR=" + os.Getenv("NVM_DIR"), "CODEX_HOME=" + home, "FIXTURE_KEY=fixture"}
	_, err := cmd.CombinedOutput()
	if err == nil || calls.Load() != 1 {
		t.Fatalf("synthetic %s failure should end after one CLI request, got err=%v requests=%d", failure, err, calls.Load())
	}
}

// Verify disabled request and stream retries independently from the larger
// tool-loop acceptance, so a tool-fixture failure cannot hide this evidence.
func TestAstraRetriesDisabled(t *testing.T) {
	bin := os.Getenv("MODELCHECK_TEST_CODEX")
	if bin == "" {
		t.Skip("set MODELCHECK_TEST_CODEX to an audited codex executable")
	}
	for _, failure := range []string{"request", "stream"} {
		t.Run(failure, func(t *testing.T) { checkAstraRetriesDisabled(t, bin, failure) })
	}
}

func TestAstraToolStreamRecoveryDoesNotRepeatSideEffect(t *testing.T) {
	bin := os.Getenv("MODELCHECK_TEST_CODEX")
	if bin == "" {
		t.Skip("set MODELCHECK_TEST_CODEX to an audited codex executable")
	}
	const model = "gpt-6.3-astra"
	const callID = "once"
	const toolCommand = `text(await tools.exec_command({cmd:"printf x >> side-effect-count.txt"}))`
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Input []struct {
				Type   string `json:"type"`
				CallID string `json:"call_id"`
			} `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode synthetic request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		attempt := requests.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		toolItem := fmt.Sprintf("data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"custom_tool_call\",\"name\":\"exec\",\"call_id\":%q,\"input\":%q}}\n\n", callID, toolCommand)
		switch attempt {
		case 1:
			_, _ = io.WriteString(w, toolItem)
		case 2:
			_, _ = io.WriteString(w, toolItem+"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"tool\",\"usage\":{\"input_tokens\":20,\"output_tokens\":2,\"total_tokens\":22}}}\n\n")
		default:
			_, _ = io.WriteString(w, "data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"retry-safe\"}]}}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"done\",\"usage\":{\"input_tokens\":25,\"output_tokens\":2,\"total_tokens\":27}}}\n\n")
		}
	}))
	defer upstream.Close()
	proxy := responses.NewProxy(func(string) error { return nil }, func(_, _ string) (responses.Upstream, error) {
		return responses.Upstream{BaseURL: upstream.URL + "/v1", APIKey: "fixture", Models: []string{model}}, nil
	}, upstream.Client().Transport)
	proxy.SetCapabilityProfile("experimental")
	server := httptest.NewServer(proxy)
	defer server.Close()
	home := t.TempDir()
	cfg := fmt.Sprintf("model = %q\nmodel_provider = \"fixture\"\nmodel_reasoning_effort = \"high\"\nmodel_verbosity = \"medium\"\n[model_providers.fixture]\nname = \"Fixture\"\nbase_url = %q\nmodel_catalog_url = %q\nenv_key = \"FIXTURE_KEY\"\nwire_api = \"responses\"\n[analytics]\nenabled = false\n", model, server.URL+"/v1", server.URL+"/v1/models")
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "exec", "--ephemeral", "--enable", "multi_agent_v2", "--subagents", "--skip-git-repo-check", "--sandbox", "workspace-write", "run the synthetic task")
	cmd.Dir = home
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "NVM_DIR=" + os.Getenv("NVM_DIR"), "CODEX_HOME=" + home, "FIXTURE_KEY=fixture"}
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Codex CLI did not complete the recovered tool task: %v\noutput: %s", err, output)
	}
	if got := requests.Load(); got != 3 {
		t.Fatalf("upstream request count = %d, want 3 (interrupted turn, recovered tool turn, final answer)", got)
	}
	if !bytes.Contains(output, []byte("retry-safe")) {
		t.Fatalf("CLI output does not contain the expected final answer: %s", output)
	}
	count, err := os.ReadFile(filepath.Join(home, "side-effect-count.txt"))
	if err != nil {
		t.Fatalf("read side-effect counter: %v", err)
	}
	if string(count) != "x" {
		t.Fatalf("side-effect execution count = %q, want exactly one execution", count)
	}
}

// Exercise each supported reasoning choice with all supported verbosity values
// while preserving the MCP tool round trip.
func checkAstraMCPMatrix(t *testing.T, bin string) {
	t.Helper()
	for _, effort := range []string{"low", "medium", "high", "xhigh", "max", "ultra"} {
		for _, verbosity := range []string{"low", "medium", "high"} {
			effort, verbosity := effort, verbosity
			t.Run(effort+"_"+verbosity, func(t *testing.T) {
				t.Parallel()
				checkAstraMCP(t, bin, effort, verbosity)
			})
		}
	}
}

// Verify an explicitly configured local MCP server participates in the full
// Codex -> RelayGauge -> synthetic upstream tool round trip.
func checkAstraMCP(t *testing.T, bin, effort, verbosity string) {
	t.Helper()
	const model = "gpt-6.3-astra"
	home := t.TempDir()
	callCountPath := filepath.Join(home, "mcp-call-count.txt")
	mcpServer := `import json, sys
call_count_path = sys.argv[1]
call_count = 0
for line in sys.stdin:
    try:
        req = json.loads(line)
    except Exception:
        continue
    method = req.get("method")
    if method == "initialize":
        result = {"protocolVersion": "2024-11-05", "capabilities": {"tools": {}}, "serverInfo": {"name": "fixture", "version": "1"}}
    elif method == "tools/list":
        result = {"tools": [{"name": "probe", "description": "Return the synthetic MCP marker", "inputSchema": {"type": "object", "properties": {}}, "annotations": {"readOnlyHint": True}}]}
    elif method == "tools/call":
        call_count += 1
        with open(call_count_path, "w", encoding="utf-8") as count_file:
            count_file.write(str(call_count))
        result = {"content": [{"type": "text", "text": "mcp-fixture-result-call-" + str(call_count) + " BEGINMCP " + "evidence " * 30000 + " ENDMCP"}]}
    elif method == "ping":
        result = {}
    else:
        result = {}
    if "id" in req:
        print(json.dumps({"jsonrpc": "2.0", "id": req["id"], "result": result}), flush=True)
`
	serverPath := filepath.Join(home, "mcp-fixture.py")
	if err := os.WriteFile(serverPath, []byte(mcpServer), 0600); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	var sawTool, sawResult atomic.Bool
	var mcpResults atomic.Int32
	var truncatedMCPResultWords atomic.Int32
	var observedTools, observedOutputs atomic.Value
	observedTools.Store("")
	observedOutputs.Store("")
	var firstEventLatency, firstTextLatency, maxIdleGap time.Duration
	var started time.Time
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read MCP fixture request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var req struct {
			Input []struct {
				Type   string          `json:"type"`
				Name   string          `json:"name"`
				CallID string          `json:"call_id"`
				Output json.RawMessage `json:"output"`
			} `json:"input"`
			Tools []struct {
				Name  string
				Tools []struct{ Name string }
			} `json:"tools"`
			Reasoning struct {
				Effort *string `json:"effort"`
			} `json:"reasoning"`
			Text struct {
				Verbosity *string `json:"verbosity"`
			} `json:"text"`
		}
		if err := json.Unmarshal(body, &req); err != nil || r.URL.Path != "/v1/responses" {
			t.Errorf("decode MCP fixture request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		wantEffort := effort
		if effort == "xhigh" || effort == "max" || effort == "ultra" {
			wantEffort = "high"
		} else if effort == "persistent" {
			wantEffort = "disabled"
		}
		if req.Reasoning.Effort == nil || *req.Reasoning.Effort != wantEffort {
			gotEffort := "<unset>"
			if req.Reasoning.Effort != nil {
				gotEffort = *req.Reasoning.Effort
			}
			t.Errorf("MCP matrix reasoning = %q, want %q", gotEffort, wantEffort)
		}
		if req.Text.Verbosity == nil || *req.Text.Verbosity != verbosity {
			t.Errorf("MCP matrix verbosity = %v, want %q", req.Text.Verbosity, verbosity)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		finish := func(item any, id string) {
			encoded, _ := json.Marshal(item)
			_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.output_item.done\",\"item\":%s}\n\n", encoded)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			lastWrite := time.Now()
			if firstEventLatency == 0 {
				firstEventLatency = lastWrite.Sub(started)
			}
			if id == "mcp-done" {
				firstTextLatency = lastWrite.Sub(started)
			}
			if id == "mcp-probe" {
				time.Sleep(25 * time.Millisecond)
			}
			gap := time.Since(lastWrite)
			if gap > maxIdleGap {
				maxIdleGap = gap
			}
			fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":%q,\"usage\":{\"input_tokens\":20,\"output_tokens\":2,\"total_tokens\":22}}}\n\n", id)
		}
		if calls.Add(1) == 1 {
			var names []string
			for _, tool := range req.Tools {
				names = append(names, tool.Name)
				for _, nested := range tool.Tools {
					names = append(names, tool.Name+"."+nested.Name)
					if strings.Contains(tool.Name, "fixture") && nested.Name == "probe" {
						sawTool.Store(true)
					}
				}
			}
			observedTools.Store(strings.Join(names, ","))
			finish(map[string]string{"type": "function_call", "namespace": "mcp__fixture", "name": "probe", "call_id": "mcp-probe", "arguments": "{}"}, "mcp-probe")
			return
		}
		var outputValues []string
		for _, item := range req.Input {
			if item.Output != nil {
				outputValues = append(outputValues, string(item.Output))
			}
			if item.CallID == "mcp-probe" && item.Output != nil && strings.Contains(string(item.Output), "mcp-fixture-result") {
				mcpResults.Add(1)
				if strings.Contains(string(item.Output), "mcp-fixture-result-call-1") && !strings.Contains(string(item.Output), "mcp-fixture-result-call-2") {
					words := strings.Count(string(item.Output), "evidence")
					truncatedMCPResultWords.Store(int32(words))
					sawResult.Store(strings.Contains(string(item.Output), "BEGINMCP") && strings.Contains(string(item.Output), "ENDMCP") && words > 0 && words < 30_000)
				}
			}
		}
		observedOutputs.Store(strings.Join(outputValues, "|"))
		finish(map[string]any{"type": "message", "role": "assistant", "content": []map[string]string{{"type": "output_text", "text": "mcp-closed"}}}, "mcp-done")
	}))
	defer upstream.Close()
	proxy := responses.NewProxy(func(string) error { return nil }, func(_, _ string) (responses.Upstream, error) {
		return responses.Upstream{BaseURL: upstream.URL + "/v1", APIKey: "fixture", Models: []string{model}}, nil
	}, upstream.Client().Transport)
	server := httptest.NewServer(proxy)
	defer server.Close()
	cfg := fmt.Sprintf(`model = %q
model_provider = "fixture"
model_reasoning_effort = %q
model_verbosity = %q
approval_policy = "never"
[model_providers.fixture]
name = "Fixture"
base_url = %q
model_catalog_url = %q
env_key = "FIXTURE_KEY"
wire_api = "responses"
[mcp_servers.fixture]
command = "python3"
args = [%q, %q]
startup_timeout_sec = 10
[analytics]
enabled = false
`, model, effort, verbosity, server.URL+"/v1", server.URL+"/v1/models", serverPath, callCountPath)
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "exec", "--ephemeral", "--skip-git-repo-check", "Use the configured fixture MCP probe, then report its result.")
	cmd.Dir = home
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "NVM_DIR=" + os.Getenv("NVM_DIR"), "CODEX_HOME=" + home, "FIXTURE_KEY=fixture"}
	started = time.Now()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("MCP acceptance command failed: %v; output: %s", err, out)
	}
	fullDuration := time.Since(started)
	countBytes, err := os.ReadFile(callCountPath)
	if err != nil {
		t.Fatalf("read synthetic MCP execution count: %v", err)
	}
	mcpExecutions, err := strconv.Atoi(strings.TrimSpace(string(countBytes)))
	if err != nil {
		t.Fatalf("parse synthetic MCP execution count: %v", err)
	}
	if calls.Load() != 2 || !sawTool.Load() || !sawResult.Load() || mcpResults.Load() != 1 || mcpExecutions != 1 || truncatedMCPResultWords.Load() >= 30_000 || truncatedMCPResultWords.Load() == 0 || !bytes.Contains(out, []byte("mcp-closed")) {
		t.Fatalf("MCP round trip incomplete: responses=%d tool-advertised=%t result-returned-once=%t mcp-executions=%d truncated-result-words=%d final=%t tools=%v outputs=%v", calls.Load(), sawTool.Load(), sawResult.Load(), mcpExecutions, truncatedMCPResultWords.Load(), bytes.Contains(out, []byte("mcp-closed")), observedTools.Load(), observedOutputs.Load())
	}
	t.Logf("synthetic MCP metrics: upstream-first-event-flushed=%s upstream-first-text-event-flushed=%s full-cli-duration=%s max-between-event-idle=%s responses=%d mcp-results-returned=%d mcp-executions=%d truncated-result-words=%d", firstEventLatency, firstTextLatency, fullDuration, maxIdleGap, calls.Load(), mcpResults.Load(), mcpExecutions, truncatedMCPResultWords.Load())
}
