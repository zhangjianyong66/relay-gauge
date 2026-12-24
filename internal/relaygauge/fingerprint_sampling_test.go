package relaygauge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/openai"
)

type fingerprintTestRecorder struct {
	questions []fingerprintQuestionRecord
}

func (recorder *fingerprintTestRecorder) RecordFingerprintQuestion(record fingerprintQuestionRecord) {
	recorder.questions = append(recorder.questions, record)
}

func TestFingerprintChallengeSetMatchesFrozenDigest(t *testing.T) {
	encoded, err := json.Marshal(fingerprintChallenges)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(encoded)
	if got := hex.EncodeToString(digest[:]); got != fingerprintChallengeDigest {
		t.Fatalf("challenge digest = %s, want %s", got, fingerprintChallengeDigest)
	}
	if counts := []int{fingerprintChallenges[0].ExpectedCount, fingerprintChallenges[1].ExpectedCount, fingerprintChallenges[2].ExpectedCount}; counts[0] != 296 || counts[1] != 311 || counts[2] != 327 {
		t.Fatalf("challenge counts = %v", counts)
	}
}

func TestFingerprintSamplerRunsFrozenChallengesSeriallyAndRecordsCost(t *testing.T) {
	var active, maximum int
	var calls []fingerprintChallenge
	request := func(_ context.Context, _ fingerprintSampleTarget, challenge fingerprintChallenge) (openai.Completion, error) {
		active++
		maximum = max(maximum, active)
		calls = append(calls, challenge)
		active--
		input, cached, output := int64(100), int64(0), int64(50)
		return openai.Completion{Text: numberSequence(challenge.ExpectedCount), ResponseModel: "fixture-response", Metrics: openai.Metrics{InputTokens: &input, CachedTokens: &cached, OutputTokens: &output, DurationMS: int64Pointer(12)}}, nil
	}
	recorder := &fingerprintTestRecorder{}
	multiplier := "0.5"
	result := runFingerprintSample(context.Background(), fingerprintSampleTarget{
		Model: "fixture-request", Cost: codexRequestCostSnapshot{Currency: "USD", InputPricePerMillion: "2", OutputPricePerMillion: "8", GroupMultiplier: &multiplier}, PriceCapturedAt: time.Unix(123, 0),
	}, request, recorder)
	if len(calls) != 3 || maximum != 1 || len(result.Questions) != 3 || len(recorder.questions) != 3 {
		t.Fatalf("calls=%d max_parallel=%d result=%+v records=%d", len(calls), maximum, result, len(recorder.questions))
	}
	for index, expected := range fingerprintChallenges {
		if calls[index] != expected || recorder.questions[index].Sequence != index+1 || recorder.questions[index].ParsedNumbers != expected.ExpectedCount || recorder.questions[index].Status != "completed" {
			t.Fatalf("question %d = %+v, call=%+v", index+1, recorder.questions[index], calls[index])
		}
	}
	if recorder.questions[0].Cost == nil || *recorder.questions[0].Cost != "0.0003" || recorder.questions[0].PriceCapturedAt != time.Unix(123, 0).UnixMilli() {
		t.Fatalf("first question fee record = %+v", recorder.questions[0])
	}
	if recorder.questions[0].CostBasis.InputPricePerMillion != "2" || recorder.questions[0].CostBasis.OutputPricePerMillion != "8" {
		t.Fatalf("fee basis = %+v", recorder.questions[0].CostBasis)
	}
}

func TestFingerprintSamplerUsesSimulatedResponsesUpstreamInFrozenOrder(t *testing.T) {
	var calls, active, maximum atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		current := active.Add(1)
		defer active.Add(-1)
		for observed := maximum.Load(); current > observed && !maximum.CompareAndSwap(observed, current); observed = maximum.Load() {
		}
		index := int(calls.Add(1)) - 1
		if index >= len(fingerprintChallenges) {
			response.WriteHeader(http.StatusTooManyRequests)
			return
		}
		var body struct {
			Model     string `json:"model"`
			Stream    bool   `json:"stream"`
			Store     bool   `json:"store"`
			Reasoning struct {
				Effort string `json:"effort"`
			} `json:"reasoning"`
			MaxOutputTokens int   `json:"max_output_tokens"`
			Tools           []any `json:"tools"`
			Input           []struct {
				Role    string `json:"role"`
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"input"`
		}
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			t.Errorf("decode request %d: %v", index+1, err)
			response.WriteHeader(http.StatusBadRequest)
			return
		}
		if request.Method != http.MethodPost || request.URL.Path != "/v1/responses" || request.Header.Get("Authorization") != "Bearer fixture-key" || body.Model != "fixture-request-model" || !body.Stream || body.Store || body.Reasoning.Effort != "low" || body.MaxOutputTokens != fingerprintOutputLimit || len(body.Tools) != 0 || len(body.Input) != 1 || body.Input[0].Role != "user" || len(body.Input[0].Content) != 1 || body.Input[0].Content[0].Type != "input_text" || body.Input[0].Content[0].Text != fingerprintChallenges[index].Prompt {
			t.Errorf("request %d did not match the frozen sampling contract: %+v", index+1, body)
			response.WriteHeader(http.StatusBadRequest)
			return
		}
		cached := 0
		response.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(response, "data: {\"type\":\"response.output_text.delta\",\"delta\":%s}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"model\":\"fixture-response-model\",\"usage\":{\"input_tokens\":100,\"input_tokens_details\":{\"cached_tokens\":%d},\"output_tokens\":50,\"total_tokens\":150}}}\n\n", mustJSON(t, numberSequence(fingerprintChallenges[index].ExpectedCount)), cached)
	}))
	defer upstream.Close()
	serverTransport := http.DefaultTransport.(*http.Transport).Clone()
	defer serverTransport.CloseIdleConnections()
	recorder := &fingerprintTestRecorder{}
	result := sampleFingerprint(t.Context(), fingerprintSampleTarget{
		BaseURL: upstream.URL, Model: "fixture-request-model", APIKey: "fixture-key", Transport: serverTransport,
		Cost:            codexRequestCostSnapshot{Currency: "USD", InputPricePerMillion: "2", OutputPricePerMillion: "8", GroupMultiplier: stringPointer("0.5")},
		PriceCapturedAt: time.Unix(123, 0),
	}, recorder)
	if calls.Load() != 3 || maximum.Load() != 1 || result.Status != "sampled_unscored" || len(recorder.questions) != 3 {
		t.Fatalf("upstream calls=%d max_parallel=%d result=%+v records=%+v", calls.Load(), maximum.Load(), result, recorder.questions)
	}
	for index, record := range recorder.questions {
		if record.Sequence != index+1 || record.ParsedNumbers != fingerprintChallenges[index].ExpectedCount || record.Status != "completed" || record.Cost == nil || *record.Cost != "0.0003" {
			t.Fatalf("record %d = %+v", index+1, record)
		}
	}
}

func TestFingerprintSamplerStopsAtFirstInvalidResult(t *testing.T) {
	for _, test := range []struct {
		name       string
		completion openai.Completion
		err        error
		status     string
		calls      int
	}{
		{name: "below minimum", completion: openai.Completion{Text: numberSequence(162)}, status: "insufficient_numbers", calls: 1},
		{name: "request error", completion: openai.Completion{Metrics: openai.Metrics{FailureKind: "interrupted"}}, err: errors.New("do not expose fixture-key"), status: "response_incomplete", calls: 1},
		{name: "empty answer", completion: openai.Completion{}, status: "empty_answer", calls: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			recorder := &fingerprintTestRecorder{}
			result := runFingerprintSample(context.Background(), fingerprintSampleTarget{Model: "fixture"}, func(_ context.Context, _ fingerprintSampleTarget, _ fingerprintChallenge) (openai.Completion, error) {
				calls++
				return test.completion, test.err
			}, recorder)
			if calls != test.calls || len(result.Questions) != 1 || result.Questions[0].Status != test.status || len(recorder.questions) != 1 {
				t.Fatalf("calls=%d result=%+v recorded=%+v", calls, result, recorder.questions)
			}
			if strings.Contains(recorder.questions[0].Error, "fixture-key") {
				t.Fatal("recorder exposed request error detail")
			}
		})
	}
}

func TestFingerprintSamplerAcceptsMinimumCountAndRejectsOutputOverLimit(t *testing.T) {
	t.Run("163 accepted for first challenge", func(t *testing.T) {
		calls := 0
		recorder := &fingerprintTestRecorder{}
		result := runFingerprintSample(t.Context(), fingerprintSampleTarget{Model: "fixture"}, func(_ context.Context, _ fingerprintSampleTarget, challenge fingerprintChallenge) (openai.Completion, error) {
			calls++
			count := challenge.ExpectedCount
			if calls == 1 {
				count = 163
			}
			return openai.Completion{Text: numberSequence(count)}, nil
		}, recorder)
		if result.Questions[0].Status != "completed" || result.Questions[0].ParsedNumbers != 163 {
			t.Fatalf("163-number answer = %+v", result.Questions[0])
		}
	})
	t.Run("overlong answer is capped for scoring", func(t *testing.T) {
		calls := 0
		recorder := &fingerprintTestRecorder{}
		result := runFingerprintSample(t.Context(), fingerprintSampleTarget{Model: "fixture"}, func(_ context.Context, _ fingerprintSampleTarget, challenge fingerprintChallenge) (openai.Completion, error) {
			calls++
			count := challenge.ExpectedCount
			if calls == 1 {
				count = challenge.ExpectedCount + 30
			}
			return openai.Completion{Text: numberSequence(count)}, nil
		}, recorder)
		if result.Questions[0].ParsedNumbers != fingerprintChallenges[0].ExpectedCount+30 || result.Questions[0].ScoringNumbers != fingerprintChallenges[0].ExpectedCount {
			t.Fatalf("overlong answer counts = %+v", result.Questions[0])
		}
	})
	t.Run("answer byte cap", func(t *testing.T) {
		calls := 0
		recorder := &fingerprintTestRecorder{}
		result := runFingerprintSample(t.Context(), fingerprintSampleTarget{Model: "fixture"}, func(_ context.Context, _ fingerprintSampleTarget, _ fingerprintChallenge) (openai.Completion, error) {
			calls++
			return openai.Completion{Text: strings.Repeat("1", fingerprintQuestionLimit+1)}, nil
		}, recorder)
		if calls != 1 || result.Status != "response_too_large" || recorder.questions[0].ParsedNumbers != 0 {
			t.Fatalf("oversized answer = calls %d, result %+v", calls, result)
		}
	})
}

func TestFingerprintSamplerChecksCancellationAndTargetBeforeEachQuestion(t *testing.T) {
	t.Run("cancelled after first response", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		calls := 0
		recorder := &fingerprintTestRecorder{}
		result := runFingerprintSample(ctx, fingerprintSampleTarget{Model: "fixture"}, func(_ context.Context, _ fingerprintSampleTarget, challenge fingerprintChallenge) (openai.Completion, error) {
			calls++
			if calls == 1 {
				cancel()
			}
			return openai.Completion{Text: numberSequence(challenge.ExpectedCount)}, nil
		}, recorder)
		if calls != 1 || len(result.Questions) != 2 || result.Questions[1].Status != "cancelled" || result.Questions[1].Sent {
			t.Fatalf("calls=%d result=%+v", calls, result)
		}
	})
	t.Run("invalid target", func(t *testing.T) {
		checks, calls := 0, 0
		recorder := &fingerprintTestRecorder{}
		result := runFingerprintSample(t.Context(), fingerprintSampleTarget{Model: "fixture", Validate: func() error {
			checks++
			if checks == 2 {
				return errors.New("private target detail")
			}
			return nil
		}}, func(_ context.Context, _ fingerprintSampleTarget, challenge fingerprintChallenge) (openai.Completion, error) {
			calls++
			return openai.Completion{Text: numberSequence(challenge.ExpectedCount)}, nil
		}, recorder)
		if calls != 1 || len(result.Questions) != 2 || result.Questions[1].Status != "target_invalid" || result.Questions[1].Sent {
			t.Fatalf("calls=%d result=%+v", calls, result)
		}
	})
}

func TestFingerprintSamplerStopsWhenResponseModelsDisagree(t *testing.T) {
	calls := 0
	recorder := &fingerprintTestRecorder{}
	result := runFingerprintSample(t.Context(), fingerprintSampleTarget{Model: "fixture"}, func(_ context.Context, _ fingerprintSampleTarget, challenge fingerprintChallenge) (openai.Completion, error) {
		calls++
		model := "fixture-response-a"
		if calls == 2 {
			model = "fixture-response-b"
		}
		return openai.Completion{Text: numberSequence(challenge.ExpectedCount), ResponseModel: model}, nil
	}, recorder)
	if calls != 2 || len(result.Questions) != 2 || result.Questions[1].Status != "response_model_mismatch" || recorder.questions[1].ResponseModel == nil || *recorder.questions[1].ResponseModel != "fixture-response-b" {
		t.Fatalf("calls=%d result=%+v", calls, result)
	}
}

func TestFingerprintSamplerRecordsResponseModelDifferenceAndMissingUsage(t *testing.T) {
	recorder := &fingerprintTestRecorder{}
	result := runFingerprintSample(t.Context(), fingerprintSampleTarget{Model: "requested-model", Cost: codexRequestCostSnapshot{Currency: "USD", InputPricePerMillion: "2", OutputPricePerMillion: "8"}}, func(_ context.Context, _ fingerprintSampleTarget, challenge fingerprintChallenge) (openai.Completion, error) {
		return openai.Completion{Text: numberSequence(challenge.ExpectedCount), ResponseModel: "different-model"}, nil
	}, recorder)
	if result.Status != "sampled_unscored" || len(recorder.questions) != 3 || !recorder.questions[0].ResponseModelDiffers || recorder.questions[0].ResponseModelMissing || recorder.questions[0].Cost != nil || recorder.questions[0].CostReason != "usage_missing" {
		t.Fatalf("missing usage or model difference = %+v", result)
	}
}

func TestFingerprintSamplerRecordsMissingResponseModel(t *testing.T) {
	recorder := &fingerprintTestRecorder{}
	result := runFingerprintSample(t.Context(), fingerprintSampleTarget{Model: "requested-model"}, func(_ context.Context, _ fingerprintSampleTarget, challenge fingerprintChallenge) (openai.Completion, error) {
		return openai.Completion{Text: numberSequence(challenge.ExpectedCount)}, nil
	}, recorder)
	if result.Status != "sampled_unscored" || len(recorder.questions) != 3 || !recorder.questions[0].ResponseModelMissing || recorder.questions[0].ResponseModel != nil {
		t.Fatalf("missing response model = %+v", result)
	}
}

func TestFingerprintSamplerRecordsMissingCacheUsageWithoutEstimatingFee(t *testing.T) {
	recorder := &fingerprintTestRecorder{}
	input, output := int64(100), int64(50)
	result := runFingerprintSample(t.Context(), fingerprintSampleTarget{Model: "requested", Cost: codexRequestCostSnapshot{Currency: "USD", InputPricePerMillion: "2", OutputPricePerMillion: "8", CachedPrice: "0.5", GroupMultiplier: stringPointer("0.5")}}, func(_ context.Context, _ fingerprintSampleTarget, challenge fingerprintChallenge) (openai.Completion, error) {
		return openai.Completion{Text: numberSequence(challenge.ExpectedCount), Metrics: openai.Metrics{InputTokens: &input, OutputTokens: &output}}, nil
	}, recorder)
	if result.Status != "sampled_unscored" || recorder.questions[0].Cost != nil || recorder.questions[0].CostReason != "cache_usage_missing" {
		t.Fatalf("unknown cache usage was treated as zero: %+v", result)
	}
}

func TestFingerprintNumberParsingUsesLongestValidRunAndCapsToExpected(t *testing.T) {
	text := "12 13 word 2, 3, 355, 356, 4"
	got := parseFingerprintNumbers(text)
	if len(got) != 4 || got[0] != 2 || got[1] != 3 || got[2] != 355 || got[3] != 4 {
		t.Fatalf("parsed numbers = %v", got)
	}
	if got := minimumFingerprintNumbers(296); got != 163 {
		t.Fatalf("296 minimum = %d", got)
	}
	if got := minimumFingerprintNumbers(311); got != 172 {
		t.Fatalf("311 minimum = %d", got)
	}
	if got := minimumFingerprintNumbers(327); got != 180 {
		t.Fatalf("327 minimum = %d", got)
	}
	for _, count := range []int{310, 311} {
		if got := len(parseFingerprintNumbers(numberSequence(count))); got != count {
			t.Errorf("parsed count for %d = %d", count, got)
		}
	}
	if got := len(parseFingerprintNumbers(numberSequence(400))); got != 400 {
		t.Fatalf("overlong parsed count = %d, want actual 400", got)
	}
}

func numberSequence(count int) string {
	values := make([]string, count)
	for index := range values {
		values[index] = fmt.Sprint(index%355 + 1)
	}
	return strings.Join(values, ",")
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}
