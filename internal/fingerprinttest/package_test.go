package fingerprinttest_test

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"relaygauge/internal/dubiaspackage"
	"relaygauge/internal/fingerprint"
	"relaygauge/internal/fingerprinttest"
)

func TestCalibratedPackageScoresAllCandidates(t *testing.T) {
	dir, digest := fingerprinttest.NewPackage(t, true)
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
	if err != nil || len(result.Candidates) != 89 || result.Probability == nil || result.ProbabilityStatus != "reference_calibrated" {
		t.Fatalf("score: %v, candidates=%d, calibration=%s", err, len(result.Candidates), result.ProbabilityStatus)
	}
}
