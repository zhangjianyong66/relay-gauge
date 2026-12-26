package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"relaygauge/internal/dbtraffic"
)

func TestTrafficPoolsReadMySQL(t *testing.T) {
	t.Setenv("RELAYGAUGE_DB_BULK_COMPRESS", "selective")
	policy, err := connectionPolicyFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	bench := newReadBenchmarkWithPolicy(t, 200, policy)
	bench.pair(t, "page200", 1, 1, func(w readWave) {
		if w.Phase != "cold" {
			return
		}
		checkTrafficDelta(t, w.Before, w.After, w.Counts)
		if w.Matched != 1 || w.HTTPFailures != 0 || !w.UnauthorizedDenied {
			t.Fatal("incomplete history page")
		}
		for _, r := range w.Rows {
			if r.Kind == "read" && r.Pool == "ranking" && r.SQL > 0 && r.Received > 0 {
				return
			}
		}
		t.Error("no metered bulk read on compressed pool")
	})
}

func TestDBTrafficPoolsMySQL(t *testing.T) {
	name := os.Getenv("RELAYGAUGE_TEST_TRAFFIC_POOLS")
	if name == "" {
		t.Skip("use ./scripts/test.sh db-traffic --pools")
	}
	if os.Getenv("RELAYGAUGE_TEST_PARALLEL_DB") != "1" {
		t.Fatal("requires disposable database")
	}
	smoke := os.Getenv("RELAYGAUGE_TEST_TRAFFIC_SMOKE") == "1"
	policy, err := connectionPolicyFromEnv()
	if err != nil || policy.legacy || !policy.SummaryRead || !policy.SummaryWorker || policy.BulkCompress == "off" {
		t.Fatal("invalid pool policy")
	}
	round, err := strconv.Atoi(os.Getenv("RELAYGAUGE_TEST_TRAFFIC_ROUND"))
	if err != nil || round < 1 || round > 5 {
		t.Fatal("invalid round")
	}
	sample := runTrafficPools(t, policy, smoke)
	sample.Name, sample.Round = name, round
	data, err := json.Marshal(sample)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("DB_POOL %s", data)
}

type poolWaits struct {
	mu      sync.Mutex
	samples map[string][]int64
}

func (w *poolWaits) observe(kind string, elapsed time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.samples != nil {
		w.samples[kind] = append(w.samples[kind], elapsed.Nanoseconds())
	}
}

func (w *poolWaits) swap(next map[string][]int64) map[string][]int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	previous := w.samples
	w.samples = next
	return previous
}

type trialPoolStats struct {
	Before, After        sql.DBStats
	Compression          bool
	NormalNS, PressureNS []int64
}

type poolSample struct {
	Name            string
	Round           int
	Policy          connectionPolicy
	Mixed           databaseTrafficWindow
	Pools           [2]map[string]*trialPoolStats
	WaitNS          [2]map[string][]int64
	App, MySQL      *processUsage
	Reads           []readWave
	ReadCompression map[string]bool
}

func negotiatedCompression(t *testing.T, db *sql.DB) bool {
	t.Helper()
	var key, value string
	if db == nil || db.QueryRowContext(t.Context(), "SHOW SESSION STATUS LIKE 'Compression'").Scan(&key, &value) != nil || (value != "ON" && value != "OFF") {
		t.Fatal("missing negotiated compression status")
	}
	return value == "ON"
}

func runTrafficPools(t *testing.T, p connectionPolicy, smoke bool) poolSample {
	result := poolSample{Policy: p}
	var waits [2]poolWaits
	meters := [2]*dbtraffic.Meter{{}, {}}
	observer := newTrafficObserver(t)
	work := newTrafficWorkloadWithPools(t, meters, p, &waits)
	var pools [2]map[string]*sql.DB
	for i, h := range work.nodes {
		pools[i] = map[string]*sql.DB{"main": h.workspace.db, "ranking": h.workspace.rankingDB}
		result.Pools[i] = make(map[string]*trialPoolStats)
		for name, db := range pools[i] {
			result.Pools[i][name] = &trialPoolStats{Compression: negotiatedCompression(t, db)}
		}
	}
	warmup, duration, size, pairs := 120*time.Second, 300*time.Second, 16000, 20
	if smoke {
		warmup, duration, size, pairs = 2*time.Second, 5*time.Second, 200, 1
	}
	result.Mixed = work.measureWindow(observer, meters, "mixed", warmup, duration, func() func() {
		for i, node := range pools {
			for name, db := range node {
				result.Pools[i][name].Before = db.Stats()
			}
			waits[i].swap(make(map[string][]int64))
		}
		stop := sampleProcesses()
		return func() {
			result.App, result.MySQL = stop()
			for i, node := range pools {
				result.WaitNS[i] = waits[i].swap(nil)
				for name, db := range node {
					result.Pools[i][name].After = db.Stats()
				}
			}
		}
	})
	// Never add these synthetic checkouts to the equal-work mixed window.
	for i, node := range pools {
		s := work.nodes[i].workspace
		lock, err := s.namedLock(t.Context(), "pool-trial", s.nodeID, false)
		if err != nil || lock == nil {
			t.Fatal("named lock unavailable")
		}
		defer lock.release()
		for _, name := range []string{"main", "ranking"} {
			stats := result.Pools[i][name]
			stats.NormalNS = probePool(t, node[name], 1, 20, lock)
			stats.PressureNS = probePool(t, node[name], 50, 1, lock)
		}
		lock.release()
		select {
		case <-s.lost():
			t.Fatal("lost working session during pool probes")
		default:
		}
	}
	work.close()
	bench := newReadBenchmarkWithPolicy(t, size, p)
	result.ReadCompression = map[string]bool{"main": negotiatedCompression(t, bench.main), "ranking": negotiatedCompression(t, bench.ranking)}
	for _, scene := range []string{"history", "page200"} {
		for pair := range pairs {
			bench.pair(t, scene, 1, pair+1, func(w readWave) { result.Reads = append(result.Reads, w) })
		}
	}
	return result
}

// Include admission, dialing and verification in checkout time. The working session and a
// named lock are already held; ownership checks must still get a third session.
func probePool(t *testing.T, db *sql.DB, users, rounds int, lock *storeNamedLock) []int64 {
	var times []int64
	for range rounds {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		start := make(chan struct{})
		batch := make([]int64, users)
		var ready, done sync.WaitGroup
		ready.Add(users)
		for i := range users {
			done.Go(func() {
				ready.Done()
				<-start
				began := time.Now()
				conn, release, err := lock.owner.borrow(ctx, db, true)
				batch[i] = time.Since(began).Nanoseconds()
				if err != nil {
					t.Error("pool checkout failed")
					return
				}
				defer release()
				if users > 1 {
					time.Sleep(2 * time.Millisecond)
				}
				if conn.Close() != nil {
					t.Error("pool checkin failed")
				}
			})
		}
		ready.Wait()
		close(start)
		if lock.checkOwner(ctx) != nil {
			t.Error("lock ownership unavailable")
		}
		done.Wait()
		cancel()
		times = append(times, batch...)
	}
	return times
}

// Linux process ticks and sampled resident pages. Never expose PIDs, paths
// or command lines; unsupported or discontinuous observations stay unknown.
type processUsage struct {
	Ticks, PeakRSS, Samples int64
}

type processSampler struct {
	pid         int
	start, last int64
	usage       processUsage
	invalid     bool
}

func (s *processSampler) sample() {
	if s.invalid {
		return
	}
	s.invalid = true
	data, err := os.ReadFile("/proc/" + strconv.Itoa(s.pid) + "/stat")
	if err != nil {
		return
	}
	// comm can contain spaces and parentheses. The remaining fields start at 3.
	fields := strings.Fields(string(data[strings.LastIndexByte(string(data), ')')+1:]))
	if len(fields) < 22 {
		return
	}
	var values [4]int64
	for i, n := range []int{14, 15, 22, 24} {
		values[i], err = strconv.ParseInt(fields[n-3], 10, 64)
		if err != nil || values[i] < 0 {
			return
		}
	}
	ticks := values[0] + values[1]
	if s.usage.Samples == 0 {
		s.start, s.last = values[2], ticks
	}
	if values[2] != s.start || ticks < s.last || values[3] == 0 {
		return
	}
	s.usage.Ticks += ticks - s.last
	s.usage.PeakRSS = max(s.usage.PeakRSS, values[3]*int64(os.Getpagesize()))
	s.usage.Samples++
	s.last = ticks
	s.invalid = false
}

func (s *processSampler) result() *processUsage {
	if s.invalid {
		return nil
	}
	return &s.usage
}

func sampleProcesses() func() (*processUsage, *processUsage) {
	pid, _ := strconv.Atoi(os.Getenv("RELAYGAUGE_TEST_MYSQL_PID"))
	app, server := processSampler{pid: os.Getpid()}, processSampler{pid: pid}
	sample := func() { app.sample(); server.sample() }
	sample()
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				sample()
			case <-stop:
				sample()
				return
			}
		}
	}()
	return func() (*processUsage, *processUsage) {
		close(stop)
		<-done
		return app.result(), server.result()
	}
}
