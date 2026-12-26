package relaygauge

import (
	"context"
	"database/sql"
	"net/http"
	"strconv"
)

type desktopEvent struct {
	ID     int64  `json:"id"`
	Event  string `json:"event"`
	Round  int    `json:"round"`
	Result string `json:"result"`
}

type desktopPage struct {
	Cursor int64          `json:"cursor"`
	Items  []desktopEvent `json:"items"`
	More   bool           `json:"more"`
}

func (h *benchmarkHandler) browserNotifications(w http.ResponseWriter, r *http.Request) {
	if h.workspace == nil {
		writeStoreResult(w, http.StatusOK, nil, errStoreUnavailable)
		return
	}
	query := r.URL.Query()
	after := int64(-1)
	if query.Has("after") {
		var err error
		after, err = strconv.ParseInt(query.Get("after"), 10, 64)
		if err != nil || after < 0 {
			writeError(w, http.StatusBadRequest, "通知游标无效。")
			return
		}
	}
	page, err := h.workspace.desktopNotifications(after)
	writeStoreResult(w, http.StatusOK, page, err)
}

func (s *store) desktopNotifications(after int64) (desktopPage, error) {
	summary, err := s.notificationSummary()
	page := desktopPage{Cursor: summary.Latest, Items: []desktopEvent{}}
	if err != nil || after < 0 || after >= summary.Latest {
		return page, err
	}
	sub, err := s.notificationSubscription("browser")
	if err != nil || !sub.Enabled {
		return page, err
	}
	feed, err := s.notificationFeed(0, after, "all")
	if err != nil {
		return page, err
	}
	page.More = feed.More
	page.Cursor = after
	err = s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		for _, item := range feed.Items {
			if next, err := nextNotificationID(ctx, tx, page.Cursor, item.ID); err != nil || !next {
				page.More = false
				return err
			}
			page.Cursor = item.ID
			event := sub.deliveryEvent(item)
			if event == "" {
				continue
			}
			result, err := tx.ExecContext(ctx, `INSERT IGNORE INTO desktop_notification_claims(notification_id) VALUES (?)`, item.ID)
			if err != nil {
				return err
			}
			changed, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if changed == 1 {
				valid, err := stillPending(ctx, tx, item)
				if err != nil {
					return err
				}
				if valid {
					page.Items = append(page.Items, desktopEvent{item.ID, event, item.Round, item.Result})
				}
			}
		}
		return nil
	})
	return page, err
}
