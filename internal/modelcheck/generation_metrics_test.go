package modelcheck

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"modelcheck/internal/openai"
)

func TestStreamingDetectionMetricsMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := bytes.Repeat([]byte{65}, 32)
	target := enrollTestDatabase(t, db, key)
	open := func() *store {
		t.Helper()
		s, err := startTestStore(t, db, target, key)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.close)
		return s
	}
	owner, peer := open(), open()
	const doc = "<html><svg><title>鹈鹕</title></svg></html>"
	var calls atomic.Int32
	finish := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		n := calls.Add(1)
		if n == 1 {
			w.Header().Set("X-Request-Id", "upstream-test-1")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":%q}\n\n", doc)
		w.(http.Flusher).Flush()
		if n == 1 {
			select {
			case <-finish:
				fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"output_tokens\":19}}}\n\n")
			case <-r.Context().Done():
			}
		}
		// The second request ends with a valid HTML document but no success event.
	}))
	t.Cleanup(upstream.Close)
	t.Cleanup(owner.close)
	saved, err := owner.saveStation(StationInput{Name: "流式检测", BaseURL: upstream.URL, Model: "gpt-5", APIKey: "fixture-key"})
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	start := func() int64 {
		t.Helper()
		ids, err := owner.startDetectionRun(detectionTarget{station.ID, station.Groups[0].ID, station.Model})
		if err != nil || len(ids) != 1 {
			t.Fatalf("start: %v %v", ids, err)
		}
		return ids[0]
	}
	wait := func(id int64, status string) runView {
		t.Helper()
		for deadline := time.Now().Add(6 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			state, err := peer.state()
			if err != nil {
				t.Fatal(err)
			}
			run := state.(benchmarkState).Runs[0]
			if run.ID == id && run.Status == status && run.Metrics != nil && run.Metrics.Characters == int64(utf8.RuneCountInString(doc)) {
				return run
			}
			if time.Now().After(deadline) {
				t.Fatalf("waiting for %d %s, got %+v with %+v", id, status, run, run.Metrics)
			}
		}
	}
	id := start()
	progress := wait(id, "running").Metrics
	if progress.StartedAtMS == 0 || progress.FirstTextMS == nil || progress.LastOutputAtMS == nil || progress.DurationMS != nil || progress.OutputTokens != nil {
		t.Fatalf("progress = %+v", progress)
	}
	if _, err := peer.preview(id); err == nil {
		t.Fatal("live stream became previewable before completion")
	}
	if err := peer.writeProgress(id, openai.Metrics{StartedAtMS: 1, Characters: 1}); err != nil {
		t.Fatal(err)
	}
	wait(id, "running")
	close(finish)
	final := wait(id, "success").Metrics
	if final.DurationMS == nil || *final.DurationMS < *progress.FirstTextMS || final.OutputTokens == nil || *final.OutputTokens != 19 || final.FailureKind != "" {
		t.Fatalf("final = %+v", final)
	}
	if err := owner.writeProgress(id, *progress); err != nil {
		t.Fatal(err)
	}
	if err := peer.saveDetectionJudgment(id, "pass"); err != nil {
		t.Fatal(err)
	}
	failedID := start()
	failed := wait(failedID, "error").Metrics
	if failed.DurationMS == nil || failed.FirstTextMS == nil || failed.OutputTokens != nil || failed.FailureKind != "interrupted" {
		t.Fatalf("interrupted = %+v", failed)
	}
	if _, err := peer.preview(failedID); err == nil || peer.saveDetectionJudgment(failedID, "pass") == nil {
		t.Fatal("interrupted response was reviewable")
	}
	handler := newTestHandler(t, peer, "details-test", false)
	cookie := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	for runID, want := range map[int64]string{id: "upstream-test-1", failedID: ""} {
		path := fmt.Sprintf("/api/runs/%d/details", runID)
		response := callWeb(handler, httptest.NewRequest(http.MethodGet, path, nil), cookie)
		var detail struct {
			ID        int64  `json:"id"`
			RequestID string `json:"upstream_request_id"`
		}
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &detail) != nil || detail.ID != runID || detail.RequestID != want {
			t.Errorf("%s: status %d, detail %+v", path, response.Code, detail)
		}
	}
	state, err := peer.state()
	if err != nil {
		t.Fatal(err)
	}
	result := state.(benchmarkState)
	if len(result.Runs) != 2 || calls.Load() != 2 || result.Runs[1].Metrics.DurationMS == nil ||
		len(result.DetectionConclusions) != 1 || result.DetectionConclusions[0].JudgedRunID == nil || *result.DetectionConclusions[0].JudgedRunID != id || result.DetectionConclusions[0].Pending {
		t.Fatalf("unexpected retry, late progress or changed judgment: %+v", result)
	}
}

// The normal shared-workbench suite can also run with two identical builds.
func TestStreamingUpgradeAndRollbackMySQL(t *testing.T) {
	previous := os.Getenv("PELICAN_TEST_WORKBENCH_PRE_STREAMING")
	if previous == "" {
		t.Skip("set PELICAN_TEST_WORKBENCH_PRE_STREAMING to a pre-streaming build")
	}
	binaries := sharedTestBinaries(t)
	f := newSharedGenerationUpstream(t, newTestDatabase(t), 1)
	enrollTestDatabase(t, f.db, f.key)
	before := f.start(t, previous, "A")
	seed, err := connectStore(t.Context(), f.db, f.key)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := seed.saveStation(sharedStationInput(1))
	seed.conn.Close()
	if err != nil {
		t.Fatal(err)
	}
	f.station = saved.(stationView)
	run := func(b sharedWorkbench) int64 {
		t.Helper()
		id := b.submit(t, 0)
		f.waitForUpstream(t, 0, b.source).result <- http.StatusOK
		b.waitForRun(t, id, "success")
		return id
	}
	oldID := run(before)
	current := f.start(t, binaries[1], "B")
	if current.waitForRun(t, oldID, "success").Metrics != nil {
		t.Fatal("fabricated metrics on a pre-upgrade run")
	}
	newID := run(current)
	if current.waitForRun(t, newID, "success").Metrics == nil {
		t.Fatal("missing metrics after upgrade")
	}
	before.requirePreview(t, newID)
	current.stop()
	current.waitForExit(t)
	before.stop()
	before.waitForExit(t)
	rollback := f.start(t, previous, "A")
	rollback.requirePreview(t, oldID)
	rollback.requirePreview(t, newID)
	rollback.requirePreview(t, run(rollback))
}
