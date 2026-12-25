package responses_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"relaygauge/internal/openai"
	"relaygauge/internal/relaytransport"
	"relaygauge/internal/responses"
)

func TestResponsesLookupFailures(t *testing.T) {
	for _, tc := range []struct {
		name       string
		upstream   responses.Upstream
		lookupErr  error
		httpStatus int
		egressCode string
		reason     string
	}{
		{
			name: "unconfigured", lookupErr: responses.ErrUnconfigured,
			httpStatus: http.StatusServiceUnavailable,
		},
		{
			name: "configured but unavailable", lookupErr: responses.ErrUnavailable,
			upstream:   responses.Upstream{StationID: 2, StationName: "station", GroupID: 7, GroupName: "selected"},
			httpStatus: http.StatusServiceUnavailable,
		},
		{
			name: "no route across saved channels", lookupErr: errors.Join(responses.ErrUnavailable, relaytransport.ErrNoRoute),
			httpStatus: http.StatusServiceUnavailable, egressCode: "relay_unavailable", reason: "暂无可用代理路线",
		},
		{
			name: "unavailable fixed proxy across saved channels", lookupErr: errors.Join(responses.ErrUnavailable, relaytransport.ErrProxyUnavailable),
			httpStatus: http.StatusServiceUnavailable, egressCode: "relay_unavailable", reason: relaytransport.ErrProxyUnavailable.Error(),
		},
		{
			name: "standalone egress failure", lookupErr: relaytransport.ErrNoRoute,
			httpStatus: http.StatusServiceUnavailable, egressCode: "egress_unavailable", reason: "暂无可用代理路线",
		},
		{
			name: "revoked during lookup", lookupErr: fmt.Errorf("lookup: %w", responses.ErrUnauthorized),
			httpStatus: http.StatusUnauthorized,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := responses.NewProxy(func(string) error { return nil }, func(_, _ string) (responses.Upstream, error) {
				return tc.upstream, tc.lookupErr
			}, roundTripperFunc(func(*http.Request) (*http.Response, error) {
				t.Fatal("attempted to contact an upstream without an authorized route")
				return nil, errors.New("unexpected upstream")
			}))
			var records []responses.RequestRecord
			h.SetRecorder(func(record responses.RequestRecord) error {
				records = append(records, record)
				return nil
			})
			w := httptest.NewRecorder()
			h.ServeHTTP(w, responsesRequest(t.Context(), `{"model":"gpt-5"}`))
			if w.Code != tc.httpStatus || len(records) != 2 {
				t.Fatalf("HTTP %d with %d updates, want HTTP %d and a start and finish", w.Code, len(records), tc.httpStatus)
			}
			running, finished := records[0], records[1]
			if tc.egressCode != "" {
				var payload struct {
					Error struct{ Code, Message string }
				}
				if json.Unmarshal(w.Body.Bytes(), &payload) != nil || payload.Error.Code != tc.egressCode ||
					payload.Error.Message != tc.reason || finished.Error != tc.reason {
					t.Fatalf("egress error = %+v, recorded reason = %q", payload.Error, finished.Error)
				}
			}
			if running.Status != "running" || finished.Status != "error" || finished.Error == "" ||
				running.ID == "" || running.ID != finished.ID || finished.Protocol != "responses" || finished.Model != "gpt-5" ||
				!finished.FirstByteAt.IsZero() || finished.FinishedAt.IsZero() {
				t.Fatalf("route failure records = %+v", records)
			}
			if running.Model != "" || running.StationID != 0 || running.GroupID != 0 {
				t.Fatalf("request started with an unexpected route: %+v", running)
			}
			if finished.StationID != tc.upstream.StationID || finished.StationName != tc.upstream.StationName ||
				finished.GroupID != tc.upstream.GroupID || finished.GroupName != tc.upstream.GroupName {
				t.Fatalf("final route snapshot = %+v, want %+v", finished, tc.upstream)
			}
		})
	}
}

func TestRelayRecordsBeforeReadingRequestBody(t *testing.T) {
	for path, protocol := range map[string]string{"/v1/responses": "responses", "/v1/chat/completions": "chat_completions"} {
		t.Run(protocol, func(t *testing.T) {
			for _, tc := range []struct {
				name, body, status string
				cancel             bool
			}{
				{name: "malformed body", body: `{"model":`, status: "error"},
				{name: "empty model", body: `{"model":" "}`, status: "error"},
				{name: "client disconnected", cancel: true, status: "disconnected"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					var records []responses.RequestRecord
					authorized := false
					h := responses.NewProxy(func(string) error {
						authorized = true
						return nil
					}, func(_, _ string) (responses.Upstream, error) {
						t.Fatal("invalid request reached route lookup")
						return responses.Upstream{}, nil
					}, nil)
					h.SetRecorder(func(record responses.RequestRecord) error {
						if !authorized {
							t.Fatal("request was recorded before authentication")
						}
						records = append(records, record)
						return nil
					})
					body := strings.NewReader(tc.body)
					req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, readerFunc(func(p []byte) (int, error) {
						if len(records) != 1 || records[0].Status != "running" || records[0].Protocol != protocol ||
							records[0].Model != "" || records[0].StartedAt.IsZero() || !records[0].FinishedAt.IsZero() {
							t.Fatalf("expected an active request before reading the body: %+v", records)
						}
						if tc.cancel {
							cancel()
							return 0, ctx.Err()
						}
						return body.Read(p)
					}))
					req.Header.Set("Authorization", "Bearer client-key")
					w := httptest.NewRecorder()
					h.ServeHTTP(w, req)
					if !tc.cancel && w.Code != http.StatusBadRequest {
						t.Fatalf("invalid body returned HTTP %d", w.Code)
					}
					if len(records) != 2 || records[1].ID == "" || records[1].ID != records[0].ID ||
						records[1].Status != tc.status || records[1].FinishedAt.IsZero() || records[1].Error == "" {
						t.Fatalf("unexpected records: %+v", records)
					}
				})
			}
		})
	}
}

func TestResponsesJSONCapture(t *testing.T) {
	for _, tc := range []struct {
		name, body, status, units, cost string
		upstreamHTTP, clientHTTP        int
		input, output, total, cached    string
	}{
		{
			name:   "complete and preserve zero",
			body:   `{"status":"completed","usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0,"input_tokens_details":{"cached_tokens":0},"cost":0,"cost_unit":"USD"}}`,
			status: "success", units: "USD", cost: "0", upstreamHTTP: 200, clientHTTP: 200, input: "0", output: "0", total: "0", cached: "0",
		},
		{
			name:   "handle malformed fields independently and preserve decimal",
			body:   `{"status":"completed","usage":{"input_tokens":"invalid","output_tokens":100,"total_tokens":9223372036854775808,"input_tokens_details":{"cached_tokens":-2},"cost":0.00000123000}}`,
			status: "success", cost: "0.00000123000", upstreamHTTP: 200, clientHTTP: 200, output: "100",
		},
		{
			name: "usage unavailable", body: `{"status":"completed","usage":null}`,
			status: "success", upstreamHTTP: 200, clientHTTP: 200,
		},
		{
			name: "incomplete response", body: `{"status":"incomplete","usage":{"input_tokens":31,"input_tokens_details":false}}`,
			status: "error", upstreamHTTP: 200, clientHTTP: 200, input: "31",
		},
		{
			name: "queued response", body: `{"status":"queued"}`,
			status: "error", upstreamHTTP: 200, clientHTTP: 200,
		},
		{
			name: "response output without status", body: `{"output":[]}`,
			status: "success", upstreamHTTP: 200, clientHTTP: 200,
		},
		{
			name: "empty response", body: `{}`,
			status: "error", upstreamHTTP: 200, clientHTTP: 502,
		},
		{
			name: "response with string error", body: `{"error":"upstream denied request"}`,
			status: "error", upstreamHTTP: 200, clientHTTP: 200,
		},
		{
			name: "malformed response", body: `{"status"`,
			status: "error", upstreamHTTP: 200, clientHTTP: 502,
		},
		{
			name: "upstream error body", body: `{"error":{"message":"private upstream detail"},"usage":{"input_tokens":10,"cost":1e-8,"currency":"CNY"}}`,
			status: "error", units: "CNY", cost: "1e-8", upstreamHTTP: 429, clientHTTP: 429, input: "10",
		},
		{
			name:   "upstream error without body",
			status: "error", upstreamHTTP: 503, clientHTTP: 503,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			h := captureProxy(roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				data, err := io.ReadAll(req.Body)
				if err != nil || string(data) != `{"model":"gpt-5","input":"fixture"}` || req.URL.Path != "/v1/responses" ||
					req.Header.Get("Accept") != "application/json" || req.Header.Get("Authorization") != "Bearer routed-key" {
					t.Fatalf("upstream request differs from the Responses call: path %s, accept %s, body %s, error %v",
						req.URL.Path, req.Header.Get("Accept"), data, err)
				}
				return &http.Response{
					StatusCode: tc.upstreamHTTP, Header: http.Header{"Content-Type": {"application/json; charset=utf-8"}},
					Body: io.NopCloser(strings.NewReader(tc.body)),
				}, nil
			}))
			records := make(map[string]responses.RequestRecord)
			h.SetRecorder(func(record responses.RequestRecord) error {
				records[record.ID] = record
				return nil
			})
			w := httptest.NewRecorder()
			h.ServeHTTP(w, responsesRequest(t.Context(), `{"model":"gpt-5","input":"fixture"}`))
			if w.Code != tc.clientHTTP || calls != 1 || len(records) != 1 {
				t.Fatalf("HTTP %d, upstream calls %d, request IDs %d", w.Code, calls, len(records))
			}
			if (tc.clientHTTP == 200 && w.Body.String() != tc.body) || strings.Contains(w.Body.String(), "private upstream detail") {
				t.Fatalf("unexpected response body: %s", w.Body.String())
			}
			for _, record := range records {
				if record.Status != tc.status || record.CostUnit != tc.units ||
					record.FirstByteAt.IsZero() != (tc.body == "") || record.FinishedAt.IsZero() {
					t.Fatalf("unexpected final record: %+v", record)
				}
				assertUsageValue(t, "input", record.InputTokens, tc.input)
				assertUsageValue(t, "output", record.OutputTokens, tc.output)
				assertUsageValue(t, "total", record.TotalTokens, tc.total)
				assertUsageValue(t, "cache", record.CachedTokens, tc.cached)
				assertUsageValue(t, "cost", record.CostAmount, tc.cost)
			}
		})
	}
}

func TestRelayCaptureCancellation(t *testing.T) {
	for _, tc := range []struct {
		name, body, mode, status, output string
		chat                             bool
	}{
		{name: "responses before headers"},
		{name: "responses before first stream byte", mode: "text/event-stream"},
		{name: "responses after first stream event", mode: "text/event-stream", body: `data: {"type":"response.in_progress","response":{"usage":{"output_tokens":0}}}` + "\n\n", output: "0"},
		{name: "responses after first JSON byte", mode: "application/json", body: `{"status":`},
		{name: "chat before headers", chat: true},
		{name: "chat after first stream event", mode: "text/event-stream", body: `data: {"choices":[],"usage":{"completion_tokens":0}}` + "\n\n", chat: true, output: "0"},
		{name: "chat after empty upstream error event", mode: "text/event-stream", body: "event: error\ndata: {}\n\n", chat: true, status: "error"},
		{name: "chat after upstream stream error", mode: "text/event-stream", body: "event: error\n" + `data: {"usage":{"completion_tokens":0}}` + "\n\n", chat: true, status: "error", output: "0"},
		{name: "chat after done while upstream remains open", mode: "text/event-stream", body: `data: {"usage":{"completion_tokens":0}}` + "\r\rdata: [DONE]\r\r", chat: true, status: "success", output: "0"},
		{name: "chat after first JSON byte", mode: "application/json", body: `{"choices":`, chat: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reached := make(chan struct{})
			h := captureProxy(roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				if tc.mode == "" {
					close(reached)
					<-req.Context().Done()
					return nil, req.Context().Err()
				}
				body := strings.NewReader(tc.body)
				return &http.Response{
					StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {tc.mode}},
					Body: io.NopCloser(readerFunc(func(p []byte) (int, error) {
						if body.Len() != 0 {
							return body.Read(p)
						}
						close(reached)
						<-req.Context().Done()
						return 0, req.Context().Err()
					})),
				}, nil
			}))
			var records []responses.RequestRecord
			var liveRecords []responses.RequestRecord
			h.SetRecorder(func(record responses.RequestRecord) error {
				records = append(records, record)
				return nil
			})
			h.SetLiveObserver(func(record responses.RequestRecord) { liveRecords = append(liveRecords, record) })
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			body := fmt.Sprintf(`{"model":"gpt-5","stream":%t}`, tc.mode != "application/json")
			req := responsesRequest(ctx, body)
			if tc.chat {
				req.URL.Path = "/v1/chat/completions"
			}
			done := make(chan struct{})
			go func() {
				h.ServeHTTP(httptest.NewRecorder(), req)
				close(done)
			}()
			waitCapture(t, reached)
			cancel()
			waitCapture(t, done)
			last := records[len(records)-1]
			wantStatus := tc.status
			if wantStatus == "" {
				wantStatus = "disconnected"
			}
			if last.Status != wantStatus || last.FirstByteAt.IsZero() != (tc.body == "") ||
				last.ID != records[0].ID || last.FinishedAt.IsZero() {
				t.Fatalf("unexpected cancellation records: %+v", records)
			}
			if tc.body != "" {
				foundFirstByte := false
				for _, update := range liveRecords {
					foundFirstByte = foundFirstByte || !update.FirstByteAt.IsZero()
				}
				if !foundFirstByte || len(records) != 3 {
					t.Fatalf("missing in-memory first byte update or unexpected database progress write: live %+v, records %+v", liveRecords, records)
				}
			}
			assertUsageValue(t, "output", last.OutputTokens, tc.output)
		})
	}
}

func TestChatCaptureRequiresFlushedTerminal(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		failedFlush  int
	}{
		{name: "client fails to receive done", failedFlush: 3, status: "disconnected"},
		{name: "client closes during trailer", failedFlush: 4, status: "success"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := captureProxy(roundTripperFunc(func(*http.Request) (*http.Response, error) {
				body := io.MultiReader(
					strings.NewReader("data: {}\n\n"),
					strings.NewReader("data: [DONE]\n\n"),
					strings.NewReader(": trailer\n\n"),
				)
				return &http.Response{
					StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(body),
				}, nil
			}))
			var record responses.RequestRecord
			h.SetRecorder(func(update responses.RequestRecord) error {
				record = update
				return nil
			})
			req := responsesRequest(t.Context(), `{"model":"gpt-5","stream":true}`)
			req.URL.Path = "/v1/chat/completions"
			w := &streamFlushWriter{ResponseRecorder: httptest.NewRecorder(), failAt: tc.failedFlush}
			h.ServeHTTP(w, req)
			if w.flushes != tc.failedFlush || record.Status != tc.status || record.FinishedAt.IsZero() {
				t.Fatalf("flushes %d, record %+v", w.flushes, record)
			}
		})
	}
}

type streamFlushWriter struct {
	*httptest.ResponseRecorder
	flushes int
	failAt  int
}

func (w *streamFlushWriter) FlushError() error {
	w.flushes++
	if w.flushes == w.failAt {
		return io.ErrClosedPipe
	}
	w.Flush()
	return nil
}

func TestChatCaptureResumesAfterOversizedStreamFrame(t *testing.T) {
	oversized := `data: {"usage":{"total_tokens":999,"cost":3},"padding":"` + strings.Repeat("a", openai.MaxResponseBytes) + `"}` + "\r\n\r\n"
	usage := `data: {"usage":{"completion_tokens":7}}` + "\r\r"
	done := "data: [DONE]\r\n\r\n"
	h := captureProxy(roundTripperFunc(func(*http.Request) (*http.Response, error) {
		body := io.MultiReader(strings.NewReader(oversized), iotest.OneByteReader(strings.NewReader(usage+done)))
		return &http.Response{
			StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(body),
		}, nil
	}))
	var record responses.RequestRecord
	h.SetRecorder(func(update responses.RequestRecord) error {
		record = update
		return nil
	})
	req := responsesRequest(t.Context(), `{"model":"gpt-5","stream":true}`)
	req.URL.Path = "/v1/chat/completions"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK || w.Body.String() != oversized+usage+done || record.Status != "success" {
		t.Fatalf("HTTP %d, forwarded %d bytes, record %+v", w.Code, w.Body.Len(), record)
	}
	assertUsageValue(t, "total", record.TotalTokens, "")
	assertUsageValue(t, "output", record.OutputTokens, "7")
	assertUsageValue(t, "cost in oversized frame", record.CostAmount, "")
}

func TestCaptureCountsEveryStreamingResponseBodyByte(t *testing.T) {
	for _, tc := range []struct {
		name, protocol, body string
	}{
		{
			name: "Responses text, reasoning, and event frames", protocol: "responses",
			body: "data: {\"type\":\"response.output_text.delta\",\"delta\":\"你好\"}\n\n" +
				"data: {\"type\":\"response.reasoning_summary_text.delta\",\"delta\":\"excluded\"}\n\n" +
				"data: {\"type\":\"response.refusal.delta\",\"delta\":\"🙂 \"}\n\n" +
				"data: {\"type\":\"response.completed\"}\n\n",
		},
		{
			name: "Chat text, refusals, tool arguments, and event frames", protocol: "chat_completions",
			body: "data: {\"choices\":[{\"delta\":{\"content\":\"你好\",\"tool_calls\":[{\"function\":{\"arguments\":\"included\"}}]}}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{\"content\":[{\"type\":\"text\",\"text\":\"世界\"}]}}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{\"refusal\":\"拒绝\"}}]}\n\n" +
				"data: [DONE]\n\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const chunkSize = 17
			h := captureProxy(roundTripperFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}},
					Body: io.NopCloser(&chunkedTestReader{data: []byte(tc.body), chunkSize: chunkSize}),
				}, nil
			}))
			var record responses.RequestRecord
			var progress []responses.RequestRecord
			h.SetRecorder(func(update responses.RequestRecord) error {
				record = update
				return nil
			})
			h.SetLiveObserver(func(update responses.RequestRecord) {
				if update.Status == "running" && update.ReceivedBytes > 0 {
					progress = append(progress, update)
				}
			})
			req := responsesRequest(t.Context(), `{"model":"gpt-5","stream":true}`)
			if tc.protocol == "chat_completions" {
				req.URL.Path = "/v1/chat/completions"
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != http.StatusOK || record.Status != "success" || record.ReceivedBytes != int64(len(tc.body)) || record.LastOutputAt.IsZero() {
				t.Fatalf("HTTP %d, request %+v", w.Code, record)
			}
			wantUpdates := (len(tc.body) + chunkSize - 1) / chunkSize
			if len(progress) != wantUpdates {
				t.Fatalf("live byte updates = %d, want %d", len(progress), wantUpdates)
			}
			for index, update := range progress {
				wantBytes := int64((index + 1) * chunkSize)
				if wantBytes > int64(len(tc.body)) {
					wantBytes = int64(len(tc.body))
				}
				if update.ReceivedBytes != wantBytes || update.LastOutputAt.IsZero() {
					t.Fatalf("live byte update %d = %+v, want %d bytes", index, update, wantBytes)
				}
			}
		})
	}
}

func TestCaptureCountsNonStreamResponseBodyBytesAfterRead(t *testing.T) {
	for _, tc := range []struct {
		name, path, body string
	}{
		{
			name: "Responses", path: "/v1/responses",
			body: `{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"你好"},{"type":"tool_call","arguments":"included"}]}]}`,
		},
		{
			name: "Chat Completions", path: "/v1/chat/completions",
			body: `{"choices":[{"message":{"content":"你好","refusal":"拒绝","tool_calls":[{"function":{"arguments":"included"}}]}}]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const chunkSize = 13
			h := captureProxy(roundTripperFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
					Body: io.NopCloser(&chunkedTestReader{data: []byte(tc.body), chunkSize: chunkSize}),
				}, nil
			}))
			var record responses.RequestRecord
			var progress []responses.RequestRecord
			h.SetRecorder(func(update responses.RequestRecord) error {
				record = update
				return nil
			})
			h.SetLiveObserver(func(update responses.RequestRecord) {
				if update.Status == "running" && update.ReceivedBytes > 0 {
					progress = append(progress, update)
				}
			})
			req := responsesRequest(t.Context(), `{"model":"gpt-5"}`)
			req.URL.Path = tc.path
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != http.StatusOK || record.Status != "success" || record.ReceivedBytes != int64(len(tc.body)) || record.LastOutputAt.IsZero() {
				t.Fatalf("HTTP %d, request %+v", w.Code, record)
			}
			if len(progress) != 1 || progress[0].ReceivedBytes != int64(len(tc.body)) {
				t.Fatalf("non-stream live progress = %+v, want one complete-response update", progress)
			}
		})
	}
}

type chunkedTestReader struct {
	data      []byte
	chunkSize int
}

func (reader *chunkedTestReader) Read(p []byte) (int, error) {
	if len(reader.data) == 0 {
		return 0, io.EOF
	}
	size := min(len(reader.data), reader.chunkSize, len(p))
	copy(p, reader.data[:size])
	reader.data = reader.data[size:]
	return size, nil
}

func TestResponsesCaptureSlowErrorBody(t *testing.T) {
	h := captureProxy(roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(readerFunc(func([]byte) (int, error) {
				<-req.Context().Done()
				return 0, req.Context().Err()
			})),
		}, nil
	}))
	var record responses.RequestRecord
	h.SetRecorder(func(update responses.RequestRecord) error {
		record = update
		return nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, responsesRequest(ctx, `{"model":"gpt-5"}`))
	if ctx.Err() != nil || !w.Flushed || w.Code != http.StatusServiceUnavailable || record.Status != "error" || !record.FirstByteAt.IsZero() {
		t.Fatalf("HTTP %d, flushed %t, request context %v, record %+v", w.Code, w.Flushed, ctx.Err(), record)
	}
}

func TestResponsesCaptureLargeTerminalAfterFirstByteWriteFailure(t *testing.T) {
	payload := strings.Repeat("a", openai.MaxResponseBytes)
	stream := `data: {"type":"response.completed","response":{"usage":{"output_tokens":12},"output":[{"type":"message","content":[{"type":"output_text","text":"` +
		payload + `"}]}]}}` + "\n\n"
	h := captureProxy(roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}},
			Body: io.NopCloser(strings.NewReader(stream)),
		}, nil
	}))
	var record responses.RequestRecord
	var liveProgress bool
	h.SetRecorder(func(update responses.RequestRecord) error {
		record = update
		return nil
	})
	h.SetLiveObserver(func(update responses.RequestRecord) {
		liveProgress = liveProgress || update.Status == "running" && !update.FirstByteAt.IsZero()
	})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, responsesRequest(t.Context(), `{"model":"gpt-5","stream":true}`))
	if w.Code != http.StatusOK || w.Body.String() != stream || !liveProgress ||
		record.Status != "success" || record.FirstByteAt.IsZero() || record.FinishedAt.IsZero() {
		t.Fatalf("HTTP %d, forwarded %d of %d bytes, live progress %t, record %+v", w.Code, w.Body.Len(), len(stream), liveProgress, record)
	}
	assertUsageValue(t, "output", record.OutputTokens, "12")
}

func captureProxy(transport http.RoundTripper) *responses.Proxy {
	return responses.NewProxy(func(string) error { return nil }, func(_, _ string) (responses.Upstream, error) {
		return responses.Upstream{BaseURL: "https://fixture.example/v1", APIKey: "routed-key"}, nil
	}, transport)
}

func responsesRequest(ctx context.Context, body string) *http.Request {
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer client-key")
	return req
}

func assertUsageValue[T int64 | string](t *testing.T, name string, got *T, want string) {
	t.Helper()
	if got == nil {
		if want != "" {
			t.Errorf("%s missing, want %q", name, want)
		}
		return
	}
	if actual := fmt.Sprint(*got); actual != want || want == "" {
		t.Errorf("%s = %q, want %q", name, actual, want)
	}
}

func waitCapture(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for the proxy")
	}
}

type readerFunc func([]byte) (int, error)

func (fn readerFunc) Read(p []byte) (int, error) { return fn(p) }
