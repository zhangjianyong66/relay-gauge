package relaygauge

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"relaygauge/internal/logging"
	"relaygauge/internal/responses"
)

func TestCodexOverviewMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	db := newTestDatabase(t)
	key := bytes.Repeat([]byte{73}, 32)
	target := enrollTestDatabase(t, db, key)
	open := func(node string) *store {
		t.Helper()
		s, err := startTestStoreOnNode(t, db, target, key, node)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.close)
		s.node = node
		return s
	}
	a, b := open("node-a"), open("node-b")
	now := time.Date(2026, 12, 10, 9, 15, 30, 123456000, time.UTC)
	minute := now.Truncate(time.Minute)
	first := minute.Add(-59 * time.Minute)
	cutoff := now.Add(-time.Minute)
	codexOverviewFixture(t, b, "before-trend", first.Add(-time.Second), first.Add(-time.Microsecond), "success", codexOverviewTokens(900))
	codexOverviewFixture(t, a, "trend-start", first.Add(-time.Second), first, "success", codexOverviewTokens(7))
	codexOverviewFixture(t, a, "cross-minute", minute.Add(-2*time.Minute), minute.Add(-25*time.Second), "success", codexOverviewTokens(20))
	codexOverviewFixture(t, b, "before-rolling", cutoff.Add(-time.Second), cutoff.Add(-time.Microsecond), "success", codexOverviewTokens(130))
	codexOverviewFixture(t, b, "rolling-start", cutoff.Add(-time.Second), cutoff, "success", codexOverviewTokens(11))
	codexOverviewFixture(t, a, "at-minute", minute.Add(-time.Second), minute, "success", codexOverviewTokens(3))
	codexOverviewFixture(t, a, "missing-usage", minute, minute.Add(12*time.Second), "success", nil)
	codexOverviewFixture(t, b, "zero-usage", minute, minute.Add(14*time.Second), "success", codexOverviewTokens(0))
	codexOverviewFixture(t, b, "rolling-end", minute, now, "success", codexOverviewTokens(5))
	codexOverviewFixture(t, b, "future-finish", minute, now.Add(time.Microsecond), "success", codexOverviewTokens(900))
	codexOverviewFixture(t, a, "failed", minute, minute.Add(24*time.Second), "error", codexOverviewTokens(900))
	codexOverviewFixture(t, b, "cancelled", minute, minute.Add(25*time.Second), "disconnected", codexOverviewTokens(900))
	codexOverviewFixture(t, a, "active-a", minute.Add(26*time.Second), time.Time{}, "running", nil)
	codexOverviewFixture(t, b, "active-b", minute.Add(27*time.Second), time.Time{}, "running", nil)
	if _, err := db.Exec(`INSERT INTO codex_relay_requests
		(id, model, group_name, started_at, finished_at, status)
		VALUES ('legacy-running', 'gpt-5', '', ?, NULL, 'running'),
			('legacy-success', 'gpt-5', '', ?, ?, 'success')`,
		minute, minute.Add(-time.Minute), minute.Add(-23*time.Second)); err != nil {
		t.Fatal(err)
	}

	assertOverview := func(s *store, node string, total, active, rpm int64, tpm json.Number) codexOverview {
		t.Helper()
		data, err := s.codexOverview(t.Context(), node, now)
		if err != nil {
			t.Fatal(err)
		}
		if data.Total != total || data.Active != active || data.RPM != rpm || data.TPM != tpm {
			t.Fatalf("概览 %q = total:%d active:%d rpm:%d tpm:%s，预期 %d %d %d %s",
				node, data.Total, data.Active, data.RPM, data.TPM, total, active, rpm, tpm)
		}
		return data
	}
	all := assertOverview(a, "", 13, 0, 7, "39")
	currentA := assertOverview(a, a.nodeID, 5, 0, 3, "23")
	assertOverview(b, b.nodeID, 7, 0, 3, "16")
	if len(all.Requests) != 13 || len(currentA.Requests) != 5 {
		t.Fatalf("最近请求条数为 %d / %d，预期 13 / 5", len(all.Requests), len(currentA.Requests))
	}
	for _, item := range currentA.Requests {
		if item.Node == nil || *item.Node != a.node {
			t.Fatalf("当前节点列表含其他节点请求 %s", item.ID)
		}
	}
	if all.Requests[0].ID != "zero-usage" {
		t.Fatalf("最近请求首条 = %s，预期 zero-usage", all.Requests[0].ID)
	}
	recentFailures, err := a.codexOverviewWithRecent(t.Context(), "", now, 10, true)
	if err != nil || len(recentFailures.Requests) != 1 || recentFailures.Requests[0].ID != "failed" || recentFailures.Requests[0].Status != "error" {
		t.Fatalf("首页失败请求 = %+v，错误 %v", recentFailures.Requests, err)
	}
	recentCurrent, err := a.codexOverviewWithRecent(t.Context(), a.nodeID, now, 10, false)
	if err != nil || len(recentCurrent.Requests) != 5 {
		t.Fatalf("当前节点首页请求条数 = %d，错误 %v", len(recentCurrent.Requests), err)
	}
	if len(all.Trend) != 60 {
		t.Fatalf("趋势桶数量 = %d，预期 60", len(all.Trend))
	}
	for i, combined := range all.Trend {
		want := codexOverviewMinute{Minute: first.Add(time.Duration(i) * time.Minute), TPM: "0"}
		wantA := want
		switch i {
		case 0:
			want.RPM, want.TPM = 1, "7"
			wantA = want
		case 58:
			want.RPM, want.TPM = 4, "161"
			wantA.RPM, wantA.TPM = 1, "20"
		case 59:
			want.RPM, want.TPM = 4, "8"
			wantA.RPM, wantA.TPM = 2, "3"
		}
		if combined != want || currentA.Trend[i] != wantA {
			t.Fatalf("分钟桶 %d = %+v / %+v，预期 %+v / %+v", i, combined, currentA.Trend[i], want, wantA)
		}
	}
	b.close()
	waitForRequestUnlock(t, db, "active-b")
	assertOverview(a, "", 13, 0, 7, "39")
}

func TestCodexOverviewMinuteRequestsMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	s, _, db := testNodePair(t)
	minute := time.Date(2026, 12, 10, 9, 15, 0, 0, time.UTC)
	codexOverviewFixture(t, s, "first", minute.Add(-time.Minute), minute, "success", codexOverviewTokens(20))
	codexOverviewFixture(t, s, "last", minute, minute.Add(time.Minute-time.Microsecond), "success", nil)
	codexOverviewFixture(t, s, "zero-usage", minute, minute.Add(50*time.Second), "success", codexOverviewTokens(0))
	codexOverviewFixture(t, s, "next", minute, minute.Add(time.Minute), "success", codexOverviewTokens(900))
	codexOverviewFixture(t, s, "previous", minute.Add(-time.Second), minute.Add(-time.Microsecond), "success", codexOverviewTokens(900))
	codexOverviewFixture(t, s, "failed", minute, minute.Add(53*time.Second), "error", codexOverviewTokens(900))
	codexOverviewFixture(t, s, "cancelled", minute, minute.Add(54*time.Second), "disconnected", codexOverviewTokens(900))
	for i := range 103 {
		codexOverviewFixture(t, s, fmt.Sprintf("extra-%03d", i), minute, minute.Add(time.Second), "success", nil)
	}
	if _, err := db.Exec(`INSERT INTO codex_relay_requests
		(id, model, group_name, started_at, finished_at, status)
		VALUES ('different-node', 'gpt-5', '', ?, ?, 'success')`, minute, minute.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO codex_relay_request_details
		(request_id, protocol, node, total_tokens)
		VALUES ('different-node', 'chat_completions', ?, 10)`, s.node+"-other"); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, node string
		byTokens   bool
		count      int
		head, tail []string
	}{
		{"rpm", "", false, 107, []string{"last", "zero-usage", "extra-102"}, []string{"extra-000", "different-node", "first"}},
		{"tpm", "", true, 107, []string{"first", "different-node", "zero-usage", "last"}, []string{"extra-001", "extra-000"}},
		{"rpm-current", s.nodeID, false, 106, []string{"last", "zero-usage", "extra-102"}, []string{"extra-001", "extra-000", "first"}},
		{"tpm-current", s.nodeID, true, 106, []string{"first", "zero-usage", "last"}, []string{"extra-001", "extra-000"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items, err := s.codexMinuteRequests(t.Context(), tc.node, minute, time.Time{}, tc.byTokens)
			if err != nil || len(items) != tc.count {
				t.Fatalf("分钟明细条数 = %d，预期 %d，错误 %v", len(items), tc.count, err)
			}
			ids := make([]string, 0, len(items))
			for _, item := range items {
				ids = append(ids, item.ID)
			}
			if !slices.Equal(ids[:len(tc.head)], tc.head) || !slices.Equal(ids[len(ids)-len(tc.tail):], tc.tail) {
				t.Fatalf("分钟明细排序 = %v", ids)
			}
			for _, item := range items {
				switch item.ID {
				case "first":
					if item.StationName == nil || *item.StationName != "测试站点" || item.DurationMS == nil || *item.DurationMS != 60000 {
						t.Fatalf("单笔详情不完整：%+v", item)
					}
				case "last":
					if item.TotalTokens != nil {
						t.Fatal("未上报用量的记录丢失缺报状态")
					}
				case "zero-usage":
					if item.TotalTokens == nil || *item.TotalTokens != 0 {
						t.Fatal("明确的 0 用量丢失")
					}
				}
			}
		})
	}

	h := newHandler(s, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	response := callWeb(h, httptest.NewRequest(http.MethodGet, "/api/codex/overview", nil), cookie)
	var overview codexOverview
	if err := json.Unmarshal(response.Body.Bytes(), &overview); response.Code != http.StatusOK || err != nil ||
		overview.AsOf.IsZero() || overview.AsOf.Nanosecond()%1000 != 0 ||
		overview.Total != 110 || len(overview.Requests) != 10 || len(overview.Trend) != 60 {
		t.Fatalf("概览响应状态 %d，截止时间 %s，总量 %d，最近请求 %d，趋势桶 %d，错误 %v",
			response.Code, overview.AsOf, overview.Total, len(overview.Requests), len(overview.Trend), err)
	}
	response = callWeb(h, httptest.NewRequest(http.MethodGet, "/api/codex/overview?status=error", nil), cookie)
	if err := json.Unmarshal(response.Body.Bytes(), &overview); response.Code != http.StatusOK || err != nil || len(overview.Requests) > 10 {
		t.Fatalf("失败请求概览状态 %d，请求 %d，错误 %v", response.Code, len(overview.Requests), err)
	}
	for _, item := range overview.Requests {
		if item.Status != "error" {
			t.Fatalf("失败筛选返回状态为 %q 的请求 %s", item.Status, item.ID)
		}
	}
	response = callWeb(h, httptest.NewRequest(http.MethodGet,
		"/api/codex/overview/minute?scope=current&minute=2026-12-10T17:15:00%2B08:00&metric=tpm", nil), cookie)
	var drilldown struct {
		Requests []codexRelayRequestView `json:"requests"`
		Total    int64                   `json:"total"`
		Page     int                     `json:"page"`
		PageSize int                     `json:"page_size"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &drilldown); response.Code != http.StatusOK || err != nil ||
		len(drilldown.Requests) != 10 || drilldown.Total != 106 || drilldown.Page != 1 || drilldown.PageSize != 10 || drilldown.Requests[0].ID != "first" {
		t.Fatalf("分钟明细响应状态 %d，条数 %d / 总数 %d / 页码 %d / 每页 %d，错误 %v",
			response.Code, len(drilldown.Requests), drilldown.Total, drilldown.Page, drilldown.PageSize, err)
	}

	t.Run("snapshot", func(t *testing.T) {
		minute := minute.Add(time.Hour)
		cutoff := minute.Add(30*time.Second + 123456*time.Microsecond)
		codexOverviewFixture(t, s, "on-cutoff", minute, cutoff, "success", codexOverviewTokens(2))
		codexOverviewFixture(t, s, "after-cutoff", minute, time.Time{}, "running", nil)
		old, err := s.codexOverview(t.Context(), s.nodeID, cutoff.Add(900*time.Nanosecond))
		if err != nil {
			t.Fatal(err)
		}
		if point := old.Trend[len(old.Trend)-1]; old.AsOf != cutoff || point.Minute != minute || point.RPM != 1 || point.TPM != "2" {
			t.Fatalf("上一张趋势图截止时间 %s，当前分钟 %+v", old.AsOf, point)
		}

		newCutoff := cutoff.Add(time.Microsecond)
		codexOverviewFixture(t, s, "after-cutoff", minute, newCutoff, "success", codexOverviewTokens(3))
		fresh, err := s.codexOverview(t.Context(), s.nodeID, newCutoff)
		if err != nil {
			t.Fatal(err)
		}
		if point := fresh.Trend[len(fresh.Trend)-1]; fresh.AsOf != newCutoff || point.Minute != minute || point.RPM != 2 || point.TPM != "5" {
			t.Fatalf("新趋势图截止时间 %s，当前分钟 %+v", fresh.AsOf, point)
		}
		codexOverviewFixture(t, s, "next-minute", minute, minute.Add(time.Minute), "success", codexOverviewTokens(10))

		for _, tc := range []struct {
			asOf time.Time
			ids  []string
		}{
			{minute.Add(-time.Microsecond), nil},
			{old.AsOf, []string{"on-cutoff"}},
			{old.AsOf.Add(900 * time.Nanosecond).In(time.FixedZone("UTC+8", 8*60*60)), []string{"on-cutoff"}},
			{fresh.AsOf, []string{"after-cutoff", "on-cutoff"}},
			{minute.Add(time.Minute), []string{"after-cutoff", "on-cutoff"}},
		} {
			params := url.Values{
				"scope": {"current"}, "metric": {"tpm"}, "minute": {minute.Format(time.RFC3339)},
				"as_of": {tc.asOf.Format(time.RFC3339Nano)},
			}
			request := httptest.NewRequest(http.MethodGet, "/api/codex/overview/minute?"+params.Encode(), nil)
			response := callWeb(h, request, cookie)
			var detail struct {
				Requests []codexRelayRequestView `json:"requests"`
			}
			err := json.Unmarshal(response.Body.Bytes(), &detail)
			ids := make([]string, 0, len(detail.Requests))
			for _, item := range detail.Requests {
				ids = append(ids, item.ID)
			}
			if response.Code != http.StatusOK || err != nil || !slices.Equal(ids, tc.ids) {
				t.Errorf("截止 %s 的分钟明细状态 %d，请求 %v，预期 %v，错误 %v", tc.asOf, response.Code, ids, tc.ids, err)
			}
		}
	})
}

func TestCodexActiveRequestsMemoryHub(t *testing.T) {
	started := time.Date(2026, 12, 15, 3, 0, 0, 0, time.UTC)
	hub := newCodexActiveRequestHub("node-a")
	first := responses.RequestRecord{ID: "active-a", Protocol: "responses", Model: "gpt-5.2",
		StationID: 41, StationName: "请求时的站点", GroupID: 52, GroupName: "请求时的分组",
		StartedAt: started, Status: "running"}
	hub.update(first)
	snapshot := hub.snapshot(started.Add(time.Second))
	if len(snapshot.Requests) != 1 || snapshot.Requests[0].ID != first.ID || snapshot.Requests[0].Node == nil || *snapshot.Requests[0].Node != "node-a" {
		t.Fatalf("node-a active snapshot = %+v", snapshot)
	}
	if snapshot.Requests[0].ReceivedBytes != 0 || snapshot.Requests[0].StationName == nil || *snapshot.Requests[0].StationName != first.StationName {
		t.Fatalf("initial active request view = %+v", snapshot.Requests[0])
	}
	otherNode := newCodexActiveRequestHub("node-b")
	otherNode.update(responses.RequestRecord{ID: "active-b", StartedAt: started, Status: "running"})
	if got := hub.snapshot(started); len(got.Requests) != 1 || got.Requests[0].ID != first.ID {
		t.Fatalf("another node's request appeared in node-a memory: %+v", got)
	}
	if got := otherNode.snapshot(started); len(got.Requests) != 1 || got.Requests[0].ID != "active-b" {
		t.Fatalf("node-b in-memory state = %+v", got)
	}

	connectedSnapshot, subscription := hub.subscribe()
	defer subscription.Cancel()
	if len(connectedSnapshot.Requests) != 1 {
		t.Fatalf("SSE initial snapshot = %+v", connectedSnapshot)
	}
	first.FirstByteAt = started.Add(250 * time.Millisecond)
	first.ReceivedBytes = 12
	first.LastOutputAt = started.Add(500 * time.Millisecond)
	hub.update(first)
	select {
	case event := <-subscription.Events:
		if event.Name != "upsert" || event.Request == nil || event.Request.ReceivedBytes != 12 || event.Request.FirstByteMS == nil || *event.Request.FirstByteMS != 250 {
			t.Fatalf("progress event = %+v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("in-memory progress was not broadcast")
	}
	finished := first
	finished.Status = "success"
	finished.FinishedAt = started.Add(time.Second)
	hub.update(finished)
	select {
	case event := <-subscription.Events:
		if event.Name != "remove" || event.ID != first.ID {
			t.Fatalf("terminal event = %+v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("terminal request was not removed from subscribers")
	}
	if got := hub.snapshot(started.Add(2 * time.Second)); len(got.Requests) != 0 {
		t.Fatalf("finished request remained in memory: %+v", got)
	}

	orderedHub := newCodexActiveRequestHub("node-order")
	for _, request := range []responses.RequestRecord{
		{ID: "newest", StartedAt: started.Add(2 * time.Second), Status: "running"},
		{ID: "tie-b", StartedAt: started.Add(time.Second), Status: "running"},
		{ID: "oldest", StartedAt: started, Status: "running"},
		{ID: "tie-a", StartedAt: started.Add(time.Second), Status: "running"},
	} {
		orderedHub.update(request)
	}
	ordered := orderedHub.snapshot(started.Add(3 * time.Second))
	orderedIDs := make([]string, 0, len(ordered.Requests))
	for _, request := range ordered.Requests {
		orderedIDs = append(orderedIDs, request.ID)
	}
	if want := []string{"oldest", "tie-a", "tie-b", "newest"}; !slices.Equal(orderedIDs, want) {
		t.Fatalf("active request order = %v, want %v", orderedIDs, want)
	}

}

func TestCodexActiveRequestsSSE(t *testing.T) {
	h := newHandler(nil, false)
	started := time.Now().UTC().Truncate(time.Microsecond)
	h.activeRequests.update(responses.RequestRecord{ID: "active", Protocol: "responses", Model: "gpt-5.2",
		StartedAt: started, Status: "running"})
	server := httptest.NewServer(logging.HTTP(h, nil))
	defer server.Close()
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	request, err := http.NewRequest(http.MethodGet, server.URL+"/api/codex/active-requests/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.AddCookie(cookie)
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "text/event-stream; charset=utf-8" ||
		response.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("SSE response status %d, headers %v", response.StatusCode, response.Header)
	}
	reader := bufio.NewReader(response.Body)
	frame := readActiveRequestSSEFrame(t, reader)
	if !strings.Contains(frame, "event: snapshot\n") || !strings.Contains(frame, `"id":"active"`) {
		t.Fatalf("initial SSE frame = %q", frame)
	}
	h.activeRequests.update(responses.RequestRecord{ID: "active", Protocol: "responses", Model: "gpt-5.2",
		StartedAt: started, FirstByteAt: started.Add(200 * time.Millisecond), ReceivedBytes: 5,
		LastOutputAt: started.Add(300 * time.Millisecond), Status: "running"})
	frame = readActiveRequestSSEFrame(t, reader)
	if !strings.Contains(frame, "event: upsert\n") || !strings.Contains(frame, `"received_bytes":5`) {
		t.Fatalf("progress SSE frame = %q", frame)
	}
	h.activeRequests.update(responses.RequestRecord{ID: "active", StartedAt: started, Status: "success", FinishedAt: started.Add(time.Second)})
	frame = readActiveRequestSSEFrame(t, reader)
	if !strings.Contains(frame, "event: remove\n") || !strings.Contains(frame, `"id":"active"`) {
		t.Fatalf("terminal SSE frame = %q", frame)
	}
}

func readActiveRequestSSEFrame(t *testing.T, reader *bufio.Reader) string {
	t.Helper()
	var frame strings.Builder
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read SSE frame: %v", err)
		}
		if line == "\n" || line == "\r\n" {
			return frame.String()
		}
		frame.WriteString(line)
	}
}

func TestCodexOverviewHTTPValidation(t *testing.T) {
	h := newHandler(nil, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	for _, path := range []string{
		"/api/codex/overview/live?minutes=1",
		"/api/codex/overview/live?minutes=5&minutes=15",
		"/api/codex/overview?scope=bad",
		"/api/codex/overview?scope=all&scope=current",
		"/api/codex/overview?status=success",
		"/api/codex/overview?status=error&status=error",
		"/api/codex/active-requests?scope=bad",
		"/api/codex/active-requests/events?scope=bad",
		"/api/codex/active-requests/events?scope=current&scope=all",
		"/api/codex/active-requests?scope=all&scope=current",
		"/api/codex/overview/minute?metric=rpm",
		"/api/codex/overview/minute?minute=2026-12-10T09:15:01Z&metric=rpm",
		"/api/codex/overview/minute?minute=2026-12-10T09:15:00Z&metric=bad",
		"/api/codex/overview/minute?minute=2026-12-10T09:15:00Z&metric=rpm&as_of=",
		"/api/codex/overview/minute?minute=2026-12-10T09:15:00Z&metric=rpm&as_of=2026-12-10",
		"/api/codex/overview/minute?minute=2026-12-10T09:15:00Z&metric=rpm&as_of=2026-12-10T09:15:00Z&as_of=2026-12-10T09:15:01Z",
	} {
		if response := callWeb(h, httptest.NewRequest(http.MethodGet, path, nil), cookie); response.Code != http.StatusBadRequest {
			t.Errorf("%s 返回 %d，预期 400", path, response.Code)
		}
	}
	response := callWeb(h, httptest.NewRequest(http.MethodGet, "/api/codex/overview", nil), nil)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("未登录请求返回 %d，预期 401", response.Code)
	}
	response = callWeb(h, httptest.NewRequest(http.MethodGet, "/api/codex/active-requests", nil), nil)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("未登录的在途请求 API 返回 %d，预期 401", response.Code)
	}
	response = callWeb(h, httptest.NewRequest(http.MethodGet, "/api/codex/active-requests/events", nil), nil)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("未登录的在途请求事件流返回 %d，预期 401", response.Code)
	}
}

func codexOverviewFixture(t *testing.T, s *store, id string, started, finished time.Time, status string, tokens *int64) {
	t.Helper()
	record := responses.RequestRecord{
		ID: id, Protocol: "responses", Model: "gpt-5", StartedAt: started, FinishedAt: finished,
		Status: status, TotalTokens: tokens, StationID: 41, StationName: "测试站点",
	}
	if err := s.recordCodexRequest(record); err != nil {
		t.Fatal(err)
	}
}

func codexOverviewTokens(value int64) *int64 {
	return &value
}

func TestRealtimeRejectsAllNodes(t *testing.T) {
	h := newHandler(nil, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	for _, path := range []string{"active-requests", "overview", "overview/live", "overview/trend", "overview/minute", "overview/latency", "overview/cache", "overview/cache/requests", "active-requests/events"} {
		req := httptest.NewRequest(http.MethodGet, "/api/codex/"+path+"?scope=all", nil)
		res := callWeb(h, req, cookie)
		if res.Code != 400 || !strings.Contains(res.Body.String(), "不支持") {
			t.Errorf("%s: expected unsupported scope, got %d", path, res.Code)
		}
	}
}

func TestCodexLiveSummaryMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	a, b, _ := testNodePair(t)
	now := time.Now().UTC().Add(-time.Second)
	add := func(id, status string, ago, duration time.Duration, output, cached *int64, state string) {
		t.Helper()
		end := now.Add(-ago)
		valid := "valid"
		if err := a.recordCodexRequest(responses.RequestRecord{
			ID: id, Protocol: "responses", Model: "gpt-5", StartedAt: end.Add(-duration), FinishedAt: end,
			Status: status, InputTokens: codexOverviewTokens(100), OutputTokens: output, CachedTokens: cached,
			InputUsageStatus: &valid, CachedUsageStatus: &state, TotalTokens: output,
		}); err != nil {
			t.Fatal(err)
		}
	}
	add("hit", "success", 0, 2*time.Second, codexOverviewTokens(20), codexOverviewTokens(120), "valid")
	add("missing", "success", 0, 0, nil, nil, "missing")
	add("bad", "success", 2*time.Minute, time.Second, nil, nil, "invalid")
	add("older", "success", 10*time.Minute, time.Second, nil, codexOverviewTokens(30), "valid")
	add("failed", "error", 0, time.Second, codexOverviewTokens(1), nil, "missing")
	codexOverviewFixture(t, b, "other", now.Add(-time.Second), now, "success", codexOverviewTokens(99))
	codexOverviewFixture(t, a, "running", now, time.Time{}, "running", nil)
	h := newHandler(a, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	read := func(path string, fresh bool) []byte {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/codex/overview/"+path, nil)
		if fresh {
			req.Header.Set("Cache-Control", "no-cache")
		}
		w := callWeb(h, req, cookie)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: HTTP %d", path, w.Code)
		}
		return w.Body.Bytes()
	}
	const live = "live?scope=current&minutes=5"
	body := read(live, false)
	var summary struct {
		AsOf      time.Time `json:"as_of"`
		RPM, TPM  int
		CacheRate *float64           `json:"cache_rate"`
		Output    codexLatencyResult `json:"output_tps"`
		Duration  codexLatencyResult
	}
	if json.Unmarshal(body, &summary) != nil || summary.AsOf.Before(now) || summary.RPM != 2 || summary.TPM != 20 ||
		summary.CacheRate == nil || *summary.CacheRate != 0.5 || summary.Output.Samples != 2 || summary.Output.AverageTPS == nil || *summary.Output.AverageTPS != 7 ||
		summary.Duration.Samples != 3 || summary.Duration.Average == nil || *summary.Duration.Average != 1000 {
		t.Fatalf("unexpected current-node aggregates: %+v", summary)
	}
	for _, key := range []string{"active", "total", "requests", "trend", "combinations", "models"} {
		if bytes.Contains(body, []byte(`"`+key+`":`)) {
			t.Errorf("unexpected %s in live summary", key)
		}
	}
	var latency codexLatencyResult
	if json.Unmarshal(read("latency?kind=output_tps&scope=current&minutes=5", false), &latency) != nil || latency.AsOf.Before(now) || latency.Samples != 2 || latency.AverageTPS == nil || *latency.AverageTPS != 7 || len(latency.Requests) != 2 || latency.Requests[0].ID != "hit" {
		t.Fatal("output speed detail and summary differ")
	}
	var trend codexOverview
	if json.Unmarshal(read("trend?scope=current", false), &trend) != nil || len(trend.Trend) != 60 {
		t.Fatal("missing hourly trend")
	}
	var rpm int64
	for _, point := range trend.Trend {
		rpm += point.RPM
	}
	if rpm != 4 {
		t.Fatalf("trend included another node or non-success: %d", rpm)
	}
	codexOverviewFixture(t, a, "late", now.Add(-time.Second), now, "success", nil)
	if !bytes.Equal(body, read(live, false)) || json.Unmarshal(read(live, true), &summary) != nil || summary.RPM != 3 {
		t.Fatal("manual refresh did not bypass the live cache")
	}
}

func TestCodexPeriodSnapshotMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	a, b, db := testNodePair(t)
	start := time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC)
	codexOverviewFixture(t, a, "previous", start.Add(-time.Microsecond), start, "success", codexOverviewTokens(9))
	codexOverviewFixture(t, a, "free", start, start, "success", codexOverviewTokens(0))
	codexOverviewFixture(t, a, "bad", start, start, "error", nil)
	codexOverviewFixture(t, a, "stopped", start, start, "disconnected", nil)
	codexOverviewFixture(t, a, "active", start, time.Time{}, "running", nil)
	codexOverviewFixture(t, b, "tiny", start.Add(15*time.Minute), start.Add(16*time.Minute), "success", codexOverviewTokens(18))
	codexOverviewFixture(t, b, "large", start, start, "success", codexOverviewTokens(9223372036854775807))
	for _, query := range []string{
		`INSERT INTO codex_relay_interruptions(request_id) VALUES ('stopped')`,
		`UPDATE codex_relay_requests SET finished_at=NULL WHERE id='stopped'`,
		`UPDATE codex_relay_request_details SET input_tokens=3,cached_tokens=4 WHERE request_id='bad'`,
		`INSERT INTO codex_relay_request_costs(request_id,currency,estimate_amount) VALUES ('free','CNY','0'),('tiny','USD','0.000000000000000000000000000001'),('large','USD','123456789012345678901234567890123456'),('bad','CNY','invalid') ON DUPLICATE KEY UPDATE currency=VALUES(currency),estimate_amount=VALUES(estimate_amount)`,
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	now := start.Add(30 * time.Minute)
	period, err := a.codexPeriod(t.Context(), "", "today", "auto", "", "", now)
	if err != nil {
		t.Fatal(err)
	}
	if period.From == nil || !period.From.Equal(start) || period.Requests != (codexRequestSummary{Total: 5, Success: 3, Error: 1, Interrupted: 1}) || len(period.Trend) != 2 || period.Trend[0].Requests != 4 || period.Trend[1].Requests != 1 {
		t.Fatalf("wrong period snapshot: %+v", period.Requests)
	}
	if period.Total.KnownSum == nil || *period.Total.KnownSum != "9223372036854775825" || period.Total.Missing != 2 || period.Output.KnownSum != nil || period.Output.Missing != 5 {
		t.Fatal("missing or overflowing tokens")
	}
	if period.Estimated != 3 || period.Unestimated != 2 || !slices.Equal(period.Estimates, []codexPeriodEstimate{{"CNY", "0", 1}, {"USD", "123456789012345678901234567890123456.000000000000000000000000000001", 2}}) {
		t.Fatalf("wrong estimates: %+v", period.Estimates)
	}
	if len(period.Reasons) != 4 || period.Reasons[0].Requests != 5 || period.Reasons[3].Requests != 1 {
		t.Fatalf("wrong coverage: %+v", period.Reasons)
	}
	month, err := a.codexPeriod(t.Context(), "", "custom", "1mo", "2026-12-01T00:00:00+08:00", "2027-02-01T00:00:00+08:00", now)
	if err != nil || len(month.Trend) != 2 || month.Trend[0].Requests != 6 || month.Trend[1].Requests != 0 {
		t.Fatalf("month boundaries: %+v, %v", month.Trend, err)
	}
	items, err := a.codexPeriodRequestsPage(t.Context(), a.nodeID, "bucket", period.From.Format(time.RFC3339Nano), period.To.Format(time.RFC3339Nano), "official_price_missing", "", 1, 10, 0, now)
	if err != nil || items.Total != 3 || len(items.Requests) != 3 {
		t.Fatalf("current-node coverage drilldown: %d, %v", items.Total, err)
	}
}

type periodDrillStats struct {
	From, To string
	Reasons  []struct {
		Code, Snapshot string
		Requests       int
	} `json:"estimate_reasons"`
	Trend []struct {
		From, To, Snapshot string
		Requests           int
	}
}

func TestCodexPeriodDrillSnapshotMySQL(t *testing.T) {
	s, db := openRelayTestStore(t)
	at := time.Date(2026, 12, 14, 16, 0, 0, 123456000, time.UTC)
	if _, err := db.Exec(`INSERT INTO codex_relay_requests(id,model,group_name,started_at,status) VALUES
		('a','m','g',?,'success'),('z','m','g',?,'success'),('b','m','g',?,'running')`, at, at, at); err != nil {
		t.Fatal(err)
	}
	get := historyReader(t, s)
	const overview = "/api/codex/overview/period?period=all"
	const drill = "/api/codex/overview/period/requests?"
	var stats periodDrillStats
	get(overview, false, 200, &stats)
	if len(stats.Trend) != 1 || stats.Trend[0].Snapshot == "" {
		t.Fatal("missing trend snapshot")
	}
	bucket := stats.Trend[0]
	q := url.Values{"period": {"bucket"}, "from": {bucket.From}, "to": {bucket.To}, "snapshot": {bucket.Snapshot}, "page_size": {"1"}}
	get(drill+q.Encode()+"&snapshot=extra", false, 400, nil)
	q.Set("snapshot", "invalid")
	get(drill+q.Encode(), false, 400, nil)
	q.Set("snapshot", bucket.Snapshot)
	q.Set("to", at.Add(time.Second).Format(time.RFC3339Nano))
	get(drill+q.Encode(), false, 409, nil)
	q.Set("to", bucket.To)
	var page struct {
		Snapshot string
		Total    int
		Requests []codexRelayRequestView
	}
	get(drill+q.Encode(), false, 200, &page)
	if page.Total != 2 || len(page.Requests) != 1 || page.Requests[0].ID != "z" || page.Snapshot != bucket.Snapshot {
		t.Fatal("first page does not match the selected bucket")
	}
	q.Set("page", "2")
	get(drill+q.Encode(), false, 200, &page)
	if len(page.Requests) != 1 || page.Requests[0].ID != "a" {
		t.Fatal("wrong second page for tied start times")
	}
	// Same total, timestamps, status, tokens and max ID; only page two changed.
	if _, err := db.Exec(`UPDATE codex_relay_requests SET status=IF(id='a','running','success') WHERE id IN ('a','b')`); err != nil {
		t.Fatal(err)
	}
	var conflict struct{ Code string }
	get(drill+q.Encode(), false, 409, &conflict)
	if conflict.Code != "history_changed" {
		t.Fatal("missing history conflict code")
	}
}

func TestCodexPeriodReasonSnapshotMySQL(t *testing.T) {
	a, b, db := testNodePair(t)
	at := time.Date(2026, 12, 14, 16, 0, 0, 123456000, time.UTC)
	codexOverviewFixture(t, a, "free", at, at, "success", nil)
	codexOverviewFixture(t, a, "priced", at, at, "success", nil)
	codexOverviewFixture(t, a, "later", at.Add(time.Minute), at.Add(time.Minute), "success", nil)
	if _, err := db.Exec(`INSERT INTO codex_relay_request_costs(request_id,currency,estimate_amount)
		VALUES ('free','CNY','0'),('priced','USD','1') ON DUPLICATE KEY UPDATE currency=VALUES(currency),estimate_amount=VALUES(estimate_amount)`); err != nil {
		t.Fatal(err)
	}
	get := historyReader(t, a)
	const overview = "/api/codex/overview/period?period=all&scope=current"
	const drill = "/api/codex/overview/period/requests?"
	var stats periodDrillStats
	get(overview, false, 200, &stats)
	if len(stats.Reasons) != 4 || stats.Reasons[0].Code != "usage_missing" || stats.Reasons[0].Snapshot == "" || len(stats.Trend) != 2 {
		t.Fatal("missing coverage snapshot")
	}
	q := url.Values{"period": {"bucket"}, "scope": {"current"}, "from": {stats.From}, "to": {stats.To}, "reason": {"usage_missing"}, "snapshot": {stats.Reasons[0].Snapshot}}
	codexOverviewFixture(t, b, "other", at, at, "success", nil)
	var page codexRequestListResult
	get(drill+q.Encode(), false, 200, &page)
	if page.Total != 3 || len(page.Requests) != 3 {
		t.Fatal("coverage must span both currencies and buckets on the selected node")
	}
	q.Set("reason", "group_quote_missing")
	get(drill+q.Encode(), false, 409, nil)
	q.Set("reason", "usage_missing")
	bucket := stats.Trend[0]
	first := drill + url.Values{"period": {"bucket"}, "scope": {"current"}, "from": {bucket.From}, "to": {bucket.To}, "snapshot": {bucket.Snapshot}}.Encode()
	get(first, false, 200, nil)
	if _, err := db.Exec(`INSERT INTO codex_cache_estimates(request_id,basis,calculated_at) VALUES('priced','{"version":2,"amount":"0.0123"}',UTC_TIMESTAMP(6))`); err != nil {
		t.Fatal(err)
	}
	get(drill+q.Encode(), false, 409, nil)
	get(first, false, 409, nil)
	q.Del("snapshot") // Legacy callers may still read a standalone page.
	get(drill+q.Encode(), false, 200, nil)
}

func TestCodexPeriodLateRecoveryMySQL(t *testing.T) {
	s, db := openRelayTestStore(t)
	at := time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC)
	codexOverviewFixture(t, s, "first", at, at, "success", nil)
	codexOverviewFixture(t, s, "pending", at.Add(time.Minute), time.Time{}, "running", nil)
	codexOverviewFixture(t, s, "last", at.Add(2*time.Minute), at.Add(2*time.Minute), "error", nil)
	if _, err := db.Exec(`UPDATE codex_relay_request_details SET input_tokens=1, output_tokens=2 WHERE request_id='pending'`); err != nil {
		t.Fatal(err)
	}
	get := historyReader(t, s)
	const overview = "/api/codex/overview/period?period=all"
	var stats periodDrillStats
	get(overview, false, 200, &stats)
	if len(stats.Trend) != 3 || stats.Trend[1].Requests != 0 || len(stats.Reasons) != 4 || stats.Reasons[0].Code != "usage_missing" || stats.Reasons[0].Requests != 2 {
		t.Fatal("expected an empty middle bucket and two missing usages")
	}
	drill := func(from, to, reason, snapshot string) string {
		return "/api/codex/overview/period/requests?" + url.Values{"period": {"bucket"}, "from": {from}, "to": {to}, "reason": {reason}, "snapshot": {snapshot}}.Encode()
	}
	middle := stats.Trend[1]
	empty := drill(middle.From, middle.To, "", middle.Snapshot)
	coverage := drill(stats.From, stats.To, "usage_missing", stats.Reasons[0].Snapshot)
	get(empty, false, 200, nil)
	get(coverage, false, 200, nil)
	get(drill(stats.From, stats.To, "cache_usage_invalid", stats.Reasons[3].Snapshot), false, 200, nil)
	if _, err := db.Exec(`UPDATE codex_relay_requests SET status='disconnected' WHERE id='pending'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO codex_relay_interruptions(request_id) VALUES ('pending')`); err != nil {
		t.Fatal(err)
	}
	get(empty, false, 409, nil)
	// Same missing-usage rows, but their displayed share changed from 2/2 to 2/3.
	get(coverage, false, 409, nil)
	get(overview, true, 200, &stats)
	if stats.Trend[1].Requests != 1 || stats.Reasons[0].Requests != 2 {
		t.Fatal("refresh must include the recovered request at its original start time")
	}
}
