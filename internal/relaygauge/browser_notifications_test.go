package relaygauge

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBrowserNotificationsMySQL(t *testing.T) {
	entry, db := openRelayTestStore(t)
	handler := newHandler(entry, false)
	session := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	const endpoint = "/api/notifications/browser"
	if callWeb(handler, httptest.NewRequest(http.MethodGet, endpoint, nil), nil).Code != http.StatusUnauthorized {
		t.Fatal("anonymous desktop poll accepted")
	}
	type delivery struct {
		Cursor int64 `json:"cursor"`
		Items  []struct {
			ID    int64  `json:"id"`
			Event string `json:"event"`
			Round int    `json:"round"`
		} `json:"items"`
	}
	read := func(query string) delivery {
		t.Helper()
		response := callWeb(handler, httptest.NewRequest(http.MethodGet, endpoint+query, nil), session)
		var page delivery
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &page) != nil || strings.Contains(response.Body.String(), "private-label") {
			t.Fatalf("invalid or unredacted desktop poll: HTTP %d", response.Code)
		}
		return page
	}
	seed := func(query string) {
		t.Helper()
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	seed(`INSERT INTO runs(id,station_id,station_name,base_url,model,created_at,status,html) VALUES
		(1,1,'private-label','https://example.test','gpt-5','2026-12-07T00:00:00Z','success',''),
		(2,1,'private-label','https://example.test','gpt-5','2026-12-07T00:01:00Z','success',''),
		(3,1,'private-label','https://example.test','gpt-5','2026-12-07T00:02:00Z','success','')`)
	seed(`INSERT INTO run_groups(run_id,group_id,group_name) VALUES (1,1,'one'),(2,1,'one'),(3,2,'two')`)
	seed(`INSERT INTO notification_triggers(run_id,reason) VALUES (1,'first'),(2,'expired')`)
	seed(`INSERT INTO workspace_notifications(id,kind,source_id,outcome) VALUES (1,'detection',1,'success')`)
	if page := read("?after=0"); page.Cursor != 1 || len(page.Items) != 0 {
		t.Fatal("disabled poll should skip history")
	}
	if callWeb(handler, newWebJSON("/api/notifications/subscriptions", `{"channel":"browser","enabled":true,"events":["first","expired"]}`), session).Code != http.StatusOK {
		t.Fatal("could not enable browser subscription")
	}
	seed(`INSERT INTO workspace_notifications(id,kind,source_id,outcome) VALUES
		(2,'review_reminder',1,'success'),(3,'detection',2,'success'),(4,'review_reminder',2,'success'),(5,'detection',3,'success')`)
	if page := read(""); page.Cursor != 5 || len(page.Items) != 0 {
		t.Fatal("initial grant replayed history")
	}
	page := read("?after=1")
	if page.Cursor != 5 || len(page.Items) != 2 || page.Items[0].ID != 3 || page.Items[0].Event != "expired" || page.Items[1].Round != 2 {
		t.Fatal("expected only both rounds of the latest subscribed work")
	}
	if err := entry.saveDetectionJudgment(2, "pass"); err != nil {
		t.Fatal(err)
	}
	if page := read("?after=3"); page.Cursor != 5 || len(page.Items) != 0 {
		t.Fatal("reviewed work still produced a reminder")
	}
}
