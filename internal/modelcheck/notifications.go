package modelcheck

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
)

// Called under the scheduler lock after recording interruptions, before releasing
// their slots. Finished jobs and historical runs are never replayed at startup.
func notifyInterruptedRuns(ctx context.Context, tx *sql.Tx, instance string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO workspace_notifications (kind, source_id, outcome)
		SELECT 'detection', j.run_id, 'error' FROM generation_jobs j JOIN runs r ON r.id=j.run_id
		WHERE j.phase IN ('queued','running') AND r.status='error' AND (?='' OR j.instance_id=?)`, instance, instance)
	return err
}

type notificationSummary struct {
	Latest int64 `json:"latest_id"`
	Unread int64 `json:"unread"`
}

type notification struct {
	ID       int64   `json:"id"`
	Kind     string  `json:"kind"`
	Created  int64   `json:"created_ms"`
	Read     bool    `json:"read"`
	Run      runView `json:"run"`
	Duration *int64  `json:"duration_ms"`
}

type notificationPage struct {
	Items []notification `json:"items"`
	More  bool           `json:"more"`
}

type notificationStore interface {
	notificationSummary() (notificationSummary, error)
	notifications(before, after int64) (notificationPage, error)
	markNotificationsRead(id int64, all bool) error
}

func (s *store) notificationSummary() (notificationSummary, error) {
	var summary notificationSummary
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT (SELECT COALESCE(MAX(id),0) FROM workspace_notifications),
			COUNT(*) FROM workspace_notifications n JOIN runs r ON r.id=n.source_id
			LEFT JOIN run_detection d ON d.run_id=r.id
			WHERE n.read_at IS NULL AND (r.status='success' AND d.judgment IS NULL OR r.status<>'success')`).Scan(&summary.Latest, &summary.Unread)
	})
	return summary, err
}

var notificationFailureReasons = map[string]string{
	"http": "API 返回错误", "timeout": "请求超时", "idle_timeout": "等待输出超时",
	"connection": "连接失败", "interrupted": "响应中断", "cancelled": "任务已中断",
	"invalid_stream": "响应格式异常", "not_sse": "未收到事件流", "save_failed": "结果保存失败",
	"incomplete": "生成未完成", "empty_output": "返回内容为空", "too_large": "响应超出大小限制",
}

const notificationPageSize = 20

func (s *store) notifications(before, after int64) (notificationPage, error) {
	page := notificationPage{Items: []notification{}}
	// Incremental reads move forward even when more than a page arrived between polls.
	order := "n.id < ? ORDER BY n.id DESC"
	cursor := before
	if after >= 0 {
		order = "n.id > ? ORDER BY n.id ASC"
		cursor = after
	}
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT n.id,n.kind,CAST(UNIX_TIMESTAMP(n.created_at)*1000 AS SIGNED),
			n.read_at IS NOT NULL,n.source_id,n.outcome,r.station_id,r.station_name,g.group_id,g.group_name,
			g.multiplier,r.model,r.created_at,d.judgment,m.duration_ms,COALESCE(m.failure_kind, '')
			FROM workspace_notifications n JOIN runs r ON r.id=n.source_id
			JOIN run_groups g ON g.run_id=r.id LEFT JOIN run_detection d ON d.run_id=r.id
			LEFT JOIN run_generation_metrics m ON m.run_id=r.id
			WHERE ((r.status='success' AND d.judgment IS NULL) OR (r.status<>'success' AND n.read_at IS NULL)) AND `+order+" LIMIT ?", cursor, notificationPageSize+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if len(page.Items) == notificationPageSize {
				page.More = true
				break
			}
			var item notification
			var failure string
			r := &item.Run
			if err := rows.Scan(&item.ID, &item.Kind, &item.Created, &item.Read, &r.ID, &r.Status,
				&r.StationID, &r.StationName, &r.GroupID, &r.GroupName, &r.Multiplier, &r.Model, &r.CreatedAt, &r.Judgment, &item.Duration, &failure); err != nil {
				return err
			}
			if r.Status != "success" {
				// Never copy upstream error text into the global feed.
				reason := notificationFailureReasons[failure]
				if reason == "" {
					reason = "请查看分组中的失败记录"
				}
				r.Error = &reason
			}
			page.Items = append(page.Items, item)
		}
		return rows.Err()
	})
	return page, err
}

func (s *store) markNotificationsRead(id int64, all bool) error {
	predicate := "id = ?"
	if all {
		predicate = "id <= ?"
	}
	return s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE workspace_notifications SET read_at=CURRENT_TIMESTAMP(3) WHERE read_at IS NULL AND "+predicate, id)
		return err
	})
}

func (h *benchmarkHandler) getNotifications(w http.ResponseWriter, r *http.Request) {
	db, ok := h.store.(notificationStore)
	if !ok {
		writeStoreResult(w, http.StatusOK, nil, errStoreUnavailable)
		return
	}
	if r.URL.Path == "/api/notifications/summary" {
		result, err := db.notificationSummary()
		writeStoreResult(w, http.StatusOK, result, err)
		return
	}
	q := r.URL.Query()
	before, after := int64(1<<63-1), int64(-1)
	var err error
	if q.Has("before") {
		before, err = strconv.ParseInt(q.Get("before"), 10, 64)
	}
	if q.Has("after") {
		after, err = strconv.ParseInt(q.Get("after"), 10, 64)
	}
	if err != nil || before <= 0 || (q.Has("after") && (after < 0 || q.Has("before"))) {
		writeError(w, http.StatusBadRequest, "通知分页参数无效。")
		return
	}
	page, err := db.notifications(before, after)
	writeStoreResult(w, http.StatusOK, page, err)
}

func (h *benchmarkHandler) readNotifications(w http.ResponseWriter, action string, data map[string]json.RawMessage) {
	var id int64
	var err error
	all := action == "read-all"
	if all {
		err = json.Unmarshal(data["through_id"], &id)
	} else if raw, ok := strings.CutSuffix(action, "/read"); ok {
		id, err = strconv.ParseInt(raw, 10, 64)
	} else {
		writeError(w, http.StatusNotFound, "接口不存在。")
		return
	}
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "通知编号无效。")
		return
	}
	db, ok := h.store.(notificationStore)
	if !ok {
		writeStoreResult(w, http.StatusOK, nil, errStoreUnavailable)
		return
	}
	writeStoreResult(w, http.StatusOK, map[string]bool{"read": true}, db.markNotificationsRead(id, all))
}
