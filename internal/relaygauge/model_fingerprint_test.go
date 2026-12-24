package relaygauge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
