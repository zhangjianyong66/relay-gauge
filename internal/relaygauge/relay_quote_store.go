package relaygauge

import (
	"context"
	"database/sql"
	"encoding/hex"
	"regexp"
	"time"

	"relaygauge/internal/responses"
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

func (s *store) readQuoteStatus(ctx context.Context, tx *sql.Tx, c relayConnection, now int64) (quoteStatus, error) {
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
	q.Deviation = s.hasQuoteHint(c, q.Checked) && !q.Overdue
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
			q, err := s.readQuoteStatus(ctx, tx, c, now)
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

// One volatile reminder per station. The existing shared quote lease and
// cooldown serialize checks across workspaces; no per-request SQL or wake-up.
type quoteHint struct {
	connection, captured int64
	account              string
}

var quoteDecimal = regexp.MustCompile(`^[0-9]{1,10}(\.[0-9]{1,8})?$`)

func (s *store) observeQuote(r responses.RequestRecord) {
	q, e := r.CostSnapshot, r.QuoteEvidence
	if !e.Verified || e.Basis != responses.AccountGroupRate || q.QuoteCapturedAt.IsZero() ||
		q.Provider == "" || q.Provider != e.Provider || q.ConnectionID <= 0 || q.ConnectionID != e.ConnectionID ||
		q.StationID <= 0 || q.StationID != r.StationID || q.StationID != e.StationID ||
		q.AccountIDHash == "" || q.AccountIDHash != e.AccountIDHash ||
		r.GroupID <= 0 || q.RemoteGroupID == "" || q.RemoteGroupID != e.RemoteGroupID ||
		q.GroupMultiplier == nil || !quoteDecimal.MatchString(*q.GroupMultiplier) || !quoteDecimal.MatchString(e.Multiplier) {
		return
	}
	quoted, _ := requestDecimal(q.GroupMultiplier)
	observed, _ := requestDecimal(&e.Multiplier)
	if quoted.Cmp(observed) == 0 {
		return
	}
	s.quoteHintMu.Lock()
	defer s.quoteHintMu.Unlock()
	if s.quoteHints == nil {
		s.quoteHints = make(map[int64]quoteHint)
	}
	if at := q.QuoteCapturedAt.UnixMilli(); at > s.quoteHints[q.StationID].captured {
		s.quoteHints[q.StationID] = quoteHint{connection: q.ConnectionID, captured: at, account: q.AccountIDHash}
	}
}

func (s *store) hasQuoteHint(c relayConnection, checked int64) bool {
	s.quoteHintMu.Lock()
	defer s.quoteHintMu.Unlock()
	hint, ok := s.quoteHints[c.StationID]
	if !ok {
		return false
	}
	identity := relayIdentity(c.Provider, c.PanelURL, c.AccountID)
	if hint.captured <= checked || hint.connection != c.ID || hint.account != hex.EncodeToString(identity[:]) {
		delete(s.quoteHints, c.StationID)
		return false
	}
	return true
}
