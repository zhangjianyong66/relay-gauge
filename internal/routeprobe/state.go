package routeprobe

import (
	"fmt"
	"slices"
	"time"
)

const Direct = "direct"
const Period = 5 * time.Minute

// Health is retained independently of whether the latest round was comparable.
// Timestamps are Unix milliseconds; durations are nanoseconds.
type Route struct {
	Name           string        `json:"name"`
	Header         time.Duration `json:"header"`
	Score          time.Duration `json:"score"`
	Tested         int64         `json:"tested"`
	Groups         []Group       `json:"groups,omitempty"`
	Reason         string        `json:"reason,omitempty"`
	Failures       []int64       `json:"failures,omitempty"`
	Until          int64         `json:"until"`
	RecoveryFailed bool          `json:"recovery_failed,omitempty"`
	Removed        bool          `json:"removed,omitempty"`
}
type Group struct {
	Name      string        `json:"name"`
	Score     time.Duration `json:"score"`
	Successes int           `json:"successes"`
	Reason    string        `json:"reason"`
}
type Event struct {
	At      int64  `json:"at"`
	Message string `json:"message"`
}
type ProbeStatus struct {
	Status      string `json:"status,omitempty"`
	Phase       string `json:"phase,omitempty"`
	StartedAt   int64  `json:"started_at,omitempty"`
	UpdatedAt   int64  `json:"updated_at,omitempty"`
	CompletedAt int64  `json:"completed_at,omitempty"`
	Done        int    `json:"done,omitempty"`
	Total       int    `json:"total,omitempty"`
	Error       string `json:"error,omitempty"`
	Reason      string `json:"reason,omitempty"`
}
type Comparison struct {
	TestedAt     int64         `json:"tested_at,omitempty"`
	Comparable   bool          `json:"comparable"`
	Best         string        `json:"best,omitempty"`
	BestScore    time.Duration `json:"best_score,omitempty"`
	Current      string        `json:"current,omitempty"`
	CurrentScore time.Duration `json:"current_score,omitempty"`
	ThresholdMet bool          `json:"threshold_met"`
	Switched     bool          `json:"switched"`
	Decision     string        `json:"decision,omitempty"`
}
type State struct {
	Current    string            `json:"current"` // last effective route, even when blocked
	Blocked    bool              `json:"blocked"`
	Chosen     bool              `json:"chosen"`
	Routes     map[string]*Route `json:"routes"`
	History    []Event           `json:"history"`
	Decision   string            `json:"decision"`
	Next       int64             `json:"next"`
	Probe      ProbeStatus       `json:"probe,omitempty"`
	Comparison Comparison        `json:"comparison,omitempty"`
}

func (s *State) Prune(now time.Time) {
	cutoff := now.Add(-30 * 24 * time.Hour).UnixMilli()
	s.History = slices.DeleteFunc(s.History, func(e Event) bool { return e.At <= cutoff })
	if len(s.History) > 100 {
		s.History = s.History[:100]
	}
}
func (s *State) Log(now time.Time, message string) {
	s.History = append([]Event{{now.UnixMilli(), message}}, s.History...)
	s.Prune(now)
}
func (s *State) Name(id string) string {
	if id == Direct {
		return "直连"
	}
	if r := s.Routes[id]; r != nil && r.Name != "" {
		return r.Name
	}
	return id[:min(len(id), 8)]
}
func (s *State) best(now time.Time) string {
	best := ""
	for id, r := range s.Routes {
		if r.Removed || r.Until != 0 || r.Tested <= now.Add(-Period).UnixMilli() || r.Score <= 0 {
			continue
		}
		if best == "" || r.Score < s.Routes[best].Score || r.Score == s.Routes[best].Score && id < best {
			best = id
		}
	}
	return best
}
func (s *State) choose(now time.Time, id, reason string) {
	s.Decision = reason
	if id == "" {
		if !s.Blocked {
			s.Log(now, "暂无可用代理路线 · "+reason)
		}
		s.Blocked = true
		return
	}
	if id != s.Current || s.Blocked || !s.Chosen {
		s.Log(now, s.Name(s.Current)+" → "+s.Name(id)+" · "+reason)
	}
	s.Current, s.Chosen, s.Blocked = id, true, false
}
func (s *State) Failover(now time.Time, why string) { s.choose(now, s.best(now), why) }
func (s *State) Observe(id string, success bool, now time.Time) {
	r := s.Routes[id]
	if r == nil || r.Until != 0 {
		return
	}
	if success {
		r.Failures = nil
		return
	}
	r.Failures = slices.DeleteFunc(r.Failures, func(ms int64) bool { return ms < now.Add(-2*time.Minute).UnixMilli() })
	r.Failures = append(r.Failures, now.UnixMilli())
	if len(r.Failures) < 3 {
		return
	}
	r.Until = now.Add(time.Minute).UnixMilli()
	r.Failures = nil
	r.Score = 0
	s.Log(now, s.Name(id)+" · 2 分钟内连续失败 3 次，暂停 60 秒")
	if id == s.Current && !s.Blocked {
		s.Failover(now, "当前路线暂停，改选有效候选")
	}
}
func (s *State) Recover(id string, successes int, now time.Time) {
	r := s.Routes[id]
	if r == nil || r.Until == 0 || r.Until > now.UnixMilli() {
		return
	}
	r.RecoveryFailed = successes < 2
	if r.RecoveryFailed {
		r.Until = now.Add(time.Minute).UnixMilli()
		s.Log(now, s.Name(id)+" · 恢复验证失败，再暂停 60 秒")
		return
	}
	r.Until = 0
	r.Failures = nil
	r.Reason = "已恢复，等待排名"
	s.Next = 0
	s.Log(now, s.Name(id)+" · 恢复参选")
}

// Apply only accepts a finished round. A route failing all samples for a group
// excludes that group globally, never just from that route's denominator.
func (s *State) Apply(now time.Time, results map[string]*Route, health map[string]bool, complete bool) {
	if !complete {
		return
	}
	comparable := false
	for _, result := range results {
		if result.Score > 0 {
			comparable = true
			break
		}
	}
	bestBefore := s.Current
	s.Comparison = Comparison{TestedAt: now.UnixMilli(), Current: bestBefore}
	for id, ok := range health {
		s.Observe(id, ok, now)
	}
	if !comparable {
		s.Decision = "没有共同有效分组，等待下一轮"
		s.Comparison.Decision = s.Decision
		return
	}
	for id, result := range results {
		old := s.Routes[id]
		if old == nil || old.Until != 0 {
			continue
		}
		result.Failures = old.Failures
		s.Routes[id] = result
	}
	best := s.best(now)
	if best == "" {
		s.Decision = "没有共同有效分组，等待下一轮"
		s.Comparison.Decision = s.Decision
		return
	}
	s.Comparison.Comparable = true
	s.Comparison.Best = best
	s.Comparison.BestScore = s.Routes[best].Score
	if current := s.Routes[bestBefore]; current != nil {
		s.Comparison.CurrentScore = current.Score
	}
	if s.Blocked || !s.Chosen {
		s.choose(now, best, "按共同分组等权均值选出最快路线")
		s.Comparison.Switched = s.Current != bestBefore
		s.Comparison.Decision = s.Decision
		return
	}
	if s.Current != bestBefore {
		return
	}
	r := s.Routes[s.Current]
	if r == nil || r.Score <= 0 || r.Tested <= now.Add(-Period).UnixMilli() {
		s.Decision = "缺少有效对照，保持当前路线"
		s.Comparison.Decision = s.Decision
		return
	}
	if best != s.Current && ShouldSwitch(r.Score, s.Routes[best].Score) {
		s.Comparison.ThresholdMet = true
		s.choose(now, best, fmt.Sprintf("候选路线更快 · %s → %s", r.Score.Round(time.Microsecond), s.Routes[best].Score.Round(time.Microsecond)))
		s.Comparison.Switched = s.Current != bestBefore
		s.Comparison.Decision = s.Decision
		return
	}
	s.Decision = "当前路线最快，保持当前路线"
	s.Comparison.Decision = s.Decision
}
