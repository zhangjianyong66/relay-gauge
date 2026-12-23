package modelcheck

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"
)

const (
	sharedGenerationOrigin = "http://generation.workbench.test"
	sharedGenerationHTML   = "<!doctype html><html><body><svg><title>Shared animation</title></svg></body></html>"
	sharedGenerationError  = "API 请求失败（HTTP 502）。"
)

type sharedGenerationRequest struct {
	source string
	model  string
	result chan int
}

type sharedGenerationFixture struct {
	db      *sql.DB
	config  mysqlSettings
	key     []byte
	station stationView
	started chan sharedGenerationRequest
	proxy   map[string]string
	mu      sync.Mutex
	total   int
	active  int
	peak    int
}

func sharedTestBinaries(t *testing.T) [2]string {
	t.Helper()
	if os.Getenv("PELICAN_TEST_MYSQL_SOCKET") == "" {
		t.Skip("set PELICAN_TEST_MYSQL_SOCKET to a disposable MySQL instance")
	}
	if first, second := os.Getenv("PELICAN_TEST_WORKBENCH_A"), os.Getenv("PELICAN_TEST_WORKBENCH_B"); first != "" || second != "" {
		if first == "" || second == "" {
			t.Fatal("set both PELICAN_TEST_WORKBENCH_A and PELICAN_TEST_WORKBENCH_B to verify a specific binary pair")
		}
		return [2]string{first, second}
	}
	binary := currentWorkbench(t)
	return [2]string{binary, binary}
}

func newSharedGenerationFixture(t *testing.T, groups int) *sharedGenerationFixture {
	t.Helper()
	fixture := newSharedGenerationUpstream(t, newTestDatabase(t), groups)
	enrollTestDatabase(t, fixture.db, fixture.key)
	s, err := startTestStore(t, fixture.db, fixture.config.Target, fixture.key)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	saved, err := s.saveStation(sharedStationInput(groups))
	if err != nil {
		t.Fatal(err)
	}
	fixture.station = saved.(stationView)
	return fixture
}

func newSharedGenerationUpstream(t *testing.T, db *sql.DB, groups int) *sharedGenerationFixture {
	t.Helper()
	fixture := &sharedGenerationFixture{
		db: db, key: bytes.Repeat([]byte{81}, 32),
		started: make(chan sharedGenerationRequest, groups+workerCount),
		proxy:   make(map[string]string),
	}
	fixture.config = preflightTestTarget(t, fixture.db)
	for _, source := range []string{"A", "B", "C"} {
		// Each process directs its requests to its own listener for the same upstream origin.
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var input struct {
				generationResponsesRequest
				Messages []struct{ Role, Content string }
			}
			if r.Method != http.MethodPost || r.URL.Host != "generation.workbench.test" ||
				r.Header.Get("Authorization") != "Bearer fixture-key" || json.NewDecoder(r.Body).Decode(&input) != nil {
				t.Error("unexpected upstream generation request")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			// The upgrade rehearsals also exercise binaries that still send Chat Completions.
			var valid bool
			switch r.URL.Path {
			case "/v1/responses":
				valid = input.valid()
			case "/v1/chat/completions":
				valid = input.Model != "" && len(input.Messages) == 1 &&
					input.Messages[0].Role == "user" && input.Messages[0].Content == fixedPrompt
			}
			if !valid {
				t.Errorf("invalid upstream generation request for %s", r.URL.Path)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			fixture.mu.Lock()
			fixture.total++
			fixture.active++
			fixture.peak = max(fixture.peak, fixture.active)
			fixture.mu.Unlock()

			request := sharedGenerationRequest{source: source, model: input.Model, result: make(chan int, 1)}
			status := func() int {
				defer func() {
					fixture.mu.Lock()
					fixture.active--
					fixture.mu.Unlock()
				}()
				select {
				case fixture.started <- request:
				case <-r.Context().Done():
					return 0
				}
				select {
				case status := <-request.result:
					return status
				case <-r.Context().Done():
					return 0
				}
			}()
			switch {
			case status == http.StatusOK && r.URL.Path == "/v1/responses":
				writeGenerationStream(w, sharedGenerationHTML)
			case status == http.StatusOK:
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, sharedGenerationHTML)
			case status != 0:
				w.WriteHeader(status)
			}
		}))
		t.Cleanup(upstream.Close)
		fixture.proxy[source] = upstream.URL
	}

	return fixture
}

func sharedStationInput(groups int) StationInput {
	input := StationInput{Name: "shared database test station", BaseURL: sharedGenerationOrigin}
	for i := range groups {
		input.Groups = append(input.Groups, GroupInput{
			Name: fmt.Sprintf("Group %d", i), Model: fmt.Sprintf("gpt-5-fixture-%d", i),
			APIKey: "fixture-key", Multiplier: 1,
		})
	}
	return input
}

func (f *sharedGenerationFixture) waitForUpstream(t *testing.T, group int, source string) sharedGenerationRequest {
	t.Helper()
	model := f.station.Groups[group].Model
	select {
	case request := <-f.started:
		if request.model != model || source != "" && source != request.source {
			t.Fatalf("upstream started model %q from %q, want model %q from %q", request.model, request.source, model, source)
		}
		return request
	case <-time.After(8 * time.Second):
		t.Fatalf("generation did not reach upstream for %q from %q", model, source)
		return sharedGenerationRequest{}
	}
}

func (f *sharedGenerationFixture) upstreamCounts() (total, active, peak int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.total, f.active, f.peak
}

func (f *sharedGenerationFixture) ownerOf(t *testing.T, id int64) string {
	t.Helper()
	var owner string
	if err := f.db.QueryRowContext(t.Context(), "SELECT instance_id FROM run_owners WHERE run_id = ?", id).Scan(&owner); err != nil {
		t.Fatalf("read the owner of run %d: %v", id, err)
	}
	if decoded, err := hex.DecodeString(owner); err != nil || len(decoded) != 16 {
		t.Fatalf("invalid instance ID for run %d: %q", id, owner)
	}
	return owner
}

func (f *sharedGenerationFixture) targets(groups ...int) map[string][]RunTarget {
	targets := make([]RunTarget, 0, len(groups))
	for _, i := range groups {
		group := f.station.Groups[i]
		targets = append(targets, RunTarget{StationID: f.station.ID, GroupID: group.ID, ExpectedModel: &group.Model})
	}
	return map[string][]RunTarget{"targets": targets}
}

type sharedWorkbench struct {
	testWorkbench
	source  string
	client  *http.Client
	fixture *sharedGenerationFixture
}

func (f *sharedGenerationFixture) start(t *testing.T, binary, source string) sharedWorkbench {
	t.Helper()
	dir := writePreflightTestConfig(t, f.config, hex.EncodeToString(f.key))
	return f.startWithConfig(t, binary, dir, source)
}

func (f *sharedGenerationFixture) startWithConfig(t *testing.T, binary, dir, source string) sharedWorkbench {
	t.Helper()
	process := launchTestWorkbench(t, binary, dir, []string{"HTTP_PROXY=" + f.proxy[source], "NO_PROXY="})
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 5 * time.Second, Jar: jar}
	t.Cleanup(client.CloseIdleConnections)
	bench := sharedWorkbench{testWorkbench: process, source: source, client: client, fixture: f}
	bench.call(t, http.MethodPost, "/api/login", map[string]string{"password": preflightAccessPassword}, http.StatusOK)
	return bench
}

func (b sharedWorkbench) request(ctx context.Context, method, path string, payload any, status int) ([]byte, error) {
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, method, b.baseURL+path, body)
	if err != nil {
		return nil, err
	}
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := b.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != status {
		return nil, fmt.Errorf("%s from %s on %s: got %s, want %d: %v\n%s", method, b.source, path, response.Status, status, err, data)
	}
	return data, nil
}

func (b sharedWorkbench) call(t *testing.T, method, path string, payload any, status int) []byte {
	t.Helper()
	body, err := b.request(t.Context(), method, path, payload, status)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func acceptedGenerationID(data []byte) (int64, error) {
	var response struct{ IDs []int64 }
	if err := json.Unmarshal(data, &response); err != nil || len(response.IDs) != 1 || response.IDs[0] <= 0 {
		return 0, fmt.Errorf("expected one run ID, got %s (%v)", data, err)
	}
	return response.IDs[0], nil
}

func (b sharedWorkbench) submit(t *testing.T, group int) int64 {
	t.Helper()
	data := b.call(t, http.MethodPost, "/api/runs", b.fixture.targets(group), http.StatusAccepted)
	id, err := acceptedGenerationID(data)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (b sharedWorkbench) state(t *testing.T) benchmarkState {
	t.Helper()
	data := b.call(t, http.MethodGet, "/api/state", nil, http.StatusOK)
	var state benchmarkState
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	return state
}

func (b sharedWorkbench) waitForRun(t *testing.T, id int64, status string) runView {
	t.Helper()
	for deadline := time.Now().Add(8 * time.Second); ; time.Sleep(25 * time.Millisecond) {
		for _, run := range b.state(t).Runs {
			if run.ID != id {
				continue
			}
			if run.Status == status {
				return run
			}
			if run.Status == "success" || run.Status == "error" || time.Now().After(deadline) {
				t.Fatalf("%s sees run %d with status %q, want %q: %+v", b.source, id, run.Status, status, run)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("run %d did not become %q on %s", id, status, b.source)
		}
	}
}

func (b sharedWorkbench) requirePreview(t *testing.T, id int64) {
	t.Helper()
	if got := string(b.call(t, http.MethodGet, fmt.Sprintf("/api/runs/%d/preview", id), nil, http.StatusOK)); got != sharedGenerationHTML {
		t.Fatalf("preview of run %d from %s = %q, want %q", id, b.source, got, sharedGenerationHTML)
	}
}

func (b sharedWorkbench) waitForExit(t *testing.T) {
	t.Helper()
	select {
	case <-b.done:
	case <-time.After(8 * time.Second):
		t.Fatalf("workbench %s did not exit", b.source)
	}
}

func TestSharedDatabaseProcessesMySQL(t *testing.T) {
	binaries := sharedTestBinaries(t)
	tests := []struct {
		name string
		stop func(*testing.T, sharedWorkbench, string)
	}{
		{"graceful stop", func(t *testing.T, a sharedWorkbench, _ string) { a.stop() }},
		{"process crash", func(t *testing.T, a sharedWorkbench, _ string) {
			if err := a.process.Kill(); err != nil {
				t.Fatal(err)
			}
			a.waitForExit(t)
		}},
		{"lost MySQL session", func(t *testing.T, a sharedWorkbench, owner string) {
			var sessionID int64
			if err := a.fixture.db.QueryRowContext(t.Context(), "SELECT IS_USED_LOCK(?)", instanceLockPrefix+owner).Scan(&sessionID); err != nil {
				t.Fatal(err)
			}
			if _, err := a.fixture.db.ExecContext(t.Context(), fmt.Sprintf("KILL CONNECTION %d", sessionID)); err != nil {
				t.Fatal(err)
			}
			// Exercise the lost session through the next state request as a live page would.
			_, _ = a.request(t.Context(), http.MethodGet, "/api/state", nil, http.StatusOK)
			a.waitForExit(t)
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			const (
				historyGroup = iota
				activeA
				activeB1
				activeB2
				activeB3
				queuedA
				queuedB
			)
			f := newSharedGenerationFixture(t, queuedB+1)
			a, b := f.start(t, binaries[0], "A"), f.start(t, binaries[1], "B")

			historical := a.submit(t, historyGroup)
			f.waitForUpstream(t, historyGroup, "A").result <- http.StatusOK
			a.waitForRun(t, historical, "success")
			b.waitForRun(t, historical, "success")
			b.requirePreview(t, historical)

			activeARun := a.submit(t, activeA)
			stoppedUpstream := f.waitForUpstream(t, activeA, "A")
			aOwner := f.ownerOf(t, activeARun)
			if prior := f.ownerOf(t, historical); prior != aOwner {
				t.Fatalf("A changed owners between runs: %q then %q", prior, aOwner)
			}
			bRuns := make(map[int64]sharedGenerationRequest)
			for _, group := range []int{activeB1, activeB2, activeB3} {
				id := b.submit(t, group)
				bRuns[id] = f.waitForUpstream(t, group, "B")
				if owner := f.ownerOf(t, id); owner == aOwner {
					t.Fatalf("A and B share owner %q", owner)
				}
			}
			queuedARun, queuedBRun := a.submit(t, queuedA), b.submit(t, queuedB)
			for _, bench := range []sharedWorkbench{a, b} {
				bench.waitForRun(t, queuedARun, "queued")
				bench.waitForRun(t, queuedBRun, "queued")
			}
			tc.stop(t, a, aOwner)

			requireStopped := func(bench sharedWorkbench, id int64) {
				t.Helper()
				failed := bench.waitForRun(t, id, "error")
				if failed.Error == nil || *failed.Error != stoppedMessage {
					t.Fatalf("run %d has incorrect stop reason on %s: %+v", id, bench.source, failed)
				}
			}
			requireStopped(b, activeARun)
			requireStopped(b, queuedARun)
			for _, id := range []int64{activeARun, queuedARun} {
				requireFailureNotification(t, f.db, id)
			}
			b.requirePreview(t, historical)
			next := f.waitForUpstream(t, queuedB, "B")
			b.waitForRun(t, queuedBRun, "running")
			next.result <- http.StatusOK
			b.waitForRun(t, queuedBRun, "success")
			for id, upstream := range bRuns {
				b.waitForRun(t, id, "running")
				upstream.result <- http.StatusOK
				b.waitForRun(t, id, "success")
			}

			a = f.start(t, binaries[0], "A")
			requireStopped(a, activeARun)
			requireStopped(a, queuedARun)
			a.requirePreview(t, historical)
			a.requirePreview(t, queuedBRun)
			retry := b.submit(t, queuedA)
			if retry <= queuedARun {
				t.Fatalf("retry reused run %d as %d", queuedARun, retry)
			}
			f.waitForUpstream(t, queuedA, "B").result <- http.StatusOK
			a.waitForRun(t, retry, "success")
			stoppedUpstream.result <- http.StatusOK
			a.requirePreview(t, retry)
			requireStopped(a, activeARun)
			requireStopped(a, queuedARun)
			if total, active, _ := f.upstreamCounts(); total != 7 || active != 0 {
				t.Fatalf("upstream got %d requests, %d active, want 7 and 0", total, active)
			}
		})
	}
	t.Run("recover without a surviving writer", func(t *testing.T) {
		f := newSharedGenerationFixture(t, 1)
		a := f.start(t, binaries[0], "A")
		active := a.submit(t, 0)
		f.waitForUpstream(t, 0, "A")
		if err := a.process.Kill(); err != nil {
			t.Fatal(err)
		}
		a.waitForExit(t)
		var status string
		if err := f.db.QueryRowContext(t.Context(), "SELECT status FROM runs WHERE id = ?", active).Scan(&status); err != nil || status != "running" {
			t.Fatalf("run %d before a writer returns: status %q, %v", active, status, err)
		}
		b := f.start(t, binaries[1], "B")
		if failed := b.waitForRun(t, active, "error"); failed.Error == nil || *failed.Error != stoppedMessage {
			t.Fatalf("run %d has incorrect recovery reason: %+v", active, failed)
		}
		requireFailureNotification(t, f.db, active)
	})
}

func requireFailureNotification(t *testing.T, db *sql.DB, id int64) {
	t.Helper()
	var count int
	err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM workspace_notifications
		WHERE kind = 'detection' AND source_id = ? AND outcome = 'error' AND read_at IS NULL`, id).Scan(&count)
	if err != nil || count != 1 {
		t.Fatalf("failure notification for run %d: got %d, %v", id, count, err)
	}
}

func TestThreeSharedWorkbenchesMySQL(t *testing.T) {
	candidate := os.Getenv("PELICAN_TEST_WORKBENCH_C")
	if candidate == "" {
		t.Skip("set PELICAN_TEST_WORKBENCH_C to the additional ECS2 binary")
	}
	binaries := sharedTestBinaries(t)
	f := newSharedGenerationFixture(t, 5)
	a := f.start(t, binaries[0], "A")
	b := f.start(t, binaries[1], "B")
	first := a.submit(t, 0)
	active := f.waitForUpstream(t, 0, "A")

	// Joining a running pair must not take over the original instance's task.
	c := f.start(t, candidate, "C")
	if b.submit(t, 0) != first || c.submit(t, 0) != first {
		t.Fatal("duplicate submission did not reuse the original task")
	}
	second := b.submit(t, 1)
	other := f.waitForUpstream(t, 1, "B")
	third := c.submit(t, 2)
	f.waitForUpstream(t, 2, "C")
	fourth := a.submit(t, 3)
	last := f.waitForUpstream(t, 3, "A")
	queued := b.submit(t, 4)
	c.waitForRun(t, queued, "queued")
	c.stop()
	a.waitForRun(t, third, "error")
	next := f.waitForUpstream(t, 4, "B")
	for _, req := range []sharedGenerationRequest{active, other, last, next} {
		req.result <- http.StatusOK
	}
	for _, id := range []int64{first, second, fourth, queued} {
		b.waitForRun(t, id, "success")
		a.requirePreview(t, id)
	}
	if total, _, peak := f.upstreamCounts(); total != 5 || peak != 4 {
		t.Fatalf("three processes made %d requests with peak %d, want 5 and 4", total, peak)
	}
}
