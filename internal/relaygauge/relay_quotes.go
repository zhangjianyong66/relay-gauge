package relaygauge

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"slices"
	"time"

	"relaygauge/internal/relayprotocol"
)

type quoteRequest struct {
	ConnectionID int64 `json:"connection_id"`
	StationID    int64 `json:"station_id,omitempty"` // explicit manual check
}
type quoteResult struct {
	ConnectionID      int64               `json:"connection_id"`
	TaskID            string              `json:"task_id"`
	AccountID         string              `json:"account_id"`
	OfficialAccountID string              `json:"official_account_id"`
	Groups            []browserRelayGroup `json:"groups"`
	Failure           string              `json:"failure"`
	RetryUntil        int64               `json:"retry_until"`
	quotaRecorded     bool                `json:"-"`
}
type quoteTask struct {
	relaySyncBrowserTask
	TaskID string `json:"task_id"`
	Reason string `json:"reason"`
}
type quoteOutcome struct {
	Task     *quoteTask `json:"task,omitempty"`
	Failure  string     `json:"failure,omitempty"`
	Verified int        `json:"verified"`
	Changed  int        `json:"changed"`
	Missing  []string   `json:"missing,omitempty"`
	Cooldown int64      `json:"cooldown_ms,omitempty"`
}

func (r quoteResult) key() browserStationKey {
	return browserStationKey{jobID: "quote", owner: r.TaskID, connectionID: r.ConnectionID}
}

func (s *relayService) startQuote(ctx context.Context, in quoteRequest, session string, personal bool) (quoteOutcome, error) {
	var out quoteOutcome
	if in.ConnectionID <= 0 || in.StationID < 0 {
		return out, validationError("请选择需要核价的连接。")
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	r := quoteResult{ConnectionID: in.ConnectionID, TaskID: hex.EncodeToString(nonce[:])}
	key := r.key()
	ok, err := s.renewBrowserStation(key, session)
	if err != nil || !ok {
		return out, err
	}
	keep := false
	defer func() {
		if !keep {
			s.releaseBrowserStation(key, session)
		}
	}()
	ctx, release, err := s.useBrowserStation(ctx, key, session)
	if err != nil {
		return out, err
	}
	defer release()
	var conn relayConnection
	// Serialize the capacity check across workspaces, then commit before any network call.
	err = s.db.relayStationTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var state []byte
		var now int64
		if err := tx.QueryRowContext(ctx, "SELECT state,"+quoteClock+" FROM relay_sync_batch WHERE id=1 FOR UPDATE").Scan(&state, &now); err != nil {
			return err
		}
		job, err := loadSharedRelaySync(state, time.UnixMilli(now))
		if err != nil {
			return err
		}
		// A paused browser sync still has expired work in active. It does not
		// own the site, so only a live full sync has priority over quote checks.
		if job.Status == "running" && (slices.ContainsFunc(job.active, func(a relaySyncStation) bool { return a.ConnectionID == in.ConnectionID }) ||
			slices.ContainsFunc(job.pending, func(p relayConnection) bool { return p.ID == in.ConnectionID })) {
			return nil
		}
		var count int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM relay_quote_checks WHERE lease_ms>?", now).Scan(&count); err != nil {
			return err
		}
		if count >= 2 {
			return nil
		}
		connections, err := listRelaySyncConnections(ctx, tx)
		if err != nil {
			return err
		}
		for _, c := range connections {
			if c.ID == in.ConnectionID {
				conn = c
				break
			}
		}
		if _, ok := browserRelaySiteForConnection(conn); !ok || conn.Personal != personal || in.StationID != 0 && conn.StationID != in.StationID {
			return relayConnectionChanged
		}
		q, err := s.db.readQuoteStatus(ctx, tx, conn, now)
		if err != nil {
			return err
		}
		if q.Failure == "token" {
			out.Failure = "token"
			return nil
		}
		if q.Running || in.StationID == 0 && !q.Ready {
			return nil
		}
		reason := "periodic"
		if q.Deviation {
			reason = "deviation"
		}
		if in.StationID != 0 {
			reason = "manual"
		}
		out.Task = &quoteTask{relaySyncBrowserTask: q.relaySyncBrowserTask, TaskID: r.TaskID, Reason: reason}
		_, err = tx.ExecContext(ctx, `INSERT INTO relay_quote_checks(connection_id,revision,checked_ms,due_ms,cooldown_ms,reason,task_id,lease_ms)
 VALUES(?,?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE revision=VALUES(revision),reason=VALUES(reason),
 failure='',task_id=VALUES(task_id),lease_ms=VALUES(lease_ms)`, conn.ID, conn.Revision, q.Checked, q.Due, q.Cooldown, reason, r.TaskID, now+quoteLease.Milliseconds())
		return err
	})
	if err != nil || out.Task == nil {
		return out, err
	}
	until, err := s.db.browserQuota(ctx, conn.PanelURL, "check", 0)
	switch {
	case err != nil:
		r.Failure = "unavailable"
	case until > 0:
		r.Failure = "rate_limited"
		r.RetryUntil = until
		r.quotaRecorded = true // The shared limiter already owns this cooldown.
	case !personal:
		keep = true
		return out, nil
	default:
		remote, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		s.personalQuotes(remote, conn, &r)
	}
	return s.saveQuoteResult(ctx, r, personal)
}

func (s *relayService) personalQuotes(ctx context.Context, c relayConnection, r *quoteResult) {
	r.Failure = "unavailable"
	session, issue, err := s.db.personalSession(ctx, c)
	if err != nil {
		return
	}
	if session == nil || issue != "" {
		r.Failure = "token"
		return
	}
	api, err := s.accessProtocol(c)
	if err != nil {
		return
	}
	ctx = s.db.pacePersonal(ctx, c.PanelURL)
	uid, err := api.Account(ctx, session)
	if err == nil && browserAccountID(accessSiteID(c.Provider), uid) != c.AccountID {
		err = relayprotocol.ErrUnauthorized
	}
	var groups []relayprotocol.Group
	if err == nil {
		groups, err = api.Groups(ctx, session)
	}
	if err != nil {
		var cooldown *accessCooldown
		if errors.Is(err, relayprotocol.ErrUnauthorized) || errors.Is(err, relayprotocol.ErrRejected) {
			r.Failure = "token"
		} else if errors.As(err, &cooldown) {
			r.Failure = "rate_limited"
			r.RetryUntil = cooldown.until
		} else if limited, until := relayRateLimit(err); limited {
			r.Failure = "rate_limited"
			r.RetryUntil = until
		}
		return
	}
	r.Failure = ""
	r.AccountID = c.AccountID
	r.OfficialAccountID = uid
	r.Groups = []browserRelayGroup{}
	for _, g := range groups {
		if g.Ineligible {
			continue
		}
		group := browserRelayGroup{ID: g.ID, OfficialID: g.ID, Name: g.ID}
		if !g.MultiplierMissing {
			group.Multiplier = &g.Multiplier
		}
		r.Groups = append(r.Groups, group)
	}
}

func (s *relayService) finishQuote(ctx context.Context, r quoteResult, session string) (quoteOutcome, error) {
	if len(r.TaskID) != 32 || r.ConnectionID <= 0 {
		return quoteOutcome{}, validationError("核价任务无效。")
	}
	key := r.key()
	ctx, release, err := s.useBrowserStation(ctx, key, session)
	if err != nil {
		return quoteOutcome{}, validationError("核价任务已过期，请重新核价。")
	}
	defer s.releaseBrowserStation(key, session)
	defer release()
	return s.saveQuoteResult(ctx, r, false)
}

func (s *relayService) saveQuoteResult(ctx context.Context, r quoteResult, personal bool) (quoteOutcome, error) {
	var out quoteOutcome
	origin := ""
	err := s.db.workbenchWrite(ctx, configChanged, func(ctx context.Context, tx *sql.Tx) error {
		var rev, now int64
		var reason string
		if err := tx.QueryRowContext(ctx, `SELECT revision,reason,`+quoteClock+` FROM relay_quote_checks WHERE connection_id=?
 AND task_id=? AND lease_ms>`+quoteClock+` FOR UPDATE`, r.ConnectionID, r.TaskID).Scan(&rev, &reason, &now); err != nil {
			if err == sql.ErrNoRows {
				return validationError("核价任务已过期，请重新核价。")
			}
			return err
		}
		c, err := requireRelayConnectionMode(ctx, tx, r.ConnectionID, rev, true)
		if err != nil {
			return err
		}
		var hasAccess bool
		if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM "+accessTable(c.Provider)+" WHERE connection_id=?)", c.ID).Scan(&hasAccess); err != nil {
			return err
		}
		if hasAccess != personal {
			return relayConnectionChanged
		}
		origin = c.PanelURL
		cooldown := now + quoteCooldown
		switch r.Failure {
		case "":
			out, err = applyQuoteGroups(ctx, tx, c, r, reason)
			if err != nil {
				return err
			}
		case "login_required", "permission_required", "account_changed", "site_incompatible", "missing_quote",
			"site_permission_denied", "device_verification_required", "not_ready", "site_timeout":
			out.Failure = r.Failure
		case "token":
			if !personal {
				return relayConnectionChanged
			}
			out.Failure = "token"
			if _, err = tx.ExecContext(ctx, "UPDATE "+accessTable(c.Provider)+" SET issue='个人资料 · 查看' WHERE connection_id=?", c.ID); err != nil {
				return err
			}
		case "rate_limited":
			out.Failure = r.Failure
			cooldown = max(cooldown, min(r.RetryUntil, now+int64(24*time.Hour/time.Millisecond)))
		default:
			out.Failure = "unavailable"
		}
		if len(out.Missing) > 0 {
			out.Cooldown = cooldown
		}
		due := cooldown
		if out.Verified > 0 {
			due = now + quoteInterval
		}
		_, err = tx.ExecContext(ctx, `UPDATE relay_quote_checks SET checked_ms=IF(?>0,?,checked_ms),due_ms=?,cooldown_ms=?,
  task_id='',lease_ms=0,changed=?,verified=?,failure=? WHERE connection_id=?`, out.Verified, now, due, cooldown, out.Changed, out.Verified, out.Failure, c.ID)
		return err
	})
	if err == nil && r.Failure == "rate_limited" && !r.quotaRecorded && origin != "" {
		if _, err = s.db.browserQuota(ctx, origin, "limited_other", r.RetryUntil); err != nil {
			return quoteOutcome{}, err
		}
	}
	return out, err
}

func applyQuoteGroups(ctx context.Context, tx *sql.Tx, c relayConnection, r quoteResult, source string) (quoteOutcome, error) {
	var out quoteOutcome
	site, ok := browserRelaySiteForConnection(c)
	if !ok || c.AccountID != r.AccountID {
		return quoteOutcome{Failure: "account_changed"}, nil
	}
	for i, g := range r.Groups {
		if g.Multiplier != nil && validateMultiplier(*g.Multiplier) != nil {
			r.Groups[i].Multiplier = nil
		}
	}
	input := browserRelayRequest{site: site, StationName: c.Name, AccountID: r.AccountID, OfficialAccountID: r.OfficialAccountID, Groups: r.Groups, Keys: []browserRelayKey{}}
	if _, err := input.validate(); err != nil {
		return quoteOutcome{Failure: "site_incompatible"}, nil
	}
	prices := map[string]float64{}
	for _, g := range r.Groups {
		if g.OfficialID != "" && g.Multiplier != nil {
			prices[g.bindingID(c)] = *g.Multiplier
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT b.group_id,b.remote_id,g.name FROM relay_group_bindings b JOIN station_groups g ON g.id=b.group_id
 WHERE b.connection_id=? AND g.station_id=? AND b.stable_id=1 AND b.unavailable=0 ORDER BY b.group_id FOR UPDATE`, c.ID, c.StationID)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	type binding struct {
		id           int64
		remote, name string
	}
	var bindings []binding
	for rows.Next() {
		var b binding
		if err = rows.Scan(&b.id, &b.remote, &b.name); err != nil {
			return out, err
		}
		bindings = append(bindings, b)
	}
	if err = rows.Err(); err != nil {
		return out, err
	}
	for _, b := range bindings {
		v, ok := prices[b.remote]
		if !ok {
			out.Missing = append(out.Missing, b.name)
			continue
		}
		if _, err = tx.ExecContext(ctx, "UPDATE station_groups SET multiplier=? WHERE id=?", v, b.id); err != nil {
			return out, err
		}
		changed, err := saveRelayQuote(ctx, tx, c.ID, b.id, v, source)
		if err != nil {
			return out, err
		}
		out.Verified++
		if changed {
			out.Changed++
		}
	}
	if out.Verified == 0 || out.Verified < len(bindings) {
		out.Failure = "missing_quote"
	}
	return out, nil
}
