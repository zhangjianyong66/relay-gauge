package relaygauge

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/responses"
)

func testFingerprintPackage() fingerprintPackage {
	return fingerprintPackage{Version: "fixture-v1", Candidates: []string{"one", "two"}}
}

func testFingerprintResult() fingerprintResult {
	input, output, cached := int64(100), int64(30), int64(0)
	return fingerprintResult{
		Questions: []fingerprintQuestion{
			{Sent: true, Completed: true, Parsed: 296, ReturnedModel: "gpt-5-mini", InputTokens: &input, OutputTokens: &output, CachedTokens: &cached},
			{Sent: true, Completed: true, Parsed: 310, InputTokens: &input, OutputTokens: &output, CachedTokens: &cached},
			{Sent: true, Completed: true, Parsed: 327, InputTokens: &input, OutputTokens: &output, CachedTokens: &cached},
		},
		Ranking: []fingerprintCandidate{{ID: "two", Score: 4}, {ID: "one", Score: 2}},
	}
}

func TestGenerationModelFingerprintSchedulingSharedMySQL(t *testing.T) {
	first, second, db := testNodePair(t)
	saved, err := first.saveStation(StationInput{Name: "指纹测试站", BaseURL: "https://fingerprint.workbench.test", Groups: []GroupInput{
		{Name: "第一组", Model: "gpt-5-mini", APIKey: "fixture-key"},
		{Name: "第二组", Model: "gpt-5-mini", APIKey: "fixture-key"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	workID := insertReviewableWork(t, db, station.ID, station.Groups[0].ID, "generated-route")
	otherWorkID := insertReviewableWork(t, db, station.ID, station.Groups[1].ID, "generated-route")
	first.fingerprintPackage = testFingerprintPackage()
	second.fingerprintPackage = testFingerprintPackage()

	started := make(chan int64, 2)
	release := make(chan struct{})
	var active, peak int
	var activeMu sync.Mutex
	runner := func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		activeMu.Lock()
		active++
		peak = max(peak, active)
		activeMu.Unlock()
		started <- task.ID
		select {
		case <-release:
		case <-ctx.Done():
		}
		activeMu.Lock()
		active--
		activeMu.Unlock()
		return testFingerprintResult(), nil
	}
	first.fingerprintRunner = runner
	second.fingerprintRunner = runner

	const submissionID = "fe5a5aa6-9047-4b22-9c30-c340d5710001"
	type result struct {
		id  int64
		err error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	var submitters sync.WaitGroup
	for _, owner := range []*store{first, second} {
		submitters.Go(func() {
			<-start
			id, err := owner.startFingerprintRun(workID, submissionID)
			results <- result{id: id, err: err}
		})
	}
	close(start)
	submitters.Wait()
	close(results)
	var runID int64
	for submitted := range results {
		if submitted.err != nil {
			t.Fatal(submitted.err)
		}
		if runID == 0 {
			runID = submitted.id
		} else if submitted.id != runID {
			t.Fatalf("duplicate submission created runs %d and %d", runID, submitted.id)
		}
	}
	if runID <= 0 {
		t.Fatalf("run ID = %d", runID)
	}
	select {
	case got := <-started:
		if got != runID {
			t.Fatalf("started run %d, want %d", got, runID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("fingerprint run did not start on its accepting instance")
	}

	if _, err := second.startFingerprintRun(workID, "fe5a5aa6-9047-4b22-9c30-c340d5710002"); err != errGroupRunActive {
		t.Fatalf("same-group resubmission error = %v, want %v", err, errGroupRunActive)
	}
	if _, err := first.startGroupRuns([]RunTarget{{StationID: station.ID, GroupID: station.Groups[0].ID}}); err != errGroupRunActive {
		t.Fatalf("manual generation conflict = %v, want %v", err, errGroupRunActive)
	}
	checkAutomaticScanWaitsForFingerprint(t, first, db, station.ID, station.Groups[0].ID)
	expiring, err := second.startFingerprintRun(otherWorkID, "fe5a5aa6-9047-4b22-9c30-c340d5710005")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.startGroupRuns([]RunTarget{{StationID: station.ID, GroupID: station.Groups[1].ID}}); err != errGroupRunActive {
		t.Fatalf("queued fingerprint did not block manual submission: %v", err)
	}
	if _, err := db.ExecContext(t.Context(), `UPDATE model_fingerprint_runs SET created_at=CURRENT_TIMESTAMP(3)-INTERVAL 6 MINUTE WHERE id=?`, expiring); err != nil {
		t.Fatal(err)
	}
	second.wakeScheduler()
	waitFingerprintStatus(t, db, expiring, "error")
	secondID, err := second.startFingerprintRun(otherWorkID, "fe5a5aa6-9047-4b22-9c30-c340d5710003")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-started:
		t.Fatalf("run %d started while run %d occupied the global fingerprint slot", got, runID)
	case <-time.After(150 * time.Millisecond):
	}

	release <- struct{}{}
	select {
	case got := <-started:
		if got != secondID {
			t.Fatalf("started queued run %d, want %d", got, secondID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second fingerprint run did not start after the first finished")
	}
	release <- struct{}{}
	waitFingerprintStatus(t, db, runID, "success")
	waitFingerprintStatus(t, db, secondID, "success")
	activeMu.Lock()
	gotPeak := peak
	activeMu.Unlock()
	if gotPeak != 1 {
		t.Fatalf("peak fingerprint executions = %d, want 1", gotPeak)
	}

	newRunID, err := first.startFingerprintRun(workID, "fe5a5aa6-9047-4b22-9c30-c340d5710004")
	if err != nil {
		t.Fatal(err)
	}
	if newRunID <= secondID {
		t.Fatalf("explicit retry reused history: got run %d after %d", newRunID, secondID)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("explicit retry did not start")
	}
	release <- struct{}{}
	waitFingerprintStatus(t, db, newRunID, "success")
}

func TestGenerationModelFingerprintCancellationSharedMySQL(t *testing.T) {
	owner, peer, db := testNodePair(t)
	saved, err := owner.saveStation(StationInput{Name: "指纹取消测试站", BaseURL: "https://fingerprint-cancel.workbench.test", Groups: []GroupInput{
		{Name: "运行组", Model: "gpt-5-mini", APIKey: "fixture-key"},
		{Name: "排队组", Model: "gpt-5-mini", APIKey: "fixture-key"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	runningWork := insertReviewableWork(t, db, station.ID, station.Groups[0].ID, "generated-route")
	queuedWork := insertReviewableWork(t, db, station.ID, station.Groups[1].ID, "generated-route")
	owner.fingerprintPackage = testFingerprintPackage()
	peer.fingerprintPackage = testFingerprintPackage()
	started := make(chan int64, 1)
	runner := func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		started <- task.ID
		<-ctx.Done()
		return fingerprintResult{}, ctx.Err()
	}
	owner.fingerprintRunner = runner
	peer.fingerprintRunner = runner

	runningID, err := owner.startFingerprintRun(runningWork, "fe5a5aa6-9047-4b22-9c30-c340d5710010")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-started:
		if got != runningID {
			t.Fatalf("started run %d, want %d", got, runningID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("fingerprint run did not start")
	}
	queuedID, err := peer.startFingerprintRun(queuedWork, "fe5a5aa6-9047-4b22-9c30-c340d5710011")
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.cancelFingerprintRun(queuedWork, queuedID); err != nil {
		t.Fatal(err)
	}
	waitFingerprintStatus(t, db, queuedID, "error")
	if err := peer.cancelFingerprintRun(runningWork, runningID); err != nil {
		t.Fatal(err)
	}
	waitFingerprintStatus(t, db, runningID, "error")
	for _, workID := range []int64{runningWork, queuedWork} {
		runs, err := peer.fingerprintRunsForWork(workID)
		if err != nil || len(runs) != 1 || runs[0].Status != "cancelled" {
			t.Fatalf("fingerprint cancellation view for work %d = %+v, %v", workID, runs, err)
		}
	}
}

func TestGenerationModelFingerprintStoppedInstanceIsNotReplayedMySQL(t *testing.T) {
	owner, peer, db := testNodePair(t)
	saved, err := owner.saveStation(StationInput{Name: "指纹中断测试站", BaseURL: "https://fingerprint-stop.workbench.test", Groups: []GroupInput{
		{Name: "中断组", Model: "gpt-5-mini", APIKey: "fixture-key"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	workID := insertReviewableWork(t, db, station.ID, station.Groups[0].ID, "generated-route")
	owner.fingerprintPackage = testFingerprintPackage()
	peer.fingerprintPackage = testFingerprintPackage()
	started := make(chan int64, 1)
	var calls atomic.Int64
	runner := func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		calls.Add(1)
		started <- task.ID
		<-ctx.Done()
		return fingerprintResult{}, ctx.Err()
	}
	owner.fingerprintRunner = runner
	peer.fingerprintRunner = runner
	runID, err := owner.startFingerprintRun(workID, "fe5a5aa6-9047-4b22-9c30-c340d5710012")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("fingerprint run did not start")
	}
	owner.close()
	waitFingerprintStatus(t, db, runID, "error")
	var message string
	if err := db.QueryRowContext(t.Context(), `SELECT error FROM model_fingerprint_runs WHERE id=?`, runID).Scan(&message); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(message, "是否已发出未知") || !strings.Contains(message, "不会重放") {
		t.Fatalf("interrupted run reason = %q", message)
	}
	time.Sleep(100 * time.Millisecond)
	if got := calls.Load(); got != 1 {
		t.Fatalf("run was replayed after accepting instance stopped: %d executions", got)
	}
}

func TestGenerationFingerprintIndependentSlotsMySQL(t *testing.T) {
	owner, peer, db := testNodePair(t)
	started := make(chan struct{}, 8)
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		started <- struct{}{}
		select {
		case <-release:
		case <-request.Context().Done():
		}
		writer.WriteHeader(http.StatusBadRequest)
	}))
	defer upstream.Close()
	defer close(release)
	var targets []RunTarget
	var works []int64
	for index := range workerCount + 2 {
		saved, err := owner.saveStation(StationInput{Name: fmt.Sprintf("slots-%d", index), BaseURL: upstream.URL, Model: "gpt-5", APIKey: "fixture"})
		if err != nil {
			t.Fatal(err)
		}
		station := saved.(stationView)
		targets = append(targets, RunTarget{StationID: station.ID, GroupID: station.Groups[0].ID})
		works = append(works, insertReviewableWork(t, db, station.ID, station.Groups[0].ID, "direct"))
	}
	peer.fingerprintPackage = testFingerprintPackage()
	peer.fingerprintRunner = func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		return testFingerprintResult(), nil
	}
	if _, err := owner.startGroupRuns(targets[:workerCount]); err != nil {
		t.Fatal(err)
	}
	for range workerCount {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("manual slots did not fill")
		}
	}
	now := time.Now().Add(6 * time.Minute)
	auto := targets[workerCount]
	if err := owner.recordCodexRequest(responses.RequestRecord{ID: "slot-auto", CodexCLI: true, StationID: auto.StationID, GroupID: auto.GroupID, Model: "gpt-5-mini", Status: "success", StartedAt: now.Add(-time.Minute), FinishedAt: now.Add(-time.Second)}); err != nil {
		t.Fatal(err)
	}
	autoSettingsAPI(t, owner, `,"auto_pelican_enabled":true,"auto_pelican_interval_minutes":5`)
	if err := owner.processAutoPelican(now); err != nil {
		t.Fatal(err)
	}
	const submission = "fe5a5aa6-9047-4b22-9c30-c340d5710006"
	for _, work := range []int64{works[0], works[workerCount]} {
		if _, err := peer.startFingerprintRun(work, submission); err != errGroupRunActive {
			t.Fatalf("generation did not exclude fingerprint: %v", err)
		}
	}
	id, err := peer.startFingerprintRun(works[workerCount+1], submission)
	if err != nil {
		t.Fatal(err)
	}
	waitFingerprintStatus(t, db, id, "success")
	state, err := peer.state()
	if err != nil || len(state.(benchmarkState).PelicanDemands) != 1 || len(started) != 0 {
		t.Fatalf("full generation slots should preserve one demand: %v", err)
	}
	if _, err := peer.startDetectionRun(detectionTarget{auto.StationID, auto.GroupID, "gpt-5-mini"}); err != nil {
		t.Fatalf("pending demand prevented manual detection: %v", err)
	}
}

func checkAutomaticScanWaitsForFingerprint(t *testing.T, owner *store, db *sql.DB, stationID, groupID int64) {
	t.Helper()
	finishedAt := time.Now().UTC().Add(time.Minute)
	if _, err := db.ExecContext(t.Context(), `INSERT INTO codex_relay_requests
		(id,model,group_id,group_name,started_at,finished_at,status)
		VALUES ('fingerprint-auto-scan','gpt-5-mini',?,'auto-target',?,?, 'success')`,
		groupID, finishedAt.Add(-time.Second), finishedAt); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO codex_relay_cli_requests(request_id) VALUES ('fingerprint-auto-scan')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO codex_relay_request_stations(request_id,station_id,station_name)
		VALUES ('fingerprint-auto-scan',?,'fingerprint-station')`, stationID); err != nil {
		t.Fatal(err)
	}
	autoSettingsAPI(t, owner, `,"auto_pelican_enabled":true,"auto_pelican_interval_minutes":5`)
	if err := owner.processAutoPelican(finishedAt.Add(4*time.Minute + 30*time.Second)); err != nil {
		t.Fatal(err)
	}
	state, err := owner.state()
	if err != nil {
		t.Fatal(err)
	}
	demands := state.(benchmarkState).PelicanDemands
	if len(demands) != 1 || demands[0].GroupID != groupID {
		t.Fatal("expected one waiting demand during fingerprint sampling")
	}
	autoSettingsAPI(t, owner, `,"auto_pelican_enabled":false,"auto_pelican_interval_minutes":5`)
}

func insertReviewableWork(t *testing.T, db *sql.DB, stationID, groupID int64, egress string) int64 {
	t.Helper()
	result, err := db.ExecContext(t.Context(), `INSERT INTO runs (station_id,station_name,base_url,model,created_at,status,html)
		VALUES (?, '指纹测试站', 'https://fingerprint.workbench.test', 'gpt-5-mini', ?, 'success', '<html><svg></svg></html>')`,
		stationID, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		t.Fatal(err)
	}
	workID, err := result.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO run_groups(run_id,group_id,group_name,multiplier) VALUES (?,?,?,1)`,
		workID, groupID, fmt.Sprintf("group-%d", groupID)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO run_request_details(run_id,node_name,egress_mode,proxy_name) VALUES (?,'source-node',?, '')`,
		workID, egress); err != nil {
		t.Fatal(err)
	}
	return workID
}

func waitFingerprintStatus(t *testing.T, db *sql.DB, runID int64, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var status string
		if err := db.QueryRowContext(t.Context(), "SELECT status FROM model_fingerprint_runs WHERE id=?", runID).Scan(&status); err == nil && status == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	var status string
	err := db.QueryRowContext(t.Context(), "SELECT status FROM model_fingerprint_runs WHERE id=?", runID).Scan(&status)
	t.Fatalf("model fingerprint run %d status = %q, %v; want %q", runID, status, err, want)
}
