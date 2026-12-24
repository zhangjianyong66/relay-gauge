package relaygauge

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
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
		if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &result) != nil || result.Partial {
			t.Fatalf("snapshot %s", res.Body)
		}
		return result.Requests
	}
	if list := read(""); len(list) != 2 || list[0].ID != remote.ID || !list[0].ProgressUnavailable || list[1].ID != local.ID {
		t.Fatalf("mixed versions: %+v", list)
	}
	if list := read("?scope=current"); len(list) != 1 || list[0].ID != local.ID {
		t.Fatalf("current: %+v", list)
	}
	_, all := a.activeRequests.subscribe(true)
	defer all.Cancel()
	_, current := a.activeRequests.subscribe(false)
	defer current.Cancel()
	next := func() activeRequestEvent {
		t.Helper()
		select {
		case event := <-all.Events:
			return event
		case <-time.After(5 * time.Second):
			t.Fatal("missing cross-node update")
		}
		return activeRequestEvent{}
	}
	remote.FirstByteAt = remote.StartedAt.Add(250 * time.Millisecond)
	remote.LastOutputAt = start
	remote.ReceivedBytes = 512
	b.activeRequests.update(remote)
	event := next()
	item := event.Request
	if event.Name != "upsert" || item == nil || item.ID != remote.ID || item.Node == nil || *item.Node != "remote" || item.ProgressUnavailable ||
		item.ReceivedBytes != 512 || item.FirstByteMS == nil || *item.FirstByteMS != 250 || item.LastOutputAt == nil || item.StationName == nil || *item.StationName != "测试站" || item.ReasoningEffort == nil || *item.ReasoningEffort != "high" {
		t.Fatalf("remote progress: %+v", item)
	}
	remote.ReceivedBytes += 1024
	b.activeRequests.update(remote)
	if event := next(); event.Request == nil || event.Request.ReceivedBytes != 1536 {
		t.Fatalf("second update: %+v", event)
	}
	if list := read("?scope=all"); len(list) != 2 || list[0].ReceivedBytes != 1536 {
		t.Fatalf("HTTP fallback: %+v", list)
	}
	remote.Status = "disconnected"
	remote.FinishedAt = time.Now().UTC()
	b.activeRequests.update(remote)
	recordTerminal := func(record responses.RequestRecord) error {
		for attempt := 0; attempt < 3; attempt++ {
			err := b.workspace.recordCodexRequest(record)
			if err == nil || !strings.Contains(err.Error(), "Deadlock found") || attempt == 2 {
				return err
			}
			time.Sleep(time.Duration(attempt+1) * 25 * time.Millisecond)
		}
		return nil
	}
	if err := recordTerminal(remote); err != nil {
		t.Fatal(err)
	}
	if event := next(); event.Name != "remove" || event.ID != remote.ID {
		t.Fatalf("terminal: %+v", event)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		var count int
		if err := db.QueryRow("SELECT COUNT(*) FROM codex_relay_active_progress WHERE request_id=?", remote.ID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("finished progress not cleaned up")
		}
		time.Sleep(50 * time.Millisecond)
	}
	orphan := local
	orphan.ID = "orphan"
	if err := recordTerminal(orphan); err != nil {
		t.Fatal(err)
	}
	if event := next(); event.Request == nil || event.Request.ID != orphan.ID {
		t.Fatalf("orphan: %+v", event)
	}
	b.workspace.close()
	if event := next(); event.Name != "remove" || event.ID != orphan.ID {
		t.Fatalf("lost lock: %+v", event)
	}
	select {
	case event := <-current.Events:
		t.Fatalf("remote event on current stream: %+v", event)
	default:
	}
}
