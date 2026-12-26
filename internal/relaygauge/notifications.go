package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-sql-driver/mysql"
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
	Judged int64 `json:"judged"`
}

type notification struct {
	ID       int64   `json:"id"`
	Kind     string  `json:"kind"`
	Created  int64   `json:"created_ms"`
	Read     bool    `json:"read"`
	Pending  bool    `json:"pending"`
	Event    string  `json:"event"`
	Round    int     `json:"round"`
	Result   string  `json:"result"`
	Link     string  `json:"link"`
	Run      runView `json:"run"`
	Duration *int64  `json:"duration_ms"`
}

type notificationPage struct {
	Items []notification `json:"items"`
	More  bool           `json:"more"`
}

type notificationStore interface {
	notificationSummary() (notificationSummary, error)
	queryNotifications(before, after int64, view string, id int64) (notificationPage, error)
	markNotificationsRead(id int64, all bool) error
}

const notificationSummarySQL = `SELECT (SELECT COALESCE(MAX(id),0) FROM workspace_notifications) AS latest,
			COUNT(*) AS unread,(SELECT COUNT(judgment) FROM run_detection) AS judged FROM workspace_notifications n
			LEFT JOIN run_detection d ON d.run_id=n.source_id
			WHERE n.read_at IS NULL AND (n.outcome<>'success' OR d.judgment IS NULL)`

func (s *store) notificationSummary() (notificationSummary, error) {
	var summary notificationSummary
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, notificationSummarySQL).Scan(&summary.Latest, &summary.Unread, &summary.Judged)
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

func nextNotificationID(ctx context.Context, tx *sql.Tx, cursor, id int64) (bool, error) {
	if id == cursor+1 {
		return true, nil
	}
	var earlier int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM workspace_notifications WHERE id>? AND id<? ORDER BY id LIMIT 1 FOR SHARE NOWAIT`, cursor, id).Scan(&earlier)
	if err == sql.ErrNoRows {
		return true, nil
	}
	var server *mysql.MySQLError
	if errors.As(err, &server) && server.Number == 3572 {
		return false, nil
	}
	return false, err
}

func (s *store) notifications(before, after int64) (notificationPage, error) {
	return s.notificationFeed(before, after, "")
}

const latestWorks = `SELECT work.id,ROW_NUMBER() OVER (
	PARTITION BY work.station_id,grp.group_id,BINARY work.model
	ORDER BY CONVERT_TZ(LEFT(work.created,19),RIGHT(work.created,6),'+00:00') DESC,
		RPAD(SUBSTRING(work.created,21,CHAR_LENGTH(work.created)-26),9,'0') DESC,work.id DESC
	) AS position_in_group FROM (
		SELECT id,station_id,model,REPLACE(created_at,'Z','+00:00') AS created FROM runs WHERE status='success'
	) work JOIN run_groups grp ON grp.run_id=work.id`

const pendingWork = `n.outcome='success' AND latest.position_in_group=1 AND d.judgment IS NULL`

func stillPending(ctx context.Context, tx *sql.Tx, item notification) (bool, error) {
	if item.Result != "success" {
		return true, nil
	}
	var pending bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM workspace_notifications n
		JOIN (`+latestWorks+`) latest ON latest.id=n.source_id
		LEFT JOIN run_detection d ON d.run_id=n.source_id WHERE n.id=? AND `+pendingWork+`)`, item.ID).Scan(&pending)
	return pending, err
}

var notificationViews = map[string]string{
	"":           `(n.outcome='success' AND d.judgment IS NULL OR n.outcome<>'success' AND n.read_at IS NULL)`,
	"pending":    pendingWork + ` AND (n.kind='review_reminder' OR NOT EXISTS(SELECT 1 FROM workspace_notifications reminder WHERE reminder.kind='review_reminder' AND reminder.source_id=n.source_id))`,
	"exceptions": `n.outcome<>'success'`,
	"all":        `TRUE`,
}

func (s *store) notificationFeed(before, after int64, view string) (notificationPage, error) {
	return s.queryNotifications(before, after, view, 0)
}

func (s *store) queryNotifications(before, after int64, view string, id int64) (notificationPage, error) {
	page := notificationPage{Items: []notification{}}
	// Incremental reads move forward even when more than a page arrived between polls.
	order := "n.id < ? ORDER BY n.id DESC"
	cursor := before
	if after >= 0 {
		order = "n.id > ? ORDER BY n.id ASC"
		cursor = after
	}
	if id > 0 {
		order, cursor = "n.id = ?", id
	}
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT n.id,n.kind,CAST(UNIX_TIMESTAMP(n.created_at)*1000 AS SIGNED),
			n.read_at IS NOT NULL OR (n.outcome='success' AND d.judgment IS NOT NULL),
			n.source_id,n.outcome,r.station_id,COALESCE(r.station_name,''),g.group_id,COALESCE(g.group_name,''),
			COALESCE(g.multiplier,0),r.model,r.created_at,d.judgment,m.duration_ms,COALESCE(m.failure_kind, ''),
			COALESCE((`+pendingWork+`),0),COALESCE(details.automatic,0),COALESCE(tr.reason,''),merged.reasons
			FROM workspace_notifications n JOIN runs r ON r.id=n.source_id
			JOIN run_groups g ON g.run_id=r.id LEFT JOIN run_detection d ON d.run_id=r.id
			LEFT JOIN (`+latestWorks+`) latest ON latest.id=r.id
			LEFT JOIN run_request_details details ON details.run_id=r.id
			LEFT JOIN notification_triggers tr ON tr.run_id=r.id
			LEFT JOIN notification_trigger_sets merged ON merged.run_id=r.id
			LEFT JOIN run_generation_metrics m ON m.run_id=r.id
			WHERE `+notificationViews[view]+` AND `+order+" LIMIT ?", cursor, notificationPageSize+1)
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
			var failure, trigger string
			var reasons []byte
			var automatic bool
			r := &item.Run
			if err := rows.Scan(&item.ID, &item.Kind, &item.Created, &item.Read, &r.ID, &item.Result,
				&r.StationID, &r.StationName, &r.GroupID, &r.GroupName, &r.Multiplier, &r.Model, &r.CreatedAt, &r.Judgment, &item.Duration, &failure,
				&item.Pending, &automatic, &trigger, &reasons); err != nil {
				return err
			}
			if reasons != nil {
				if err := json.Unmarshal(reasons, &r.PelicanReasons); err != nil {
					return err
				}
			}
			item.classify(automatic, trigger)
			r.Status = item.Result
			if item.Result == "fail" {
				r.Status = "success"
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
	view := q.Get("view")
	var id int64
	if q.Has("id") {
		id, err = strconv.ParseInt(q.Get("id"), 10, 64)
		if err != nil || id <= 0 || q.Has("before") || q.Has("after") || q.Has("view") {
			writeError(w, http.StatusBadRequest, "通知编号无效。")
			return
		}
		view = "all"
	}
	if _, exists := notificationViews[view]; !exists {
		writeError(w, http.StatusBadRequest, "通知分类无效。")
		return
	}
	page, err := db.queryNotifications(before, after, view, id)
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
