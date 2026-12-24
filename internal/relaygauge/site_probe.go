package relaygauge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"

	"relaygauge/internal/openai"
	"relaygauge/internal/relaytransport"
	"relaygauge/internal/routeprobe"
)

const probeLimit = 20

// A cancelled waiter still hands its grant back. Rotate stations on each
// release, ahead of additional samples from the same large subscription.
type probeWaiter struct {
	station  int64
	priority int
	grant    chan struct{}
}
type probeSlots struct {
	mu      sync.Mutex
	used    int
	waiting []*probeWaiter
	last    int64
}

func (l *probeSlots) acquire(ctx context.Context, id int64, priority int) bool {
	l.mu.Lock()
	if l.used < probeLimit {
		l.used++
		l.mu.Unlock()
		return true
	}
	w := &probeWaiter{id, priority, make(chan struct{})}
	l.waiting = append(l.waiting, w)
	l.mu.Unlock()
	select {
	case <-w.grant:
		return true
	case <-ctx.Done():
		l.mu.Lock()
		i := slices.Index(l.waiting, w)
		if i >= 0 {
			l.waiting = slices.Delete(l.waiting, i, i+1)
		}
		l.mu.Unlock()
		if i < 0 {
			l.release()
		}
		return false
	}
}
func (l *probeSlots) release() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.waiting) == 0 {
		l.used--
		return
	}
	best := 0
	for i, w := range l.waiting {
		b := l.waiting[best]
		if w.priority < b.priority || w.priority == b.priority && stationRoundRobinDistance(w.station, l.last) < stationRoundRobinDistance(b.station, l.last) {
			best = i
		}
	}
	w := l.waiting[best]
	l.last = w.station
	l.waiting = slices.Delete(l.waiting, best, best+1)
	close(w.grant)
}

type probeResult struct {
	complete  bool
	routes    map[string]*routeprobe.Route
	health    map[string]bool
	recovered map[string]int
}
type sample struct {
	elapsed          time.Duration
	fault, uncertain bool
	reason           string
}

func sampleFailure(err error) sample {
	var network net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &network) && network.Timeout() {
		return sample{uncertain: true, reason: "超时"}
	}
	var op *net.OpError
	if errors.Is(err, relaytransport.ErrProxyUnavailable) || errors.Is(err, relaytransport.ErrUnavailable) || errors.As(err, &op) && (op.Op == "dial" || op.Op == "proxyconnect") {
		return sample{fault: true, reason: "连接或隧道失败"}
	}
	return sample{uncertain: true, reason: "连接中断"}
}
func (p *probeScheduler) sample(j *probeJob, id, key, base string) sample {
	if j.ctx.Err() != nil {
		return sample{}
	}
	gate := &p.headers
	endpoint := base
	priority := j.priority
	if key != "" {
		gate = &p.catalog
		var err error
		endpoint, err = openai.ModelsEndpoint(endpoint)
		if err != nil {
			return sample{reason: "目录地址无效"}
		}
	}
	u, err := url.Parse(endpoint)
	if err != nil || !relaytransport.PublicURL(u) {
		return sample{reason: "非公开 HTTPS 地址"}
	}
	if !gate.acquire(j.ctx, j.station, priority) {
		return sample{}
	}
	defer gate.release()
	if j.ctx.Err() != nil {
		return sample{}
	}
	ctx, cancel := context.WithTimeout(j.ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return sample{reason: "地址无效"}
	}
	req.Close = true
	req.Header.Set("Accept-Encoding", "identity")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	node := j.inputs.nodes[id]
	var rt http.RoundTripper
	switch {
	case p.transport != nil:
		rt = p.transport(node)
	case node == nil:
		rt = relaytransport.New()
	default:
		rt = newProxyProbeTransport(node)
	}
	defer closeIdleConnections(rt)
	start := time.Now()
	res, err := rt.RoundTrip(req)
	elapsed := time.Since(start)
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return sampleFailure(err)
	}
	defer res.Body.Close()
	if res.StatusCode == 407 {
		return sample{fault: true, reason: "代理拒绝"}
	}
	if key == "" {
		return sample{elapsed: elapsed}
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return sample{uncertain: res.StatusCode >= 500, reason: fmt.Sprintf("HTTP %d", res.StatusCode)}
	}
	var first [1]byte
	if _, err = io.ReadFull(res.Body, first[:]); err != nil {
		return sample{uncertain: true, reason: "响应中断"}
	}
	elapsed = time.Since(start)
	rest, err := io.ReadAll(io.LimitReader(res.Body, openai.MaxResponseBytes))
	if err != nil {
		return sample{uncertain: true, reason: "响应中断"}
	}
	if len(rest) >= openai.MaxResponseBytes {
		return sample{reason: "目录超限"}
	}
	if _, err = openai.ParseModels(append(first[:], rest...)); err != nil {
		return sample{reason: "目录无效"}
	}
	return sample{elapsed: elapsed}
}

// Limit goroutines as well as live sockets. Each phase waits for all routes
// before moving to the next group. The instance-wide gates span all phases.
func (j *probeJob) parallel(ids []string, fn func(string)) {
	queue := make(chan string)
	var wg sync.WaitGroup
	for range min(len(ids), probeLimit) {
		wg.Go(func() {
			for id := range queue {
				if j.ctx.Err() == nil {
					fn(id)
				}
			}
		})
	}
	for _, id := range ids {
		if j.ctx.Err() != nil {
			break
		}
		queue <- id
	}
	close(queue)
	wg.Wait()
}

type routeSamples struct {
	route        *routeprobe.Route
	values       map[int64][]time.Duration
	failures     int
	fault, valid bool
	uncertain    map[int64]bool
}

func (p *probeScheduler) measure(j *probeJob) probeResult {
	out := probeResult{routes: map[string]*routeprobe.Route{}, health: map[string]bool{}, recovered: map[string]int{}}
	var mu sync.Mutex
	if len(j.recovery) > 0 {
		if j.progress != nil {
			j.progress("恢复验证", 0, len(j.recovery))
		}
		j.parallel(j.recovery, func(id string) {
			ok := 0
			if len(j.inputs.groups) > 0 {
				for i := range 3 {
					if p.sample(j, id, j.inputs.groups[i%len(j.inputs.groups)].key, j.inputs.groups[i%len(j.inputs.groups)].baseURL).elapsed > 0 {
						ok++
					}
				}
			}
			mu.Lock()
			out.recovered[id] = ok
			mu.Unlock()
		})
		if j.progress != nil {
			j.progress("恢复验证", len(j.recovery), len(j.recovery))
		}
		return out
	}
	latencies := map[string]time.Duration{}
	var ids []string
	for id, n := range j.inputs.nodes {
		if j.paused[id] {
			continue
		}
		ids = append(ids, id)
		name := "直连"
		if n != nil {
			name = n.Name
		}
		out.routes[id] = &routeprobe.Route{Name: name}
	}
	if j.progress != nil {
		j.progress("公开 HTTPS 初筛", 0, len(ids))
	}
	j.parallel(ids, func(id string) {
		var headers []time.Duration
		for range 3 {
			if r := p.sample(j, id, "", j.inputs.base); r.elapsed > 0 {
				headers = append(headers, r.elapsed)
			}
		}
		r := out.routes[id]
		r.Tested = time.Now().UnixMilli()
		r.Reason = "初筛无有效样本"
		if ms, ok := routeprobe.GroupScore(headers); ok {
			r.Header = ms
			r.Reason = "初筛淘汰"
			mu.Lock()
			latencies[id] = ms
			mu.Unlock()
		}
	})
	if j.progress != nil {
		j.progress("公开 HTTPS 初筛", len(ids), len(ids))
	}
	selected := routeprobe.SelectCandidates(latencies, j.current)
	ids = slices.Sorted(maps.Keys(selected))
	scores := map[string]map[int64][]time.Duration{}
	samples := map[string]*routeSamples{}
	for _, id := range ids {
		r := out.routes[id]
		if r == nil {
			return out
		}
		r.Reason = "没有共同有效分组"
		scores[id] = map[int64][]time.Duration{}
		samples[id] = &routeSamples{route: r, values: scores[id], uncertain: map[int64]bool{}}
	}
	for groupIndex, g := range j.inputs.groups {
		if j.ctx.Err() != nil {
			return out
		}
		j.parallel(ids, func(id string) {
			t := samples[id]
			group := routeprobe.Group{Name: g.name, Reason: "连续失败，停止采样"}
			for i := 0; i < 3 && t.failures < 3 && j.ctx.Err() == nil; i++ {
				a := p.sample(j, id, g.key, g.baseURL)
				if a.elapsed > 0 {
					t.values[g.id] = append(t.values[g.id], a.elapsed)
					t.failures = 0
					t.fault = false
					t.valid = true
					continue
				}
				group.Reason = a.reason
				t.fault = t.fault || a.fault
				t.uncertain[g.id] = t.uncertain[g.id] || a.uncertain
				// A rejected credential, rate limit or business response is not a path failure.
				if a.fault || a.uncertain {
					t.failures++
				} else {
					t.failures = 0
				}
			}
			group.Successes = len(t.values[g.id])
			group.Score, _ = routeprobe.GroupScore(t.values[g.id])
			if group.Successes > 0 {
				group.Reason = "纳入等权评分"
			}
			t.route.Groups = append(t.route.Groups, group)
		})
		valid := 0
		for _, id := range ids {
			if len(samples[id].values[g.id]) > 0 {
				valid++
			}
		}
		if valid > 0 {
			for _, id := range ids {
				t := samples[id]
				if len(t.values[g.id]) > 0 || t.failures >= 3 || !t.uncertain[g.id] || j.ctx.Err() != nil {
					continue
				}
				confirmed := true
				for range 3 {
					a := p.sample(j, id, g.key, g.baseURL)
					if a.elapsed > 0 {
						t.values[g.id] = append(t.values[g.id], a.elapsed)
						t.failures = 0
						t.fault = false
						t.valid = true
						confirmed = false
						break
					}
					if !a.fault && !a.uncertain {
						confirmed = false
					}
				}
				group := &t.route.Groups[len(t.route.Groups)-1]
				if confirmed {
					t.fault = true
					group.Reason = "对照复测确认路线异常"
				} else if len(t.values[g.id]) > 0 {
					t.uncertain[g.id] = false
					group.Reason = "复测成功，纳入等权评分"
				}
				group.Successes = len(t.values[g.id])
				group.Score, _ = routeprobe.GroupScore(t.values[g.id])
			}
		}
		validCount := 0
		for _, id := range ids {
			if len(scores[id][g.id]) > 0 {
				validCount++
			}
		}
		if validCount != len(ids) {
			for _, id := range ids {
				t := samples[id]
				if len(t.values[g.id]) > 0 {
					t.route.Groups[len(t.route.Groups)-1].Reason = "其他候选无有效样本，排除"
				} else if validCount > 0 && t.uncertain[g.id] {
					t.fault = true
				}
			}
		}
		if j.progress != nil {
			j.progress("模型目录对照", (groupIndex+1)*len(ids), len(ids)*len(j.inputs.groups))
		}
	}
	if j.ctx.Err() != nil {
		return out
	}
	ranked, _ := routeprobe.StationScores(scores)
	now := time.Now().UnixMilli()
	for id, t := range samples {
		if t.valid || t.fault {
			out.health[id] = t.valid && !t.fault
		}
		t.route.Tested = now
		if score, ok := ranked[id]; ok {
			t.route.Score = score
			t.route.Reason = "有效"
		}
	}
	out.complete = true
	return out
}

func stationRoundRobinDistance(candidate, last int64) uint64 {
	if candidate > last {
		return uint64(candidate - last)
	}
	return uint64(int64(^uint64(0)>>1)-last) + uint64(candidate) + 1
}
