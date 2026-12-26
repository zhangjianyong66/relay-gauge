package relaygauge

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

func prepareFeishuSubscription(ctx context.Context, tx *sql.Tx, enabled bool) error {
	_, err := tx.ExecContext(ctx, `UPDATE feishu_robot SET revision=revision+1,
		cursor_id=IF(? AND NOT EXISTS(SELECT 1 FROM notification_subscriptions WHERE channel='feishu' AND enabled),
		(SELECT COALESCE(MAX(id),0) FROM workspace_notifications),cursor_id) WHERE id=1`, enabled)
	return err
}

func (h *benchmarkHandler) dispatchFeishu() {
	defer h.workspace.group.Done()
	ctx := h.workspace.ctx
	runBackground(ctx, h.workspace.feishuWake, func() (time.Time, error) {
		for ctx.Err() == nil {
			more, err := h.nextFeishu(ctx)
			if !more || err != nil {
				return time.Time{}, err
			}
		}
		return time.Time{}, ctx.Err()
	})
}

func (h *benchmarkHandler) nextFeishu(ctx context.Context) (bool, error) {
	store := h.workspace
	var cursor, revision int64
	err := store.db.QueryRowContext(ctx, `SELECT cursor_id,revision FROM feishu_robot
  WHERE id=1 AND EXISTS(SELECT 1 FROM notification_subscriptions WHERE channel='feishu' AND enabled)
  AND cursor_id < (SELECT MAX(id) FROM workspace_notifications)`).Scan(&cursor, &revision)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	page, err := store.notificationFeed(0, cursor, "all")
	if err != nil || len(page.Items) == 0 {
		return false, err
	}
	return h.dispatchFeishuPage(ctx, page, cursor, revision)
}

func (h *benchmarkHandler) dispatchFeishuPage(ctx context.Context, page notificationPage, cursor, revision int64) (bool, error) {
	store := h.workspace
	sub, err := store.notificationSubscription("feishu")
	if err != nil || !sub.Enabled {
		return false, err
	}
	robot, status, err := store.feishuConfig("", nil)
	if err != nil || !status.Configured {
		return false, err
	}
	for _, item := range page.Items {
		completed := item.Created
		item.Event = sub.deliveryEvent(item)
		if item.Round == 2 && item.Event != "" {
			err := store.db.QueryRowContext(ctx, `SELECT CAST(UNIX_TIMESTAMP(created_at)*1000 AS SIGNED)
				FROM workspace_notifications WHERE kind='detection' AND source_id=?`, item.Run.ID).Scan(&completed)
			if err != nil && err != sql.ErrNoRows {
				return false, err
			}
			if err == sql.ErrNoRows {
				created, _ := time.Parse(time.RFC3339, item.Run.CreatedAt)
				completed = created.UnixMilli()
			}
		}
		claimed, deliver, err := store.claimFeishu(cursor, revision, item, robot.sealed)
		if err != nil {
			return false, err
		}
		if !claimed {
			// A peer may have consumed just the head of our page. Re-read
			// the shared cursor with backoff, also for a NOWAIT gap.
			return false, errors.New("feishu notification cursor contested")
		}
		cursor = item.ID
		if !deliver {
			continue
		}
		// Claim advances the shared cursor before delivery. Back off on a
		// failure but never replay this item.
		return true, h.sendFeishu(ctx, robot, robot.text(item, completed), "通知")
	}
	return page.More, nil
}

func (s *store) claimFeishu(cursor, revision int64, item notification, sealed []byte) (bool, bool, error) {
	var changed int64
	var deliver bool
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if next, err := nextNotificationID(ctx, tx, cursor, item.ID); err != nil || !next {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE feishu_robot SET cursor_id=? WHERE id=1 AND cursor_id=? AND revision=? AND credentials=?`, item.ID, cursor, revision, sealed)
		if err != nil {
			return err
		}
		changed, err = result.RowsAffected()
		if err == nil && changed == 1 && item.Event != "" {
			deliver, err = stillPending(ctx, tx, item)
		}
		return err
	})
	return changed == 1, deliver, err
}

var feishuReasons = map[string]string{
	"first": "首次使用", "expired": "检测过期", "count": "请求量达标", "recovery": "恢复检测", "manual": "手动检测",
}

func (robot feishuRobot) text(item notification, completed int64) string {
	run := item.Run
	summary := "站点：" + robot.field(run.StationName) + "\n分组：" + robot.field(run.GroupName) + "\n模型：" + robot.field(run.Model)
	link := robot.Origin + item.Link
	if item.Result == "success" {
		generated := time.UnixMilli(completed).UTC().Format(time.RFC3339)
		return summary + "\n触发原因：" + feishuReasons[item.Event] + "\n生成时间：" + generated + "\n评审：" + link
	}
	result := map[string]string{"timeout": "生成超时", "error": "生成失败", "fail": "人工判定不过关"}[item.Result]
	switch item.Event {
	case "quality_paused":
		result = "因质量暂停转发：无过关渠道"
	case "recovery_exhausted":
		result = "恢复额度耗尽，最后结果：" + result
	case "auto_failed":
		result = "自动任务最终" + result
	case "manual_failed":
		result = "手动检测" + result
	}
	return summary + "\n" + result + "\n处理：" + link
}

func (robot feishuRobot) field(value string) string {
	if strings.ContainsAny(value, "<>\r\n") || strings.Contains(value, "://") ||
		strings.Contains(value, robot.Webhook[strings.LastIndexByte(robot.Webhook, '/')+1:]) ||
		robot.Secret != "" && strings.Contains(value, robot.Secret) {
		return "已隐藏"
	}
	return value
}
