package relaygauge

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"relaygauge/internal/responses"
)

func TestCodexActiveRequestsSharedMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := bytes.Repeat([]byte{73}, 32)
	target := enrollTestDatabase(t, db, key)
	open := func(name string) *benchmarkHandler {
		t.Helper()
		s, err := startTestStore(t, db, target, key)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.close)
		s.node = name
		return newHandler(s, false)
	}
	a, b := open("local"), open("remote")
	start := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Second)
	local := responses.RequestRecord{ID: "local", StartedAt: start, Model: "gpt-5", Protocol: "responses", Status: "running"}
	remote := responses.RequestRecord{ID: "remote", StartedAt: start.Add(-time.Second), Model: "gpt-5", Protocol: "chat_completions", Status: "running", StationID: 3, StationName: "测试站", GroupName: "线路", GroupID: 8, ReasoningCaptured: true, ReasoningEffort: stringPointer("high")}
	if err := a.workspace.recordCodexRequest(local); err != nil {
		t.Fatal(err)
	}
	a.activeRequests.update(local)
	if err := b.workspace.recordCodexRequest(remote); err != nil {
		t.Fatal(err)
	}
	cookie := &http.Cookie{Name: sessionCookie, Value: a.createSession()}
	read := func(scope string) []codexRelayRequestView {
		t.Helper()
		res := callWeb(a, httptest.NewRequest(http.MethodGet, "/api/codex/active-requests"+scope, nil), cookie)
		var result codexActiveRequestList
		if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &result) != nil {
			t.Fatalf("snapshot %s", res.Body)
		}
		return result.Requests
	}
	remote.ReceivedBytes = 512
	b.activeRequests.update(remote)
	for _, scope := range []string{"", "?scope=current"} {
		if list := read(scope); len(list) != 1 || list[0].ID != local.ID {
			t.Fatal("snapshot included remote activity")
		}
	}
	res := callWeb(a, httptest.NewRequest(http.MethodGet, "/api/codex/overview", nil), cookie)
	var overview codexOverview
	if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &overview) != nil || overview.Active != 1 || overview.Total != 0 {
		t.Fatalf("active=%d history=%d", overview.Active, overview.Total)
	}
	// A stopped database must not hide local progress or resurrect another process's requests.
	offline := newHandler(nil, false)
	a = offline
	cookie.Value = a.createSession()
	local.ReceivedBytes = 1234
	a.activeRequests.update(local)
	if list := read(""); len(list) != 1 || list[0].ReceivedBytes != 1234 {
		t.Fatal("lost local progress")
	}
}

func TestServiceNodeHistoryMySQL(t *testing.T) {
	a, b, db := testNodePair(t)
	now := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Second)
	codexOverviewFixture(t, a, "success-a", now.Add(-time.Hour), now, "success", codexOverviewTokens(42))
	codexOverviewFixture(t, b, "success-b", now.Add(-time.Second), now, "success", codexOverviewTokens(70))
	codexOverviewFixture(t, a, "active-a", now, time.Time{}, "running", nil)
	codexOverviewFixture(t, a, "lost", now, time.Time{}, "interrupted", nil)
	codexOverviewFixture(t, a, "error", now, now, "error", nil)
	codexOverviewFixture(t, a, "cancel", now, now, "disconnected", nil)
	if _, err := db.Exec(`INSERT INTO codex_relay_requests(id,model,group_name,started_at,finished_at,status) VALUES ('old','gpt-5','',?,?,'success')`, now, now); err != nil {
		t.Fatal(err)
	}
	a.node = "renamed"
	h := newHandler(a, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	get := func(path string, out any) {
		t.Helper()
		r := callWeb(h, httptest.NewRequest(http.MethodGet, "/api/codex/"+path, nil), cookie)
		if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), out) != nil {
			t.Fatalf("%s failed: %d", path, r.Code)
		}
	}
	for _, tc := range []struct {
		scope string
		want  int64
	}{{"", 6}, {"current", 4}} {
		var history codexRequestListResult
		if tc.scope == "" {
			get("requests", &history)
		} else {
			get("requests?scope=current", &history)
		}
		if history.Total != tc.want || int64(len(history.Requests)) != tc.want {
			t.Errorf("history %s: %d", tc.scope, history.Total)
		}
		var period codexPeriodResult
		path := "overview/period?period=all"
		if tc.scope != "" {
			path += "&scope=current"
		}
		get(path, &period)
		if period.Requests.Total != tc.want || period.Requests.Interrupted != 1 || period.Requests.Running != 0 {
			t.Errorf("period %s: %+v", tc.scope, period.Requests)
		}
	}
	var live codexOverview
	get("overview", &live)
	if live.Total != 4 || live.RPM != 1 || live.TPM != "42" {
		t.Errorf("local total=%d rpm=%d tpm=%s", live.Total, live.RPM, live.TPM)
	}
	var page codexMinuteRequestPage
	get("overview/minute?metric=rpm&minute="+now.Truncate(time.Minute).Format(time.RFC3339), &page)
	if page.Total != 1 || page.Requests[0].ID != "success-a" {
		t.Errorf("minute: %d", page.Total)
	}
}
