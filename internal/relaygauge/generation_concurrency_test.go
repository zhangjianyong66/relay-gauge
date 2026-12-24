package relaygauge

import (
	"encoding/json"
	"net/http"
	"reflect"
	"sync"
	"testing"
)

func TestGroupGenerationConcurrencyMySQL(t *testing.T) {
	binaries := sharedTestBinaries(t)
	const (
		sharedGroup       = 0
		firstBlockedGroup = 1
		firstQueuedGroup  = firstBlockedGroup + workerCount
		unusedGroup       = firstQueuedGroup + 3
	)
	f := newSharedGenerationFixture(t, unusedGroup+1)
	a, b := f.start(t, binaries[0], "A"), f.start(t, binaries[1], "B")
	benches := []sharedWorkbench{a, b}

	if state := b.state(t); len(state.Runs) != 0 || len(state.Stations) != 1 {
		t.Fatalf("idle B's initial state has %d runs and %d stations", len(state.Runs), len(state.Stations))
	}

	requireCount := func(want int) {
		t.Helper()
		var count int
		if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM runs").Scan(&count); err != nil || count != want {
			t.Fatalf("database has %d runs, want %d: %v", count, want, err)
		}
	}
	requireSharedRun := func(id int64, status string) runView {
		t.Helper()
		first, second := a.waitForRun(t, id, status), b.waitForRun(t, id, status)
		if !reflect.DeepEqual(first, second) {
			t.Fatalf("run %d differs between A and B: %+v, %+v", id, first, second)
		}
		return first
	}
	requireSameID := func(got, want int64) {
		t.Helper()
		if got != want {
			t.Fatalf("duplicate submission got run %d, want %d", got, want)
		}
	}

	type submission struct {
		id  int64
		err error
	}
	const requestsPerBench = 4
	start := make(chan struct{})
	results := make(chan submission, requestsPerBench*len(benches))
	var submitters sync.WaitGroup
	for _, bench := range benches {
		for range requestsPerBench {
			submitters.Go(func() {
				<-start
				data, err := bench.request(t.Context(), http.MethodPost, "/api/runs", f.targets(sharedGroup), http.StatusAccepted)
				if err != nil {
					results <- submission{err: err}
					return
				}
				id, err := acceptedGenerationID(data)
				results <- submission{id: id, err: err}
			})
		}
	}
	close(start)
	submitters.Wait()
	close(results)
	var runID int64
	for result := range results {
		if result.err != nil {
			t.Fatal(result.err)
		}
		if runID == 0 {
			runID = result.id
		}
		requireSameID(result.id, runID)
	}
	requireCount(1)
	first := f.waitForUpstream(t, sharedGroup, "")
	currentOwner := f.ownerOf(t, runID)
	requireSharedRun(runID, "running")
	for _, bench := range benches {
		requireSameID(bench.submit(t, sharedGroup), runID)
	}
	legacyTargets := map[string][]int64{"station_ids": {f.station.ID}}
	legacyResponse := b.call(t, http.MethodPost, "/api/runs", legacyTargets, http.StatusAccepted)
	legacyID, err := acceptedGenerationID(legacyResponse)
	if err != nil {
		t.Fatal(err)
	}
	requireSameID(legacyID, runID)
	requireCount(1)

	first.result <- http.StatusOK
	requireSharedRun(runID, "success")
	for _, bench := range benches {
		bench.requirePreview(t, runID)
	}
	failedID := b.submit(t, sharedGroup)
	if failedID <= runID {
		t.Fatalf("submission after success returned %d, prior run %d", failedID, runID)
	}
	failed := f.waitForUpstream(t, sharedGroup, "B")
	a.waitForRun(t, failedID, "running")
	failed.result <- http.StatusBadGateway
	if run := requireSharedRun(failedID, "error"); run.Error == nil || *run.Error != sharedGenerationError {
		t.Fatalf("run %d has incorrect failure reason: %+v", failedID, run)
	}
	requireFailureNotification(t, f.db, failedID)
	retriedID := a.submit(t, sharedGroup)
	if retriedID <= failedID {
		t.Fatalf("submission after failure returned %d, prior run %d", retriedID, failedID)
	}
	f.waitForUpstream(t, sharedGroup, "A").result <- http.StatusOK
	requireSharedRun(retriedID, "success")
	owners := map[string]string{"A": f.ownerOf(t, retriedID), "B": f.ownerOf(t, failedID)}
	if owners["A"] == owners["B"] || currentOwner != owners[first.source] {
		t.Fatalf("first upstream request came from %s, with owner %q, instance owners: %v", first.source, currentOwner, owners)
	}

	running := make([]sharedGenerationRequest, 0, workerCount)
	for i := range workerCount {
		bench := benches[i%len(benches)]
		group := firstBlockedGroup + i
		id := bench.submit(t, group)
		running = append(running, f.waitForUpstream(t, group, bench.source))
		requireSharedRun(id, "running")
	}
	type queuedRun struct {
		id    int64
		group int
		bench sharedWorkbench
	}
	var queued []queuedRun
	for i := range 3 {
		bench, other := benches[i%len(benches)], benches[(i+1)%len(benches)]
		group := firstQueuedGroup + i
		id := bench.submit(t, group)
		if i > 0 && id <= queued[i-1].id {
			t.Fatalf("accepted queue order is %d before %d", queued[i-1].id, id)
		}
		requireSameID(other.submit(t, group), id)
		queued = append(queued, queuedRun{id: id, group: group, bench: bench})
	}
	for _, entry := range queued {
		requireSharedRun(entry.id, "queued")
	}
	if total, active, peak := f.upstreamCounts(); total != 3+workerCount || active != workerCount || peak != workerCount {
		t.Fatalf("with pending runs, upstream had %d total, %d active, %d peak", total, active, peak)
	}
	data := b.call(t, http.MethodPost, "/api/runs", f.targets(unusedGroup, queued[0].group), http.StatusConflict)
	var conflict struct{ Code, Error string }
	if err := json.Unmarshal(data, &conflict); err != nil || conflict.Code != "group_run_active" || conflict.Error == "" {
		t.Fatalf("expected an atomic multi-target conflict, got %s (%v)", data, err)
	}
	requireCount(3 + len(running) + len(queued))

	for i, entry := range queued {
		running[i].result <- http.StatusOK
		request := f.waitForUpstream(t, entry.group, entry.bench.source)
		requireSharedRun(entry.id, "running")
		for _, waiting := range queued[i+1:] {
			requireSharedRun(waiting.id, "queued")
		}
		running[i] = request
	}
	for _, request := range running {
		request.result <- http.StatusOK
	}
	for _, entry := range queued {
		requireSharedRun(entry.id, "success")
	}
	if total, active, peak := f.upstreamCounts(); total != 3+workerCount+len(queued) || active != 0 || peak != workerCount {
		t.Fatalf("upstream finished with %d total, %d active, %d peak", total, active, peak)
	}
	requireCount(3 + len(running) + len(queued))
}
