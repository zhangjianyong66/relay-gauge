package relaygauge

import (
	"context"
	"math/rand/v2"
	"time"
)

func signalBackground(wake chan<- struct{}) {
	select {
	case wake <- struct{}{}:
	default:
	}
}

func earlier(a, b time.Time) time.Time {
	if a.IsZero() || !b.IsZero() && b.Before(a) {
		return b
	}
	return a
}

// Each worker owns its timer. The buffer retains a change committed while the
// worker was busy. A zero deadline means only remote discovery is pending.
func runBackground(ctx context.Context, wake <-chan struct{}, dispatch func() (time.Time, error)) {
	steps := [...]int{1, 2, 4, 8, 15, 30}
	failures := 0
	var known time.Time
	for ctx.Err() == nil {
		start := time.Now()
		due, err := dispatch()
		if err != nil {
			wait := time.Duration(steps[failures]) * time.Second
			failures = min(failures+1, len(steps)-1)
			// Never defer an independent business deadline behind a failed scan.
			if known.After(start) {
				due = earlier(due, known)
			}
			known = due
			due = earlier(due, time.Now().Add(wait-rand.N(wait/10)))
		} else {
			known = due
			failures = 0
		}
		due = earlier(due, start.Add(30*time.Second))
		timer := time.NewTimer(time.Until(due))
		select {
		case <-ctx.Done():
		case <-wake:
		case <-timer.C:
		}
		timer.Stop()
	}
}
