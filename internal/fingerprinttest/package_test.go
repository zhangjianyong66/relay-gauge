package fingerprinttest_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"relaygauge/internal/dubiaspackage"
	"relaygauge/internal/fingerprint"
	"relaygauge/internal/fingerprinttest"
)

func TestPackageRejectsCalibrationMismatch(t *testing.T) {
	for _, scenario := range []string{"unapproved", "missing", "broken-binding", "broken-marked-unavailable", "calibrated-marked-unavailable"} {
		t.Run(scenario, func(t *testing.T) {
			dir, _ := fingerprinttest.NewPackage(t, scenario != "unapproved" && scenario != "missing")
			read := func(name string) []byte {
				data, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil {
					t.Fatal(err)
				}
				return data
			}
			write := func(name string, data []byte) {
				path := filepath.Join(dir, name)
				if os.Chmod(path, 0600) != nil || os.WriteFile(path, data, 0600) != nil || os.Chmod(path, 0400) != nil {
					t.Fatal("cannot prepare read-only negative fixture")
				}
			}
			var manifest map[string]any
			if err := json.Unmarshal(read(dubiaspackage.ManifestName), &manifest); err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(scenario, "broken-") {
				detector := read(dubiaspackage.DetectorName)
				detector = bytes.Replace(detector, []byte(`"reference_sha256":"`+dubiaspackage.SourceReferenceSHA256), []byte(`"reference_sha256":"`+strings.Repeat("0", 64)), 1)
				write(dubiaspackage.DetectorName, detector)
				manifest["detector_sha256"] = fmt.Sprintf("%x", sha256.Sum256(detector))
			}
			switch scenario {
			case "unapproved":
				delete(manifest, "calibration")
			case "missing":
				manifest["calibration"] = "embedded in pinned detector; SDK self-test required"
			case "broken-marked-unavailable", "calibrated-marked-unavailable":
				manifest["calibration"] = "uncalibrated ranking explicitly approved"
			}
			data, err := json.Marshal(manifest)
			if err != nil {
				t.Fatal(err)
			}
			write(dubiaspackage.ManifestName, data)
			digest, err := dubiaspackage.PackageDigest(dir)
			if err != nil || dubiaspackage.Verify(dir, digest, false) != nil {
				t.Fatal("negative fixture must pass structural and integrity checks")
			}
			if dubiaspackage.Verify(dir, digest, true) == nil {
				t.Fatal("accepted inconsistent calibration")
			}
		})
	}
}

func TestCalibratedPackageScoresAllCandidates(t *testing.T) {
	checkPackageScore(t, true, "reference_calibrated")
}

func TestApprovedUncalibratedPackageScoresWithoutProbabilities(t *testing.T) {
	checkPackageScore(t, false, "unavailable")
}

func checkPackageScore(t *testing.T, calibrated bool, status string) {
	t.Helper()
	dir, digest := fingerprinttest.NewPackage(t, calibrated)
	if err := dubiaspackage.Verify(dir, digest, true); err != nil {
		t.Fatal(err)
	}
	input := fingerprint.Input{ProtocolVersion: fingerprint.ProtocolVersion, PackageID: digest}
	random := rand.New(rand.NewPCG(265, 256))
	for _, count := range []int{296, 311, 327} {
		var answer strings.Builder
		for index := range count {
			fmt.Fprintf(&answer, "%d ", random.IntN(160)+1+195*(index%2))
		}
		input.Outputs = append(input.Outputs, fingerprint.Output{Text: answer.String(), ExpectedCount: count})
	}
	result, err := fingerprint.Score(t.Context(), input, fingerprint.Config{PackageDir: dir, PackageDigest: digest})
	if err != nil || len(result.Candidates) != 89 || (result.Probability != nil) != calibrated || result.ProbabilityStatus != status {
		t.Fatalf("score: %v, candidates=%d, calibration=%s", err, len(result.Candidates), result.ProbabilityStatus)
	}
	for _, candidate := range result.Candidates {
		if (candidate.Probability != nil) != calibrated {
			t.Fatal("candidate probability does not match approved mode")
		}
	}
}
