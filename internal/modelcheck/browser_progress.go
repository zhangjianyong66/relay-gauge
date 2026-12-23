package modelcheck

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"modelcheck/internal/relayprotocol"
)

const browserCacheTTL = int64(24 * time.Hour / time.Millisecond)

type browserCheckpoint struct {
	Fingerprint [32]byte
	Checked     int64
	Result      browserRelayGroupResult
}
type browserProgress struct {
	Plan                []string
	GroupName, Stage    string
	Updated, RetryUntil int64
	LockName            string
	LockID              uint64
	Managed             map[string]managedCheckpoint `json:",omitempty"`
	SingleReveal        bool                         `json:",omitempty"`
	Run                 string
	CreateIssued        map[string]bool `json:",omitempty"`
	Limited             bool
	Done                map[string]browserCheckpoint
}

func (s *store) loadBrowserProgress(ctx context.Context, id int64) (browserProgress, error) {
	p := browserProgress{Done: map[string]browserCheckpoint{}}
	err := s.relayStationTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var data []byte
		err := tx.QueryRowContext(ctx, "SELECT state FROM relay_browser_progress WHERE connection_id=? AND (pending OR expires_ms>?)", id, time.Now().UnixMilli()).Scan(&data)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return json.Unmarshal(data, &p)
	})
	return p, err
}

func (s *store) saveBrowserProgress(ctx context.Context, id int64, p browserProgress, until int64) error {
	p.Updated = time.Now().UnixMilli()
	if until > 0 {
		p.RetryUntil = until
	}
	if lock, _ := ctx.Value(relayStationLockContextKey{}).(*storeNamedLock); lock != nil {
		p.LockName, p.LockID = lock.name, lock.connectionID
	}
	if p.Run == "" {
		p.Plan = nil
		p.GroupName = ""
		p.Stage = ""
		p.RetryUntil = 0
		p.Managed = nil
	}
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	expires := max(time.Now().UnixMilli(), until) + browserCacheTTL
	return s.relayStationTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO relay_browser_progress(connection_id,expires_ms,pending,state) VALUES (?,?,?,?) AS v ON DUPLICATE KEY UPDATE expires_ms=v.expires_ms,pending=v.pending,state=v.state`, id, expires, p.Run != "", data)
		return err
	})
}

func browserFingerprint(c relayConnection, r browserRelayRequest, g browserRelayGroup, keys []relayprotocol.Key) [32]byte {
	ordered := slices.Clone(keys)
	slices.SortFunc(ordered, func(a, b relayprotocol.Key) int { return strings.Compare(a.ID, b.ID) })
	data, _ := json.Marshal([]any{g, ordered})
	return relayIdentity(c.AccountID, c.PanelURL, r.site.gateway, r.OfficialAccountID, string(data))
}

// The station lease serializes the entire read/modify/write sequence. Never
// store a request, a prepared secret or model payload in this snapshot.
func (s *store) browserPlan(ctx context.Context, c relayConnection, r browserRelayRequest, keys map[string][]relayprotocol.Key, p *browserProgress, out *browserRelayResponse) error {
	bindings, err := s.listRelayBindings(c.ID)
	if err != nil {
		return err
	}
	bound := map[string]string{}
	for _, b := range bindings {
		bound[b.RemoteID] = b.RemoteKeyID
	}
	now := time.Now().UnixMilli()
	resume := p.Run != "" && !r.Force
	if r.ResumeRun != "" && p.Run != r.ResumeRun {
		return validationError("此轮同步已结束或被替换。")
	}
	if !resume {
		p.Run = rand.Text()
		p.CreateIssued = nil
		p.Limited = false
		p.SingleReveal = false
	}
	out.Run = p.Run
	next := map[string]browserCheckpoint{}
	var local, existing, missing []string
	for _, g := range r.Groups {
		id := g.bindingID(c)
		ks := keys[g.ID]
		prev, ok := p.Done[id]
		if ok && !r.Force && prev.Fingerprint == browserFingerprint(c, r, g, ks) && (resume || prev.Result.Code == "no_gpt_models" && now-prev.Checked < browserCacheTTL) {
			next[id] = prev
			result := prev.Result
			if !resume {
				result.Message = "24 小时内已核验无 GPT 文本模型，复用结果。"
				result.Cached = true
			}
			out.Results = append(out.Results, result)
			continue
		}
		hasKey, hasBound := false, false
		for _, k := range ks {
			if k.Usable {
				hasKey = true
				hasBound = hasBound || k.ID == bound[id]
			}
		}
		switch {
		case hasBound:
			local = append(local, g.ID)
		case hasKey:
			existing = append(existing, g.ID)
		default:
			missing = append(missing, g.ID)
		}
	}
	p.Plan = nil
	p.Managed = nil
	for _, g := range r.Groups {
		p.Plan = append(p.Plan, g.ID)
	}
	p.GroupName, p.Stage, p.RetryUntil = "", "核对分组", 0
	p.Done = next
	out.Order = append(append(local, existing...), missing...)
	return s.saveBrowserProgress(ctx, c.ID, *p, 0)
}

func (s *store) browserControl(ctx context.Context, c relayConnection, r browserRelayRequest, keys map[string][]relayprotocol.Key, p *browserProgress, out *browserRelayResponse) error {
	if r.Mode != "plan" && (p.Run == "" || r.Run != p.Run) {
		return validationError("同步进度已变化，请重新读取。")
	}
	switch r.Mode {
	case "limited":
		if r.Until <= 0 || r.Until > 8640000000000000 {
			return validationError("冷却时间无效。")
		}
		stage := r.LimitedStage
		if stage != "create" && stage != "reveal" {
			stage = "other"
		}
		until, err := s.browserQuota(ctx, r.site.origin, "limited_"+stage, r.Until)
		if err != nil {
			return err
		}
		out.WaitUntil = until
		p.Limited = true
		return s.saveBrowserProgress(ctx, c.ID, *p, until)
	case "finish":
		clean := !p.Limited
		for _, checkpoint := range p.Done {
			clean = clean && (checkpoint.Result.OK || checkpoint.Result.Code == "no_gpt_models")
		}
		if clean && len(p.Done) == len(r.Groups) && len(p.Done) > 0 {
			if _, err := s.browserQuota(ctx, r.site.origin, "success", 0); err != nil {
				return err
			}
		}
		p.Run = ""
		p.CreateIssued = nil
		for id, v := range p.Done {
			if v.Result.Code != "no_gpt_models" {
				delete(p.Done, id)
			}
		}
		return s.saveBrowserProgress(ctx, c.ID, *p, 0)
	case "failed":
		if len(r.GroupIDs) != 1 {
			return validationError("请选择一个分组。")
		}
		for _, g := range r.Groups {
			if g.ID == r.GroupIDs[0] {
				result := browserRelayGroupResult{relayGroupResult: relayGroupResult{GroupID: g.ID}, Name: g.Name, Kind: "group", Status: "failed", Message: "本轮专用 Key 核验失败，请在同步结束后重试。"}
				id := g.bindingID(c)
				if _, done := p.Done[id]; !done {
					p.Done[id] = browserCheckpoint{browserFingerprint(c, r, g, keys[g.ID]), time.Now().UnixMilli(), result}
				}
				return s.saveBrowserProgress(ctx, c.ID, *p, 0)
			}
		}
		return validationError("分组无效。")
	case "plan", "work", "refresh":
	default:
		return validationError("同步操作无效。")
	}
	until, err := s.browserQuota(ctx, r.site.origin, "check", 0)
	if err != nil {
		return err
	}
	if until > 0 {
		out.WaitUntil = until
		out.Limited = true
		return nil
	}
	if r.Mode == "plan" {
		return s.browserPlan(ctx, c, r, keys, p, out)
	}
	if len(r.GroupIDs) != 1 {
		return validationError("请选择一个分组。")
	}
	return nil
}

func browserStationFlags(ctx context.Context, tx *sql.Tx) (map[int64]map[string]any, error) {
	connections, err := listRelaySyncConnections(ctx, tx)
	if err != nil {
		return nil, err
	}
	flags := map[int64]map[string]any{}
	for _, c := range connections {
		if _, ok := browserRelaySiteForConnection(c); ok {
			flags[c.StationID] = map[string]any{"pending": false}
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT c.station_id,p.state FROM relay_browser_progress p JOIN relay_connections c ON c.id=p.connection_id WHERE c.station_id IS NOT NULL AND p.pending`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	pending := map[int64]browserProgress{}
	for rows.Next() {
		var id int64
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		var p browserProgress
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		pending[id] = p
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for id, p := range pending {
		var running bool
		if p.LockID != 0 {
			if err := tx.QueryRowContext(ctx, "SELECT COALESCE(IS_USED_LOCK(?) = ?,0)", p.LockName, p.LockID).Scan(&running); err != nil {
				return nil, err
			}
		}
		flags[id] = map[string]any{
			"pending": true, "running": running, "management": p.Managed != nil,
			"group_name": p.GroupName, "stage": p.Stage,
			"processed_groups": len(p.Done) + len(p.Managed), "total_groups": len(p.Plan),
			"updated_ms": p.Updated, "retry_until": p.RetryUntil,
		}
	}
	return flags, rows.Err()
}
