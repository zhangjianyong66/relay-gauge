package modelcheck

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"
)

const (
	quoteInterval  = int64(6 * time.Hour / time.Millisecond)
	quoteCooldown  = int64(30 * time.Minute / time.Millisecond)
	quoteLease     = 2 * time.Minute
	quoteChecksDDL = `CREATE TABLE IF NOT EXISTS relay_quote_checks (
 connection_id BIGINT PRIMARY KEY, revision BIGINT NOT NULL, checked_ms BIGINT NOT NULL DEFAULT 0,
 due_ms BIGINT NOT NULL DEFAULT 0, cooldown_ms BIGINT NOT NULL DEFAULT 0,
 reason VARCHAR(24) NOT NULL, failure VARCHAR(40) NOT NULL DEFAULT '',
 task_id CHAR(32) NOT NULL DEFAULT '', lease_ms BIGINT NOT NULL DEFAULT 0,
 changed INT NOT NULL DEFAULT 0, verified INT NOT NULL DEFAULT 0
 ) ENGINE=InnoDB`
	quoteChangesDDL = `CREATE TABLE IF NOT EXISTS relay_quote_changes (
 id BIGINT AUTO_INCREMENT PRIMARY KEY, connection_id BIGINT NOT NULL, group_id BIGINT NOT NULL,
 previous DECIMAL(18,8), multiplier DECIMAL(18,8) NOT NULL,
 source VARCHAR(24) NOT NULL, updated_at DATETIME(6) NOT NULL,
 KEY quote_history(connection_id,id)
 ) ENGINE=InnoDB`
	quoteClock = "CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS SIGNED)"
)

// Both full sync and read-only checks use the same transaction as station_groups.
func saveRelayQuote(ctx context.Context, tx *sql.Tx, conn, group int64, value float64, source string) (bool, error) {
	var old sql.NullFloat64
	if err := tx.QueryRowContext(ctx, "SELECT (SELECT multiplier FROM relay_group_quotes WHERE group_id=? FOR UPDATE)", group).Scan(&old); err != nil {
		return false, err
	}
	changed := !old.Valid || old.Float64 != value
	if changed {
		if _, err := tx.ExecContext(ctx, `INSERT INTO relay_quote_changes(connection_id,group_id,previous,multiplier,source,updated_at)
  VALUES(?,?,?,?,?,UTC_TIMESTAMP(6))`, conn, group, old, value, source); err != nil {
			return false, err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO relay_group_quotes(group_id,multiplier) VALUES (?,?)
 ON DUPLICATE KEY UPDATE multiplier=VALUES(multiplier)`, group, value); err != nil {
		return false, err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO relay_quote_times(group_id,multiplier,updated_at)
 VALUES (?,?,UTC_TIMESTAMP(6)) ON DUPLICATE KEY UPDATE multiplier=VALUES(multiplier),updated_at=VALUES(updated_at)`, group, value)
	return changed, err
}

func saveFullSyncQuote(ctx context.Context, tx *sql.Tx, c relayConnection, group int64, value float64) error {
	changed, err := saveRelayQuote(ctx, tx, c.ID, group, value, "sync")
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO relay_quote_checks(connection_id,revision,checked_ms,due_ms,cooldown_ms,reason,verified,changed)
 VALUES(?,?,`+quoteClock+`,`+quoteClock+`+?,`+quoteClock+`+?,'sync',1,?)
 ON DUPLICATE KEY UPDATE revision=VALUES(revision),checked_ms=VALUES(checked_ms),due_ms=VALUES(due_ms),
 cooldown_ms=VALUES(cooldown_ms),reason='sync',failure='',task_id='',lease_ms=0,verified=1,changed=VALUES(changed)`,
		c.ID, c.Revision, quoteInterval, quoteCooldown, changed)
	return err
}

type quoteStatus struct {
	relaySyncBrowserTask
	Personal   bool         `json:"personal"`
	Checked    int64        `json:"checked_ms"`
	Due        int64        `json:"due_ms"`
	Cooldown   int64        `json:"cooldown_ms"`
	Reason     string       `json:"reason"`
	Failure    string       `json:"failure,omitempty"`
	Running    bool         `json:"running"`
	Deviation  bool         `json:"deviation"`
	Ready      bool         `json:"ready"`
	Overdue    bool         `json:"overdue"`
	Changed    int          `json:"changed"`
	Verified   int          `json:"verified"`
	LastChange *quoteChange `json:"last_change,omitempty"`
}
type quoteChange struct {
	GroupID    int64   `json:"group_id"`
	Name       string  `json:"name"`
	Previous   float64 `json:"previous"`
	Multiplier float64 `json:"multiplier"`
	At         int64   `json:"at_ms"`
	Source     string  `json:"source"`
}

func readQuoteStatus(ctx context.Context, tx *sql.Tx, c relayConnection, now int64) (quoteStatus, error) {
	site, _ := browserRelaySiteForConnection(c)
	q := quoteStatus{relaySyncBrowserTask: relaySyncBrowserTask{ConnectionID: c.ID, StationID: c.StationID, StationName: c.Name, SiteID: site.id, Origin: site.origin}, Personal: c.Personal}
	var lease, rev int64
	var issue string
	err := tx.QueryRowContext(ctx, `SELECT IFNULL(q.revision,0),IFNULL(q.checked_ms,t.latest),IFNULL(q.due_ms,0),
 IFNULL(q.cooldown_ms,0),IFNULL(q.reason,''),IFNULL(q.failure,''),IFNULL(q.lease_ms,0),IFNULL(q.changed,0),IFNULL(q.verified,0),IFNULL(a.issue,'')
 FROM (SELECT COALESCE(MAX(TIMESTAMPDIFF(MICROSECOND,'1970-01-01',t.updated_at)) DIV 1000,0) latest
 FROM relay_group_bindings b JOIN relay_quote_times t ON t.group_id=b.group_id WHERE b.connection_id=?) t
 LEFT JOIN relay_quote_checks q ON q.connection_id=? LEFT JOIN `+accessTable(c.Provider)+` a ON a.connection_id=?`, c.ID, c.ID, c.ID).
		Scan(&rev, &q.Checked, &q.Due, &q.Cooldown, &q.Reason, &q.Failure, &lease, &q.Changed, &q.Verified, &issue)
	if err != nil {
		return q, err
	}
	if q.Due == 0 && q.Checked > 0 {
		q.Due = q.Checked + quoteInterval
		q.Cooldown = q.Checked + quoteCooldown
	}
	if rev != c.Revision || q.Failure == "token" && issue == "" {
		q.Failure = ""
	}
	if issue != "" {
		q.Failure = "token"
	}
	q.Running = lease > now
	q.Overdue = q.Checked == 0 || q.Checked+quoteInterval <= now
	if !q.Overdue {
		q.Deviation, err = quoteDeviation(ctx, tx, c.ID, q.Checked)
		if err != nil {
			return q, err
		}
	}
	paused := q.Failure == "token" || q.Failure == "login_required" || q.Failure == "permission_required" || q.Failure == "account_changed" ||
		q.Failure == "device_verification_required" || q.Failure == "site_permission_denied"
	q.Ready = !paused && !q.Running && now >= q.Cooldown && (q.Due <= now || q.Deviation)
	return q, nil
}

func (s *store) quoteStatuses() ([]quoteStatus, error) {
	result := []quoteStatus{}
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var now int64
		if err := tx.QueryRowContext(ctx, "SELECT "+quoteClock).Scan(&now); err != nil {
			return err
		}
		connections, err := listRelaySyncConnections(ctx, tx)
		if err != nil {
			return err
		}
		for _, c := range connections {
			if _, ok := browserRelaySiteForConnection(c); !ok {
				continue
			}
			q, err := readQuoteStatus(ctx, tx, c, now)
			if err != nil {
				return err
			}
			var change quoteChange
			err = tx.QueryRowContext(ctx, `SELECT h.group_id,g.name,h.previous,h.multiplier,TIMESTAMPDIFF(MICROSECOND,'1970-01-01',h.updated_at) DIV 1000,h.source
 FROM relay_quote_changes h JOIN station_groups g ON g.id=h.group_id WHERE h.connection_id=? AND h.previous IS NOT NULL ORDER BY h.id DESC LIMIT 1`, c.ID).
				Scan(&change.GroupID, &change.Name, &change.Previous, &change.Multiplier, &change.At, &change.Source)
			if err == nil {
				q.LastChange = &change
			} else if err != sql.ErrNoRows {
				return err
			}
			result = append(result, q)
		}
		return nil
	})
	return result, err
}

// Compare only the newest three comparable requests per binding. Billing arrival
// order must never make an old sample newer than a normal request or a check.
func quoteDeviation(ctx context.Context, tx *sql.Tx, conn, checked int64) (bool, error) {
	rows, err := tx.QueryContext(ctx, `WITH comparable AS (
 SELECT r.group_id,e.basis,b.amount,b.currency,
  ROW_NUMBER() OVER(PARTITION BY r.group_id ORDER BY r.started_at DESC,r.id DESC) AS newest
 FROM relay_group_bindings g JOIN relay_connections c ON c.id=g.connection_id
 JOIN relay_quote_times t ON t.group_id=g.group_id
 JOIN codex_relay_requests r ON r.group_id=g.group_id
 JOIN codex_relay_request_costs f ON f.request_id=r.id AND f.connection_id=g.connection_id
 JOIN codex_cache_estimates e ON e.request_id=r.id
 JOIN codex_relay_request_details d ON d.request_id=r.id
 JOIN codex_relay_billing b ON b.request_id=r.id
 LEFT JOIN codex_relay_billing_metadata m ON m.request_id=r.id
 WHERE g.connection_id=? AND r.status='success' AND r.started_at>? AND r.started_at>t.updated_at
 AND f.quote_captured_at>t.updated_at AND f.group_multiplier=t.multiplier
 AND BINARY g.remote_id=BINARY f.remote_group_id AND HEX(c.identity_hash)=UPPER(f.account_id_hash)
 AND d.cached_tokens BETWEEN 0 AND d.input_tokens AND d.output_tokens>=0
 AND b.status='matched' AND COALESCE(b.reason,'')='' AND b.currency=f.currency AND b.currency='USD'
 AND b.amount IS NOT NULL AND COALESCE(m.billing_request_id,m.detail_id,b.billing_id) IS NOT NULL AND b.connection_id=f.connection_id AND LOWER(b.account_id_hash)=LOWER(f.account_id_hash)
 )
 SELECT group_id,basis,amount,currency FROM comparable WHERE newest<=3 ORDER BY group_id,newest`, conn, time.UnixMilli(checked).UTC().Format("2006-01-02 15:04:05.000"))
	if err != nil {
		return false, err
	}
	defer rows.Close()
	streak := map[int64]int{}
	for rows.Next() {
		var group int64
		var raw []byte
		var amount, currency string
		if err := rows.Scan(&group, &raw, &amount, &currency); err != nil {
			return false, err
		}
		if streak[group] == 4 {
			continue
		}
		var b estimateBasis
		if json.Unmarshal(raw, &b) != nil || b.Version != 2 || b.Warning != "" || b.Quote == nil || b.InputPrice == "" || b.OutputPrice == "" {
			continue
		}
		b.CheckQuote, b.Percent = false, ""
		b.compare(codexRequestBilling{Status: "matched", Amount: &amount, Currency: &currency}, currency)
		if b.Percent == "" {
			// A matched zero-cost row has no meaningful relative deviation and
			// breaks the consecutive-sample streak.
			streak[group] = 4
			continue
		}
		dir := 1
		if strings.HasPrefix(b.Difference, "-") {
			dir = -1
		}
		if !b.CheckQuote || streak[group]*dir < 0 {
			streak[group] = 4
			continue
		}
		streak[group] += dir
		if streak[group]*dir == 3 {
			return true, nil
		}
	}
	return false, rows.Err()
}
