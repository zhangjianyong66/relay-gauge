package relaygauge

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

const robotSubscription = `{"channel":"feishu","enabled":true,"events":["first","expired","count","recovery","auto_failed","quality_paused","recovery_exhausted"]}`
const subscriptionsPath = "/api/notifications/subscriptions"

func TestFeishuSubscriptionEvents(t *testing.T) {
	data, err := os.ReadFile("../../testdata/pelican-events.json")
	if err != nil {
		t.Fatal(err)
	}
	var events struct {
		Triggers   map[string]string
		Exceptions []string
	}
	if err := json.Unmarshal(data, &events); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(feishuReasons, events.Triggers) {
		t.Error("Feishu trigger labels differ from the shared list")
	}
	for _, event := range events.Exceptions {
		events.Triggers[event] = ""
	}
	if len(events.Triggers) != len(defaultNotificationEvents)+2 {
		t.Fatal("unexpected number of subscription events")
	}
	for _, event := range append(defaultNotificationEvents, "manual", "manual_failed") {
		if _, ok := events.Triggers[event]; !ok {
			t.Errorf("missing subscription event %q", event)
		}
	}
}

func robotWork(t *testing.T, entry *store, group int, trigger, outcome string) int64 {
	t.Helper()
	var runID int64
	err := entry.transaction(func(ctx context.Context, tx *sql.Tx) error {
		status := outcome
		if status == "timeout" {
			status = "error"
		}
		created, err := tx.ExecContext(ctx, `INSERT INTO runs(station_id,station_name,base_url,model,created_at,status,html)
			VALUES(1,'测试站','https://fixture-only.example.test','gpt-test','2026-12-25T09:00:00Z',?,?)`, status, stubPreview)
		if err != nil {
			return err
		}
		runID, err = created.LastInsertId()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO run_groups(run_id,group_id,group_name) VALUES(?,?,?)`, runID, group, fmt.Sprintf("分组%d", group)); err != nil {
			return err
		}
		if trigger != "manual" {
			if err := setNotificationTrigger(ctx, tx, runID, trigger); err != nil {
				return err
			}
		}
		completed := time.Date(2026, 12, 25, 9, 1, 0, 0, time.UTC)
		_, err = tx.ExecContext(ctx, `INSERT INTO workspace_notifications(kind,source_id,outcome,created_at)
			VALUES('detection',?,?,FROM_UNIXTIME(?))`, runID, outcome, completed.Unix())
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	// The fixture bypasses writeRun. Publish its post-commit event too.
	signalBackground(entry.feishuWake)
	return runID
}

func nextRobotText(t *testing.T, received <-chan string) string {
	t.Helper()
	select {
	case text := <-received:
		return text
	case <-time.After(5 * time.Second):
		t.Fatal("missing background robot message")
		return ""
	}
}

func TestFeishuStalePageMySQL(t *testing.T) {
	var messages []string
	mockRobot(t, func(response http.ResponseWriter, request *http.Request) {
		messages = append(messages, robotText(t, request, true))
		io.WriteString(response, `{"code":0}`)
	})
	first, second, _ := testNodePair(t)
	if err := first.saveNotificationSubscription("feishu", notificationSubscription{true, []string{"first"}}); err != nil {
		t.Fatal(err)
	}
	var config map[string]json.RawMessage
	if err := json.Unmarshal([]byte(robotConfig), &config); err != nil {
		t.Fatal(err)
	}
	if _, _, err := first.feishuConfig("https://workspace.example.test", config); err != nil {
		t.Fatal(err)
	}
	reviewed := robotWork(t, first, 1, "first", "success")
	robotWork(t, first, 2, "first", "success")
	robotWork(t, first, 3, "first", "success")
	page, err := first.notificationFeed(0, 0, "all")
	if err != nil {
		t.Fatal(err)
	}
	if err := second.saveDetectionJudgment(reviewed, "pass"); err != nil {
		t.Fatal(err)
	}
	robotWork(t, second, 2, "manual", "success")
	handler := benchmarkHandler{workspace: first, feishu: newFeishuClient()}
	handler.dispatchFeishuPage(t.Context(), page, 0, 1)
	// A second worker may have consumed the only wake for the tail of
	// the feed but still be holding the previous cursor.
	if _, err := handler.dispatchFeishuPage(t.Context(), page, 0, 1); err == nil {
		t.Fatal("losing the cursor race must schedule a retry, not idle discovery")
	}
	if len(messages) != 1 || !strings.Contains(messages[0], "分组3") {
		t.Fatal("expected only the still-pending work from the stale page")
	}
}

func TestFeishuSharedDeliveryMySQL(t *testing.T) {
	received := make(chan string, 16)
	mockRobot(t, func(w http.ResponseWriter, req *http.Request) {
		received <- robotText(t, req, true)
		io.WriteString(w, `{"code":0}`)
	})
	first, second, _ := testNodePair(t)
	admin, other := robotAdmin(t, first), robotAdmin(t, second)
	admin(robotPath, robotConfig, 200)
	robotWork(t, first, 1, "expired", "success")
	other(subscriptionsPath, `{"channel":"browser","enabled":true,"events":["manual"]}`, 200)
	admin(subscriptionsPath, robotSubscription, 200)
	robotWork(t, second, 2, "manual", "success")
	work := robotWork(t, first, 3, "first", "success")
	const expected = "站点：测试站\n分组：分组3\n模型：gpt-test\n触发原因：首次使用\n生成时间：2026-12-25T09:01:00Z\n评审：https://workspace.example.test/#notification="
	if nextRobotText(t, received) != expected+"3" {
		t.Fatal("expected only subscribed pending work, summary fields and login-protected link")
	}
	for _, node := range []*store{first, second} {
		if err := node.transaction(func(ctx context.Context, tx *sql.Tx) error {
			return notifyReviewReminder(ctx, tx, work)
		}); err != nil {
			t.Fatal(err)
		}
		signalBackground(node.feishuWake)
	}
	if nextRobotText(t, received) != expected+"4" {
		t.Fatal("expected one second round linked to the reminder")
	}
	if err := second.saveDetectionJudgment(work, "fail"); err != nil {
		t.Fatal(err)
	}
	for _, node := range []*store{first, second} {
		if err := node.transaction(func(ctx context.Context, tx *sql.Tx) error {
			return notifyQualityPaused(ctx, tx, work)
		}); err != nil {
			t.Fatal(err)
		}
		signalBackground(node.feishuWake)
	}
	if !strings.Contains(nextRobotText(t, received), "质量暂停") {
		t.Fatal("missing merged pause")
	}
	if err := first.transaction(func(ctx context.Context, tx *sql.Tx) error {
		return notifyRecoveryExhausted(ctx, tx, work)
	}); err != nil {
		t.Fatal(err)
	}
	signalBackground(first.feishuWake)
	last := nextRobotText(t, received)
	if !strings.Contains(last, "恢复额度耗尽") || !strings.Contains(last, "不过关") || !strings.Contains(last, "处理：https://workspace.example.test/#notification=") {
		t.Fatal("exhaustion must include final result and action link")
	}
	select {
	case <-received:
		t.Fatal("duplicate delivery")
	case <-time.After(1500 * time.Millisecond):
	}
}

func TestFeishuFailureAndRestartMySQL(t *testing.T) {
	received := make(chan string, 8)
	resume := make(chan struct{})
	mockRobot(t, func(w http.ResponseWriter, req *http.Request) {
		text := robotText(t, req, true)
		received <- text
		select {
		case <-resume:
		case <-req.Context().Done():
			t.Error("review or detection blocked by notification delivery")
		}
		if strings.Contains(text, "分组7") {
			io.WriteString(w, `{"code":0}`)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		io.WriteString(w, `{"msg":"fixture-signature"}`)
	})
	db := newTestDatabase(t)
	key := bytes.Repeat([]byte{73}, 32)
	target := enrollTestDatabase(t, db, key)
	open := func() *store {
		t.Helper()
		entry, err := startTestStore(t, db, target, key)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(entry.close)
		return entry
	}
	entry := open()
	admin := robotAdmin(t, entry)
	waitForResult := func(want string) {
		t.Helper()
		for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if strings.Contains(admin(robotPath, "", 200).LastResult, want) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("push result %q not recorded", want)
			}
		}
	}
	admin(robotPath, robotConfig, 200)
	admin(subscriptionsPath, robotSubscription, 200)
	robotWork(t, entry, 1, "first", "timeout")
	if !strings.Contains(nextRobotText(t, received), "自动任务最终生成超时") {
		t.Fatal("automatic timeout was not reported")
	}
	work := robotWork(t, entry, 2, "count", "success")
	if err := entry.transaction(func(ctx context.Context, tx *sql.Tx) error {
		return notifyReviewReminder(ctx, tx, work)
	}); err != nil {
		t.Fatal(err)
	}
	signalBackground(entry.feishuWake)
	if err := entry.saveDetectionJudgment(work, "pass"); err != nil {
		t.Fatal(err)
	}
	robotWork(t, entry, 3, "expired", "success")
	robotWork(t, entry, 3, "manual", "success")
	close(resume)
	waitForResult("503")
	entry.close()
	restarted := open()
	admin = robotAdmin(t, restarted)
	robotWork(t, restarted, 4, "recovery", "success")
	if !strings.Contains(nextRobotText(t, received), "触发原因：恢复检测") {
		t.Fatal("restart replayed failure, reviewed or superseded work")
	}
	admin(subscriptionsPath, `{"channel":"feishu","enabled":false,"events":["manual"]}`, 200)
	robotWork(t, restarted, 5, "manual", "success")
	admin(subscriptionsPath, `{"channel":"feishu","enabled":true,"events":["manual"]}`, 200)
	robotWork(t, restarted, 6, "first", "success")
	robotWork(t, restarted, 7, "manual", "success")
	if !strings.Contains(nextRobotText(t, received), "分组7") {
		t.Fatal("re-enabling replayed history or ignored the new subscription")
	}
	waitForResult("发送成功")
}
