package relaygauge

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestBackgroundDispatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		wake := make(chan struct{}, 1)
		start := time.Now()
		first := true
		calls := make(chan time.Duration, 8)
		go runBackground(ctx, wake, func() (time.Time, error) {
			elapsed := time.Since(start)
			if first {
				first = false
				signalBackground(wake)
				signalBackground(wake)
			}
			calls <- elapsed
			if elapsed < 4*time.Second {
				return start.Add(4 * time.Second), nil
			}
			return time.Time{}, nil
		})
		if got := <-calls; got != 0 {
			t.Fatalf("startup after %s", got)
		}
		time.Sleep(time.Second)
		signalBackground(wake)
		for _, want := range []time.Duration{0, time.Second, 4 * time.Second, 34 * time.Second} {
			if got := <-calls; got != want {
				t.Fatalf("dispatch at %s, want %s", got, want)
			}
		}
	})
}

func TestBackgroundRetryAndRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		calls := make(chan time.Time, 1)
		nCalls := 0
		go runBackground(ctx, nil, func() (time.Time, error) {
			calls <- time.Now()
			nCalls++
			if nCalls == 8 {
				return time.Now().Add(300 * time.Millisecond), nil
			}
			return time.Time{}, context.DeadlineExceeded
		})
		previous := <-calls
		for _, n := range []int{1, 2, 4, 8, 15, 30, 30} {
			now := <-calls
			want := time.Duration(n) * time.Second
			if elapsed := now.Sub(previous); elapsed > want || elapsed < want-want/10 {
				t.Fatalf("retry after %s, want %s with jitter", elapsed, want)
			}
			previous = now
		}
		recovered := <-calls
		if recovered.Sub(previous) != 300*time.Millisecond || (<-calls).Sub(recovered) > time.Second {
			t.Fatal("recovery failed to reset deadline and backoff")
		}
	})
}

func TestBackgroundBusinessDeadlineSurvivesFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		calls := make(chan time.Duration, 1)
		go runBackground(ctx, nil, func() (time.Time, error) {
			elapsed := time.Since(start)
			calls <- elapsed
			if elapsed == 0 {
				return start.Add(1500 * time.Millisecond), context.DeadlineExceeded
			}
			return time.Time{}, context.DeadlineExceeded
		})
		<-calls
		<-calls
		if at := <-calls; at != 1500*time.Millisecond {
			t.Fatalf("known deadline lost during backoff: %v", at)
		}
	})
}
