package relaygauge

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"relaygauge/internal/relayprotocol"
)

func secondRelayTestStore(t *testing.T, db *sql.DB) *store {
	t.Helper()
	s, err := startTestStore(t, db, readTestTarget(t, db), bytes.Repeat([]byte{73}, 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	return s
}

func saveRelaySyncTestStation(t *testing.T, db *store, connection relayConnection, remoteID string) relayConnection {
	t.Helper()
	connection, err := db.saveRelayConnection(connection)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.saveRelayGroup(t.Context(), relayGroupInput{
		ConnectionID: connection.ID, Revision: connection.Revision, RemoteID: remoteID, RemoteKeyID: "original",
		Name: "已导入组", Model: "gpt-5", APIKey: "fixture-original", Multiplier: 1, StableID: true,
	}); err != nil {
		t.Fatal(err)
	}
	connection, err = db.loadRelayConnection(connection.ID)
	if err != nil {
		t.Fatal(err)
	}
	return connection
}

type blockingRelayGroups struct {
	*relayScenario
	once    sync.Once
	started chan struct{}
	resume  chan struct{}
}

func (protocol *blockingRelayGroups) Groups(ctx context.Context, session *relayprotocol.Session) ([]relayprotocol.Group, error) {
	protocol.once.Do(func() {
		close(protocol.started)
		select {
		case <-protocol.resume:
		case <-ctx.Done():
		}
	})
	return protocol.relayScenario.Groups(ctx, session)
}

func TestSharedRelayManagementStationWaitsAndReusesKeyMySQL(t *testing.T) {
	for _, batchFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("batch-first-%t", batchFirst), func(t *testing.T) {
			db, sqlDB := openRelayTestStore(t)
			batch, manual := newRelayService(db), newRelayService(secondRelayTestStore(t, sqlDB))
			initial := saveRelaySyncTestStation(t, db, relayConnection{
				Name: "管理站点", Provider: "sub2api", AccountID: "42",
				PanelURL: "https://sync-panel.example.com", BaseURL: "https://sync-panel.example.com/v1",
				Session: []byte(`{"AccessToken":"fixture-panel-session"}`),
			}, "11")
			scenario := &relayScenario{
				t: t, groups: []relayprotocol.Group{{ID: "11", Name: "已导入组", Multiplier: 2}},
				keys: make(map[string][]relayprotocol.Key), models: map[string][]string{"fixture-secret-new-key": {"gpt-5"}},
			}
			protocol := &blockingRelayGroups{relayScenario: scenario, started: make(chan struct{}), resume: make(chan struct{})}
			batch.factory = func(string, string) (relayprotocol.Protocol, error) { return protocol, nil }
			manual.factory = func(string, string) (relayprotocol.Protocol, error) { return scenario, nil }
			if !batchFirst {
				manual.factory, batch.factory = batch.factory, manual.factory
			}
			var release sync.Once
			resume := func() { release.Do(func() { close(protocol.resume) }) }
			defer resume()
			waitStarted := func() {
				t.Helper()
				select {
				case <-protocol.started:
				case <-time.After(5 * time.Second):
					t.Fatal("first operation did not reach the upstream catalog")
				}
			}
			manualResult := make(chan error, 1)
			startManual := func() {
				go func() {
					response, err := manual.action(t.Context(), "session", "import", relayRequest{
						ConnectionID: initial.ID, Groups: []relaySelection{{GroupID: "11", Model: "gpt-5"}},
					})
					if err == nil {
						results := response.(map[string]any)["results"].([]relayGroupResult)
						if len(results) != 1 || !results[0].OK {
							err = fmt.Errorf("manual import failed: %+v", results)
						}
					}
					manualResult <- err
				}()
			}
			var jobID string
			startBatch := func() {
				job, err := batch.startRelaySync(relaySyncStart{Owner: "batch-page"})
				if err != nil {
					t.Fatal(err)
				}
				jobID = job["job_id"].(string)
			}
			if batchFirst {
				startBatch()
				waitStarted()
				startManual()
			} else {
				startManual()
				waitStarted()
				startBatch()
			}
			if lock, err := manual.lockRelayStation(t.Context(), initial.ID, false); err != nil || lock != nil {
				t.Fatalf("station is not held by the first operation: %v", err)
			}
			select {
			case err := <-manualResult:
				t.Fatalf("manual operation returned while the station was blocked: %v", err)
			case <-time.After(100 * time.Millisecond):
			}
			assertBatchRunning, err := manual.relaySyncStatus(jobID)
			if err != nil || assertBatchRunning["status"] != "running" || assertBatchRunning["processed"] != 0 {
				t.Fatalf("batch completed before the first operation was released: %v, %v", assertBatchRunning, err)
			}
			resume()
			select {
			case err := <-manualResult:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("manual operation did not finish")
			}
			state := waitRelaySyncStatus(t, manual, jobID, "completed")
			if len(state["results"].([]relaySyncResult)) != 1 || len(scenario.createIDs) != 1 {
				t.Fatalf("shared batch results = %v, upstream create count = %d", state, len(scenario.createIDs))
			}
		})
	}
}

func waitRelaySyncStatus(t *testing.T, service *relayService, jobID, status string) map[string]any {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		state, err := service.relaySyncStatus(jobID)
		if err != nil {
			t.Fatal(err)
		}
		if state["status"] == status {
			return state
		}
		if time.Now().After(deadline) {
			t.Fatalf("batch state = %v, want %s", state, status)
		}
	}
}

func killRelayStationSessionAndWaitForRelease(t *testing.T, db *sql.DB, lock *storeNamedLock) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), storeTimeout)
	defer cancel()
	barrier, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer discardConnection(barrier)
	if _, err := barrier.ExecContext(ctx, fmt.Sprintf("KILL CONNECTION %d", lock.connectionID)); err != nil {
		t.Fatal(err)
	}
	var acquired sql.NullInt64
	err = barrier.QueryRowContext(ctx, "SELECT GET_LOCK(?, ?)", lock.name, int(storeTimeout/time.Second)).Scan(&acquired)
	if err != nil || !acquired.Valid || acquired.Int64 != 1 {
		t.Fatalf("station release barrier: %v, %v", acquired, err)
	}
	if err := releaseLock(ctx, barrier, lock.name); err != nil {
		t.Fatal(err)
	}
}

func TestSharedRelayStationWritesRejectLostMySQLLock(t *testing.T) {
	db, sqlDB := openRelayTestStore(t)
	first, second := newRelayService(db), newRelayService(secondRelayTestStore(t, sqlDB))
	station := saveRelaySyncTestStation(t, db, relayConnection{
		Name: "并发写入站", Provider: "sub2api", PanelURL: "https://write-lock.example.com",
		BaseURL: "https://write-lock.example.com/v1", AccountID: "42", Session: []byte(`{}`),
	}, "7")
	lock, err := first.lockRelayStation(t.Context(), station.ID, false)
	if err != nil || lock == nil {
		t.Fatalf("first station lock: %v", err)
	}
	defer lock.release()
	ctx, cancel := lock.stationContext(t.Context())
	defer cancel()
	operationID := relayNamedOperationPrefix + strings.Repeat("b", 24)
	if _, started, err := db.beginRelayKeyOperation(ctx, station.ID, station.Revision, "7", operationID); err != nil || !started {
		t.Fatalf("first station did not record its Key operation: %v", err)
	}
	// Losing the physical session must roll back even a write already in flight.
	err = db.relayStationTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE relay_group_bindings SET remote_key_id = 'stale' WHERE connection_id = ?", station.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := sqlDB.ExecContext(ctx, fmt.Sprintf("KILL CONNECTION %d", lock.connectionID)); err != nil {
			t.Fatal(err)
		}
		return nil
	})
	if err == nil {
		t.Fatal("lost station session committed an in-flight write")
	}
	replacement, err := second.lockRelayStation(t.Context(), station.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	defer replacement.release()
	if err := lock.checkOwner(t.Context()); !errors.Is(err, errStoreUnavailable) {
		t.Fatalf("old task accepted the replacement lock owner: %v", err)
	}
	if err := db.clearRelayKeyOperation(ctx, station.ID, operationID); err == nil {
		t.Fatal("old station session cleared its Key operation after losing the lock")
	}
	if err := db.completeRelayKeyOperation(ctx, station.ID, operationID, "old-key", "fixture-old-key"); err == nil {
		t.Fatal("old station session completed a Key operation after losing the lock")
	}
	if _, err := db.saveRelayGroup(ctx, relayGroupInput{ConnectionID: station.ID, Revision: station.Revision,
		RemoteID: "7", RemoteKeyID: "old-key", Name: "已导入组", Model: "gpt-5", APIKey: "fixture-old-key", Multiplier: 9,
		StableID: true}); err == nil {
		t.Fatal("old station session saved a group after losing the lock")
	}
	operation, err := second.db.loadRelayKeyOperation(station.ID, "7")
	if err != nil || operation.ID != operationID || !operation.awaitingDiscovery() {
		t.Fatalf("pending Key operation lost: %+v, %v", operation, err)
	}
	bindings, err := second.db.listRelayBindings(station.ID)
	if err != nil || len(bindings) != 1 || bindings[0].RemoteKeyID != "original" {
		t.Fatalf("stale station write changed the saved group: %+v, %v", bindings, err)
	}
}

func TestSharedRelayBrowserLeaseHandoffMySQL(t *testing.T) {
	t.Run("release", func(t *testing.T) { testBrowserLeaseHandoff(t, false) })
	t.Run("disconnect", func(t *testing.T) { testBrowserLeaseHandoff(t, true) })
}

func testBrowserLeaseHandoff(t *testing.T, disconnect bool) {
	db, sqlDB := openRelayTestStore(t)
	batch, manual := newRelayService(db), newRelayService(secondRelayTestStore(t, sqlDB))
	const origin = "https://handoff.example.com"
	station := saveRelaySyncTestStation(t, db, relayConnection{
		Name: "交接站", Provider: browserSub2APIProvider, PanelURL: origin, BaseURL: origin + "/v1",
		AccountID: browserAccountID("sub2api", "53"), Session: []byte(`{}`),
	}, "7")
	if _, err := sqlDB.ExecContext(t.Context(), "CREATE TABLE handoff_probe (id INT PRIMARY KEY) ENGINE=InnoDB"); err != nil {
		t.Fatal(err)
	}
	start, err := batch.startRelaySync(relaySyncStart{BrowserParallel: true, Owner: "page"})
	if err != nil {
		t.Fatal(err)
	}
	claim := relaySyncBrowserClaim{JobID: start["job_id"].(string), Owner: "page", BrowserParallel: true}
	assertBatchClaim := func(wantTask bool, wantErr error) {
		t.Helper()
		got, err := batch.claimBrowserSync(claim)
		task, present := got["task"]
		if !present || (task != nil) != wantTask || !errors.Is(err, wantErr) {
			t.Fatalf("batch claim: present=%t, hasTask=%t, wantTask=%t, err=%v, wantErr=%v", present, task != nil, wantTask, err, wantErr)
		}
	}
	assertBatchClaim(true, nil)
	claim.ConnectionID = station.ID
	key := batchBrowserStationKey(claim.JobID, claim.Owner, station.ID)
	defer batch.releaseBrowserStation(key, "")
	request := browserStationRequest{ConnectionID: station.ID, Owner: "manual", Action: "start"}
	defer manual.releaseBrowserStation(browserStationKey{owner: request.Owner, connectionID: station.ID}, "session")
	ctx, done, err := batch.useBrowserStation(t.Context(), key, "")
	if err != nil {
		t.Fatal(err)
	}
	written, resume, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var writeErr error
	go func() {
		defer close(finished)
		defer done()
		writeErr = db.relayStationTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO handoff_probe WITH RECURSIVE seq AS (
				SELECT 1 AS id UNION ALL SELECT id+1 FROM seq WHERE id<100
			) SELECT (lhs.id-1)*100+rhs.id FROM seq lhs CROSS JOIN seq rhs`); err != nil {
				return err
			}
			close(written)
			<-resume
			return nil
		})
	}()
	finishWrite := sync.OnceFunc(func() {
		close(resume)
		<-finished
	})
	defer finishWrite()
	select {
	case <-written:
	case <-finished:
		t.Fatalf("batch write ended before handoff: %v", writeErr)
	}
	assertBatchClaim(true, nil)
	assertManualReady := func(want bool) {
		t.Helper()
		got, err := manual.browserStation(request, "session")
		ready, present := got["ready"]
		if err != nil || !present || ready != want {
			t.Fatalf("manual %s: present=%t, ready=%t, want=%t, err=%v", request.Action, present, ready, want, err)
		}
	}
	assertManualReady(false)
	wantRows := 10000
	if disconnect {
		wantRows = 0
		lock := ctx.Value(relayStationLockContextKey{}).(*storeNamedLock)
		killRelayStationSessionAndWaitForRelease(t, sqlDB, lock)
	} else {
		batch.releaseBrowserStation(key, "")
		assertBatchClaim(false, nil)
		assertManualReady(false)
		finishWrite()
	}
	assertManualReady(true)
	if disconnect {
		assertBatchClaim(false, errStoreUnavailable)
		finishWrite()
	}
	if (writeErr != nil) != disconnect {
		t.Fatalf("batch transaction: disconnect=%t, err=%v", disconnect, writeErr)
	}
	request.Action = "heartbeat"
	assertManualReady(true)
	var count int
	if err := sqlDB.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM handoff_probe").Scan(&count); err != nil || count != wantRows {
		t.Fatalf("batch write left %d rows, want %d: %v", count, wantRows, err)
	}
}

func TestSharedRelayBrowserLeaseResumeAndKeyRecoveryMySQL(t *testing.T) {
	db, sqlDB := openRelayTestStore(t)
	first, second := newRelayService(db), newRelayService(secondRelayTestStore(t, sqlDB))
	old := saveRelaySyncTestStation(t, db, relayConnection{
		Name: "已完成站", Provider: "sub2api", PanelURL: "https://finished.example.com",
		BaseURL: "https://finished.example.com/v1", AccountID: "42", Session: []byte(`{}`),
	}, "7")
	if err := db.disconnectRelayConnection(t.Context(), old.ID); err != nil {
		t.Fatal(err)
	}
	const origin = "https://fixture-sub2api.example.com"
	accountID := browserAccountID("sub2api", "53")
	station := saveRelaySyncTestStation(t, db, relayConnection{
		Name: "扩展站", Provider: browserSub2APIProvider, PanelURL: origin, BaseURL: origin + "/v1", AccountID: accountID,
		// The fixture seeds the connection using the management save helper.
		Session: []byte(`{}`),
	}, "7")
	mock := &relayScenario{t: t, models: map[string][]string{"fixture-new-key": {"gpt-5"}}}
	first.factory = func(string, string) (relayprotocol.Protocol, error) { return mock, nil }
	second.factory = first.factory
	manual := browserStationRequest{ConnectionID: station.ID, Owner: "manual", Action: "start"}
	if got, err := first.browserStation(manual, "manual-session"); err != nil || !got["ready"] {
		t.Fatalf("manual station lease = %v, %v", got, err)
	}
	start, err := second.startRelaySync(relaySyncStart{BrowserParallel: true, Owner: "abandoned-page"})
	if err != nil {
		t.Fatal(err)
	}
	jobID := start["job_id"].(string)
	claim := relaySyncBrowserClaim{JobID: jobID, Owner: "abandoned-page", BrowserParallel: true}
	if busy, err := second.claimBrowserSync(claim); err != nil || busy["task"] != nil {
		t.Fatalf("batch claimed a site while a manual lease owned it: %v, %v", busy, err)
	}
	manual.Action = "finish"
	if _, err := first.browserStation(manual, "manual-session"); err != nil {
		t.Fatal(err)
	}
	if task, err := second.claimBrowserSync(claim); err != nil || task["task"] == nil {
		t.Fatalf("waiting batch did not start: %v, %v", task, err)
	}
	manual.Action = "start"
	if got, err := first.browserStation(manual, "manual-session"); err != nil || got["ready"] {
		t.Fatalf("manual task acquired the batch-owned station: %v, %v", got, err)
	}
	if _, err := first.startRelaySync(relaySyncStart{BrowserParallel: true, Owner: "observer"}); err != nil {
		t.Fatal(err)
	}
	observerClaim := claim
	observerClaim.Owner = "observer"
	if got, err := first.claimBrowserSync(observerClaim); err != nil || got["task"] != nil {
		t.Fatalf("observer claimed browser work: %v, %v", got, err)
	}
	complete := true
	multiplier := 2.0
	input := browserRelayRequest{
		BatchJobID: jobID, BatchOwner: claim.Owner, CatalogComplete: &complete, SiteID: "sub2api",
		AccountID: accountID, OfficialAccountID: "53", ConnectionID: station.ID, StationID: station.StationID,
		Groups:        []browserRelayGroup{{ID: "7", OfficialID: "7", Name: "已导入组", Multiplier: &multiplier}},
		PresentGroups: []browserRelayPresentGroup{{ID: "7", OfficialID: "7", Name: "已导入组"}},
		BlockedGroups: []browserRelayBlockedGroup{}, Keys: []browserRelayKey{}, GroupIDs: []string{"7"},
	}
	prepare := func(service *relayService) browserRelayCreate {
		t.Helper()
		data, err := service.browserRelay(t.Context(), "prepare", input)
		if err != nil {
			t.Fatal(err)
		}
		response := data.(browserRelayResponse)
		if len(response.Create) != 1 {
			t.Fatalf("expected one Key plan, got %+v", response)
		}
		return response.Create[0]
	}
	draft := prepare(second)
	if draft.RecoveryOnly || draft.Name == "" {
		t.Fatalf("first extension did not get a creation plan: %+v", draft)
	}
	observed, err := first.relaySyncStatus(jobID)
	if err != nil || observed["current_group"] != "已导入组" {
		t.Fatalf("extension group not visible remotely: %v, %v", observed, err)
	}
	if rows := observed["results"].([]relaySyncResult); observed["processed"] != 1 || len(rows) != 1 || rows[0].StationName != old.Name {
		t.Fatalf("completed station not visible remotely: %v", observed)
	}
	// A lost MySQL station session must fence the old browser before its
	// shared heartbeat deadline, even if it has a result ready to submit.
	stationKey := batchBrowserStationKey(jobID, claim.Owner, station.ID)
	second.browserStationMu.Lock()
	lease := second.browserStations[stationKey]
	second.browserStationMu.Unlock()
	killRelayStationSessionAndWaitForRelease(t, sqlDB, lease.lock)
	if got, err := first.browserStation(manual, "manual-session"); err != nil || !got["ready"] {
		t.Fatalf("manual did not acquire the released station: %v, %v", got, err)
	}
	oldResult := relaySyncBrowserFinish{JobID: jobID, Owner: claim.Owner, ConnectionID: station.ID,
		Results: []relaySyncResult{{Status: "updated", GroupName: "已导入组"}}}
	if state, err := second.finishBrowserSync(oldResult); err == nil {
		t.Fatalf("old browser finished without its station lock: %v", state)
	}
	manual.Action = "finish"
	if _, err := first.browserStation(manual, "manual-session"); err != nil {
		t.Fatal(err)
	}

	// Model the closed page's expired heartbeat without slowing the test down.
	if err := second.changeSharedRelaySync(func(_ context.Context, _ *sql.Tx, job *relaySyncJob) error {
		job.browser[station.ID].deadline = job.now().Add(-time.Second)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	second.releaseBrowserStation(stationKey, "")
	waitRelaySyncStatus(t, first, jobID, "paused")
	resumed, err := first.startRelaySync(relaySyncStart{BrowserParallel: true, Owner: "continuing-page"})
	if err != nil || resumed["job_id"] != jobID || resumed["processed"] != 1 || resumed["browser_owned"] != true {
		t.Fatalf("remote resume lost job progress: %v, %v", resumed, err)
	}
	if result, err := second.claimBrowserSync(claim); err != nil || result["task"] != nil {
		t.Fatalf("old page reclaimed resumed work: %v, %v", result, err)
	}
	if _, err := second.browserRelay(t.Context(), "prepare", input); err == nil {
		t.Fatal("old page used the resumed station")
	}
	claim.Owner = "continuing-page"
	if task, err := first.claimBrowserSync(claim); err != nil || task["task"] == nil {
		t.Fatalf("resuming instance did not claim work: %v, %v", task, err)
	}
	input.BatchOwner = claim.Owner
	if retry := prepare(first); retry.Name != draft.Name || !retry.RecoveryOnly {
		t.Fatalf("uncertain extension creation enabled a duplicate: %+v", retry)
	}
	usable := true
	input.Keys = []browserRelayKey{{ID: "27", Name: draft.Name, GroupID: "7", Usable: &usable}}
	if found := prepare(first); found.KeyID != "27" || found.Name != draft.Name {
		t.Fatalf("the follow-up catalog did not reuse the existing Key: %+v", found)
	}
	input.PreparedKey = &browserRelayPreparedKey{ID: "27", GroupID: "7", Name: draft.Name, Secret: "fixture-new-key"}
	synced, err := first.browserRelay(t.Context(), "sync", input)
	if err != nil || !synced.(browserRelayResponse).Results[0].OK {
		t.Fatalf("save the recovered Key: %v, %v", synced, err)
	}
	finish := relaySyncBrowserFinish{JobID: jobID, Owner: claim.Owner, ConnectionID: station.ID, Results: []relaySyncResult{
		{Status: "updated", GroupName: "已导入组"},
		{Kind: "channel", Status: "channel_pending", GroupName: "已导入组"},
	}}
	if _, err := first.finishBrowserSync(finish); err != nil {
		t.Fatal(err)
	}
	if _, err := first.finishBrowserSync(finish); err != nil {
		t.Fatalf("retrying a completed request: %v", err)
	}
	finish.Owner = "abandoned-page"
	if _, err := second.finishBrowserSync(finish); err == nil {
		t.Fatal("old page submitted its result after completion")
	}
	state := waitRelaySyncStatus(t, second, jobID, "completed")
	if state["processed"] != 2 || len(state["results"].([]relaySyncResult)) != 2 {
		t.Fatalf("remote final results = %v", state)
	}
	if err := second.changeSharedRelaySync(func(_ context.Context, _ *sql.Tx, job *relaySyncJob) error {
		if len(job.Results) != 3 || job.Results[2].Status != "channel_pending" {
			t.Fatalf("legacy browser result was removed from the shared state: %+v", job.Results)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	readKey, err := second.db.lookupRelayKeySecret(station.ID, "7", "27")
	if err != nil || readKey != "fixture-new-key" {
		t.Fatalf("confirmed Key was not saved: %v", err)
	}
}

func TestRelayKeyRecoveryRequiresUniqueRecord(t *testing.T) {
	operation := relayKeyOperation{ID: relayNamedOperationPrefix + strings.Repeat("a", 24), Status: "unknown"}
	matching := []relayprotocol.Key{{ID: "1", Name: operation.dedicatedName()}, {ID: "2", Name: operation.dedicatedName()}}
	if _, err := uniqueRelayOperationKey(matching, operation); !errors.Is(err, relayprotocol.ErrCreateUnknown) {
		t.Fatalf("ambiguous upstream ownership = %v", err)
	}
}

func TestRelayKeyOperationUsesRelayGaugeNameAndRecoversLegacyOperation(t *testing.T) {
	suffix := strings.Repeat("a", 24)
	for _, tc := range []struct {
		id, want string
	}{
		{relayNamedOperationPrefix + suffix, "relaygauge-" + suffix},
		{legacyRelayNamedOperationPrefix + suffix, "model-check-" + suffix},
	} {
		operation := relayKeyOperation{ID: tc.id, Status: "unknown"}
		if got := operation.dedicatedName(); got != tc.want {
			t.Errorf("dedicatedName() for %q = %q, want %q", tc.id, got, tc.want)
		}
		if !operation.matches(relayprotocol.Key{ID: "remote-fixture", Name: tc.want}) {
			t.Errorf("operation %q did not match its persisted Key name %q", tc.id, tc.want)
		}
	}
}

func TestSharedRelayResumeOneAfterRestartMySQL(t *testing.T) {
	db, sqlDB := openRelayTestStore(t)
	s := newRelayService(db)
	a := saveRelaySyncTestStation(t, db, relayConnection{Name: "浏览器站", Provider: browserSub2APIProvider, PanelURL: "https://one.example.com", BaseURL: "https://one.example.com/v1", AccountID: browserAccountID("sub2api", "51"), Session: []byte("{}")}, "7")
	b := saveRelaySyncTestStation(t, db, relayConnection{Name: "服务端站", Provider: "sub2api", PanelURL: "https://two.example.com", BaseURL: "https://two.example.com/v1", AccountID: "52", Session: []byte("{}")}, "7")
	if err := db.disconnectRelayConnection(t.Context(), b.ID); err != nil {
		t.Fatal(err)
	}
	p := browserProgress{Plan: []string{"1", "2"}, GroupName: "第二组", Stage: "同步模型", Run: "interrupted", Done: map[string]browserCheckpoint{"1": {Checked: 1}}}
	if err := db.saveBrowserProgress(t.Context(), a.ID, p, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := sqlDB.Exec("UPDATE relay_browser_progress SET expires_ms=1 WHERE connection_id=?", a.ID); err != nil {
		t.Fatal(err)
	}
	if loaded, err := db.loadBrowserProgress(t.Context(), a.ID); err != nil || loaded.Run != p.Run {
		t.Fatalf("lost expired checkpoint: %v %v", loaded, err)
	}
	const jobID = "restart"
	if err := s.changeSharedRelaySync(func(_ context.Context, _ *sql.Tx, j *relaySyncJob) error {
		j.ID, j.Status, j.Total = jobID, "running", 2
		j.serverOwners[b.ID] = "stopped-instance"
		slot := b
		slot.StationID = 0 // First group was saved after dispatch.
		j.servers = map[int64]relayConnection{b.ID: slot}
		j.active = []relaySyncStation{{StationID: b.StationID, ConnectionID: b.ID}}
		j.pending = []relayConnection{a}
		j.browserOwner = "old"
		s.startQueuedRelaySync(j)
		j.browser[a.ID].deadline = j.now().Add(-time.Second)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	next := newRelayService(secondRelayTestStore(t, sqlDB))
	state := waitRelaySyncStatus(t, next, jobID, "paused")
	if len(state["paused_stations"].([]int64)) != 2 || state["processed"] != 0 {
		t.Fatal(state)
	}
	flag := state["browser_stations"].(map[int64]map[string]any)[a.StationID]
	if flag["total_groups"] != 2 || flag["processed_groups"] != 1 || flag["group_name"] != "第二组" || flag["running"] != false {
		t.Fatal(flag)
	}
	input := relaySyncStart{JobID: jobID, StationID: a.StationID, ResumeStation: true, Owner: "new"}
	if _, err := next.startRelaySync(input); err != nil {
		t.Fatal(err)
	}
	claim, err := next.claimBrowserSync(relaySyncBrowserClaim{JobID: jobID, Owner: "new"})
	if err != nil || claim["task"] == nil {
		t.Fatal(claim, err)
	}
	if _, err = next.finishBrowserSync(relaySyncBrowserFinish{JobID: jobID, Owner: "new", ConnectionID: a.ID, Results: []relaySyncResult{{Status: "updated", GroupName: "已导入组"}}}); err != nil {
		t.Fatal(err)
	}
	state = waitRelaySyncStatus(t, s, jobID, "paused")
	if state["processed"] != 1 || len(state["paused_stations"].([]int64)) != 1 || state["paused_stations"].([]int64)[0] != b.StationID {
		t.Fatal(state)
	}
	if _, err := s.startRelaySync(input); err == nil {
		t.Fatal("accepted already completed station")
	}
	if _, err := s.startRelaySync(relaySyncStart{Owner: "top"}); err != nil {
		t.Fatal(err)
	}
	state = waitRelaySyncStatus(t, next, jobID, "completed")
	if state["processed"] != 2 || len(state["results"].([]relaySyncResult)) != 2 {
		t.Fatal(state)
	}
}
