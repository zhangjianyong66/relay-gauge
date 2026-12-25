package fingerprinttest

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"

	"relaygauge/internal/dubiaspackage"
)

type candidate struct {
	ID            string `json:"id"`
	DisplayName   string `json:"display_name"`
	Family        string `json:"family"`
	FamilyName    string `json:"family_name"`
	ResponseCount int    `json:"response_count"`
}

type object = map[string]any

func encode(t testing.TB, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func checksum(data []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func NewPackage(t testing.TB, calibrated bool) (dir, digest string) {
	t.Helper()
	dir = t.TempDir()
	builder := sha256.New()
	var license []byte
	for _, name := range []string{"package.go", "questions.go", "upstream-LICENSE"} {
		data, err := os.ReadFile(filepath.Join("..", "dubiaspackage", name))
		if err != nil {
			t.Fatal(err)
		}
		builder.Write([]byte(name + "\x00"))
		builder.Write(data)
		if name == "upstream-LICENSE" {
			license = data
		}
	}
	models := make([]candidate, dubiaspackage.ExpectedCandidates)
	ids := make([]string, len(models))
	provenance := make([]object, len(models))
	for index := range models {
		ids[index] = fmt.Sprintf("synthetic-%02d", index)
		models[index] = candidate{ids[index], fmt.Sprintf("Synthetic %02d", index), "synthetic", "Synthetic", 1}
		provenance[index] = object{"id": ids[index], "response_count": 1, "sources": []object{{"channel": "synthetic", "sample_count": 1, "successful": 1}}}
	}
	bank := encode(t, object{"built_at": builtAt, "models": models})
	detector := detectorBytes(t, ids, calibrated)
	questions := encode(t, []object{{"expected_count": 296, "prompt": "synthetic one"}, {"expected_count": 311, "prompt": "synthetic two"}, {"expected_count": 327, "prompt": "synthetic three"}})
	calibration := "embedded in pinned detector; SDK self-test required"
	if !calibrated {
		calibration = "uncalibrated ranking explicitly approved"
	}
	manifest := encode(t, object{
		"schema": "relaygauge-dubias-package-v1", "source_repository": "Ikaleio/dubias", "source_commit": dubiaspackage.SourceCommit,
		"source_bank_sha256": dubiaspackage.SourceBankSHA256, "source_detector_sha256": dubiaspackage.SourceDetectorSHA256, "source_reference_sha256": dubiaspackage.SourceReferenceSHA256,
		"sdk_module": "github.com/Ikaleio/dubias/sdk/go", "sdk_version": dubiaspackage.SDKVersion, "detector_schema": "shared-detector-v2",
		"candidate_count": len(models), "candidate_order_sha256": checksum(encode(t, models)), "candidate_provenance": provenance,
		"question_count": 3, "sampling_config": object{"question_count": 3, "response_format": "responses", "reasoning_effort": "low", "service_tier": "default", "max_output_tokens": 4096, "stream": true, "store": false},
		"index_sha256": checksum(bank), "detector_sha256": checksum(detector), "questions_sha256": checksum(questions),
		"builder_sha256": hex.EncodeToString(builder.Sum(nil)), "calibration": calibration, "built_at": builtAt, "review_conclusion": "synthetic test fixture only",
	})
	for name, data := range map[string][]byte{dubiaspackage.BankName: bank, dubiaspackage.DetectorName: detector, dubiaspackage.ManifestName: manifest, dubiaspackage.LicenseName: license, dubiaspackage.QuestionsName: questions} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0400); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(dir, 0700); err != nil && !os.IsNotExist(err) {
			t.Error(err)
		}
	})
	digest, err := dubiaspackage.PackageDigest(dir)
	if err != nil {
		t.Fatal(err)
	}
	return dir, digest
}

const builtAt = "2026-01-01T00:00:00Z"

func detectorBytes(t testing.TB, ids []string, calibrated bool) []byte {
	const marginal, ordered, position, sequence = 355, 74, 102, 220
	const width = marginal + ordered + position + sequence
	values := make([]float32, 2*width+len(ids))
	for index := range width {
		values[width+index] = 1
	}
	for index := range ids {
		values[2*width+index] = -float32(index)
	}
	values[2*width] = 1000
	ref := func(offset, size int) object { return object{"$f32": offset, "n": size} }
	params := make([]object, 0, 4)
	for _, size := range []int{marginal, ordered, position, sequence} {
		params = append(params, object{"mean": ref(0, size), "scale": ref(width, size)})
	}
	rows := func(size int) []object {
		result := make([]object, len(ids))
		for index := range result {
			result[index] = ref(0, size)
		}
		return result
	}
	bank := func(size int) object {
		return object{"feature_mean": ref(0, size), "feature_scale": ref(width, size), "centroids": rows(size), "environment_centroids": [][]object{rows(size)}}
	}
	references := make([][]object, len(ids))
	for index := range references {
		references[index] = []object{ref(0, marginal+ordered)}
	}
	bias := ref(2*width, len(ids))
	ranker := object{
		"head_params": params[:2], "full_params": params[:2], "lda_weights": rows(marginal + ordered), "lda_bias": bias, "references": references,
		"bank": object{"hellinger": bank(marginal), "ordered_blocks": bank(ordered)}, "blend": object{"frequency": 0.5, "positional": 0.5},
		"positional": object{"params": params, "weights": rows(width), "bias": bias},
	}
	base := checksum(encode(t, ranker))
	header := object{"schema": "shared-detector-v2", "bank_built_at": builtAt, "model_ids": ids, "response_counts": ref(width, len(ids)), "ranker": ranker, "base_sha256": base, "source_reference_sha256": dubiaspackage.SourceReferenceSHA256}
	if calibrated {
		calibration := object{"schema": "shared-confidence-v2", "method": "ranking-temperature", "tau": 1, "calibration_run": "synthetic", "binding": object{"model_ids": ids, "base_sha256": base, "reference_sha256": dubiaspackage.SourceReferenceSHA256}}
		header["calibration"] = calibration
		header["calibration_sha256"] = checksum(encode(t, calibration))
	}
	data := encode(t, header)
	start := (len(data) + 7) &^ 3
	output := make([]byte, start+4*len(values))
	binary.LittleEndian.PutUint32(output, uint32(len(data)))
	copy(output[4:], data)
	for index, value := range values {
		for plane := range 4 {
			output[start+plane*len(values)+index] = byte(math.Float32bits(value) >> (8 * plane))
		}
	}
	return output
}
