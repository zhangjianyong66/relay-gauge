package relaygauge

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"relaygauge/internal/proxysub"
	"relaygauge/internal/routeprobe"
)

type probeGroup struct {
	id                 int64
	name, key, baseURL string
}
type probeInputs struct {
	base, fingerprint string
	groups            []probeGroup
	nodes             map[string]*proxysub.Node
}

// Node IDs include the connection parameters, not the display name or the
// randomized encryption nonce. Never put credentials in a snapshot or event.
func (s *store) probeInputs(ctx context.Context, tx *sql.Tx, id int64, lock bool) (probeInputs, error) {
	in := probeInputs{nodes: map[string]*proxysub.Node{routeprobe.Direct: nil}}
	suffix := ""
	if lock {
		suffix = " FOR SHARE"
	}
	if err := tx.QueryRowContext(ctx, "SELECT base_url FROM stations WHERE id=?"+suffix, id).Scan(&in.base); err != nil {
		return in, err
	}
	hash := sha256.New()
	fmt.Fprintf(hash, "%q", in.base)
	rows, err := tx.QueryContext(ctx, `SELECT g.id,g.name,k.ciphertext,COALESCE(m.base_url,st.base_url) FROM station_groups g JOIN stations st ON st.id=g.station_id JOIN station_group_secrets k ON k.group_id=g.id LEFT JOIN station_group_models m ON m.group_id=g.id AND BINARY m.base_url=BINARY st.base_url LEFT JOIN relay_group_bindings b ON b.group_id=g.id WHERE g.station_id=? AND g.active=1 AND COALESCE(b.unavailable,0)=0 AND (m.group_id IS NULL OR BINARY m.base_url=BINARY st.base_url) ORDER BY g.id`+suffix, id)
	if err != nil {
		return in, err
	}
	defer rows.Close()
	for rows.Next() {
		var g probeGroup
		var sealed []byte
		if err = rows.Scan(&g.id, &g.name, &sealed, &g.baseURL); err != nil {
			return in, err
		}
		g.key, err = s.decryptGroupKey(g.id, sealed)
		if err != nil {
			return in, err
		}
		fmt.Fprintf(hash, "|%d:%q:%q:%x", g.id, g.name, g.baseURL, sha256.Sum256([]byte(g.key)))
		if g.key != "" {
			in.groups = append(in.groups, g)
		}
	}
	if err = rows.Err(); err != nil {
		return in, err
	}
	nodes, err := tx.QueryContext(ctx, `SELECT id,name,type,server,port,tls,secret_ciphertext,source_type,COALESCE(proxy_url,'') FROM proxy_nodes WHERE node_id=? AND available=1 ORDER BY id`+suffix, s.nodeID)
	if err != nil {
		return in, err
	}
	defer nodes.Close()
	pool := sha256.New()
	for nodes.Next() {
		var n proxysub.Node
		var sealed []byte
		var source string
		if err = nodes.Scan(&n.ID, &n.Name, &n.Type, &n.Server, &n.Port, &n.TLS, &sealed, &source, &n.ProxyURL); err != nil {
			return in, err
		}
		if source != "external" {
			c, err := s.proxyCredentials(n.ID, sealed)
			if err != nil {
				return in, err
			}
			n.Username, n.Password, n.VLESS = c.Username, c.Password, c.VLESS
		}
		fmt.Fprintf(pool, "|%s", n.ID)
		in.nodes[n.ID] = &n
	}
	hash.Write(pool.Sum(nil))
	in.fingerprint = fmt.Sprintf("%x", hash.Sum(nil))
	return in, nodes.Err()
}
func (e *siteEgress) resetInputs(in probeInputs, now time.Time) {
	if e.fingerprint != "" {
		e.Version++
		e.Log(now, "配置取消 · 分组、凭据或候选变化，重新探测")
	}
	for id, r := range e.Routes {
		if _, ok := in.nodes[id]; !ok {
			e.Log(now, "候选移除 · "+r.Name)
			r.Removed = true
			r.Score, r.Header, r.Tested = 0, 0, 0
			r.Groups = nil
			r.Reason = "候选已移除"
		}
	}
	if _, ok := in.nodes[e.Current]; !ok {
		e.Failover(now, "原节点不可用")
	}
	for id, n := range in.nodes {
		name := "直连"
		if n != nil {
			name = n.Name
		}
		r := &routeprobe.Route{Name: name}
		if prev := e.Routes[id]; prev != nil {
			r.Until, r.RecoveryFailed, r.Failures = prev.Until, prev.RecoveryFailed, prev.Failures
		}
		e.Routes[id] = r
	}
	e.fingerprint = in.fingerprint
	e.Next = 0
	e.Decision = ""
}

type probeJob struct {
	priority              int
	ctx                   context.Context
	cancel                context.CancelFunc
	station, version, seq int64
	recovery              []string
	current               string
	inputs                probeInputs
	paused                map[string]bool
	progress              func(string, int, int)
}
type probeScheduler struct {
	mu                 sync.Mutex
	jobs               map[int64]*probeJob
	wake               chan struct{}
	dirty, poolChanged bool
	headers, catalog   probeSlots
	traffic            map[trafficKey]*trafficWindow
	// Optional local test transport, installed before enabling any probes.
	transport func(*proxysub.Node) http.RoundTripper
}

func (p *probeScheduler) init() {
	p.wake = make(chan struct{}, 1)
	p.jobs = make(map[int64]*probeJob)
	p.traffic = make(map[trafficKey]*trafficWindow)
}
func (p *probeScheduler) wakeUp() { signalBackground(p.wake) }

func (p *probeScheduler) invalidate(pool bool) {
	p.mu.Lock()
	p.dirty = true
	p.poolChanged = p.poolChanged || pool
	p.mu.Unlock()
	p.wakeUp()
}

// A group change must be visible to all nodes even if the writer exits
// immediately after commit. Keep the original fingerprint for comparison.
func invalidateProbeInputs(ctx context.Context, tx *sql.Tx, station int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE station_egress_settings SET due_at=-1 WHERE station_id=? AND mode='auto'`, station)
	return err
}

func (p *probeScheduler) running(id, version int64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	j := p.jobs[id]
	return j != nil && j.version == version
}

// Discover only routing metadata. Never transfer group secrets or the proxy
// pool to decide whether a future deadline has arrived.
func (s *store) probeQueue(now time.Time, prune, pool bool) ([]int64, map[int64]bool, time.Time, error) {
	var ids []int64
	enabled := make(map[int64]bool)
	next := now.Add(30 * time.Second)
	err := s.withConnection(func(ctx context.Context, c *sql.Conn) error {
		rows, err := c.QueryContext(ctx, `SELECT e.station_id,e.mode,e.due_at FROM station_egress_settings e
 WHERE e.node_id=? AND (e.mode='auto' OR ? OR (e.mode='fixed' AND e.blocked=EXISTS(
 SELECT 1 FROM proxy_nodes n WHERE n.id=e.current_proxy_node_id AND n.node_id=e.node_id AND n.available=1))) ORDER BY e.station_id`, s.nodeID, prune)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, due int64
			var mode string
			if err := rows.Scan(&id, &mode, &due); err != nil {
				return err
			}
			enabled[id] = mode == "auto"
			if prune || pool || mode != "auto" || due <= now.UnixMilli() {
				ids = append(ids, id)
			} else {
				next = earlier(next, time.UnixMilli(due))
			}
		}
		return rows.Err()
	})
	return ids, enabled, next, err
}

// One pending deadline per station. Advancing it at launch (not completion)
// folds arbitrarily many missed periods into one refresh. Recovery may preempt
// a long running round but never overlaps another group on this station.
func (s *store) scheduleProbes() {
	defer s.group.Done()
	p := &s.probes
	var workers sync.WaitGroup
	defer workers.Wait()
	var lastPrune, next time.Time
	runBackground(s.ctx, p.wake, func() (time.Time, error) {
		now := time.Now()
		p.mu.Lock()
		dirty, pool := p.dirty, p.poolChanged
		p.dirty, p.poolChanged = false, false
		p.mu.Unlock()
		if !dirty && now.Before(next) {
			return next, nil
		}
		prune := now.Sub(lastPrune) >= time.Hour
		ids, enabled, due, err := s.probeQueue(now, prune, pool)
		if err != nil {
			next = time.Time{}
			p.mu.Lock()
			p.poolChanged = p.poolChanged || pool
			p.mu.Unlock()
			return next, err
		}
		next = due
		if prune {
			lastPrune = now
		}
		p.mu.Lock()
		for id, j := range p.jobs {
			if !enabled[id] {
				j.cancel()
			}
		}
		for k, w := range p.traffic {
			if now.Sub(w.last) > 10*time.Minute {
				delete(p.traffic, k)
			}
		}
		p.mu.Unlock()
		for _, id := range ids {
			if s.ctx.Err() != nil {
				return time.Time{}, s.ctx.Err()
			}
			j, deadline, probeErr := s.nextProbe(id, now)
			next = earlier(next, deadline)
			if probeErr != nil {
				if probeErr != sql.ErrNoRows {
					err = errors.Join(err, probeErr)
					slog.Warn("egress.schedule_failed", "station", id)
				}
				continue
			}
			if j == nil {
				continue
			}
			p.mu.Lock()
			p.jobs[id] = j
			p.mu.Unlock()
			workers.Go(func() {
				defer j.cancel()
				result := p.measure(j)
				if j.ctx.Err() == nil {
					if err := s.finishProbe(j, result, time.Now()); err != nil {
						slog.Warn("egress.publish_failed", "station", id)
						_ = s.markProbeStatus(j, "failed", "保存探测结果失败")
					}
				} else {
					reason := "探测任务被取消"
					if s.ctx.Err() != nil {
						reason = "服务重启导致任务中断"
					}
					_ = s.markProbeStatus(j, "cancelled", reason)
				}
				p.mu.Lock()
				delete(p.jobs, id)
				p.mu.Unlock()
				p.invalidate(false)
				signalBackground(s.autoWake)
			})
		}
		if err != nil {
			p.mu.Lock()
			p.dirty = true
			p.poolChanged = p.poolChanged || pool
			p.mu.Unlock()
		}
		return next, err
	})
}
func (s *store) nextProbe(id int64, now time.Time) (*probeJob, time.Time, error) {
	p := &s.probes
	p.mu.Lock()
	active := p.jobs[id]
	p.mu.Unlock()
	var job *probeJob
	var deadline time.Time
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		e, err := s.readEgress(ctx, tx, id, true)
		if err != nil {
			return err
		}
		n := len(e.History)
		e.Prune(now)
		dirty := len(e.History) != n || e.inputsChanged
		e.inputsChanged = false
		if e.Mode != "auto" {
			if active != nil {
				active.cancel()
			}
			if e.Mode == "fixed" {
				var available bool
				err := tx.QueryRowContext(ctx, `SELECT available FROM proxy_nodes WHERE node_id=? AND id=?`, s.nodeID, e.Current).Scan(&available)
				missing := err == sql.ErrNoRows || err == nil && !available
				if err != nil && err != sql.ErrNoRows {
					return err
				}
				if missing && !e.Blocked {
					e.Blocked = true
					e.Log(now, "候选移除 · 固定节点不可用")
					dirty = true
				}
				if !missing && e.Blocked {
					e.Blocked = false
					e.Log(now, "固定节点已恢复可用")
					dirty = true
				}
			}
			if dirty {
				return s.writeEgress(ctx, tx, e)
			}
			return nil
		}
		in, err := s.probeInputs(ctx, tx, id, false)
		if err != nil {
			return err
		}
		if e.fingerprint != in.fingerprint {
			e.resetInputs(in, now)
			dirty = true
		}
		paused := map[string]bool{}
		var recovery []string
		for key, r := range e.Routes {
			if r.Until != 0 {
				paused[key] = true
				if r.Until > now.UnixMilli() {
					deadline = earlier(deadline, time.UnixMilli(r.Until))
				}
				if r.Until <= now.UnixMilli() {
					recovery = append(recovery, key)
				}
			}
		}
		if active != nil {
			if active.version != e.Version || len(recovery) > 0 && len(active.recovery) == 0 {
				active.cancel()
				e.Next = 0
				dirty = true
			}
		} else if len(recovery) > 0 || e.Next <= now.UnixMilli() {
			e.seq++
			dirty = true
			if len(recovery) == 0 {
				// Stagger the first periodic deadline by up to 15s, then use
				// a full five-minute cadence without accumulating jitter.
				stagger := time.Duration(0)
				if e.seq == 1 {
					stagger = time.Duration((id*7919)%15000) * time.Millisecond
				}
				e.Next = now.Add(routeprobe.Period - stagger).UnixMilli()
			}
			job = &probeJob{station: id, version: e.Version, seq: e.seq, recovery: recovery, current: e.Current, inputs: in, paused: paused}
			phase, total := "公开 HTTPS 初筛", len(in.nodes)
			if len(recovery) > 0 {
				phase, total = "恢复验证", len(recovery)
			}
			nowMS := now.UnixMilli()
			e.Probe = routeprobe.ProbeStatus{Status: "running", Phase: phase, StartedAt: nowMS, UpdatedAt: nowMS, Total: total}
			job.progress = func(phase string, done, total int) {
				_ = s.updateProbeProgress(id, e.Version, e.seq, phase, done, total)
			}
			if len(recovery) == 0 {
				job.priority = 1
				if e.Chosen && e.Routes[e.Current] != nil && e.Routes[e.Current].Tested > now.Add(-4*time.Minute).UnixMilli() {
					job.priority = 2
				}
			}
			if e.Blocked {
				job.current = ""
			}
		}
		if e.Next > now.UnixMilli() {
			deadline = earlier(deadline, time.UnixMilli(e.Next))
		}
		if dirty {
			return s.writeEgress(ctx, tx, e)
		}
		return nil
	})
	if err != nil {
		return nil, time.Time{}, err
	}
	if job != nil {
		job.ctx, job.cancel = context.WithCancel(s.ctx)
	}
	return job, deadline, nil
}
func (s *store) finishProbe(j *probeJob, result probeResult, now time.Time) error {
	return s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		e, err := s.readEgress(ctx, tx, j.station, true)
		if err != nil {
			return err
		}
		if j.ctx.Err() != nil || e.Mode != "auto" || j.version != e.Version || j.seq != e.seq {
			return nil
		}
		in, err := s.probeInputs(ctx, tx, j.station, true)
		if err != nil {
			return err
		}
		if j.ctx.Err() != nil || in.fingerprint != j.inputs.fingerprint {
			return nil
		}
		if len(j.recovery) > 0 {
			for id, count := range result.recovered {
				e.Recover(id, count, now)
			}
		} else {
			for id, r := range e.Routes {
				if (r.Until != 0) != j.paused[id] {
					e.Next = 0
					return s.writeEgress(ctx, tx, e)
				}
			}
			e.Apply(now, result.routes, result.health, result.complete)
		}
		e.Probe.Status = "waiting"
		e.Probe.Phase = "已完成"
		e.Probe.Done = e.Probe.Total
		e.Probe.UpdatedAt = now.UnixMilli()
		e.Probe.CompletedAt = now.UnixMilli()
		e.Probe.Error = ""
		e.Probe.Reason = "等待下一轮探测"
		return s.writeEgress(ctx, tx, e)
	})
}
