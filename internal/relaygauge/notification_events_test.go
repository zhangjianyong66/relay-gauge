package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestReviewSubscriptionsMySQL(t *testing.T) {
	entry, _ := openRelayTestStore(t)
	handler := newHandler(entry, false)
	session := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	const endpoint = "/api/notifications/subscriptions"
	type selection struct {
		Enabled bool     `json:"enabled"`
		Events  []string `json:"events"`
	}
	read := func() map[string]selection {
		t.Helper()
		response := callWeb(handler, httptest.NewRequest(http.MethodGet, endpoint, nil), session)
		var result map[string]selection
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &result) != nil {
			t.Fatalf("read subscriptions: HTTP %d", response.Code)
		}
		return result
	}
	defaults := read()
	for _, channel := range []string{"browser", "feishu"} {
		if defaults[channel].Enabled || !slices.Equal(defaults[channel].Events, []string{"first", "expired", "count", "recovery", "auto_failed", "quality_paused", "recovery_exhausted"}) {
			t.Fatalf("unexpected %s defaults", channel)
		}
	}
	post := func(body string, want int) {
		t.Helper()
		if response := callWeb(handler, newWebJSON(endpoint, body), session); response.Code != want {
			t.Fatalf("save subscription: HTTP %d, want %d", response.Code, want)
		}
	}
	post(`{"channel":"browser","enabled":true,"events":["manual"]}`, http.StatusOK)
	post(`{"channel":"feishu","enabled":true,"events":["count","auto_failed"]}`, http.StatusOK)
	post(`{"channel":"browser","enabled":true,"events":["invalid"]}`, http.StatusBadRequest)
	post(`{"channel":"browser","events":[]}`, http.StatusBadRequest)
	post(`{"channel":"unknown","enabled":true,"events":[]}`, http.StatusBadRequest)
	result := read()
	if !result["browser"].Enabled || !result["feishu"].Enabled || !slices.Equal(result["browser"].Events, []string{"manual"}) || !slices.Equal(result["feishu"].Events, []string{"count", "auto_failed"}) {
		t.Fatal("saving a subscription changed the other channel")
	}
}

func TestReviewEventsMySQL(t *testing.T) {
	entry, db := openRelayTestStore(t)
	handler := newHandler(entry, false)
	session := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	read := func(query string) []notification {
		t.Helper()
		response := callWeb(handler, httptest.NewRequest(http.MethodGet, "/api/notifications?"+query, nil), session)
		var page notificationPage
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &page) != nil {
			t.Fatalf("notification page: HTTP %d", response.Code)
		}
		return page.Items
	}
	seed := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	events := []string{"first", "expired", "count", "recovery", "manual", "auto_failed", "manual_failed"}
	for index, event := range events {
		id, status := index+1, "success"
		if index >= 5 {
			status = "error"
		}
		seed(`INSERT INTO runs(id,station_id,station_name,base_url,model,created_at,status,html)
			VALUES (?,1,'站点','https://example.test','gpt-5','2026-12-07T00:00:00Z',?,?)`, id, status, stubPreview)
		seed(`INSERT INTO run_groups(run_id,group_id,group_name) VALUES (?,?,'分组')`, id, id)
		seed(`INSERT INTO run_request_details(run_id,automatic,node_name,egress_mode) VALUES (?,?,'test','direct')`, id, index != 4 && index != 6)
		if index < 4 {
			if err := entry.transaction(func(ctx context.Context, tx *sql.Tx) error {
				return setNotificationTrigger(ctx, tx, int64(id), event)
			}); err != nil {
				t.Fatal(err)
			}
		}
		seed(`INSERT INTO workspace_notifications(kind,source_id,outcome) VALUES ('detection',?,?)`, id, status)
	}
	items := read("view=all&after=0")
	if len(items) != len(events) {
		t.Fatalf("got %d initial events", len(items))
	}
	for index, item := range items {
		if item.Event != events[index] || item.Round != 1 || item.Pending != (index < 5) || item.Link != fmt.Sprintf("/#notification=%d", item.ID) {
			t.Fatalf("unexpected event %d: %s", index, item.Event)
		}
	}
	if err := entry.saveDetectionJudgment(1, "fail"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := entry.transaction(func(ctx context.Context, tx *sql.Tx) error {
			if err := notifyQualityPaused(ctx, tx, 1); err != nil {
				return err
			}
			if err := notifyRecoveryExhausted(ctx, tx, 6); err != nil {
				return err
			}
			return notifyReviewReminder(ctx, tx, 2)
		}); err != nil {
			t.Fatal(err)
		}
	}
	alerts := read("view=exceptions")
	if len(alerts) != 4 || alerts[0].Event != "recovery_exhausted" || alerts[0].Result != "error" || alerts[1].Event != "quality_paused" {
		t.Fatal("expected one merged pause and one exhaustion alongside two final failures")
	}
	if pending := read("view=pending"); len(pending) != 4 || pending[0].Round != 2 || pending[0].Event != "expired" {
		t.Fatal("reminder should not duplicate pending work")
	}
	if linked := read(fmt.Sprintf("id=%d", items[0].ID)); len(linked) != 1 || linked[0].Run.ID != 1 || linked[0].Pending {
		t.Fatal("link did not resolve the reviewed work")
	}
}
