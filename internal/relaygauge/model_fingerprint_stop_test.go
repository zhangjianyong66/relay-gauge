package relaygauge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func startFingerprintFixture(t *testing.T, runner fingerprintRunner) (*store, *store, int64, int64) {
	t.Helper()
	owner, peer, db := testNodePair(t)
	saved, err := owner.saveStation(StationInput{Name: "stop", BaseURL: "https://stop.example.test", Groups: []GroupInput{
		{Name: "sample", Model: "gpt-5-mini", APIKey: "fixture-key", Multiplier: 2},
	}})
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	work := insertReviewableWork(t, db, station.ID, station.Groups[0].ID, "direct")
	if _, err := db.ExecContext(t.Context(), `REPLACE INTO official_model_prices(model,data) VALUES ('gpt-5-mini','{"version":"price-v1","active":{"input":"1","output":"5"}}')`); err != nil {
		t.Fatal(err)
	}
	owner.fingerprintPackage = testFingerprintPackage()
	owner.fingerprintRunner = runner
	id, err := owner.startFingerprintRun(work, "fe5a5aa6-9047-4b22-9c30-c340d5710262")
	if err != nil {
		t.Fatal(err)
	}
	return owner, peer, work, id
}

func fingerprintHistoryAt(t *testing.T, peer *store, work int64, status string) (fingerprintRunView, fingerprintResult) {
	t.Helper()
	deadline := time.Now().Add(6 * time.Second)
	for {
		runs, err := peer.fingerprintRunsForWork(work)
		if err != nil || len(runs) != 1 {
			t.Fatalf("history length %d: %v", len(runs), err)
		}
		run := runs[0]
		if run.Status == status {
			var result fingerprintResult
			if err := json.Unmarshal(run.Result, &result); err != nil {
				t.Fatal(err)
			}
			return run, result
		}
		if time.Now().After(deadline) {
			t.Fatalf("status %s, want %s", run.Status, status)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestGenerationFingerprintCancelBeforeScoreCommitMySQL(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	owner, peer, work, id := startFingerprintFixture(t, func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return testFingerprintResult(), nil
	})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("runner did not start")
	}
	if err := peer.cancelFingerprintRun(work, id); err != nil {
		t.Fatal(err)
	}
	close(release)
	_, result := fingerprintHistoryAt(t, owner, work, "cancelled")
	if len(result.Ranking) != 0 || result.RequestedRank != 0 || result.RequestedMatch != "" || result.Calibration != "" {
		t.Fatal("late score exposed a ranking or requested-model explanation")
	}
	if len(result.Questions) != 3 || result.EstimateUSD == nil || *result.EstimateUSD != "0.0015" {
		t.Fatal("cancellation lost incurred costs")
	}
}

type fingerprintBufferedBody struct {
	io.ReadCloser
	received chan struct{}
	ctx      context.Context
}

func (body *fingerprintBufferedBody) Read(buffer []byte) (int, error) {
	count, err := io.ReadFull(body.ReadCloser, buffer)
	close(body.received)
	select {
	case <-body.ctx.Done():
	case <-time.After(6 * time.Second):
	}
	return count, err
}

func TestGenerationFingerprintBufferedSSECancelMySQL(t *testing.T) {
	received := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(writer, "data: {\"type\":\"response.output_text.delta\",\"delta\":%q}\n\n", numberSequence(296))
		fmt.Fprint(writer, `data: {"type":"response.completed","response":{"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":0},"output_tokens":30}}}`+"\n\n")
	}))
	defer upstream.Close()
	_, peer, work, id := startFingerprintFixture(t, func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		target := fingerprintSampleTarget{BaseURL: upstream.URL, Model: task.Model, APIKey: task.APIKey, Cost: fingerprintCostSnapshot(task.Price), Authorize: task.authorize}
		target.Transport = roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			response, err := upstream.Client().Transport.RoundTrip(request)
			if err == nil {
				response.Body = &fingerprintBufferedBody{response.Body, received, request.Context()}
			}
			return response, err
		})
		var result fingerprintResult
		sampleFingerprint(ctx, target, fingerprintQuestionRecorderFunc(func(record fingerprintQuestionRecord) {
			result.Questions = append(result.Questions, record.question())
		}))
		return result, ctx.Err()
	})
	waitFingerprintRequest(t, received)
	if err := peer.cancelFingerprintRun(work, id); err != nil {
		t.Fatal(err)
	}
	_, result := fingerprintHistoryAt(t, peer, work, "cancelled")
	if len(result.Questions) != 1 || result.Questions[0].Completed || result.Questions[0].Parsed != 0 || len(result.Ranking) != 0 || valueOrEmpty(result.EstimateUSD) != "0.0005" {
		t.Fatal("cancellation discarded buffered SSE usage or accepted late text")
	}
}

func TestGenerationFingerprintLateUsageMySQL(t *testing.T) {
	progress := make(chan func(fingerprintResult), 1)
	_, peer, work, id := startFingerprintFixture(t, func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		questions := testFingerprintResult().Questions[:2]
		questions[1] = fingerprintQuestion{Number: 2, Sent: true, Status: "cancelled"}
		task.progress(fingerprintResult{Questions: questions})
		progress <- task.progress
		<-ctx.Done()
		return fingerprintResult{}, ctx.Err()
	})
	var report func(fingerprintResult)
	select {
	case report = <-progress:
	case <-time.After(5 * time.Second):
		t.Fatal("no progress")
	}
	if err := peer.cancelFingerprintRun(work, id); err != nil {
		t.Fatal(err)
	}
	before, _ := fingerprintHistoryAt(t, peer, work, "cancelled")
	late := testFingerprintResult()
	late.Questions = late.Questions[1:2]
	late.Questions[0].Number = 2
	report(fingerprintResult{Questions: []fingerprintQuestion{{Number: 2, InputTokens: late.Questions[0].InputTokens}}})
	report(fingerprintResult{Questions: []fingerprintQuestion{{Number: 2, OutputTokens: late.Questions[0].OutputTokens}}})
	_, incomplete := fingerprintHistoryAt(t, peer, work, "cancelled")
	if incomplete.EstimateUSD != nil || incomplete.Questions[1].EstimateUSD != nil || incomplete.Questions[1].CostReason != "cache_usage_missing" {
		t.Fatal("late input and output cannot imply zero cached tokens")
	}
	report(fingerprintResult{Questions: []fingerprintQuestion{{Number: 2, CachedTokens: late.Questions[0].CachedTokens}}})
	_, complete := fingerprintHistoryAt(t, peer, work, "cancelled")
	if valueOrEmpty(complete.EstimateUSD) != "0.001" {
		t.Fatal("late cached tokens did not complete the estimate")
	}
	report(late)
	report(late)
	after, result := fingerprintHistoryAt(t, peer, work, "cancelled")
	if !after.FinishedAt.Equal(*before.FinishedAt) || len(result.Ranking) != 0 || len(result.Questions) != 2 || result.EstimateUSD == nil || *result.EstimateUSD != "0.001" {
		t.Fatal("late usage lost, counted twice or changed cancellation")
	}
	second := result.Questions[1]
	if second.Status != "cancelled" || second.Completed || second.Parsed != 0 || second.OutputTokens == nil || *second.OutputTokens != 30 {
		t.Fatal("late report must only supplement the second question's usage")
	}
}
