package relaygauge

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"relaygauge/internal/openai"
	"relaygauge/internal/responses"
)

const reminderEndpoint = "/api/notifications/reminder"

func saveReminder(t *testing.T, entry *store, body string, want int) {
	t.Helper()
	handler := newHandler(entry, false)
	session := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	response := callWeb(handler, newWebJSON(reminderEndpoint, body), session)
	if response.Code != want {
		t.Fatalf("reminder settings save: HTTP %d, want %d", response.Code, want)
	}
}

func TestReviewReminderSettingsMySQL(t *testing.T) {
	first, second, _ := testNodePair(t)
	handler := newHandler(second, false)
	session := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	check := func(enabled bool, minutes int) {
		t.Helper()
		response := callWeb(handler, httptest.NewRequest(http.MethodGet, reminderEndpoint, nil), session)
		var result struct {
			Enabled  bool `json:"enabled"`
			Interval int  `json:"interval_minutes"`
		}
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &result) != nil || result.Enabled != enabled || result.Interval != minutes {
			t.Fatalf("expected enabled=%v, interval=%d; got HTTP %d, %+v", enabled, minutes, response.Code, result)
		}
	}
	check(true, 15)
	saveReminder(t, first, `{"enabled":true,"interval_minutes":1440}`, http.StatusOK)
	for _, invalid := range []string{
		`{"enabled":true,"interval_minutes":0}`, `{"enabled":false,"interval_minutes":1441}`,
		`{"enabled":true,"interval_minutes":1.5}`, `{"enabled":true,"interval_minutes":"15"}`,
		`{"enabled":null,"interval_minutes":1}`, `{"interval_minutes":1}`, `{"enabled":true}`,
	} {
		saveReminder(t, first, invalid, http.StatusBadRequest)
	}
	check(true, 1440)
	saveReminder(t, first, `{"enabled":false,"interval_minutes":1}`, http.StatusOK)
	check(false, 1)
}

func setReminderClock(t *testing.T, entry *store, at time.Time) {
	t.Helper()
	if err := entry.withConnection(func(ctx context.Context, conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, "SET timestamp = ?", at.Unix())
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func reminderWork(t *testing.T, entry *store, at time.Time, target detectionTarget, event string) int64 {
	t.Helper()
	setReminderClock(t, entry, at)
	var runID int64
	err := entry.transaction(func(ctx context.Context, tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `INSERT INTO runs(station_id,station_name,base_url,model,created_at,status)
			VALUES (?,'站点','https://example.test',?,?,'running')`, target.StationID, target.Model, at.Format(time.RFC3339))
		if err != nil {
			return err
		}
		runID, err = result.LastInsertId()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO run_groups(run_id,group_id,group_name) VALUES (?,?,'分组')`, runID, target.GroupID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO run_owners(run_id,instance_id) VALUES (?,?)`, runID, entry.instanceID); err != nil {
			return err
		}
		if event != "manual" {
			return setNotificationTrigger(ctx, tx, runID, event)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := entry.writeRun(runID, "success", stubPreview, nil, openai.Metrics{}); err != nil {
		t.Fatal(err)
	}
	return runID
}

func reminderUse(t *testing.T, entry *store, at time.Time, target detectionTarget, id string) {
	t.Helper()
	err := entry.recordCodexRequest(responses.RequestRecord{ID: id, CodexCLI: true, Status: "success",
		StationID: target.StationID, GroupID: target.GroupID, Model: target.Model,
		StartedAt: at.Add(-time.Second), FinishedAt: at})
	if err != nil {
		t.Fatal(err)
	}
}

func reminderFeed(t *testing.T, entry *store, after int64) []notification {
	t.Helper()
	page, err := entry.notificationFeed(0, after, "all")
	if err != nil {
		t.Fatal(err)
	}
	return page.Items
}

func TestReviewReminderAfterReadMySQL(t *testing.T) {
	first, second, _ := testNodePair(t)
	at := time.Date(2030, 1, 2, 9, 1, 0, 0, time.UTC)
	target := detectionTarget{11, 22, "gpt-5"}
	runID := reminderWork(t, first, at, target, "first")
	initial := reminderFeed(t, second, 0)
	if len(initial) != 1 || initial[0].Created != at.UnixMilli() || initial[0].Round != 1 || initial[0].Event != "first" {
		t.Fatal("09:01 should produce an immediate reminder")
	}
	if err := second.markNotificationsRead(initial[0].ID, false); err != nil {
		t.Fatal(err)
	}
	reminderUse(t, second, at.Add(14*time.Minute), target, "still-active")
	due := at.Add(15 * time.Minute)
	if err := first.processReviewReminders(due.Add(-time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if len(reminderFeed(t, first, initial[0].ID)) != 0 {
		t.Fatal("early reminder")
	}
	setReminderClock(t, first, due)
	setReminderClock(t, second, due)
	errs := make(chan error, 2)
	go func() { errs <- first.processReviewReminders(time.Time{}) }()
	go func() { errs <- second.processReviewReminders(time.Time{}) }()
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	items := reminderFeed(t, second, initial[0].ID)
	if len(items) != 1 || items[0].Created != due.UnixMilli() || items[0].Run.ID != runID || items[0].Round != 2 || items[0].Event != "first" || !items[0].Pending || items[0].Read {
		t.Fatal("09:16 should produce a single unread reminder on both entries")
	}
	if err := second.processReviewReminders(due.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if len(reminderFeed(t, first, items[0].ID)) != 0 {
		t.Fatal("unexpected third reminder")
	}
}

func TestReviewReminderRescheduleAndDisableMySQL(t *testing.T) {
	database := newTestDatabase(t)
	key := bytes.Repeat([]byte{73}, 32)
	identity := enrollTestDatabase(t, database, key)
	open := func() *store {
		t.Helper()
		entry, err := startTestStore(t, database, identity, key)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(entry.close)
		return entry
	}
	entry := open()
	at := time.Date(2030, 1, 2, 9, 1, 0, 0, time.UTC)
	target := detectionTarget{11, 22, "gpt-5"}
	reminderWork(t, entry, at, target, "expired")
	reminderUse(t, entry, at.Add(time.Second), target, "in-use")
	saveReminder(t, entry, `{"enabled":true,"interval_minutes":1}`, http.StatusOK)
	entry.close()
	entry = open()
	check := func(after time.Duration, count int) {
		t.Helper()
		if err := entry.processReviewReminders(at.Add(after)); err != nil {
			t.Fatal(err)
		}
		if items := reminderFeed(t, entry, 0); len(items) != count {
			t.Fatalf("at +%s got %d notifications, want %d", after, len(items), count)
		}
	}
	check(time.Minute-time.Millisecond, 1)
	check(time.Minute, 2)
	entry.close()
	entry = open()
	check(15*time.Minute, 2)
	reminderWork(t, entry, at.Add(16*time.Minute), target, "recovery")
	reminderUse(t, entry, at.Add(17*time.Minute), target, "active-again")
	saveReminder(t, entry, `{"enabled":true,"interval_minutes":30}`, http.StatusOK)
	check(31*time.Minute, 3)
	saveReminder(t, entry, `{"enabled":false,"interval_minutes":30}`, http.StatusOK)
	check(46*time.Minute, 3)
	reminderWork(t, entry, at.Add(47*time.Minute), target, "manual")
	reminderUse(t, entry, at.Add(48*time.Minute), target, "active-disabled")
	saveReminder(t, entry, `{"enabled":true,"interval_minutes":30}`, http.StatusOK)
	check(80*time.Minute, 4)
}

func TestReviewReminderLatestActiveWorkMySQL(t *testing.T) {
	first, peer, _ := testNodePair(t)
	at := time.Date(2030, 1, 2, 9, 1, 0, 0, time.UTC)
	target := detectionTarget{11, 22, "gpt-5"}
	reminderUse(t, first, at.Add(-time.Second), target, "last-use")
	reminderWork(t, first, at, target, "count")
	for _, request := range []responses.RequestRecord{{ID: "not-cli", Status: "success"}, {ID: "failed", Status: "error", CodexCLI: true}} {
		request.StationID, request.GroupID, request.Model = target.StationID, target.GroupID, target.Model
		request.StartedAt, request.FinishedAt = at, at.Add(time.Minute)
		if err := peer.recordCodexRequest(request); err != nil {
			t.Fatal(err)
		}
	}
	for index, other := range []detectionTarget{{12, 22, "gpt-5"}, {11, 23, "gpt-5"}, {11, 22, "GPT-5"}} {
		reminderUse(t, peer, at.Add(time.Minute), other, fmt.Sprintf("other-%d", index))
	}
	judged := detectionTarget{11, 24, "gpt-5"}
	reviewed := reminderWork(t, first, at, judged, "recovery")
	reminderUse(t, first, at.Add(time.Minute), judged, "reviewed")
	if err := peer.saveDetectionJudgment(reviewed, "pass"); err != nil {
		t.Fatal(err)
	}
	replaced := detectionTarget{11, 25, "gpt-5"}
	old := reminderWork(t, first, at, replaced, "expired")
	newest := reminderWork(t, first, at.Add(time.Minute), replaced, "manual")
	reminderUse(t, peer, at.Add(14*time.Minute), replaced, "replaced")
	if err := first.processReviewReminders(at.Add(15 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	if len(reminderFeed(t, peer, 0)) != 4 {
		t.Fatal("inactive, reviewed or superseded works must not receive a second round")
	}
	reminderUse(t, peer, at.Add(16*time.Minute), target, "resumed-too-late")
	if err := first.processReviewReminders(at.Add(16 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	if items := reminderFeed(t, peer, 0); len(items) != 5 || items[4].Run.ID != newest || items[4].Round != 2 {
		t.Fatal("only the latest work should have a second reminder")
	}
	if err := peer.saveDetectionJudgment(old, "fail"); err != nil {
		t.Fatal(err)
	}
}

func TestReviewReminderSubscriptionsMySQL(t *testing.T) {
	entry, _ := openRelayTestStore(t)
	at := time.Date(2030, 1, 2, 9, 1, 0, 0, time.UTC)
	for _, channel := range []string{"browser", "feishu"} {
		sub, err := entry.notificationSubscription(channel)
		if err != nil {
			t.Fatal(err)
		}
		sub.Enabled = true
		if channel == "feishu" {
			sub.Events = []string{"count", "recovery"}
		}
		if err := entry.saveNotificationSubscription(channel, sub); err != nil {
			t.Fatal(err)
		}
	}
	for index, event := range []string{"first", "expired", "count", "recovery", "manual"} {
		target := detectionTarget{11, int64(index + 1), "gpt-5"}
		reminderWork(t, entry, at, target, event)
		reminderUse(t, entry, at.Add(15*time.Minute), target, event)
	}
	if err := entry.processReviewReminders(at.Add(15 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	items := reminderFeed(t, entry, 0)
	if len(items) != 10 {
		t.Fatalf("got %d station notifications, want 5 per round", len(items))
	}
	for channel, want := range map[string][]string{
		"browser": {"first:1", "expired:1", "count:1", "recovery:1", "first:2", "expired:2", "count:2", "recovery:2"},
		"feishu":  {"count:1", "recovery:1", "count:2", "recovery:2"},
	} {
		sub, err := entry.notificationSubscription(channel)
		if err != nil {
			t.Fatal(err)
		}
		var received []string
		for _, item := range items {
			if item.Pending && sub.Accepts(item.Event) {
				received = append(received, fmt.Sprintf("%s:%d", item.Event, item.Round))
			}
		}
		if !slices.Equal(received, want) {
			t.Fatalf("%s received %v, want %v", channel, received, want)
		}
	}
}
