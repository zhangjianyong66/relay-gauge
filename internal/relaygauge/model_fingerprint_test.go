package relaygauge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestGenerationFingerprintHistoryHTTPMySQL(t *testing.T) {
	owner, peer, db := testNodePair(t)
	saved, err := owner.saveStation(StationInput{Name: "history", BaseURL: "https://history.example.test", Groups: []GroupInput{
		{Name: "original", Model: "gpt-5", APIKey: "fixture-key", Multiplier: 2},
	}})
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	group := station.Groups[0].ID
	work := insertReviewableWork(t, db, station.ID, group, "original")
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`REPLACE INTO official_model_prices(model,data) VALUES ('gpt-5-mini','{"version":"price-v1","active":{"input":"1","output":"5"}}')`)
	const path = "/api/model-fingerprint/runs"
	const submission = "fe5a5aa6-9047-4b22-9c30-c340d5710001"
	input := fmt.Sprintf(`{"work_id":%d,"submission_id":"%s"}`, work, submission)
	handler := newHandler(owner, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	statusResponse := callWeb(handler, httptest.NewRequest(http.MethodGet, "/api/model-fingerprint/status", nil), cookie)
	var fingerprintStatus struct {
		Enabled bool                     `json:"enabled"`
		Route   fingerprintRouteSnapshot `json:"current_route"`
	}
	if statusResponse.Code != http.StatusOK || json.Unmarshal(statusResponse.Body.Bytes(), &fingerprintStatus) != nil || fingerprintStatus.Enabled {
		t.Fatalf("fingerprint did not default to disabled: %d %s", statusResponse.Code, statusResponse.Body.String())
	}
	get := func() *http.Request {
		return httptest.NewRequest(http.MethodGet, fmt.Sprintf("%s?work_id=%d", path, work), nil)
	}
	for _, request := range []*http.Request{get(), newWebJSON(path, input)} {
		if response := callWeb(handler, request, nil); response.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated request: %d", response.Code)
		}
	}
	post := func(body string, want int) int64 {
		t.Helper()
		response := callWeb(handler, newWebJSON(path, body), cookie)
		if response.Code != want {
			t.Fatalf("submission returned %d, want %d", response.Code, want)
		}
		var accepted struct {
			ID int64 `json:"id"`
		}
		if want == http.StatusAccepted && (json.Unmarshal(response.Body.Bytes(), &accepted) != nil || accepted.ID <= 0) {
			t.Fatal("missing accepted ID")
		}
		return accepted.ID
	}
	post(input, http.StatusBadRequest)
	release := make(chan struct{})
	owner.fingerprintRunner = func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		select {
		case <-release:
		case <-ctx.Done():
			return fingerprintResult{}, ctx.Err()
		}
		result := testFingerprintResult()
		if task.Package.Version == "fixture-v2" {
			result.Questions = result.Questions[:2]
			result.Questions[1].OutputTokens = nil
			return result, errors.New("fixture-private-response")
		}
		first, second := 0.75, 0.25
		result.Ranking[0].Probability, result.Ranking[1].Probability = &first, &second
		return result, nil
	}
	post(input, http.StatusBadRequest)
	owner.fingerprintPackage = testFingerprintPackage()
	owner.fingerprintPackage.Calibrated = true
	preview := fmt.Sprintf("/api/model-fingerprint/status?work_id=%d", work)
	statusResponse = callWeb(handler, httptest.NewRequest(http.MethodGet, preview, nil), cookie)
	if statusResponse.Code != http.StatusOK || json.Unmarshal(statusResponse.Body.Bytes(), &fingerprintStatus) != nil || !fingerprintStatus.Enabled {
		t.Fatalf("enabled fingerprint status missing: %d %s", statusResponse.Code, statusResponse.Body.String())
	}
	if fingerprintStatus.Route.Mode != "direct" || fingerprintStatus.Route.NodeName != owner.nodeID || strings.Contains(statusResponse.Body.String(), "fixture-key") || strings.Contains(statusResponse.Body.String(), "history.example.test") {
		t.Fatal("missing or unsafe current route preview")
	}
	if history, err := owner.fingerprintRunsForWork(work); err != nil || len(history) != 0 {
		t.Fatal("preview submitted a run")
	}
	for _, extra := range []string{`"group_id":1`, `"base_url":"https://invalid.example"`, `"model":"gpt-5"`} {
		post(strings.TrimSuffix(input, "}")+","+extra+"}", http.StatusBadRequest)
	}
	exec(`UPDATE runs SET html=NULL WHERE id=?`, work)
	post(input, http.StatusBadRequest)
	exec(`UPDATE runs SET html='<svg></svg>' WHERE id=?`, work)
	id := post(input, http.StatusAccepted)
	if got, err := peer.startFingerprintRun(work, strings.ToUpper(submission)); err != nil || got != id {
		t.Fatalf("peer retry: %d, %v", got, err)
	}
	if _, err := peer.startFingerprintRun(work+1, submission); err == nil {
		t.Fatal("submission reused across works")
	}
	owner.fingerprintPackage.Version = "fixture-v2"
	exec(`UPDATE station_groups SET multiplier=3 WHERE id=?`, group)
	close(release)
	waitFingerprintStatus(t, db, id, "success")
	peerHandler := newHandler(peer, false)
	peerCookie := &http.Cookie{Name: sessionCookie, Value: peerHandler.createSession()}
	finishedCancel := callWeb(peerHandler, newWebJSON(fmt.Sprintf("/api/model-fingerprint/runs/%d/cancel", id), fmt.Sprintf(`{"work_id":%d}`, work)), peerCookie)
	if finishedCancel.Code != http.StatusAccepted {
		t.Fatalf("terminal cancellation request returned %d", finishedCancel.Code)
	}
	waitFingerprintStatus(t, db, id, "success")
	second := post(strings.Replace(input, "0001\"", "0002\"", 1), http.StatusAccepted)
	waitFingerprintStatus(t, db, second, "error")
	if err := owner.finishFingerprintRun(second, "", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	third := strings.Replace(input, "0001\"", "0003\"", 1)
	exec(`UPDATE station_groups SET active=0 WHERE id=?`, group)
	post(third, http.StatusBadRequest)
	exec(`DELETE FROM station_groups WHERE id=?`, group)
	post(third, http.StatusBadRequest)
	exec(`DELETE FROM official_model_prices WHERE model='gpt-5-mini'`)
	response := callWeb(handler, get(), cookie)
	var runs []fingerprintRunView
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &runs) != nil || len(runs) != 2 {
		t.Fatalf("history: status %d, count %d", response.Code, len(runs))
	}
	for _, forbidden := range []string{"fixture-key", "fixture-private-response", "history.example.test"} {
		if strings.Contains(response.Body.String(), forbidden) {
			t.Fatal("history exposed private fields")
		}
	}
	run := runs[0]
	if run.ID != id || run.WorkID != work || run.StationID != station.ID || run.GroupID != group || run.Model != "gpt-5-mini" || run.PackageVersion != "fixture-v1" || !strings.Contains(string(run.Price), "price-v1") || !strings.Contains(string(run.Parameters), fingerprintQuestionSetSHA256) || !strings.Contains(string(run.SourceRoute), "original") || !strings.Contains(string(run.SamplingRoute), owner.nodeID) || run.TotalMS != fingerprintTotalTimeout.Milliseconds() || run.IdleMS != fingerprintIdleTimeout.Milliseconds() || run.QueueMS != fingerprintQueueTimeout.Milliseconds() {
		t.Fatal("submission snapshot changed")
	}
	var result, failed fingerprintResult
	if json.Unmarshal(run.Result, &result) != nil || len(result.Questions) != 3 || result.Questions[1].Parsed != 310 || result.EstimateUSD == nil || *result.EstimateUSD != "0.0015" || len(result.Ranking) != 2 || result.Ranking[0].ID != "two" || result.Calibration != "calibrated" {
		t.Fatal("missing question, frozen cost or complete ranking")
	}
	if runs[1].PackageVersion != "fixture-v2" || runs[1].Error == nil || json.Unmarshal(runs[1].Result, &failed) != nil || len(failed.Questions) != 2 || failed.Questions[0].EstimateUSD == nil || *failed.Questions[0].EstimateUSD != "0.00075" || failed.EstimateUSD != nil || len(failed.Ranking) != 0 {
		t.Fatal("failure lost partial costs or retained ranking")
	}
	var count int
	if err := db.QueryRowContext(t.Context(), `SELECT (SELECT COUNT(*) FROM codex_relay_requests)+(SELECT COUNT(*) FROM run_detection)+(SELECT COUNT(*) FROM model_fingerprint_runs WHERE status IN ('queued','running'))`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("unexpected effects or active runs: %d, %v", count, err)
	}
}

func TestGenerationFingerprintCancellationAcrossEntriesMySQL(t *testing.T) {
	owner, peer, db := testNodePair(t)
	saved, err := owner.saveStation(StationInput{Name: "cancel", BaseURL: "https://cancel.example.test", Groups: []GroupInput{
		{Name: "original", Model: "gpt-5", APIKey: "fixture-key", Multiplier: 1},
		{Name: "queued", Model: "gpt-5", APIKey: "fixture-key", Multiplier: 1},
	}})
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	work := insertReviewableWork(t, db, station.ID, station.Groups[0].ID, "original")
	queuedWork := insertReviewableWork(t, db, station.ID, station.Groups[1].ID, "original")
	started := make(chan struct{})
	canceled := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseRunner := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseRunner)
	owner.fingerprintPackage = testFingerprintPackage()
	owner.fingerprintRunner = func(ctx context.Context, _ fingerprintTask) (fingerprintResult, error) {
		close(started)
		<-ctx.Done()
		close(canceled)
		<-release
		return testFingerprintResult(), nil
	}
	peer.fingerprintPackage = testFingerprintPackage()
	peer.fingerprintRunner = func(context.Context, fingerprintTask) (fingerprintResult, error) {
		t.Fatal("a peer accepted a run while the group remained occupied")
		return fingerprintResult{}, nil
	}
	id, err := owner.startFingerprintRun(work, "fe5a5aa6-9047-4b22-9c30-c340d5710004")
	if err != nil {
		t.Fatal(err)
	}
	queuedID, err := owner.startFingerprintRun(queuedWork, "fe5a5aa6-9047-4b22-9c30-c340d5710006")
	if err != nil {
		t.Fatal(err)
	}
	waitFingerprintStatus(t, db, queuedID, "queued")
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("fingerprint runner did not start")
	}

	handler := newHandler(peer, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	cancelPath := fmt.Sprintf("/api/model-fingerprint/runs/%d/cancel", id)
	response := callWeb(handler, newWebJSON(cancelPath, fmt.Sprintf(`{"work_id":%d}`, work)), nil)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated cancellation returned %d", response.Code)
	}
	response = callWeb(handler, newWebJSON(cancelPath, fmt.Sprintf(`{"work_id":%d}`, work+1)), cookie)
	if response.Code != http.StatusNotFound {
		t.Fatalf("foreign work cancellation returned %d", response.Code)
	}
	response = callWeb(handler, newWebJSON(cancelPath, fmt.Sprintf(`{"work_id":%d}`, work)), cookie)
	queuedPath := fmt.Sprintf("/api/model-fingerprint/runs/%d/cancel", queuedID)
	queuedResponse := callWeb(handler, newWebJSON(queuedPath, fmt.Sprintf(`{"work_id":%d}`, queuedWork)), cookie)
	if queuedResponse.Code != http.StatusAccepted {
		t.Fatalf("queued cancellation returned %d", queuedResponse.Code)
	}
	waitFingerprintStatus(t, db, queuedID, "error")
	var queuedError string
	if err := db.QueryRowContext(t.Context(), "SELECT error FROM model_fingerprint_runs WHERE id=?", queuedID).Scan(&queuedError); err != nil || queuedError != "模型指纹运行已取消。" {
		t.Fatalf("queued cancellation reason = %q, %v", queuedError, err)
	}
	if response.Code != http.StatusAccepted {
		t.Fatalf("cross-entry cancellation returned %d: %s", response.Code, response.Body.String())
	}
	var history []fingerprintRunView
	historyResponse := callWeb(handler, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/model-fingerprint/runs?work_id=%d", work), nil), cookie)
	if historyResponse.Code != http.StatusOK || json.Unmarshal(historyResponse.Body.Bytes(), &history) != nil || len(history) != 1 || !history[0].CancelRequested {
		t.Fatalf("cancellation state missing from history: %d %s", historyResponse.Code, historyResponse.Body.String())
	}
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("accepted instance did not stop the runner")
	}
	if _, err := peer.startFingerprintRun(work, "fe5a5aa6-9047-4b22-9c30-c340d5710005"); err != errGroupRunActive {
		t.Fatalf("group slot was released before runner stopped: %v", err)
	}
	releaseRunner()
	waitFingerprintStatus(t, db, id, "error")
	var status, message string
	var result []byte
	if err := db.QueryRowContext(t.Context(), "SELECT status,error,result_json FROM model_fingerprint_runs WHERE id=?", id).Scan(&status, &message, &result); err != nil {
		t.Fatal(err)
	}
	if status != "error" || message != "模型指纹运行已取消。" || len(result) == 0 || strings.Contains(string(result), "ranking") {
		t.Fatalf("terminal cancellation changed: %s %q %s", status, message, result)
	}
}

func TestGenerationFingerprintStoppedOwnerIsUnknownAndNotReplayedMySQL(t *testing.T) {
	owner, peer, db := testNodePair(t)
	saved, err := owner.saveStation(StationInput{Name: "interrupt", BaseURL: "https://interrupt.example.test", Groups: []GroupInput{
		{Name: "original", Model: "gpt-5", APIKey: "fixture-key", Multiplier: 1},
	}})
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	work := insertReviewableWork(t, db, station.ID, station.Groups[0].ID, "original")
	started := make(chan struct{})
	var calls atomic.Int32
	owner.fingerprintPackage = testFingerprintPackage()
	owner.fingerprintRunner = func(ctx context.Context, _ fingerprintTask) (fingerprintResult, error) {
		calls.Add(1)
		close(started)
		<-ctx.Done()
		return fingerprintResult{}, ctx.Err()
	}
	id, err := owner.startFingerprintRun(work, "fe5a5aa6-9047-4b22-9c30-c340d5710007")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("fingerprint runner did not start")
	}
	owner.loseLeaseLocked("lock_not_owned", nil, 1)
	if err := peer.reapStoppedInstances(); err != nil {
		t.Fatal(err)
	}
	waitFingerprintStatus(t, db, id, "error")
	peer.dispatchNextFingerprint()
	var message string
	if err := db.QueryRowContext(t.Context(), "SELECT error FROM model_fingerprint_runs WHERE id=?", id).Scan(&message); err != nil {
		t.Fatal(err)
	}
	if message != "受理实例已停止，请求是否已发出未知；不会重放。" || calls.Load() != 1 {
		t.Fatalf("stopped run was replayed or misclassified: %q, runner calls %d", message, calls.Load())
	}
}

func TestFingerprintResultFinalizesRequestedModelExplanation(t *testing.T) {
	result := testFingerprintResult()
	result.finalize(fingerprintTask{Model: "two", Package: fingerprintPackage{Version: "fixture-v1", Candidates: []string{"one", "two"}}}, nil)
	if result.RequestedRank != 1 || result.RequestedMatch != "exact" {
		t.Fatalf("missing exact requested-model explanation: %+v", result)
	}
	result = testFingerprintResult()
	result.finalize(fingerprintTask{Model: "absent", Package: fingerprintPackage{Version: "fixture-v1", Candidates: []string{"one", "two"}}}, nil)
	if result.RequestedRank != -1 || result.RequestedMatch != "not_in_reference" {
		t.Fatalf("missing absent requested-model explanation: %+v", result)
	}
}
