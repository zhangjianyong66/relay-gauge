package responses

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

var errUpstreamIdle = errors.New("upstream idle timeout")

// SetTimeouts configures the proxy before serving requests. Non-positive
// durations select the corresponding default independently.
func (p *Proxy) SetTimeouts(idle, total time.Duration) {
	if idle <= 0 {
		idle = upstreamIdleTimeout
	}
	if total <= 0 {
		total = responsesTimeout
	}
	p.idleTimeout, p.totalTimeout = idle, total
}

func (p *Proxy) timeoutFailure(ctx context.Context) (code, reason string) {
	if errors.Is(context.Cause(ctx), errUpstreamIdle) {
		return "upstream_idle_timeout", "上游连续 " + timeoutDuration(p.idleTimeout) + "未返回响应数据。"
	}
	return "upstream_timeout", "上游请求超过 " + timeoutDuration(p.totalTimeout) + "总时限。"
}

func timeoutDuration(d time.Duration) string {
	switch {
	case d%time.Minute == 0:
		return fmt.Sprintf("%d 分钟", d/time.Minute)
	case d%time.Second == 0:
		return fmt.Sprintf("%d 秒", d/time.Second)
	case d%time.Millisecond == 0:
		return fmt.Sprintf("%d 毫秒", d/time.Millisecond)
	default:
		return d.String()
	}
}

type upstreamIdleWatch struct {
	mu       sync.Mutex
	timeout  time.Duration
	timer    *time.Timer
	cancel   context.CancelCauseFunc
	deadline time.Time
}

func newUpstreamIdleWatch(timeout time.Duration, cancel context.CancelCauseFunc) *upstreamIdleWatch {
	return &upstreamIdleWatch{timeout: timeout, cancel: cancel}
}

func (watch *upstreamIdleWatch) start() {
	watch.mu.Lock()
	defer watch.mu.Unlock()
	if watch.timer == nil {
		watch.deadline = time.Now().Add(watch.timeout)
		watch.timer = time.AfterFunc(watch.timeout, watch.expire)
	}
}

func (watch *upstreamIdleWatch) reset() {
	watch.mu.Lock()
	defer watch.mu.Unlock()
	if watch.timer != nil {
		now := time.Now()
		if !now.Before(watch.deadline) {
			watch.cancel(errUpstreamIdle)
			return
		}
		watch.deadline = now.Add(watch.timeout)
	}
}

func (watch *upstreamIdleWatch) expire() {
	watch.mu.Lock()
	defer watch.mu.Unlock()
	if watch.timer == nil {
		return
	}
	// A read may have extended the deadline while this callback was queued.
	if delay := time.Until(watch.deadline); delay > 0 {
		watch.timer.Reset(delay)
		return
	}
	watch.cancel(errUpstreamIdle)
}

func (watch *upstreamIdleWatch) stop() {
	watch.mu.Lock()
	defer watch.mu.Unlock()
	if watch.timer != nil {
		watch.timer.Stop()
		watch.timer = nil
	}
}

type upstreamActivityReader struct {
	io.Reader
	activity func()
}

func (reader *upstreamActivityReader) Read(buffer []byte) (int, error) {
	n, err := reader.Reader.Read(buffer)
	if n > 0 {
		reader.activity()
	}
	return n, err
}
