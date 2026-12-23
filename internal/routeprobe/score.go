// Package routeprobe contains the deterministic scoring rules used by station
// route probing. It has no persistence or network side effects.
package routeprobe

import (
	"sort"
	"time"
)

const MinimumCandidates = 6
const FastRouteThreshold = 500 * time.Millisecond

// GroupScore applies the route-probe sample rule: three successes use the
// median, two use their arithmetic mean, one uses that sample, and zero is
// unavailable. Durations are kept at nanosecond precision for deterministic
// comparisons even though the UI may display milliseconds.
func GroupScore(samples []time.Duration) (time.Duration, bool) {
	if len(samples) == 0 {
		return 0, false
	}
	ordered := append([]time.Duration(nil), samples...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i] < ordered[j] })
	mid := len(ordered) / 2
	if len(ordered)%2 == 1 {
		return ordered[mid], true
	}
	return ordered[mid-1] + (ordered[mid]-ordered[mid-1])/2, true
}

// StationScores compares candidates over the intersection of group IDs that
// have at least one valid sample for every candidate. Each common group gets
// equal weight, independent of traffic volume. A false result means there is
// no valid comparison for this round.
func StationScores(samples map[string]map[int64][]time.Duration) (map[string]time.Duration, bool) {
	scores := make(map[string]time.Duration)
	var count time.Duration
	for _, groups := range samples {
		for id := range groups {
			common := true
			for _, other := range samples {
				if len(other[id]) == 0 {
					common = false
					break
				}
			}
			if !common {
				continue
			}
			count++
			for key, g := range samples {
				score, _ := GroupScore(g[id])
				scores[key] += score
			}
		}
		break
	}
	for key := range scores {
		scores[key] /= count
	}
	return scores, count > 0
}

// SelectCandidates keeps every route strictly below 500ms, then adds the
// fastest remaining measured routes until six are selected. The currently
// active route is always included for a complete comparison, even if it is
// slower than the initial candidate set. Routes without a measurement cannot
// be ranked and are not selected unless supplied as currentRoute.
func SelectCandidates(latencies map[string]time.Duration, currentRoute string) map[string]bool {
	selected := make(map[string]bool)
	ordered := make([]string, 0, len(latencies))
	for routeID, latency := range latencies {
		if latency < FastRouteThreshold {
			selected[routeID] = true
		}
		ordered = append(ordered, routeID)
	}
	sort.Slice(ordered, func(i, j int) bool {
		left, right := latencies[ordered[i]], latencies[ordered[j]]
		if left == right {
			return ordered[i] < ordered[j]
		}
		return left < right
	})
	for _, routeID := range ordered {
		if len(selected) >= MinimumCandidates {
			break
		}
		selected[routeID] = true
	}
	if currentRoute != "" {
		selected[currentRoute] = true
	}
	return selected
}

// ShouldSwitch reports whether candidate is strictly faster than current.
func ShouldSwitch(current, candidate time.Duration) bool {
	if current <= 0 || candidate < 0 {
		return false
	}
	return candidate < current
}
