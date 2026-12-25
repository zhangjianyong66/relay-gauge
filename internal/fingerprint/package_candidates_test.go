package fingerprint_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"relaygauge/internal/dubiaspackage"
	"relaygauge/internal/fingerprint"
)

func TestPackageCandidatesReportsCalibration(t *testing.T) {
	dir := t.TempDir()
	models := make([]string, dubiaspackage.ExpectedCandidates)
	for index := range models {
		models[index] = fmt.Sprintf(`{"id":"fixture-%d"}`, index)
	}
	if err := os.WriteFile(filepath.Join(dir, dubiaspackage.BankName), []byte(`{"models":[`+strings.Join(models, ",")+`]}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []struct {
		mode       string
		calibrated bool
		invalid    bool
	}{
		{"embedded in pinned detector; SDK self-test required", true, false},
		{"uncalibrated ranking explicitly approved", false, false},
		{"", false, true},
	} {
		if err := os.WriteFile(filepath.Join(dir, dubiaspackage.ManifestName), []byte(`{"calibration":"`+fixture.mode+`"}`), 0600); err != nil {
			t.Fatal(err)
		}
		_, calibrated, err := fingerprint.PackageCandidates(dir)
		if (err != nil) != fixture.invalid || calibrated != fixture.calibrated {
			t.Errorf("mode %q: calibrated=%t, err=%v", fixture.mode, calibrated, err)
		}
	}
}
