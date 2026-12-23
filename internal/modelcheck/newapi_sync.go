package modelcheck

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"modelcheck/internal/relayprotocol"
)

type accessRun struct {
	*relayService
	conn      relayConnection
	api       tokenAccess
	reuseOnly bool
	gateway   relayprotocol.Protocol
	session   *relayprotocol.Session
	input     browserRelayRequest
	groups    map[string]browserRelayGroup
	keys      map[string][]relayprotocol.Key
	progress  browserProgress
	model     string
	results   []relaySyncResult
	until     int64
	stage     string
}

func (s *relayService) runAccessSync(job string, c relayConnection) {
	r := &accessRun{relayService: s, conn: c, stage: "个人资料 · 查看"}
	err := r.execute()
	if s.db.ctx.Err() != nil {
		return
	}
	if err != nil {
		r.until = 0
		msg, code := relayGroupError(err)
		if errors.Is(err, relayprotocol.ErrUnauthorized) {
			msg = accessError(r.stage, err).Error()
			code = "access_required"
		}
		r.results = append(r.results, relaySyncResult{Kind: "station", Status: "failed", Code: code, Message: msg, Error: msg})
	}
	for i := range r.results {
		result := &r.results[i]
		result.ConnectionID = c.ID
		result.StationName = c.Name
	}
	err = s.changeSharedRelaySync(func(ctx context.Context, tx *sql.Tx, j *relaySyncJob) error {
		if j.ID != job || j.serverOwners[c.ID] != s.db.instanceID {
			return nil
		}
		for i, a := range j.active {
			if a.ConnectionID == c.ID {
				j.active[i].StationID = r.conn.StationID
			}
		}
		if r.until > 0 {
			delete(j.servers, c.ID)
			delete(j.serverOwners, c.ID)
			j.active = slices.DeleteFunc(j.active, func(a relaySyncStation) bool { return a.ConnectionID == c.ID })
			r.conn.ResumeAt = r.until
			j.pending = append(j.pending, r.conn)
			s.startQueuedRelaySync(j)
		} else {
			s.finishRelaySyncStation(j, c.ID, r.results)
		}
		return nil
	})
	if err != nil {
		s.finishSharedRelaySyncStation(job, c.ID, []relaySyncResult{{Kind: "station", Status: "failed", Message: "保存同步结果失败。"}})
		return
	}
	if r.until > 0 {
		time.AfterFunc(time.Until(time.UnixMilli(r.until))+time.Millisecond*100, func() {
			if s.db.ctx.Err() == nil {
				_ = s.changeSharedRelaySync(func(context.Context, *sql.Tx, *relaySyncJob) error { return nil })
			}
		})
	}
}

func (r *accessRun) execute() error {
	ctx, cancel := context.WithTimeout(r.db.ctx, 5*time.Minute)
	defer cancel()
	lock, err := r.lockRelayStation(ctx, r.conn.ID, true)
	if err != nil {
		return err
	}
	defer lock.release()
	ctx, stop := lock.stationContext(ctx)
	defer stop()
	current, err := r.db.loadRelayConnection(r.conn.ID)
	if err != nil {
		return err
	}
	if current.Revision != r.conn.Revision || current.Provider != r.conn.Provider || !supportsAccess(current.Provider) {
		return relayConnectionChanged
	}
	issue := ""
	r.session, issue, err = r.db.personalSession(ctx, current)
	if err != nil {
		return err
	}
	if r.session == nil || issue != "" {
		return validationError("请在连接设置中更新访问令牌。")
	}
	if current.Provider == nexoTokenBrowserSite.provider {
		if err = r.db.relayStationTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
			return tx.QueryRowContext(ctx, "SELECT reuse_only FROM relay_nexotoken_access WHERE connection_id=?", current.ID).Scan(&r.reuseOnly)
		}); err != nil {
			return err
		}
	}
	r.api, err = r.accessProtocol(current)
	if err != nil {
		return err
	}
	r.gateway, err = r.protocolFor("newapi", r.conn.BaseURL, r.conn.StationID)
	if err != nil {
		return err
	}
	r.until, err = r.db.browserQuota(ctx, current.PanelURL, "check", 0)
	if err != nil || r.until > 0 {
		return err
	}
	err = r.sync(r.db.pacePersonal(ctx, current.PanelURL))
	var cooldown *accessCooldown
	if errors.As(err, &cooldown) {
		r.until = cooldown.until
		return nil
	}
	if errors.Is(err, relayprotocol.ErrUnauthorized) || errors.Is(err, relayprotocol.ErrRejected) && r.stage == "个人资料 · 查看" {
		if e := r.db.accessIssue(ctx, current, r.stage); e != nil {
			return e
		}
		return relayprotocol.ErrUnauthorized
	} else if limited, until := relayRateLimit(err); limited {
		deadline, e := r.db.browserQuota(ctx, current.PanelURL, "limited_other", until)
		if e != nil {
			return e
		}
		if r.conn.Recoveries >= 3 {
			r.results = append(r.results, relaySyncResult{Kind: "station", Status: "rate_limited", RetryUntil: deadline, Message: "官网限流，请稍后继续同步。"})
			return nil
		}
		if r.progress.Run != "" {
			r.progress.Limited = true
			if e := r.db.saveBrowserProgress(ctx, current.ID, r.progress, deadline); e != nil {
				return e
			}
		}
		r.conn.Recoveries++
		r.until = deadline
		return nil
	}
	return err
}

func (r *accessRun) readKeys(ctx context.Context) error {
	r.stage = "API 密钥 · 查看"
	keys, err := r.api.Keys(ctx, r.session, "")
	if err != nil {
		return err
	}
	r.input.Keys = []browserRelayKey{}
	for _, k := range keys {
		if relayprotocol.IsDedicatedKey(k.Name) {
			r.input.Keys = append(r.input.Keys, browserRelayKey{ID: k.ID, Name: k.Name, GroupID: k.GroupID, Usable: &k.Usable})
		}
	}
	r.keys, err = r.input.validate()
	return err
}

func (r *accessRun) sync(ctx context.Context) error {
	c := r.conn
	uid, err := r.api.Account(ctx, r.session)
	if err != nil {
		return err
	}
	if browserAccountID(accessSiteID(c.Provider), uid) != c.AccountID {
		return relayprotocol.ErrUnauthorized
	}
	site, ok := browserRelaySiteForConnection(c)
	if !ok {
		return relayConnectionChanged
	}
	r.input = browserRelayRequest{site: site, SiteID: site.id, StationOwner: "server", Mode: "work", personal: true, AccountID: c.AccountID, OfficialAccountID: uid, StationName: c.Name, Groups: []browserRelayGroup{}}
	groups, err := r.api.Groups(ctx, r.session)
	if err != nil {
		return err
	}
	r.groups = map[string]browserRelayGroup{}
	for _, g := range groups {
		g.Name = strings.TrimSpace(g.Name)
		if !validBrowserRelayID(g.Name) || validateGroupText("分组名称", g.Name) != nil {
			g.Name = g.ID
		}
		group := browserRelayGroup{ID: g.ID, OfficialID: g.ID, Name: g.Name}
		if !g.MultiplierMissing {
			group.Multiplier = &g.Multiplier
		}
		r.input.PresentGroups = append(r.input.PresentGroups, browserRelayPresentGroup{ID: g.ID, OfficialID: g.ID, Name: g.Name})
		if !g.Ineligible {
			r.input.Groups = append(r.input.Groups, group)
			r.groups[g.ID] = group
		}
	}
	r.input.reuseOnly = r.reuseOnly
	if err = r.readKeys(ctx); err != nil {
		if site != nexoTokenBrowserSite || !errors.Is(err, relayprotocol.ErrRejected) {
			return err
		}
		r.input.reuseOnly, r.input.keyListDenied = true, true
		r.input.Keys = []browserRelayKey{}
		r.keys, err = r.input.validate()
		if err != nil {
			return err
		}
	}
	r.model, err = r.db.loadDefaultGPTModel()
	if err != nil {
		return err
	}
	r.progress, err = r.db.loadBrowserProgress(ctx, c.ID)
	if err != nil {
		return err
	}
	var plan browserRelayResponse
	if err = r.db.browserPlan(ctx, c, r.input, r.keys, &r.progress, &plan); err != nil {
		return err
	}
	r.input.Run = r.progress.Run
	for _, result := range plan.Results {
		r.add(result)
	}
	var reveal []relayprotocol.Key
	var create []browserRelayCreate
	for _, id := range plan.Order {
		g := r.groups[id]
		if err := r.markGroup(ctx, g, "核验专用 Key"); err != nil {
			return err
		}
		// Do not start a pending key operation before its quota slot. A paced
		// continuation would mistake an unsent creation for an uncertain one.
		if site == nexoTokenBrowserSite && !r.input.reuseOnly && !slices.ContainsFunc(r.keys[id], func(k relayprotocol.Key) bool { return k.Usable }) {
			create = append(create, browserRelayCreate{GroupID: id})
			continue
		}
		_, p, e := r.browserRelayGroup(ctx, r.conn, nil, g, r.keys[id], r.model, r.input)
		if e != nil {
			if err := r.failure(ctx, g, e); err != nil {
				return err
			}
			continue
		}
		if p == nil {
			e = r.saveGroup(ctx, g, nil)
			if errors.Is(e, relayprotocol.ErrModelKeyRejected) && !r.input.reuseOnly {
				request := r.input
				request.Mode = "refresh"
				_, p, e = r.browserRelayGroup(ctx, r.conn, nil, g, r.keys[id], r.model, request)
			}
			if e != nil {
				if limited, _ := relayRateLimit(e); limited {
					return e
				}
				if err := r.failure(ctx, g, e); err != nil {
					return err
				}
			}
			if e != nil || p == nil {
				continue
			}
		}
		if p.KeyID == "" {
			if p.RecoveryOnly && !p.RetryMissing || r.progress.CreateIssued[id] {
				if err := r.failure(ctx, g, relayprotocol.ErrCreateUnknown); err != nil {
					return err
				}
				continue
			}
			create = append(create, *p)
		} else {
			reveal = append(reveal, relayprotocol.Key{ID: p.KeyID, GroupID: id, Name: p.Name, Usable: true})
		}
	}
	if err = r.revealKeys(ctx, reveal); err != nil || r.until > 0 {
		return err
	}
	for _, p := range create {
		if err := r.markGroup(ctx, r.groups[p.GroupID], "创建专用 Key"); err != nil {
			return err
		}
		if err = r.reserve(ctx, "create"); err != nil || r.until > 0 {
			return err
		}
		if p.Name == "" {
			g := r.groups[p.GroupID]
			_, plan, e := r.browserRelayGroup(ctx, r.conn, nil, g, r.keys[g.ID], r.model, r.input)
			if e != nil {
				if err := r.failure(ctx, g, e); err != nil {
					return err
				}
				continue
			}
			if plan == nil || plan.RecoveryOnly || plan.KeyID != "" || r.progress.CreateIssued[g.ID] {
				if err := r.failure(ctx, g, relayprotocol.ErrCreateUnknown); err != nil {
					return err
				}
				continue
			}
			p = *plan
		}
		if err = r.createKey(ctx, p); err != nil {
			if limited, _ := relayRateLimit(err); limited || errors.Is(err, relayprotocol.ErrUnauthorized) {
				return err
			}
			if err := r.failure(ctx, r.groups[p.GroupID], err); err != nil {
				return err
			}
		}
		if r.until > 0 {
			return nil
		}
	}
	if r.conn.StationID > 0 {
		response, e := r.reconcileBrowserRelayGroups(ctx, r.conn, r.input)
		if e != nil {
			return e
		}
		for _, result := range response.Results {
			r.add(result)
		}
	}
	if len(r.results) == 0 {
		r.results = append(r.results, relaySyncResult{Kind: "station", Status: "skipped", Message: "没有可导入的固定分组。"})
	}
	r.input.Mode = "finish"
	return r.db.browserControl(ctx, r.conn, r.input, r.keys, &r.progress, &browserRelayResponse{})
}

func (r *accessRun) reserve(ctx context.Context, action string) error {
	until, err := r.db.browserQuota(ctx, r.conn.PanelURL, action, 0)
	if err != nil {
		return err
	}
	r.until = until
	if until > 0 {
		return r.db.saveBrowserProgress(ctx, r.conn.ID, r.progress, until)
	}
	return nil
}

func (r *accessRun) revealKeys(ctx context.Context, keys []relayprotocol.Key) error {
	r.stage = "API 密钥 · 查看完整密钥"
	batchAPI, canBatch := r.api.(relayprotocol.NewAPIAccess)
	batch := canBatch && !r.progress.SingleReveal
	for len(keys) > 0 {
		if err := r.markGroup(ctx, r.groups[keys[0].GroupID], "读取专用 Key"); err != nil {
			return err
		}
		if err := r.reserve(ctx, "reveal"); err != nil || r.until > 0 {
			return err
		}
		if r.conn.Provider == nexoTokenBrowserSite.provider {
			k := keys[0]
			keys = keys[1:]
			if e := r.revealNexoKey(ctx, k); e != nil {
				if limited, _ := relayRateLimit(e); limited || errors.Is(e, relayprotocol.ErrUnauthorized) {
					return e
				}
				if err := r.failure(ctx, r.groups[k.GroupID], e); err != nil {
					return err
				}
			}
			continue
		}
		n := min(len(keys), 100)
		var secrets map[string]string
		var err error
		if batch && n > 1 {
			secrets, err = batchAPI.RevealBatch(ctx, r.session, keys[:n])
			var httpErr *relayprotocol.HTTPError
			if errors.As(err, &httpErr) && (httpErr.StatusCode == 404 || httpErr.StatusCode == 405) {
				r.progress.SingleReveal = true
				batch = false
				continue
			}
			if err != nil {
				return err
			}
		}
		if !batch || n == 1 {
			n = 1
			k := keys[0]
			raw, e := r.api.Reveal(ctx, r.session, k.GroupID, k.ID)
			if e != nil {
				return e
			}
			secrets = map[string]string{k.ID: raw}
		}
		for _, k := range keys[:n] {
			g := r.groups[k.GroupID]
			if e := r.saveGroup(ctx, g, &browserRelayPreparedKey{ID: k.ID, Name: k.Name, GroupID: k.GroupID, Secret: secrets[k.ID]}); e != nil {
				if limited, _ := relayRateLimit(e); limited {
					return e
				}
				if err := r.failure(ctx, g, e); err != nil {
					return err
				}
			}
		}
		keys = keys[n:]
	}
	return nil
}

func (r *accessRun) revealNexoKey(ctx context.Context, k relayprotocol.Key) error {
	r.stage = "API 密钥 · 查看完整密钥"
	secret, err := r.api.Reveal(ctx, r.session, k.GroupID, k.ID)
	if errors.Is(err, relayprotocol.ErrRejected) {
		return validationError("官网拒绝读取专用 Key，请检查令牌权限或官网安全验证。已保留原配置。")
	}
	if err != nil {
		return err
	}
	return r.saveGroup(ctx, r.groups[k.GroupID], &browserRelayPreparedKey{ID: k.ID, Name: k.Name, GroupID: k.GroupID, Secret: secret})
}

func (r *accessRun) createKey(ctx context.Context, p browserRelayCreate) error {
	r.stage = "API 密钥 · 编辑"
	if r.progress.CreateIssued == nil {
		r.progress.CreateIssued = map[string]bool{}
	}
	r.progress.CreateIssued[p.GroupID] = true
	if err := r.db.saveBrowserProgress(ctx, r.conn.ID, r.progress, 0); err != nil {
		return err
	}
	created, err := r.api.Create(ctx, r.session, p.GroupID, p.Name, "")
	limited, _ := relayRateLimit(err)
	if r.conn.Provider == nexoTokenBrowserSite.provider && (limited || errors.Is(err, relayprotocol.ErrRejected) || errors.Is(err, relayprotocol.ErrUnauthorized)) {
		// A definitive rejection did not create a key. A later permission change may unblock it.
		op, e := r.db.loadRelayKeyOperation(r.conn.ID, r.groups[p.GroupID].bindingID(r.conn))
		if e != nil {
			return e
		}
		if op.awaitingDiscovery() && op.dedicatedName() == p.Name {
			if e = r.db.clearRelayKeyOperation(ctx, r.conn.ID, op.ID); e != nil {
				return e
			}
		}
		delete(r.progress.CreateIssued, p.GroupID)
		if errors.Is(err, relayprotocol.ErrRejected) {
			return validationError("官网拒绝创建专用 Key，请检查令牌权限或官网安全验证。已保留原配置。")
		}
	}
	if limited || err != nil && !errors.Is(err, relayprotocol.ErrCreateUnknown) {
		return err
	}
	if err = r.readKeys(ctx); err != nil {
		return err
	}
	var selected relayprotocol.Key
	for _, k := range r.keys[p.GroupID] {
		if k.Name == p.Name {
			if selected.ID != "" || !k.Usable {
				return relayprotocol.ErrCreateUnknown
			}
			selected = k
		}
	}
	if selected.ID == "" || (r.conn.Provider == nexoTokenBrowserSite.provider && created.ID != "" && selected.ID != created.ID) {
		return relayprotocol.ErrCreateUnknown
	}
	if r.conn.Provider == nexoTokenBrowserSite.provider {
		// A create and its verified readback share one quota reservation.
		return r.revealNexoKey(ctx, selected)
	}
	return r.revealKeys(ctx, []relayprotocol.Key{selected})
}

func (r *accessRun) markGroup(ctx context.Context, g browserRelayGroup, stage string) error {
	r.progress.GroupName, r.progress.Stage = g.Name, stage
	return r.db.saveBrowserProgress(ctx, r.conn.ID, r.progress, 0)
}
func (r *accessRun) saveGroup(ctx context.Context, g browserRelayGroup, key *browserRelayPreparedKey) error {
	request := r.input
	if err := r.markGroup(ctx, g, "同步模型"); err != nil {
		return err
	}
	request.PreparedKey = key
	result, _, err := r.browserRelayGroup(ctx, r.conn, r.gateway, g, r.keys[g.ID], r.model, request)
	if err != nil {
		return err
	}
	if result.Code == "refresh_key" {
		return relayprotocol.ErrModelKeyRejected
	}
	if !result.OK && result.Status != "skipped" {
		return validationError(result.Error)
	}
	if result.OK && r.conn.StationID == 0 {
		current, err := r.db.loadRelayConnection(r.conn.ID)
		if err != nil {
			return err
		}
		r.conn.StationID = current.StationID
	}
	result.Models = nil
	result.Key = nil
	r.add(result)
	r.conn.Recoveries = 0
	r.progress.Done[g.bindingID(r.conn)] = browserCheckpoint{browserFingerprint(r.conn, r.input, g, r.keys[g.ID]), time.Now().UnixMilli(), result}
	return r.db.saveBrowserProgress(ctx, r.conn.ID, r.progress, 0)
}
func (r *accessRun) add(v browserRelayGroupResult) {
	r.results = append(r.results, relaySyncResult{GroupName: v.Name, Error: v.Error, Kind: v.Kind, Status: v.Status, Message: v.Message, Detail: v.Warning, Code: v.Code, OldValue: v.OldValue, NewValue: v.NewValue})
}
func (r *accessRun) failure(ctx context.Context, g browserRelayGroup, e error) error {
	msg, code := relayGroupError(e)
	result := browserRelayGroupResult{
		relayGroupResult: relayGroupResult{GroupID: g.ID, Error: msg, Code: code},
		Name:             g.Name, Kind: "group", Status: "failed", Message: msg,
	}
	r.add(result)
	// A paced continuation must advance past failed groups too.
	r.progress.Done[g.bindingID(r.conn)] = browserCheckpoint{browserFingerprint(r.conn, r.input, g, r.keys[g.ID]), time.Now().UnixMilli(), result}
	return r.db.saveBrowserProgress(ctx, r.conn.ID, r.progress, 0)
}
