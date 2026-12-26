package relaygauge

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"relaygauge/internal/dbtraffic"
)

// Small fixture contract, also runnable without the opt-in scale benchmark.
func TestTrafficReadBusinessMySQL(t *testing.T) {
	bench := newReadBenchmark(t, 200)
	bench.run(t, []int{1, 5}, true, func(wave readWave) {
		checkTrafficDelta(t, wave.Before, wave.After, wave.Counts)
		if wave.Matched != wave.Users || !wave.UnauthorizedDenied || wave.Counts.Failed != 0 {
			t.Errorf("%s/%s: verified %d of %d", wave.Scene, wave.Phase, wave.Matched, wave.Users)
		}
	})
	// Exercise a fresh physical connection after the metered waves. The
	// default replay must enforce the same identity policy as the service.
	if _, err := bench.main.ExecContext(t.Context(), "UPDATE relaygauge_database_identity SET database_id=REPEAT('0',32)"); err != nil {
		t.Fatal(err)
	}
	bench.ranking.SetMaxIdleConns(0)
	if bench.ranking.PingContext(t.Context()) == nil || bench.main.PingContext(t.Context()) == nil {
		t.Fatal("business read replay continued after database identity change")
	}
}

type readWave struct {
	History, Works, Users, Pair int
	Scene, Phase                string
	Parts                       []string
	Before, After               serverTraffic
	Counts                      dbtraffic.Counts
	Rows                        []dbtraffic.Row
	NS                          []int64
	Matched, HTTPFailures       int
	UnauthorizedDenied          bool
}

func (b *readBenchmark) run(t *testing.T, levels []int, smoke bool, emit func(readWave)) {
	for _, scene := range []string{"overview", "trend", "ranking", "today", "history", "page200", "channels", "scopes", "detail", "groups", "works", "unchanged", "progress", "all"} {
		if scene == "progress" {
			if _, err := b.main.Exec(`DELETE FROM run_detection WHERE run_id=?`, b.works); err != nil {
				t.Fatal(err)
			}
			if _, err := b.main.Exec(`UPDATE runs SET status='running',html=NULL WHERE id=?`, b.works); err != nil {
				t.Fatal(err)
			}
			if _, err := b.main.Exec(`INSERT INTO run_generation_metrics(run_id,started_at_ms,character_count,output_tokens,failure_kind)
 VALUES(?,?,240,80,'')`, b.works, b.anchor.UnixMilli()); err != nil {
				t.Fatal(err)
			}
			if _, err := b.main.Exec(`INSERT INTO generation_jobs(group_id,run_id,instance_id,phase) VALUES(?,?,'fixture','running')`, b.first+9, b.works); err != nil {
				t.Fatal(err)
			}
		}
		for _, users := range levels {
			pairs := (20 + users - 1) / users
			if scene == "ranking" && users == 1 {
				pairs = 31
			}
			if smoke {
				pairs = 1
			}
			for i := range pairs {
				b.pair(t, scene, users, i+1, emit)
			}
		}
	}
}

func (b *readBenchmark) snapshot(t *testing.T) serverTraffic {
	// COM_QUIT does not wait for a reply. Give retired pool connections time
	// to exit, then wait for idle sessions, never for particular counter values.
	time.Sleep(5 * time.Millisecond)
	b.observer.waitForSessionState(t, `SELECT NOT EXISTS(SELECT 1 FROM performance_schema.threads WHERE PROCESSLIST_USER=? AND PROCESSLIST_COMMAND <> 'Sleep')`, b.config.User)
	return b.observer.snapshot(t)
}

func (b *readBenchmark) pair(t *testing.T, scene string, users, pair int, emit func(readWave)) {
	primary, closePrimary := b.handler(t, "node-a")
	defer closePrimary()
	other := primary
	if scene == "scopes" && users > 1 {
		var closeOther func()
		other, closeOther = b.handler(t, "node-b")
		defer closeOther()
	}
	handlers := make([]*benchmarkHandler, users)
	sessions := make([]*http.Cookie, users)
	for i := range users {
		handlers[i] = primary
		if i%2 == 1 {
			handlers[i] = other
		}
		sessions[i] = &http.Cookie{Name: sessionCookie, Value: handlers[i].createSession()}
	}
	parts := []string{scene}
	if scene == "groups" {
		parts = []string{"unchanged", "config", "filter", "summary"}
	}
	for _, phase := range []string{"cold", "hot"} {
		wave := readWave{History: b.size, Works: b.works, Users: users, Pair: pair, Scene: scene, Phase: phase, Parts: parts, NS: make([]int64, users)}
		responses := make([][]*httptest.ResponseRecorder, users)
		start := make(chan struct{})
		var ready, done sync.WaitGroup
		ready.Add(users)
		for i := range users {
			requests := make([]*http.Request, len(parts))
			responses[i] = make([]*httptest.ResponseRecorder, len(parts))
			for j, part := range parts {
				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, b.path(part, i), nil)
				req.AddCookie(sessions[i])
				if scene == "scopes" {
					req.Header.Set("Cache-Control", "no-cache")
				}
				requests[j], responses[i][j] = req, httptest.NewRecorder()
			}
			done.Go(func() {
				ready.Done()
				<-start
				began := time.Now()
				serve := func(j int) { handlers[i].ServeHTTP(responses[i][j], requests[j]) }
				serve(0)
				if scene == "groups" {
					// Match the page: changes, config and filter in parallel, then summaries.
					var parallel sync.WaitGroup
					parallel.Go(func() { serve(1) })
					serve(2)
					parallel.Wait()
					serve(3)
				}
				wave.NS[i] = time.Since(began).Nanoseconds()
			})
		}
		ready.Wait()
		b.config.meter.Drain()
		wave.Before = b.snapshot(t)
		close(start)
		done.Wait()
		wave.After = b.snapshot(t)
		sample := b.config.meter.Drain()
		wave.Counts, wave.Rows = sample.Total, sample.Rows
		for i, results := range responses {
			matched := true
			for j, res := range results {
				if res.Code != http.StatusOK {
					wave.HTTPFailures++
					matched = false
				} else if !b.matches(parts[j], i, res.Body.Bytes()) {
					matched = false
				}
			}
			if matched {
				wave.Matched++
			}
		}
		// Probe after authenticated users have populated caches, outside the wave.
		wave.UnauthorizedDenied = true
		for i, h := range handlers {
			if i > 0 && scene != "scopes" {
				break
			}
			for _, part := range parts {
				unauth := httptest.NewRecorder()
				h.ServeHTTP(unauth, httptest.NewRequest(http.MethodGet, b.path(part, i), nil))
				if unauth.Code != http.StatusUnauthorized {
					wave.UnauthorizedDenied = false
				}
			}
		}
		emit(wave)
	}
}

func (b *readBenchmark) path(scene string, i int) string {
	switch scene {
	case "ranking":
		return "/api/group-rankings?period=7d&page=1&page_size=10"
	case "overview":
		return "/api/codex/overview/live?scope=current&minutes=5"
	case "trend":
		return "/api/codex/overview/trend?scope=current"
	case "today", "all":
		return "/api/codex/overview/period?scope=all&period=" + scene + "&granularity=auto"
	case "history":
		return "/api/codex/requests?summary=1&page=1&page_size=10"
	case "page200":
		return "/api/codex/requests?summary=1&page=1&page_size=200"
	case "detail":
		return "/api/codex/requests?id=read-00000002"
	case "channels", "scopes":
		q := "/api/codex/channel-stats?minutes=30&page=1&page_size=10"
		if scene == "scopes" && i%3 != 2 {
			q += "&node=current"
		}
		return q
	case "unchanged", "progress":
		return "/api/workbench/changes"
	case "config", "filter":
		return "/api/workbench/" + scene
	case "summary":
		var groups []string
		for j := range 10 {
			groups = append(groups, strconv.FormatInt(b.first+int64(j), 10))
		}
		return "/api/workbench/summary?groups=" + strings.Join(groups, ",")
	case "works":
		return "/api/workbench/history?group_id=" + strconv.FormatInt(b.first, 10)
	}
	panic("unknown read")
}

func readPageMatches(page *HistoryPage, total, count int) bool {
	return page != nil && page.Snapshot != "" && page.AsOf != "" && page.Total == int64(total) && page.Page == 1 && page.PageSize == count
}

func readEstimateMatches(m *codexRequestMoney) bool {
	return m != nil && m.Amount != nil && *m.Amount == "0.008" && m.Currency != nil && *m.Currency == "USD"
}

func (b *readBenchmark) matches(scene string, i int, data []byte) bool {
	switch scene {
	case "ranking":
		var r groupRankings
		if json.Unmarshal(data, &r) != nil || !readPageMatches(r.HistoryPage, 10, 10) || len(r.Groups) != 10 {
			return false
		}
		seen := map[int64]bool{}
		for _, g := range r.Groups {
			if seen[g.GroupID] || g.GroupID < b.first || g.GroupID >= b.first+10 || g.Total != int64(min(b.size, 16000)/10) || g.EstimatedCount != g.Total ||
				g.Snapshot == "" || g.Source != "estimated" || g.Multiplier == nil || *g.Multiplier != 20.0/11 {
				return false
			}
			seen[g.GroupID] = true
		}
		return true
	case "overview":
		var r codexLiveSummary
		if json.Unmarshal(data, &r) != nil || r.AsOf.Before(b.anchor) || r.AsOf.Sub(b.anchor) >= 4*time.Minute {
			return false
		}
		// Determine rolling membership from the response snapshot, including when a
		// cached result straddles the 60-second boundary.
		var count int64
		for n := range 100 {
			finished := b.anchor.Add(-time.Second - time.Duration(n)*time.Millisecond)
			if n%10 < 6 && !finished.Before(r.AsOf.Add(-time.Minute)) {
				count++
			}
		}
		tokens, err := r.TPM.Int64()
		return err == nil && r.RPM == count && tokens == count*1100 && r.CacheRate != nil && *r.CacheRate == 0 &&
			r.Output.Samples == 60 && r.Output.Average != nil && *r.Output.Average == 100 &&
			r.Duration.Samples == 60 && r.Duration.Average != nil && *r.Duration.Average == 1000
	case "trend":
		var r codexLiveTrend
		if json.Unmarshal(data, &r) != nil || len(r.Trend) != 60 || r.AsOf.Before(b.anchor) {
			return false
		}
		var rpm, tpm int64
		for _, bucket := range r.Trend {
			n, err := bucket.TPM.Int64()
			if err != nil {
				return false
			}
			rpm += bucket.RPM
			tpm += n
		}
		return rpm == 60 && tpm == 66000
	case "today", "all":
		var r codexPeriodResult
		want := int64(b.size)
		if scene == "today" {
			want = 100
		}
		if json.Unmarshal(data, &r) != nil || r.Period != scene || r.Requests != (codexRequestSummary{Total: want, Success: want}) || r.Estimated != want || r.Unestimated != 0 || len(r.Estimates) != 1 || r.Total.KnownSum == nil || *r.Total.KnownSum != strconv.FormatInt(want*1100, 10) {
			return false
		}
		var sum int64
		for _, bucket := range r.Trend {
			sum += bucket.Requests
		}
		amount := strconv.FormatFloat(float64(want)/125, 'f', -1, 64)
		return sum == want && r.Estimates[0] == (codexPeriodEstimate{Currency: "USD", Amount: amount, Requests: want})
	case "detail":
		var v codexRelayRequestView
		return json.Unmarshal(data, &v) == nil && v.ID == "read-00000002" && v.Model == "gpt-5" && v.Status == "success" && v.TotalTokens != nil && *v.TotalTokens == 1100 && readEstimateMatches(v.Estimate)
	case "history", "page200":
		var r struct {
			HistoryPage
			Requests []requestSummary
		}
		count := 10
		if scene == "page200" {
			count = 200
		}
		if json.Unmarshal(data, &r) != nil || !readPageMatches(&r.HistoryPage, b.size, count) || len(r.Requests) != count {
			return false
		}
		for j, v := range r.Requests {
			if !v.Summary || v.ID != fmt.Sprintf("read-%08d", j) || v.Status != "success" || v.Model != "gpt-5" || v.InputTokens == nil || *v.InputTokens != 1000 || v.OutputTokens == nil || *v.OutputTokens != 100 || !readEstimateMatches(v.Estimate) {
				return false
			}
		}
		return true
	case "channels", "scopes":
		var r codexChannelStatsResult
		if json.Unmarshal(data, &r) != nil {
			return false
		}
		scoped := scene == "scopes" && i%3 != 2
		n := 10
		if scoped {
			if i%2 == 0 {
				n = 6
			} else {
				n = 4
			}
		}
		if !readPageMatches(r.HistoryPage, n, 10) || len(r.Channels) != n {
			return false
		}
		seen := map[int64]bool{}
		for _, c := range r.Channels {
			// The fixture assigns two consecutive IDs to each group and
			// the first six requests of each ten to node A.
			offset := c.GroupID - b.first
			if offset < 0 || offset >= 10 || seen[c.GroupID] || (scoped && (offset%5 < 3) != (i%2 == 0)) ||
				c.Requests != 10 || c.Success != 10 || c.CacheSamples != 10 || c.Snapshot == "" || c.Unestimated != 0 || len(c.Estimates) != 1 ||
				c.Estimates[0] != (codexPeriodEstimate{Currency: "USD", Amount: "0.08", Requests: 10}) {
				return false
			}
			seen[c.GroupID] = true
		}
		return true
	case "unchanged", "progress":
		var state struct {
			Config, Works, Reviews, Revision *int64
			Runs                             []runView
		}
		if json.Unmarshal(data, &state) != nil || state.Config == nil || state.Works == nil || state.Reviews == nil || state.Revision == nil || state.Runs == nil {
			return false
		}
		if scene == "unchanged" {
			return len(state.Runs) == 0
		}
		if len(state.Runs) != 1 {
			return false
		}
		run := state.Runs[0]
		return run.ID == int64(b.works) && run.GroupID != nil && *run.GroupID == b.first+9 && run.Status == "running" && run.Judgment == nil &&
			run.Metrics != nil && run.Metrics.Characters == 240 && run.Metrics.OutputTokens != nil && *run.Metrics.OutputTokens == 80
	case "filter":
		var filter struct {
			Models   []string
			Failed   []int64
			Archived []json.RawMessage
		}
		return json.Unmarshal(data, &filter) == nil && len(filter.Models) == 1 && filter.Models[0] == "gpt-5" && filter.Failed != nil && len(filter.Failed) == 0 && filter.Archived != nil && len(filter.Archived) == 0
	case "config":
		var state benchmarkState
		if json.Unmarshal(data, &state) != nil || len(state.Stations) != 10 || len(state.Runs) != 0 {
			return false
		}
		seen := map[int64]bool{}
		for _, station := range state.Stations {
			if len(station.Groups) != 1 {
				return false
			}
			id := station.Groups[0].ID
			if id < b.first || id >= b.first+10 || seen[id] {
				return false
			}
			seen[id] = true
		}
		return true
	case "summary":
		var state struct {
			benchmarkState
			Groups []detectionConclusion
		}
		if json.Unmarshal(data, &state) != nil || len(state.Runs) != 10 || len(state.Groups) != 10 || len(state.DetectionConclusions) != 10 {
			return false
		}
		latest := func(id int64) int64 { return int64(b.works-9) + id - b.first }
		seen := map[int64]bool{}
		for _, run := range state.Runs {
			if run.GroupID == nil || *run.GroupID < b.first || *run.GroupID >= b.first+10 || seen[*run.GroupID] || !readWorkMatches(run, *run.GroupID, latest(*run.GroupID)) {
				return false
			}
			seen[*run.GroupID] = true
		}
		for _, list := range [][]detectionConclusion{state.Groups, state.DetectionConclusions} {
			checked := map[int64]bool{}
			for _, c := range list {
				if !seen[c.GroupID] || checked[c.GroupID] || c.LatestWorkID != latest(c.GroupID) || c.Pending || c.Judgment == nil || *c.Judgment != "pass" {
					return false
				}
				checked[c.GroupID] = true
			}
		}
		return true
	case "works":
		var page struct {
			Runs   []runView
			Cursor string
		}
		if json.Unmarshal(data, &page) != nil || len(page.Runs) != 4 || (page.Cursor != "") != (b.works > 40) {
			return false
		}
		for j, run := range page.Runs {
			if !readWorkMatches(run, b.first, int64(b.works-9-10*j)) {
				return false
			}
		}
		return true
	}
	return false
}

func readWorkMatches(run runView, group, id int64) bool {
	return run.ID == id && run.GroupID != nil && *run.GroupID == group && run.Status == "success" && run.Judgment != nil && *run.Judgment == "pass"
}

func TestDBTrafficReadsMySQL(t *testing.T) {
	value := os.Getenv("RELAYGAUGE_TEST_TRAFFIC_READS")
	if value == "" {
		t.Skip("use ./scripts/test.sh db-traffic --reads")
	}
	size, err := strconv.Atoi(value)
	if err != nil || (size != 200 && size != 16000 && size != 100000 && size != 1000000) || os.Getenv("RELAYGAUGE_TEST_PARALLEL_DB") != "1" {
		t.Fatal("requires isolated read matrix")
	}
	levels := []int{1, 5, 10, 50}
	if size == 200 {
		levels = levels[:2]
	}
	newReadBenchmark(t, size).run(t, levels, size == 200, func(wave readWave) {
		data, err := json.Marshal(wave)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("DB_READ %s", data)
	})
}
