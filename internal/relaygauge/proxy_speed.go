package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"time"
)

const speedDownloadBytes = 5 << 20
const speedLatencyConcurrency = 200

type speedResult struct {
	TestedAt       string `json:"tested_at"`
	Successes      int    `json:"successes"`
	Samples        int    `json:"samples"`
	MedianMS       int64  `json:"median_ms"`
	Bytes          int64  `json:"bytes"`
	BytesPerSecond int64  `json:"bytes_per_second"`
	Error          string `json:"error,omitempty"`
}

// 同一进程内下载独占带宽。延迟测试仅允许五个不同节点并发。
func (s *store) measureSpeed(ctx context.Context, id, kind string) (speedResult, error) {
	s.speedMu.Lock()
	if s.speedJobs == nil {
		s.speedJobs = make(map[string]string)
	}
	if speedTestBusy(s.speedJobs, id, kind) {
		s.speedMu.Unlock()
		return speedResult{}, validationError("测速繁忙，请稍后重试。")
	}
	s.speedJobs[id] = kind
	s.speedMu.Unlock()
	defer func() { s.speedMu.Lock(); delete(s.speedJobs, id); s.speedMu.Unlock() }()

	var transport http.RoundTripper
	err := s.transaction(func(dbctx context.Context, tx *sql.Tx) error {
		node, err := s.loadProxyNodeByID(dbctx, tx, id)
		if err != nil {
			return err
		}
		transport = newProxyProbeTransport(node)
		return nil
	})
	if err != nil {
		return speedResult{}, err
	}
	result := runSpeedTest(ctx, transport, kind)
	if err := ctx.Err(); err != nil {
		return speedResult{}, err
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return speedResult{}, err
	}
	err = s.transaction(func(dbctx context.Context, tx *sql.Tx) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var available bool
		if err := tx.QueryRowContext(dbctx, "SELECT available FROM proxy_nodes WHERE node_id=? AND id=? FOR UPDATE", s.nodeID, id).Scan(&available); err == sql.ErrNoRows || err == nil && !available {
			return validationError("测速节点已不可用。")
		} else if err != nil {
			return err
		}
		_, err := tx.ExecContext(dbctx, `INSERT INTO proxy_speed_results(node_id,proxy_node_id,kind,result_json) VALUES(?,?,?,?)
 ON DUPLICATE KEY UPDATE result_json=VALUES(result_json)`, s.nodeID, id, kind, raw)
		return err
	})
	return result, err
}

func speedTestBusy(jobs map[string]string, id, kind string) bool {
	if jobs[id] != "" {
		return true
	}
	if kind == "download" {
		return len(jobs) > 0
	}
	latencyJobs := 0
	for _, running := range jobs {
		if running != "latency" {
			return true
		}
		latencyJobs++
	}
	return latencyJobs >= speedLatencyConcurrency
}

func runSpeedTest(ctx context.Context, t http.RoundTripper, kind string) speedResult {
	result := speedResult{Samples: 3}
	amount, timeout := 0, 8*time.Second
	if kind == "download" {
		amount, timeout, result.Samples = speedDownloadBytes, 20*time.Second, 1
	}
	client := http.Client{Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if kind == "latency" {
		return runLatencySamples(ctx, &client, timeout)
	}
	var times []int64
	for i := 0; i < result.Samples && ctx.Err() == nil; i++ {
		sample, cancel := context.WithTimeout(ctx, timeout)
		elapsed, failure := measureSample(sample, &client, amount, &result)
		if sample.Err() == context.DeadlineExceeded {
			failure = "超时"
		}
		cancel()
		if failure != "" {
			result.Error = failure
			continue
		}
		result.Successes++
		times = append(times, elapsed.Milliseconds())
	}
	if result.Successes > 0 {
		sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
		result.MedianMS = medianLatencyMS(times)
		result.Error = ""
	} else {
		result.BytesPerSecond = 0
	}
	result.TestedAt = time.Now().UTC().Format(time.RFC3339Nano)
	return result
}

func runLatencySamples(ctx context.Context, client *http.Client, timeout time.Duration) speedResult {
	result := speedResult{Samples: 3}
	if ctx.Err() != nil {
		result.TestedAt = time.Now().UTC().Format(time.RFC3339Nano)
		return result
	}
	type sampleResult struct {
		elapsed time.Duration
		failure string
	}
	results := make(chan sampleResult, result.Samples)
	for i := 0; i < result.Samples; i++ {
		go func() {
			sample, cancel := context.WithTimeout(ctx, timeout)
			elapsed, failure := measureSample(sample, client, 0, &speedResult{})
			if sample.Err() == context.DeadlineExceeded {
				failure = "超时"
			}
			cancel()
			results <- sampleResult{elapsed: elapsed, failure: failure}
		}()
	}
	var times []int64
	for i := 0; i < result.Samples; i++ {
		sample := <-results
		if sample.failure != "" {
			if result.Error == "" {
				result.Error = sample.failure
			}
			continue
		}
		result.Successes++
		times = append(times, sample.elapsed.Milliseconds())
	}
	if result.Successes > 0 {
		sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
		result.MedianMS = medianLatencyMS(times)
		result.Error = ""
	}
	result.TestedAt = time.Now().UTC().Format(time.RFC3339Nano)
	return result
}

func measureSample(ctx context.Context, c *http.Client, amount int, r *speedResult) (time.Duration, string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("https://speed.cloudflare.com/__down?bytes=%d", amount), nil)
	if err != nil {
		return 0, "无法创建请求"
	}
	req.Header.Set("Accept-Encoding", "identity")
	req.Close = true
	start := time.Now()
	response, err := c.Do(req)
	elapsed := time.Since(start)
	if err != nil {
		return 0, "连接失败"
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return 0, fmt.Sprintf("HTTP %d", response.StatusCode)
	}
	if amount == 0 {
		return elapsed, ""
	}
	if enc := response.Header.Get("Content-Encoding"); enc != "" && enc != "identity" {
		return 0, "响应编码异常"
	}
	start = time.Now()
	r.Bytes, err = io.CopyN(io.Discard, response.Body, int64(amount))
	duration := time.Since(start)
	if err != nil || duration <= 0 {
		return 0, "下载中断"
	}
	r.BytesPerSecond = int64(float64(r.Bytes) / duration.Seconds())
	return elapsed, ""
}
