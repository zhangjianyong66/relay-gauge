package fingerprint_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"relaygauge/internal/dubiaspackage"
	"relaygauge/internal/fingerprint"
	"relaygauge/internal/fingerprinttest"
)

func faultClient(t *testing.T, mode string) (fingerprint.Client, fingerprint.Input) {
	t.Helper()
	t.Setenv("SYNTHETIC_PARENT_ONLY", "fixture-env")
	dir := t.TempDir()
	models := make([]map[string]string, 89)
	for index := range models {
		models[index] = map[string]string{"id": fmt.Sprintf("model-%02d", index)}
	}
	bank, err := json.Marshal(map[string]any{"models": models})
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		dubiaspackage.BankName:      bank,
		dubiaspackage.DetectorName:  []byte("synthetic"),
		dubiaspackage.QuestionsName: []byte("[]"),
		dubiaspackage.ManifestName:  []byte(`{"calibration":"uncalibrated ranking explicitly approved"}`),
		dubiaspackage.LicenseName:   []byte("synthetic"),
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o444); err != nil {
			t.Fatal(err)
		}
	}
	digest, err := dubiaspackage.PackageDigest(dir)
	if err != nil {
		t.Fatal(err)
	}
	client := fingerprint.Client{Executable: filepath.Join(t.TempDir(), mode), PackageDir: dir, PackageDigest: digest}
	if err := os.WriteFile(client.Executable, []byte(fingerprinttest.ScorerScript), 0o700); err != nil {
		t.Fatal(err)
	}
	input := fingerprint.Input{ProtocolVersion: 1, PackageID: digest, Outputs: []fingerprint.Output{
		{Text: "fixture-answer", ExpectedCount: 296},
		{Text: "2", ExpectedCount: 311},
		{Text: "3", ExpectedCount: 327},
	}}
	return client, input
}

func checkReaped(t *testing.T, client fingerprint.Client) {
	t.Helper()
	data, err := os.ReadFile(client.Executable + ".pid")
	pid, parseErr := strconv.Atoi(string(data))
	if err != nil || parseErr != nil || pid <= 1 || syscall.Kill(pid, 0) != syscall.ESRCH {
		t.Fatal("scorer did not confirm startup or was not reaped before Score returned")
	}
}

func checkFault(t *testing.T, client fingerprint.Client, input fingerprint.Input, response fingerprint.Response, err error) {
	t.Helper()
	checkReaped(t, client)
	if err == nil || !reflect.DeepEqual(response, fingerprint.Response{}) || strings.Contains(err.Error(), "fixture-") {
		t.Fatal("expected a sanitized error and no response")
	}
	healthy := filepath.Join(filepath.Dir(client.Executable), "healthy")
	if err := os.Rename(client.Executable, healthy); err != nil {
		t.Fatal(err)
	}
	client.Executable = healthy
	next, err := client.Score(t.Context(), input)
	checkReaped(t, client)
	if err != nil || next.Status != "scored" || len(next.Candidates) != 89 || next.Probability != nil {
		t.Fatal("next score with exactly 256 KiB stdout did not recover")
	}
}

func TestClientVerifyReapsChild(t *testing.T) {
	for _, mode := range []string{"hang", "broken", "healthy"} {
		t.Run(mode, func(t *testing.T) {
			client, _ := faultClient(t, mode)
			client.Timeout = time.Second
			started := time.Now()
			err := client.Verify(t.Context())
			checkReaped(t, client)
			if time.Since(started) > 3*time.Second || (err == nil) != (mode == "healthy") {
				t.Fatal("self-test did not enforce timeout and digest")
			}
		})
	}
}

func TestClientScoreReapsFaults(t *testing.T) {
	for _, mode := range []string{"crash", "nonzero", "broken", "wrong-package", "missing", "duplicate", "memory"} {
		t.Run(mode, func(t *testing.T) {
			client, input := faultClient(t, mode)
			response, err := client.Score(t.Context(), input)
			if mode == "memory" {
				data, readErr := os.ReadFile(client.Executable + ".peak")
				peak, parseErr := strconv.Atoi(string(data))
				if readErr != nil || parseErr != nil || peak <= 0 {
					t.Fatal("no evidence of allocation refusal under child-only memory limit")
				}
				t.Logf("child RLIMIT_AS=64 MiB, held=16 MiB, refused=80 MiB, peak RSS=%d KiB", peak)
			}
			checkFault(t, client, input, response, err)
		})
	}
}

func TestClientScoreReapsHungScorer(t *testing.T) {
	for _, mode := range []string{"default", "deadline", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			client, input := faultClient(t, "hang")
			budget := 5 * time.Second
			if mode == "deadline" {
				budget = time.Second
			}
			ctx, cancel := context.WithTimeout(t.Context(), budget+3*time.Second)
			defer cancel()
			if mode == "deadline" {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, budget)
				defer stop()
			}
			start := time.Now()
			var response fingerprint.Response
			var err error
			done := make(chan struct{})
			go func() {
				defer close(done)
				response, err = client.Score(ctx, input)
			}()
			if mode == "cancel" {
				for {
					if data, _ := os.ReadFile(client.Executable + ".pid"); len(data) != 0 {
						break
					}
					select {
					case <-done:
						t.Fatal("scorer exited before cancellation")
					case <-time.After(5 * time.Millisecond):
					}
				}
				start = time.Now()
				cancel()
				budget = 0
			}
			<-done
			elapsed := time.Since(start)
			if elapsed < budget-100*time.Millisecond || elapsed > budget+2*time.Second {
				t.Errorf("unexpected scoring duration: %v", elapsed)
			}
			checkFault(t, client, input, response, err)
		})
	}
}

func TestClientScoreRejectsOversizedSerializedInputBeforeExec(t *testing.T) {
	client, input := faultClient(t, "healthy")
	for index := range input.Outputs {
		input.Outputs[index].Text = strings.Repeat("\x01", 128<<10)
	}
	response, err := client.Score(t.Context(), input)
	if _, statErr := os.Stat(client.Executable + ".pid"); !os.IsNotExist(statErr) || err == nil || !reflect.DeepEqual(response, fingerprint.Response{}) {
		t.Fatal("serialized input exceeding 1 MiB must be rejected before spawning the scorer")
	}
}

func TestClientScoreRejectsEchoedAnswer(t *testing.T) {
	client, input := faultClient(t, "echo")
	response, err := client.Score(t.Context(), input)
	checkFault(t, client, input, response, err)
}

func TestClientScoreStopsOnOutputOverflow(t *testing.T) {
	client, input := faultClient(t, "overflow")
	start := time.Now()
	response, err := client.Score(t.Context(), input)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("output overflow waited for scoring timeout: %v", elapsed)
	}
	checkFault(t, client, input, response, err)
}
