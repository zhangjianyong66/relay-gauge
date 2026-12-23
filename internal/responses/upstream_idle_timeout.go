package responses

import (
	"io"
	"sync"
	"time"
)

const upstreamIdleTimeoutMessage = "上游连续 2 分钟未返回响应数据。"

type upstreamIdleWatch struct {
	mu      sync.Mutex
	timeout time.Duration
	timer   *time.Timer
	cancel  func()
	expired bool
}

func newUpstreamIdleWatch(timeout time.Duration, cancel func()) *upstreamIdleWatch {
	return &upstreamIdleWatch{timeout: timeout, cancel: cancel}
}

func (watch *upstreamIdleWatch) start() {
	watch.mu.Lock()
	defer watch.mu.Unlock()
	if watch.timer == nil {
		watch.timer = time.AfterFunc(watch.timeout, watch.expire)
	}
}

func (watch *upstreamIdleWatch) reset() {
	watch.mu.Lock()
	defer watch.mu.Unlock()
	if watch.timer != nil && !watch.expired {
		watch.timer.Reset(watch.timeout)
	}
}

func (watch *upstreamIdleWatch) expire() {
	watch.mu.Lock()
	defer watch.mu.Unlock()
	if watch.expired {
		return
	}
	watch.expired = true
	watch.cancel()
}

func (watch *upstreamIdleWatch) expiredState() bool {
	watch.mu.Lock()
	defer watch.mu.Unlock()
	return watch.expired
}

func (watch *upstreamIdleWatch) timeoutMessage() string {
	if watch.expiredState() {
		return upstreamIdleTimeoutMessage
	}
	return "上游请求超过 10 分钟总时限。"
}

func (watch *upstreamIdleWatch) timeoutCode() string {
	if watch.expiredState() {
		return "upstream_idle_timeout"
	}
	return "upstream_timeout"
}

func (watch *upstreamIdleWatch) stop() {
	watch.mu.Lock()
	defer watch.mu.Unlock()
	if watch.timer != nil {
		watch.timer.Stop()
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
