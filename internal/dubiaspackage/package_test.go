package dubiaspackage

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestCompactBankKeepsOnlyRuntimeCandidateFields(t *testing.T) {
	input := []byte(`{"built_at":"2026-12-22T07:32:45.044Z","schema":"robust-number-fingerprint-bank","calibration":{"tau":1.2},"models":[{"id":"model-a","display_name":"Model A","family":"family-a","family_name":"Family A","response_count":36,"frequency_references":[1,2],"sources":{"direct":36}}]}`)
	compact, err := compactBank(input)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(compact, &decoded); err != nil {
		t.Fatal(err)
	}
	if got := decoded["built_at"]; got != "2026-12-22T07:32:45.044Z" {
		t.Fatalf("built_at = %v", got)
	}
	models, ok := decoded["models"].([]any)
	if !ok || len(models) != 1 {
		t.Fatalf("models = %#v", decoded["models"])
	}
	model := models[0].(map[string]any)
	want := map[string]any{
		"id": "model-a", "display_name": "Model A", "family": "family-a",
		"family_name": "Family A", "response_count": float64(36),
	}
	if !reflect.DeepEqual(model, want) {
		t.Fatalf("model fields = %#v, want %#v", model, want)
	}
}

func TestCompactBankPreservesCandidateOrder(t *testing.T) {
	input := []byte(`{"built_at":"time","models":[{"id":"second","display_name":"Second","family":"f","family_name":"F","response_count":36},{"id":"first","display_name":"First","family":"f","family_name":"F","response_count":36}]}`)
	compact, err := compactBank(input)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Models []candidate `json:"models"`
	}
	if err := json.Unmarshal(compact, &decoded); err != nil {
		t.Fatal(err)
	}
	if got := []string{decoded.Models[0].ID, decoded.Models[1].ID}; !reflect.DeepEqual(got, []string{"second", "first"}) {
		t.Fatalf("candidate order = %v", got)
	}
}

func TestVerifyRejectsChangedPackageAgainstIndependentDigest(t *testing.T) {
	dir := t.TempDir()
	models := make([]candidate, ExpectedCandidates)
	provenance := make([]candidateProvenance, ExpectedCandidates)
	for index := range models {
		models[index] = candidate{ID: fmt.Sprintf("model-%02d", index), DisplayName: "Model", Family: "Family", FamilyName: "Family", ResponseCount: 36}
		provenance[index] = candidateProvenance{ID: models[index].ID, ResponseCount: models[index].ResponseCount, Sources: []sourceRecord{{Channel: "synthetic"}}}
	}
	bank, err := json.Marshal(struct {
		BuiltAt string      `json:"built_at"`
		Models  []candidate `json:"models"`
	}{BuiltAt: "time", Models: models})
	if err != nil {
		t.Fatal(err)
	}
	detector := []byte("detector")
	questions := []byte(`[{"expected_count":296,"prompt":"one"},{"expected_count":311,"prompt":"two"},{"expected_count":327,"prompt":"three"}]`)
	metadata := manifest{
		Schema: "relaygauge-dubias-package-v1", SourceRepository: "Ikaleio/dubias", SourceCommit: SourceCommit,
		SDKModule: "github.com/Ikaleio/dubias/sdk/go", SDKVersion: SDKVersion, DetectorSchema: "shared-detector-v2",
		SourceBankSHA256: SourceBankSHA256, SourceDetectorSHA256: SourceDetectorSHA256, SourceReferenceSHA256: SourceReferenceSHA256,
		CandidateCount: ExpectedCandidates, CandidateOrderSHA256: candidateOrderDigest(models), QuestionCount: 3,
		CandidateProvenance: provenance,
		Sampling:            samplingConfig{QuestionCount: 3, ResponseFormat: "responses", ReasoningEffort: "low", ServiceTier: "default", MaxOutputTokens: 4096, Stream: true},
		IndexSHA256:         digest(bank), DetectorSHA256: digest(detector), QuestionsSHA256: digest(questions),
		BuilderSHA256: builderDigest(),
	}
	manifestBytes, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	originalFiles := map[string][]byte{
		BankName: bank, DetectorName: detector, QuestionsName: questions, ManifestName: manifestBytes, LicenseName: mustReadUpstreamLicense(),
	}
	for name, data := range originalFiles {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o444); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o755)
	trusted, err := PackageDigest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(dir, trusted, false); err != nil {
		t.Fatalf("verify intact synthetic package: %v", err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dir, BankName), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "unified_bank.json"), []byte(`{"built_at":"changed","models":[]}`), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := Verify(dir, trusted, false); err == nil {
		t.Fatal("expected independently trusted digest to reject modified package")
	}
	mutations := map[string]struct {
		file string
		edit func([]byte) []byte
	}{
		"candidate-order": {BankName, func(data []byte) []byte {
			var bank struct {
				BuiltAt string      `json:"built_at"`
				Models  []candidate `json:"models"`
			}
			if err := json.Unmarshal(data, &bank); err != nil {
				return append(data, ' ')
			}
			bank.Models[0], bank.Models[1] = bank.Models[1], bank.Models[0]
			changed, _ := json.Marshal(bank)
			return changed
		}},
		"response-count": {BankName, func(data []byte) []byte {
			var bank struct {
				BuiltAt string      `json:"built_at"`
				Models  []candidate `json:"models"`
			}
			if err := json.Unmarshal(data, &bank); err != nil {
				return append(data, ' ')
			}
			bank.Models[0].ResponseCount++
			changed, _ := json.Marshal(bank)
			return changed
		}},
		"question-set": {QuestionsName, func(data []byte) []byte { return append(data, ' ') }},
		"detector":     {DetectorName, func(data []byte) []byte { return append(data, ' ') }},
		"manifest":     {ManifestName, func(data []byte) []byte { return append(data, ' ') }},
		"license":      {LicenseName, func(data []byte) []byte { return append(data, ' ') }},
	}
	for name, mutation := range mutations {
		copyDir := filepath.Join(t.TempDir(), "package")
		if err := os.Mkdir(copyDir, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(copyDir, 0o755) })
		for _, fileName := range packageFiles {
			data := append([]byte(nil), originalFiles[fileName]...)
			if fileName == mutation.file {
				data = mutation.edit(data)
			}
			if err := os.WriteFile(filepath.Join(copyDir, fileName), data, 0o444); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chmod(copyDir, 0o555); err != nil {
			t.Fatal(err)
		}
		if err := Verify(copyDir, trusted, false); err == nil {
			t.Fatalf("expected %s tampering to be rejected", name)
		}
	}
}

func TestFixedQuestionsAreBoundedAndOrdered(t *testing.T) {
	var questions []question
	if err := json.Unmarshal(questionsJSON, &questions); err != nil {
		t.Fatal(err)
	}
	want := []int{296, 311, 327}
	if len(questions) != len(want) {
		t.Fatalf("question count = %d, want %d", len(questions), len(want))
	}
	for index, expected := range want {
		if questions[index].ExpectedCount != expected || strings.TrimSpace(questions[index].Prompt) == "" {
			t.Fatalf("question %d = %#v", index, questions[index])
		}
	}
}
