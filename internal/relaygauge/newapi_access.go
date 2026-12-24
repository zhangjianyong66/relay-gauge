package relaygauge

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/url"
	"slices"
	"strings"
	"time"

	"relaygauge/internal/relayprotocol"
)

type accessRequest struct {
	Provider     string `json:"provider"`
	ReuseOnly    bool   `json:"reuse_only"`
	ConnectionID int64  `json:"connection_id"`
	Address      string `json:"address"`
	Token        string `json:"access_token"`
	Force        bool   `json:"force_full"`
}

type accessView struct {
	Provider  string `json:"provider"`
	ReuseOnly bool   `json:"reuse_only,omitempty"`
	ID        int64  `json:"connection_id"`
	StationID int64  `json:"station_id"`
	Origin    string `json:"origin"`
	Verified  int64  `json:"verified_ms"`
	Issue     string `json:"issue"`
	Billing   string `json:"billing"`
}

func accessViews(ctx context.Context, tx *sql.Tx, provider string) ([]accessView, error) {
	extra := "COALESCE(a.billing,''),FALSE"
	if provider == nexoTokenBrowserSite.provider {
		extra = "'',COALESCE(a.reuse_only,FALSE)"
	}
	rows, err := tx.QueryContext(ctx, `SELECT c.id,COALESCE(c.station_id,0),c.panel_url,COALESCE(a.verified_ms,0),COALESCE(a.issue,''),`+extra+`
 FROM relay_connections c LEFT JOIN `+accessTable(provider)+` a ON a.connection_id=c.id
 WHERE c.provider=? AND (c.station_id IS NOT NULL OR a.connection_id IS NOT NULL)`, provider)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	views := []accessView{}
	for rows.Next() {
		v := accessView{Provider: accessSiteID(provider)}
		if err := rows.Scan(&v.ID, &v.StationID, &v.Origin, &v.Verified, &v.Issue, &v.Billing, &v.ReuseOnly); err != nil {
			return nil, err
		}
		views = append(views, v)
	}
	return views, rows.Err()
}

func (s *store) personalSession(ctx context.Context, c relayConnection) (session *relayprotocol.Session, issue string, err error) {
	var sealed []byte
	err = s.relayStationTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, "SELECT ciphertext,issue FROM "+accessTable(c.Provider)+" WHERE connection_id=?", c.ID).Scan(&sealed, &issue)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	raw, err := s.openRelayValue(accessKind(c.Provider), relaySessionIdentity(c), sealed)
	if err != nil {
		return nil, "", err
	}
	return relayprotocol.PersonalSession(string(raw)), issue, nil
}

func (s *store) accessIssue(ctx context.Context, c relayConnection, issue string) error {
	return s.relayStationTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE "+accessTable(c.Provider)+" SET issue=? WHERE connection_id=?", issue, c.ID)
		return err
	})
}

func (s *relayService) accessProtocol(c relayConnection) (tokenAccess, error) {
	if c.Provider == nexoTokenBrowserSite.provider {
		if !nexoTokenBrowserSite.matches(c) {
			return nil, relayConnectionChanged
		}
		transport, err := s.relayTransport(c.StationID)
		if err != nil {
			return nil, err
		}
		return relayprotocol.NewNexoTokenAccess(transport), nil
	}
	p, err := s.protocolFor("newapi", c.PanelURL, c.StationID)
	if err != nil {
		return nil, err
	}
	api, ok := p.(relayprotocol.NewAPIAccess)
	if !ok {
		return nil, relayprotocol.ErrUnsupported
	}
	return api, nil
}

type accessCooldown struct{ until int64 }

func (e *accessCooldown) Error() string { return "官网请求频率受限，请稍后重试。" }

func accessError(stage string, err error) error {
	var cooldown *accessCooldown
	if limited, _ := relayRateLimit(err); limited || errors.As(err, &cooldown) {
		return validationError("官网请求频率受限，请稍后重试。")
	}
	if errors.Is(err, relayprotocol.ErrUnauthorized) || errors.Is(err, relayprotocol.ErrRejected) {
		return validationError("访问令牌无效或权限不足，请检查「" + stage + "」。")
	}
	return validationError("无法验证「" + stage + "」，请检查官网地址、接口支持及网络连接。")
}

func (s *relayService) accessAction(ctx context.Context, action string, in accessRequest) (any, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	var c relayConnection
	var err error
	if in.ConnectionID > 0 {
		c, err = s.db.loadRelayConnection(in.ConnectionID)
		if err != nil || !supportsAccess(c.Provider) || !isBrowserRelayConnection(c) {
			return nil, validationError("请选择支持访问令牌的站点。")
		}
	} else {
		if action != "save" && action != "verify" {
			return nil, validationError("请选择已保存的连接。")
		}
		if in.Provider == nexoTokenBrowserSite.id {
			site := nexoTokenBrowserSite
			c = relayConnection{PanelURL: site.origin, BaseURL: site.gateway, Name: site.name, Provider: site.provider}
		} else {
			origin, gateway, err := relayprotocol.ImportURLs(strings.TrimSpace(in.Address))
			if err != nil || !strings.HasPrefix(origin, "https://") {
				return nil, validationError("请输入公开的 HTTPS New API 官网地址。")
			}
			u, _ := url.Parse(origin)
			c = relayConnection{PanelURL: origin, BaseURL: gateway, Name: u.Host, Provider: browserNewAPIProvider}
		}
		// Resolve the site's proxy and saved gateway before sending any credentials.
		connections, err := s.db.listRelayConnections()
		if err != nil {
			return nil, err
		}
		for _, existing := range connections {
			if existing.Provider == c.Provider && existing.StationID != 0 && existing.PanelURL == c.PanelURL {
				if c.ID != 0 {
					return nil, browserRelayStationConflict
				}
				c = existing
			}
		}
	}

	nexo := c.Provider == nexoTokenBrowserSite.provider
	if in.Provider != "" && in.Provider != accessSiteID(c.Provider) {
		return nil, validationError("访问令牌类型与站点不符。")
	}
	if nexo && in.Address != "" && strings.TrimSuffix(strings.TrimSpace(in.Address), "/") != nexoTokenBrowserSite.origin {
		return nil, validationError("NexoToken 仅支持固定官网地址。")
	}
	if !nexo && (in.ReuseOnly || strings.HasPrefix(strings.TrimSpace(in.Token), "nexo_pat_")) {
		return nil, validationError("请选择 NexoToken 全局访问令牌接入方式。")
	}
	table := accessTable(c.Provider)
	var session *relayprotocol.Session
	if action != "remove" && action != "sync" {
		token := strings.TrimSpace(in.Token)
		if token == "" && action == "verify" && in.ConnectionID > 0 {
			session, _, err = s.db.personalSession(ctx, c)
			if err != nil {
				return nil, err
			}
		} else if token != "" && len(token) <= 4096 && validAPIKey(token) && !strings.HasPrefix(token, "sk-") {
			session = relayprotocol.PersonalSession(token)
		}
		if nexo && (session == nil || !relayprotocol.ValidNexoToken(session.AccessToken)) {
			return nil, validationError("请输入 NexoToken 全局访问令牌，不能使用分组 API Key。")
		}
		if session == nil {
			return nil, validationError("请输入 New API 个人访问令牌，不能使用模型 API Key。")
		}
		ctx = s.db.pacePersonal(ctx, c.PanelURL)
		api, err := s.accessProtocol(c)
		if err != nil {
			return nil, err
		}
		failure := func(stage string, cause error) error {
			if limited, until := relayRateLimit(cause); limited {
				if _, e := s.db.browserQuota(ctx, c.PanelURL, "limited_other", until); e != nil {
					return e
				}
			}
			if action == "verify" && token == "" && (errors.Is(cause, relayprotocol.ErrUnauthorized) || errors.Is(cause, relayprotocol.ErrRejected)) {
				if e := s.db.transaction(func(ctx context.Context, tx *sql.Tx) error {
					_, e := tx.ExecContext(ctx, "UPDATE "+table+" a JOIN relay_connections c ON c.id=a.connection_id SET a.issue=? WHERE c.id=? AND c.revision=?", stage, c.ID, c.Revision)
					return e
				}); e != nil {
					return e
				}
			}
			if nexo && errors.Is(cause, relayprotocol.ErrUnavailable) {
				if limited, _ := relayRateLimit(cause); !limited {
					return validationError("NexoToken 官网读取失败，请检查网络和分组目录是否完整。")
				}
			}
			return accessError(stage, cause)
		}
		uid, err := api.Account(ctx, session)
		if err != nil {
			return nil, failure("个人资料 · 查看", err)
		}
		account := browserAccountID(accessSiteID(c.Provider), uid)
		if c.ID != 0 && account != c.AccountID {
			return nil, validationError("请使用原站点同一官网账号的访问令牌。")
		}
		if _, err = api.Groups(ctx, session); err != nil {
			return nil, failure("个人资料 · 查看", err)
		}
		if !nexo {
			if _, err = api.Keys(ctx, session, ""); err != nil {
				return nil, failure("API 密钥 · 查看", err)
			}
			if err = api.(relayprotocol.NewAPIAccess).CheckUsage(ctx, session); err != nil {
				return nil, failure("用量 · 查看", err)
			}
		}
		if action == "verify" && token != "" {
			return map[string]bool{"verified": true}, nil
		}
		if c.ID == 0 {
			site, ok := browserRelaySiteForConnection(c)
			if !ok {
				return nil, relayConnectionChanged
			}
			c, err = s.db.browserRelayConnection(browserRelayRequest{site: site, AccountID: account, OfficialAccountID: uid, StationName: c.Name})
			if err != nil {
				return nil, err
			}
		}
	}
	lock, err := s.lockRelayStation(ctx, c.ID, true)
	if err != nil {
		return nil, err
	}
	defer lock.release()
	ctx, stop := lock.stationContext(ctx)
	defer stop()
	deferred := false
	err = s.changeSharedRelaySyncContext(ctx, func(ctx context.Context, tx *sql.Tx, job *relaySyncJob) error {
		current, err := requireRelayConnectionMode(ctx, tx, c.ID, c.Revision, true)
		if err != nil {
			return err
		}
		if current.AccountID != c.AccountID || current.PanelURL != c.PanelURL || current.BaseURL != c.BaseURL {
			return relayConnectionChanged
		}
		if action == "verify" {
			if nexo {
				if _, err = tx.ExecContext(ctx, "UPDATE relay_quote_checks SET failure='', cooldown_ms=0,due_ms=0 WHERE connection_id=? AND failure='token'", c.ID); err != nil {
					return err
				}
			}
			_, err = tx.ExecContext(ctx, "UPDATE "+table+" SET verified_ms=?,issue=IF(issue IN ('个人资料 · 查看','用量 · 查看','API 密钥 · 查看'),'',issue) WHERE connection_id=?", time.Now().UnixMilli(), c.ID)
			return err
		}
		if slices.ContainsFunc(job.active, func(a relaySyncStation) bool { return a.ConnectionID == c.ID }) {
			return validationError("该站点正在同步，请完成后重试。")
		}
		if action == "sync" {
			return s.queueAccess(ctx, tx, job, c, in.Force)
		}
		if action == "remove" {
			if i := slices.IndexFunc(job.pending, func(p relayConnection) bool { return p.ID == c.ID }); i >= 0 {
				job.pending = slices.Delete(job.pending, i, i+1)
				job.Total--
				s.startQueuedRelaySync(job)
			}
			_, err = tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE connection_id=?", c.ID)
		} else {
			sealed, e := s.db.sealRelayValue(accessKind(c.Provider), relaySessionIdentity(c), []byte(session.AccessToken))
			if e != nil {
				return e
			}
			if nexo {
				_, err = tx.ExecContext(ctx, `INSERT INTO relay_nexotoken_access(connection_id,ciphertext,verified_ms,reuse_only) VALUES(?,?,?,?) AS v
 ON DUPLICATE KEY UPDATE ciphertext=v.ciphertext,verified_ms=v.verified_ms,issue='',reuse_only=v.reuse_only`, c.ID, sealed, time.Now().UnixMilli(), in.ReuseOnly)
			} else {
				_, err = tx.ExecContext(ctx, `INSERT INTO relay_newapi_access(connection_id,ciphertext,verified_ms) VALUES(?,?,?) AS v
 ON DUPLICATE KEY UPDATE ciphertext=v.ciphertext,verified_ms=v.verified_ms,issue='',billing='ready',billing_after=0`, c.ID, sealed, time.Now().UnixMilli())
			}
		}
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE relay_connections SET revision=revision+1 WHERE id=?", c.ID); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM relay_browser_progress WHERE connection_id=? AND NOT pending", c.ID); err != nil {
			return err
		}
		if nexo {
			if _, err = tx.ExecContext(ctx, "UPDATE relay_quote_checks SET failure='', due_ms=0,cooldown_ms=0,task_id='',lease_ms=0 WHERE connection_id=?", c.ID); err != nil {
				return err
			}
		}
		if !nexo && action == "save" && current.StationID != 0 {
			if err := enqueueAccessRechecks(ctx, tx, c.ID); err != nil {
				return err
			}
		}
		if action == "save" {
			c.Revision++
			if job.Status == "paused" {
				// Keep an unrelated paused browser batch intact. A queued station
				// must resume with its new credential revision and transport.
				deferred = true
				if i := slices.IndexFunc(job.pending, func(p relayConnection) bool { return p.ID == c.ID }); i >= 0 {
					c.Session, c.Personal = nil, true
					job.pending[i] = c
				}
				return nil
			}
			return s.queueAccess(ctx, tx, job, c, false)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !nexo && action == "save" {
		s.db.wakeCodexBilling()
	}
	result := map[string]any{"connection_id": c.ID, "station_id": c.StationID}
	if deferred {
		result["sync_deferred"] = true
	}
	return result, nil
}

// Single imports share the workspace execution slots. Persist the credential,
// revision and queue entry atomically, before dispatching remote work.
func (s *relayService) queueAccess(ctx context.Context, tx *sql.Tx, job *relaySyncJob, c relayConnection, force bool) error {
	var issue string
	if err := tx.QueryRowContext(ctx, "SELECT issue FROM "+accessTable(c.Provider)+" WHERE connection_id=?", c.ID).Scan(&issue); err != nil {
		return validationError("请先保存访问令牌。")
	}
	if issue != "" {
		return validationError("请在连接设置中更新访问令牌。")
	}
	if job.Status == "paused" {
		return validationError("请先继续已暂停的更新，再同步此站点。")
	}
	if job.Status != "running" {
		var id [12]byte
		if _, err := rand.Read(id[:]); err != nil {
			return err
		}
		*job = relaySyncJob{ID: hex.EncodeToString(id[:]), Status: "running", UpdatedAt: job.now(), clock: job.clock, shared: true, serverOwners: map[int64]string{}, Results: []relaySyncResult{}}
	}
	if job.RetryStationID != 0 {
		return validationError("请等待本次重试结束。")
	}
	c.Session = nil
	c.Personal = true
	if force {
		if _, err := tx.ExecContext(ctx, "DELETE FROM relay_browser_progress WHERE connection_id=?", c.ID); err != nil {
			return err
		}
	}
	if i := slices.IndexFunc(job.pending, func(p relayConnection) bool { return p.ID == c.ID }); i >= 0 {
		job.pending[i] = c
	} else {
		job.pending = append(job.pending, c)
		job.Total++
	}
	s.startQueuedRelaySync(job)
	return nil
}

func (s *store) pacePersonal(ctx context.Context, origin string) context.Context {
	return relayprotocol.WithRequestPacing(ctx, func(ctx context.Context, path string) error {
		action := "read"
		if path == "/v1/models" {
			action = "models"
		}
		for {
			until, err := s.browserQuota(ctx, origin, action, 0)
			if err != nil || until == 0 {
				return err
			}
			delay := time.Until(time.UnixMilli(until))
			if delay > 2*time.Second {
				return &accessCooldown{until: until}
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
		}
	})
}
