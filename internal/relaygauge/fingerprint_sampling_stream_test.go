package relaygauge

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestFingerprintRecordedFeesSurviveProgressAndFinalization(t *testing.T) {
	price := fingerprintPrice{Rate: &priceRate{Input: "2", Cached: "0.5", Output: "8"}, Multiplier: stringPointer("0.5"), QuoteUpdatedAt: "2026-12-23"}
	target := fingerprintStreamTarget(func(_ context.Context, sequence int, writer io.Writer) {
		fmt.Fprintf(writer, "data: {\"type\":\"response.output_text.delta\",\"delta\":%q}\n\n", numberSequence(311))
		if sequence == 1 {
			fmt.Fprint(writer, `data: {"type":"response.completed","response":{"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":40},"output_tokens":50}}}`+"\n\n")
		} else {
			fmt.Fprint(writer, `data: {"type":"response.failed","response":{"usage":{"input_tokens":100,"output_tokens":50}}}`+"\n\n")
		}
	})
	target.Cost = fingerprintCostSnapshot(price)
	var result fingerprintResult
	sampleFingerprint(t.Context(), target, fingerprintQuestionRecorderFunc(func(record fingerprintQuestionRecord) {
		result.Questions = append(result.Questions, record.question())
	}))
	for _, stage := range []string{"progress", "final"} {
		if stage == "final" {
			result.finalize(fingerprintTask{Price: price}, context.Canceled)
		}
		if len(result.Questions) != 2 || result.EstimateUSD != nil || len(result.Ranking) != 0 {
			t.Fatalf("%s: unexpected partial result", stage)
		}
		first, second := result.Questions[0], result.Questions[1]
		if first.EstimateUSD == nil || *first.EstimateUSD != "0.00027" || first.Currency != "USD" || second.EstimateUSD != nil || second.CostReason != "cache_usage_missing" {
			t.Fatalf("%s: wrong per-question fees: %s", stage, mustJSON(t, result.Questions))
		}
	}
}

func TestFingerprintSamplerChargesCachedUsageEvenWhenAnswerFails(t *testing.T) {
	var calls int
	target := fingerprintStreamTarget(func(_ context.Context, sequence int, writer io.Writer) {
		calls = sequence
		fmt.Fprintf(writer, "data: {\"type\":\"response.output_text.delta\",\"delta\":%q}\n\n", numberSequence(310))
		if sequence == 1 {
			fmt.Fprint(writer, `data: {"type":"response.completed","response":{"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":40},"output_tokens":50}}}`+"\n\n")
		} else {
			fmt.Fprint(writer, `data: {"type":"response.incomplete","response":{"incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":0},"output_tokens":50}}}`+"\n\n")
		}
	})
	target.Cost = codexRequestCostSnapshot{Currency: "USD", InputPricePerMillion: "2", CachedPrice: "0.5", OutputPricePerMillion: "8", GroupMultiplier: stringPointer("0.5")}
	recorder := &fingerprintTestRecorder{}
	result := sampleFingerprint(t.Context(), target, recorder)
	if result.Status != "response_incomplete" || len(recorder.questions) != 2 || calls != 2 || strings.Contains(mustJSON(t, result), "1,2,3,4") {
		t.Fatalf("status=%s, calls=%d, records=%d", result.Status, calls, len(recorder.questions))
	}
	first, second := recorder.questions[0], recorder.questions[1]
	if first.Cost == nil || *first.Cost != "0.00027" || second.Cost == nil || *second.Cost != "0.0003" || second.ParsedNumbers != 0 {
		t.Fatalf("unexpected charge or parsing: %s", mustJSON(t, recorder.questions))
	}
}

func fingerprintStreamTarget(write func(context.Context, int, io.Writer)) fingerprintSampleTarget {
	calls := 0
	return fingerprintSampleTarget{
		BaseURL: "https://fixture.example", Model: "fixture", APIKey: "fixture-key",
		Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			calls++
			reader, writer := io.Pipe()
			ctx := request.Context()
			context.AfterFunc(ctx, func() { reader.Close() })
			go func(sequence int) {
				defer writer.Close()
				write(ctx, sequence, writer)
			}(calls)
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: reader}, nil
		}),
	}
}

func TestFingerprintSamplerHeartbeatCannotExtendTotalLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		target := fingerprintStreamTarget(func(ctx context.Context, sequence int, writer io.Writer) {
			for range 7 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(50 * time.Second):
					fmt.Fprint(writer, ": heartbeat\n\n")
				}
			}
		})
		recorder := &fingerprintTestRecorder{}
		start := time.Now()
		result := sampleFingerprint(t.Context(), target, recorder)
		if result.Status != "timeout" || time.Since(start) != 5*time.Minute || len(recorder.questions) != 1 || !recorder.questions[0].Sent {
			t.Fatalf("status=%s, duration=%s, records=%d", result.Status, time.Since(start), len(recorder.questions))
		}
	})
}

func TestFingerprintSamplerTimesOutOnlyAfterSixtySecondsWithoutStreamBytes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		target := fingerprintStreamTarget(func(ctx context.Context, sequence int, writer io.Writer) {
			time.Sleep(59 * time.Second)
			fmt.Fprint(writer, ": heartbeat\n\n")
			if sequence == 1 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(59 * time.Second):
				}
				fmt.Fprintf(writer, "data: {\"type\":\"response.output_text.delta\",\"delta\":%q}\n\ndata: {\"type\":\"response.completed\"}\n\n", numberSequence(163))
				return
			}
			<-ctx.Done()
		})
		recorder := &fingerprintTestRecorder{}
		result := sampleFingerprint(t.Context(), target, recorder)
		if result.Status != "timeout" || len(recorder.questions) != 2 {
			t.Fatalf("status=%s, records=%d", result.Status, len(recorder.questions))
		}
		first, second := recorder.questions[0], recorder.questions[1]
		if first.Status != "completed" || *first.DurationMS != 118000 || second.FailureKind != "idle_timeout" || *second.DurationMS != 119000 {
			t.Fatalf("unexpected stream timing: %+v", recorder.questions)
		}
	})
}
