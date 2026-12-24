package fingerprint

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
	"testing"

	lmfpd "github.com/Ikaleio/dubias/sdk/go"
)

func TestDecodeInputAcceptsOnlyThreeBoundedOutputs(t *testing.T) {
	input := Input{ProtocolVersion: ProtocolVersion, PackageID: strings.Repeat("a", 64), Outputs: []Output{
		{Text: "1, 2, 3", ExpectedCount: 296},
		{Text: "4, 5, 6", ExpectedCount: 311},
		{Text: "7, 8, 9", ExpectedCount: 327},
	}}
	data, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeInput(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Outputs) != ExpectedAnswers || got.PackageID != input.PackageID {
		t.Fatalf("decoded input = %#v", got)
	}
}

func TestDecodeInputRejectsUnknownFieldsAndTrailingValues(t *testing.T) {
	base := `{"protocol_version":1,"package_id":"` + strings.Repeat("a", 64) + `","outputs":[{"text":"1","expected_count":1},{"text":"2","expected_count":1},{"text":"3","expected_count":1}]}`
	for name, data := range map[string]string{
		"unknown field":      strings.TrimSuffix(base, "}") + `,"identity":"model"}`,
		"trailing value":     base + ` {}`,
		"wrong answer count": strings.Replace(base, `},{"text":"3","expected_count":1}`, `}`, 1),
		"oversized answer":   strings.Replace(base, `"1"`, `"`+strings.Repeat("x", MaxTextBytes+1)+`"`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := DecodeInput(strings.NewReader(data)); err == nil {
				t.Fatal("expected protocol rejection")
			}
		})
	}
}

func TestValidateAnalysisRejectsPartialOrMalformedRanking(t *testing.T) {
	ids := []string{"model-a", "model-b"}
	base := func() *lmfpd.Analysis {
		return &lmfpd.Analysis{
			Decision: "scored", UsedOutputs: 3,
			Diagnostics: []lmfpd.Diagnostic{{Index: 0}, {Index: 1}, {Index: 2}},
			Results: []lmfpd.AnalysisResult{
				{Model: "model-a", Score: 1, Probability: floatPtr(0.6)},
				{Model: "model-b", Score: 0, Probability: floatPtr(0.4)},
			},
			Probability: floatPtr(0.6), ProbabilityStatus: "reference_calibrated",
		}
	}
	for name, mutate := range map[string]func(*lmfpd.Analysis){
		"missing candidate":   func(analysis *lmfpd.Analysis) { analysis.Results[1].Model = "missing" },
		"duplicate candidate": func(analysis *lmfpd.Analysis) { analysis.Results[1].Model = "model-a" },
		"nan score":           func(analysis *lmfpd.Analysis) { analysis.Results[0].Score = math.NaN() },
		"bad probability sum": func(analysis *lmfpd.Analysis) { analysis.Results[1].Probability = floatPtr(0.5) },
	} {
		t.Run(name, func(t *testing.T) {
			analysis := base()
			mutate(analysis)
			if err := validateAnalysis(analysis, ids, false); err == nil {
				t.Fatal("expected malformed ranking rejection")
			}
		})
	}
}

func TestValidateAnalysisAllowsOnlyExplicitUncalibratedRanking(t *testing.T) {
	analysis := &lmfpd.Analysis{
		Decision: "scored", UsedOutputs: 3,
		Diagnostics:       []lmfpd.Diagnostic{{Index: 0}, {Index: 1}, {Index: 2}},
		Results:           []lmfpd.AnalysisResult{{Model: "model-a", Score: 1}, {Model: "model-b", Score: 0}},
		ProbabilityStatus: "unavailable",
	}
	if err := validateAnalysis(analysis, []string{"model-a", "model-b"}, false); err == nil {
		t.Fatal("uncalibrated ranking must be rejected by default")
	}
	if err := validateAnalysis(analysis, []string{"model-a", "model-b"}, true); err != nil {
		t.Fatalf("explicitly approved uncalibrated ranking rejected: %v", err)
	}
}

func TestHandleReturnsFailureWithoutEchoingInputText(t *testing.T) {
	var output bytes.Buffer
	err := Handle(t.Context(), strings.NewReader(`{"protocol_version":1,"package_id":"bad","outputs":[]}`), &output, Config{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), "bad") || !strings.Contains(output.String(), `"status":"failed"`) {
		t.Fatalf("failure response = %s", output.String())
	}
}

func TestAllowedEnvironmentIsNarrow(t *testing.T) {
	environ := AllowedEnvironment("/tmp/package", strings.Repeat("b", 64))
	if len(environ) != 2 || !strings.HasPrefix(environ[0], "RELAYGAUGE_FINGERPRINT_PACKAGE_DIR=") || !strings.HasPrefix(environ[1], "RELAYGAUGE_FINGERPRINT_PACKAGE_DIGEST=") {
		t.Fatalf("environment = %#v", environ)
	}
	if dir, digest := ParseEnvironment(append(environ, "HOME=/private", "HTTP_PROXY=https://example.invalid")); dir != "/tmp/package" || digest != strings.Repeat("b", 64) {
		t.Fatalf("parsed environment = %q, %q", dir, digest)
	}
}

func TestValidateResponseRejectsUnsortedOrMismatchedProbability(t *testing.T) {
	probability := 0.5
	response := Response{
		ProtocolVersion: ProtocolVersion, PackageID: strings.Repeat("a", 64), Status: statusScored,
		ValidAnswerCount: ExpectedAnswers, Diagnostics: []Diagnostic{{}, {}, {}},
		Probability: &probability, ProbabilityStatus: "reference_calibrated",
		Candidates: []Candidate{
			{Model: "model-a", Score: 1, Probability: &probability},
			{Model: "model-b", Score: 2, Probability: &probability},
		},
	}
	if err := validateResponse(response, []string{"model-a", "model-b"}, false); err == nil {
		t.Fatal("unsorted response must be rejected")
	}
	response.Candidates[1].Score = 0
	secondProbability := 0.4
	response.Candidates[1].Probability = &secondProbability
	if err := validateResponse(response, []string{"model-a", "model-b"}, false); err == nil {
		t.Fatal("mismatched probability sum must be rejected")
	}
}

func floatPtr(value float64) *float64 { return &value }
