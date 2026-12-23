package modelcheck

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"modelcheck/internal/relayprotocol"
	"modelcheck/internal/responses"
)

type fakeBillingQuerier struct {
	result relayprotocol.BillingRecord
	err    error
	calls  int
}

func (q *fakeBillingQuerier) QueryBilling(context.Context, *relayprotocol.Session, string, relayprotocol.BillingQuery) (relayprotocol.BillingRecord, error) {
	q.calls++
	return q.result, q.err
}

func TestCodexBillingProcessStoresMatchedResultAndRejectsStaleLeaseMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := make([]byte, 32)
	target := enrollTestDatabase(t, db, key)
	store, err := startTestStore(t, db, target, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.close)
	if _, err := db.Exec(`INSERT INTO codex_relay_billing
		(request_id, status, attempt, next_at, lease_version, billing_id, billing_source)
		VALUES ('billing-process', 'pending', 1, UTC_TIMESTAMP(6), 3, 'remote-1', 'X-Oneapi-Request-Id')`); err != nil {
		t.Fatal(err)
	}
	job := codexBillingJob{RequestID: "billing-process", Attempt: 1, Version: 3}
	querier := &fakeBillingQuerier{result: relayprotocol.BillingRecord{Status: "matched", RawAmount: "120000", RawUnit: "quota", Amount: "0.24", Currency: "USD", BillingType: "wallet", DetailID: "77"}}
	if err := store.processCodexBilling(context.Background(), job, querier, nil, "", relayprotocol.BillingQuery{RequestID: "request-1", RemoteKeyID: "4"}); err != nil {
		t.Fatal(err)
	}
	if querier.calls != 1 {
		t.Fatalf("querier calls = %d, want 1", querier.calls)
	}
	var status, reason, raw, unit, amount, currency, billingType string
	if err := db.QueryRow(`SELECT status, raw_amount, raw_unit, amount, currency, billing_type FROM codex_relay_billing WHERE request_id = 'billing-process'`).Scan(&status, &raw, &unit, &amount, &currency, &billingType); err != nil {
		t.Fatal(err)
	}
	if status != "matched" || raw != "120000" || unit != "quota" || amount != "0.24" || currency != "USD" || billingType != "wallet" {
		t.Fatalf("stored billing = %q %q %q %q %q %q", status, raw, unit, amount, currency, billingType)
	}
	if _, err := db.Exec(`INSERT INTO codex_relay_billing
		(request_id, status, attempt, next_at, lease_version, billing_id, billing_source)
		VALUES ('billing-duplicate', 'pending', 1, UTC_TIMESTAMP(6), 1, 'remote-2', 'X-Oneapi-Request-Id')`); err != nil {
		t.Fatal(err)
	}
	if err := store.processCodexBilling(context.Background(), codexBillingJob{RequestID: "billing-duplicate", Attempt: 1, Version: 1}, querier, nil, "", relayprotocol.BillingQuery{}); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT status, reason FROM codex_relay_billing WHERE request_id = 'billing-process'`).Scan(&status, &reason); err != nil || status != "conflict" || reason != "ownership_conflict" {
		t.Fatalf("first duplicate owner = %q %q, %v", status, reason, err)
	}
	if err := db.QueryRow(`SELECT status, reason FROM codex_relay_billing WHERE request_id = 'billing-duplicate'`).Scan(&status, &reason); err != nil || status != "conflict" || reason != "ownership_conflict" {
		t.Fatalf("second duplicate owner = %q %q, %v", status, reason, err)
	}
	stale := &fakeBillingQuerier{result: relayprotocol.BillingRecord{Status: "matched", Amount: "9"}}
	err = store.processCodexBilling(context.Background(), codexBillingJob{RequestID: "billing-process", Version: 3}, stale, nil, "", relayprotocol.BillingQuery{})
	if !errors.Is(err, errCodexBillingLeaseLost) {
		t.Fatalf("stale process error = %v, want lease loss", err)
	}
	if _, err := db.Exec(`UPDATE codex_relay_billing SET status = 'pending', lease_version = 4, next_at = UTC_TIMESTAMP(6), lease_until = NULL WHERE request_id = 'billing-process'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO codex_relay_requests (id, model, group_name, started_at, finished_at, status)
		VALUES ('billing-process', 'gpt-5.4', 'test', DATE_SUB(UTC_TIMESTAMP(6), INTERVAL 5 SECOND), DATE_SUB(UTC_TIMESTAMP(6), INTERVAL 3 SECOND), 'success')`); err != nil {
		t.Fatal(err)
	}
	notFound := &fakeBillingQuerier{result: relayprotocol.BillingRecord{Status: "not_found", Reason: "not_found"}}
	if err := store.processCodexBilling(context.Background(), codexBillingJob{RequestID: "billing-process", Attempt: 1, Version: 4}, notFound, nil, "", relayprotocol.BillingQuery{}); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT status, reason FROM codex_relay_billing WHERE request_id = 'billing-process'`).Scan(&status, &reason); err != nil {
		t.Fatal(err)
	}
	if status != "retrying" || reason != "not_found" {
		t.Fatalf("not-found billing = %q %q", status, reason)
	}
}

func TestCodexBillingIdentityScopeAndConflictMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	s, db := openRelayTestStore(t)
	insert := func(requestID string, stationID, connectionID int64, provider, accountHash, remoteKeyID, billingID, detailID string) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO codex_relay_requests (id, model, group_name, started_at, finished_at, status)
			VALUES (?, 'gpt-5.4', 'scope', UTC_TIMESTAMP(6), UTC_TIMESTAMP(6), 'success')`, requestID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO codex_relay_billing
			(request_id, status, attempt, next_at, station_id, connection_id, provider, account_id_hash, remote_key_id, billing_source)
			VALUES (?, 'matched', 1, UTC_TIMESTAMP(6), ?, ?, ?, ?, ?, 'X-Oneapi-Request-Id')`,
			requestID, stationID, connectionID, provider, accountHash, remoteKeyID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO codex_relay_billing_metadata
			(request_id, billing_request_id, billing_source, station_id, connection_id, provider, account_id_hash, remote_key_id, detail_id)
			VALUES (?, ?, 'X-Oneapi-Request-Id', ?, ?, ?, ?, ?, ?)`,
			requestID, billingID, stationID, connectionID, provider, accountHash, remoteKeyID, detailID); err != nil {
			t.Fatal(err)
		}
	}
	register := func(requestID string) {
		t.Helper()
		if err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
			return registerCodexBillingIdentities(ctx, tx, requestID)
		}); err != nil {
			t.Fatal(err)
		}
	}
	insert("scope-a", 1, 11, "newapi", "account-a", "key-a", "same-request-id", "detail-a")
	if _, err := db.Exec(`UPDATE codex_relay_billing SET lease_owner = '12345678901234567890123456789012',
		lease_until = DATE_ADD(UTC_TIMESTAMP(6), INTERVAL 30 SECOND), lease_version = 5 WHERE request_id = 'scope-a'`); err != nil {
		t.Fatal(err)
	}
	register("scope-a")
	insert("scope-b", 1, 12, "newapi", "account-b", "key-b", "same-request-id", "detail-a")
	register("scope-b")
	insert("scope-a-duplicate", 1, 99, "newapi", "account-a", "key-a", "same-request-id", "detail-other")
	register("scope-a-duplicate")
	if err := s.applyCodexBillingResult(t.Context(), codexBillingJob{RequestID: "scope-a", Attempt: 1, Version: 5},
		relayprotocol.BillingRecord{Status: "matched", Amount: "9", Currency: "USD"}, nil); !errors.Is(err, errCodexBillingLeaseLost) {
		t.Fatalf("stale in-flight result after ownership conflict = %v, want lease loss", err)
	}
	insert("detail-a", 1, 21, "sub2api", "account-c", "key-c", "request-a", "same-detail-id")
	register("detail-a")
	insert("detail-b", 1, 21, "sub2api", "account-c", "key-c", "request-b", "same-detail-id")
	register("detail-b")
	insert("newapi-detail-a", 1, 31, "newapi", "account-d", "key-d", "newapi-request-a", "reused-detail-id")
	register("newapi-detail-a")
	insert("newapi-detail-b", 1, 31, "newapi", "account-d", "key-d", "newapi-request-b", "reused-detail-id")
	register("newapi-detail-b")
	statuses := make(map[string]string)
	rows, err := db.Query(`SELECT request_id, status FROM codex_relay_billing`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var requestID, status string
		if err := rows.Scan(&requestID, &status); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		statuses[requestID] = status
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatal(err)
	}
	rows.Close()
	for _, requestID := range []string{"scope-a", "scope-a-duplicate", "detail-a", "detail-b"} {
		if statuses[requestID] != "conflict" {
			t.Errorf("%s status = %q, want conflict", requestID, statuses[requestID])
		}
	}
	for _, requestID := range []string{"scope-b", "newapi-detail-a", "newapi-detail-b"} {
		if statuses[requestID] != "matched" {
			t.Errorf("%s status = %q, want matched", requestID, statuses[requestID])
		}
	}
	var newAPIDetailIdentityCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM codex_relay_billing_identity WHERE request_id IN ('newapi-detail-a', 'newapi-detail-b') AND identity_kind = 'detail_id'`).Scan(&newAPIDetailIdentityCount); err != nil {
		t.Fatal(err)
	}
	if newAPIDetailIdentityCount != 0 {
		t.Fatalf("New API detail identities = %d, want none", newAPIDetailIdentityCount)
	}
	if statuses["scope-b"] != "matched" {
		t.Fatalf("same upstream ID at another account/key should remain matched: %v", statuses)
	}
}

func TestRepairNewAPIDetailIdentityConflictsMySQL(t *testing.T) {
	s, db := openRelayTestStore(t)
	insert := func(requestID, requestBillingID string) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO codex_relay_requests (id, model, group_name, started_at, finished_at, status)
			VALUES (?, 'gpt-6.3-astra', 'repair', UTC_TIMESTAMP(6), UTC_TIMESTAMP(6), 'success')`, requestID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO codex_relay_billing
			(request_id, status, reason, attempt, next_at, station_id, connection_id, provider, account_id_hash, remote_key_id,
			 billing_source, raw_amount, raw_unit, amount, currency)
			VALUES (?, 'conflict', 'ownership_conflict', 1, UTC_TIMESTAMP(6), 1, 31, 'newapi-generic-browser',
			 'account-d', 'key-d', 'X-Oneapi-Request-Id', '24112', 'quota', '0.048224', 'USD')`, requestID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO codex_relay_billing_metadata
			(request_id, billing_request_id, billing_source, station_id, connection_id, provider, account_id_hash, remote_key_id,
			 detail_id, quota_per_unit)
			VALUES (?, ?, 'X-Oneapi-Request-Id', 1, 31, 'newapi-generic-browser', 'account-d', 'key-d', '1', '500000')`,
			requestID, requestBillingID); err != nil {
			t.Fatal(err)
		}
	}
	insert("repair-a", "request-a")
	insert("repair-b", "request-b")
	insert("repair-c", "request-a")
	insertRequestIdentity := func(requestID, billingRequestID string) {
		t.Helper()
		hash := billingIdentityHash("billing_request_id", "1", "newapi-generic-browser", "account-d", "key-d", "X-Oneapi-Request-Id", billingRequestID)
		if _, err := db.Exec(`INSERT IGNORE INTO codex_relay_billing_identity
			(scope_hash, request_id, identity_kind, station_id, connection_id, provider, account_id_hash, remote_key_id, billing_source, billing_id)
			VALUES (?, ?, 'billing_request_id', 1, 31, 'newapi-generic-browser', 'account-d', 'key-d', 'X-Oneapi-Request-Id', ?)`,
			hash, requestID, billingRequestID); err != nil {
			t.Fatal(err)
		}
	}
	insertRequestIdentity("repair-a", "request-a")
	insertRequestIdentity("repair-b", "request-b")
	detailHash := billingIdentityHash("detail_id", "1", "newapi-generic-browser", "account-d", "key-d", "X-Oneapi-Request-Id", "1")
	if _, err := db.Exec(`INSERT INTO codex_relay_billing_identity
		(scope_hash, request_id, identity_kind, station_id, connection_id, provider, account_id_hash, remote_key_id, billing_source, billing_id)
		VALUES (?, 'repair-a', 'detail_id', 1, 31, 'newapi-generic-browser', 'account-d', 'key-d', 'X-Oneapi-Request-Id', '1')`, detailHash); err != nil {
		t.Fatal(err)
	}
	if err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		return repairNewAPIDetailIdentityConflicts(ctx, tx)
	}); err != nil {
		t.Fatal(err)
	}
	wantStatus := map[string]string{"repair-a": "conflict", "repair-b": "matched", "repair-c": "conflict"}
	for requestID, want := range wantStatus {
		var status string
		var reason sql.NullString
		if err := db.QueryRow(`SELECT status, reason FROM codex_relay_billing WHERE request_id = ?`, requestID).Scan(&status, &reason); err != nil {
			t.Fatal(err)
		}
		if status != want {
			t.Errorf("repaired billing %s status = %q, want %q", requestID, status, want)
		}
		if want == "matched" && reason.Valid || want == "conflict" && (!reason.Valid || reason.String != "ownership_conflict") {
			t.Errorf("repaired billing %s reason = %v, status %q", requestID, reason, status)
		}
	}
	var detailIdentities int
	if err := db.QueryRow(`SELECT COUNT(*) FROM codex_relay_billing_identity WHERE identity_kind = 'detail_id' AND provider = 'newapi-generic-browser'`).Scan(&detailIdentities); err != nil {
		t.Fatal(err)
	}
	if detailIdentities != 0 {
		t.Fatalf("New API detail identities after repair = %d, want 0", detailIdentities)
	}
	if err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		return repairNewAPIDetailIdentityConflicts(ctx, tx)
	}); err != nil {
		t.Fatalf("repeat repair: %v", err)
	}
}

func TestCodexBillingMigrationRestoresRequestAndDetailIDsMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := make([]byte, 32)
	target := enrollTestDatabase(t, db, key)
	if _, err := db.Exec(`CREATE TABLE codex_relay_billing (
		request_id VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY,
		status ENUM('pending','retrying','matched','unavailable','conflict','expired') NOT NULL,
		reason VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL,
		attempt INT NOT NULL DEFAULT 0, next_at DATETIME(6) NOT NULL,
		lease_owner CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL, lease_until DATETIME(6) NULL,
		lease_version BIGINT NOT NULL DEFAULT 0, billing_id VARBINARY(256) NULL,
		billing_source VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL,
		station_id BIGINT NULL, connection_id BIGINT NULL,
		provider VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL,
		account_id_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL,
		remote_key_id TEXT NULL, raw_amount TEXT NULL, raw_unit VARCHAR(32) NULL,
		amount TEXT NULL, currency VARCHAR(16) NULL, billing_type VARCHAR(32) NULL,
		UNIQUE KEY codex_billing_identity (billing_source, billing_id), KEY codex_billing_due (status, next_at, lease_until)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE codex_relay_request_upstreams (
		request_id VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY,
		upstream_id VARBINARY(256) NULL, id_source VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL,
		id_status VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		forwarding VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, http_status SMALLINT UNSIGNED NULL
	) ENGINE=InnoDB`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO codex_relay_request_upstreams (request_id, upstream_id, id_source, id_status, forwarding, http_status)
		VALUES ('legacy-matched', 'original-header-id', 'X-Oneapi-Request-Id', 'protocol', 'forwarded', 200)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO codex_relay_billing
		(request_id, status, attempt, next_at, billing_id, billing_source, station_id, connection_id, provider, account_id_hash, remote_key_id, raw_amount, raw_unit, amount, currency)
		VALUES ('legacy-matched', 'matched', 1, UTC_TIMESTAMP(6), 'detail-row-77', 'X-Oneapi-Request-Id', 4, 9, 'newapi', 'account-hash', 'remote-key', '120000', 'quota', '0.24', 'USD')`); err != nil {
		t.Fatal(err)
	}
	store, err := startTestStore(t, db, target, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.close)
	var legacyID sql.NullString
	if err := db.QueryRow(`SELECT billing_id FROM codex_relay_billing WHERE request_id = 'legacy-matched'`).Scan(&legacyID); err != nil {
		t.Fatal(err)
	}
	if !legacyID.Valid || legacyID.String != "detail-row-77" {
		t.Fatalf("legacy billing ID column was not preserved for rollback compatibility: %+v", legacyID)
	}
	var requestID, source, detailID string
	var identityCount int
	if err := db.QueryRow(`SELECT CAST(billing_request_id AS CHAR), billing_source, CAST(detail_id AS CHAR)
		FROM codex_relay_billing_metadata WHERE request_id = 'legacy-matched'`).Scan(&requestID, &source, &detailID); err != nil {
		t.Fatal(err)
	}
	if requestID != "original-header-id" || source != "X-Oneapi-Request-Id" || detailID != "detail-row-77" {
		t.Fatalf("migrated request identity = %q %q detail %q", requestID, source, detailID)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM codex_relay_billing_identity WHERE request_id = 'legacy-matched'`).Scan(&identityCount); err != nil {
		t.Fatal(err)
	}
	if identityCount != 1 {
		t.Fatalf("backfilled identity count = %d, want only the upstream request ID for New API", identityCount)
	}
}

func TestCodexBillingFinalRoundMayCommitAfterRetryWindowMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := make([]byte, 32)
	target := enrollTestDatabase(t, db, key)
	store, err := startTestStore(t, db, target, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.close)
	if _, err := db.Exec(`INSERT INTO codex_relay_requests (id, model, group_name, started_at, finished_at, status)
		VALUES ('billing-final-round', 'gpt-5.4', 'test', DATE_SUB(UTC_TIMESTAMP(6), INTERVAL 602 SECOND), DATE_SUB(UTC_TIMESTAMP(6), INTERVAL 601 SECOND), 'success')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO codex_relay_billing
		(request_id, status, attempt, next_at, lease_owner, lease_until, lease_version, billing_id, billing_source)
		VALUES ('billing-final-round', 'retrying', 5, DATE_SUB(UTC_TIMESTAMP(6), INTERVAL 1 SECOND), ?, DATE_ADD(UTC_TIMESTAMP(6), INTERVAL 10 SECOND), 8, 'remote-final', 'X-Oneapi-Request-Id')`, store.instanceID); err != nil {
		t.Fatal(err)
	}
	job, err := store.claimCodexBilling(time.Now(), store.instanceID)
	if err != nil || job != nil {
		t.Fatalf("claimed a live final-round lease after window: %+v, %v", job, err)
	}
	queryer := &fakeBillingQuerier{result: relayprotocol.BillingRecord{Status: "matched", RawAmount: "0", RawUnit: "quota", Amount: "0", Currency: "USD"}}
	if err := store.processCodexBilling(context.Background(), codexBillingJob{RequestID: "billing-final-round", Attempt: 5, Version: 8}, queryer, nil, "", relayprotocol.BillingQuery{}); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := db.QueryRow(`SELECT status FROM codex_relay_billing WHERE request_id = 'billing-final-round'`).Scan(&status); err != nil || status != "matched" {
		t.Fatalf("late final-round result status = %q, %v", status, err)
	}
}

func TestBillingNextAttemptUsesFiveRoundWindow(t *testing.T) {
	finished := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	for _, delay := range billingRetryDelays {
		due, ok := billingNextAttempt(finished, finished.Add(delay))
		if !ok || !due.Equal(finished.Add(delay)) {
			t.Fatalf("delay %v = %v, %v", delay, due, ok)
		}
	}
	if _, ok := billingNextAttempt(finished, finished.Add(601*time.Second)); ok {
		t.Fatal("scheduled a query after the 600 second window")
	}
}

func TestBillingNextScheduledAttemptKeepsFixedWindowAndHonorsRetryAfter(t *testing.T) {
	finished := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	if due, ok := billingNextScheduledAttempt(finished, finished.Add(3*time.Second), 1, 0); !ok || !due.Equal(finished.Add(10*time.Second)) {
		t.Fatalf("next fixed round after first query = %v, %v", due, ok)
	}
	if due, ok := billingNextScheduledAttempt(finished, finished.Add(31*time.Second), 1, 0); !ok || !due.Equal(finished.Add(120*time.Second)) {
		t.Fatalf("late query should skip elapsed rounds = %v, %v", due, ok)
	}
	if due, ok := billingNextScheduledAttempt(finished, finished.Add(3*time.Second), 1, 20*time.Second); !ok || !due.Equal(finished.Add(30*time.Second)) {
		t.Fatalf("Retry-After should select the next allowed fixed round = %v, %v", due, ok)
	}
	if _, ok := billingNextScheduledAttempt(finished, finished.Add(600*time.Second), 5, 0); ok {
		t.Fatal("scheduled a sixth round")
	}
}

func TestCodexBillingWorkerClaimsOnceAndResumesExpiredLeaseMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := make([]byte, 32)
	target := enrollTestDatabase(t, db, key)
	first, err := startTestStore(t, db, target, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(first.close)
	second, err := startTestStore(t, db, target, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(second.close)

	finished := time.Now().UTC().Add(-5 * time.Second)
	makeRecord := func(id string) responses.RequestRecord {
		t.Helper()
		return responses.RequestRecord{ID: id, Protocol: "responses", Model: "gpt-5.4", StartedAt: finished.Add(-time.Second), FinishedAt: finished,
			Status: "success", UpstreamRequest: responses.UpstreamRequest{ID: "remote-" + id, Source: responses.NewAPIRequestIDHeader, IDStatus: "protocol", Forwarding: "forwarded"},
			CostSnapshot: responses.CostSnapshot{StationID: 1, ConnectionID: 2, Provider: "newapi", AccountIDHash: "account", RemoteKeyID: "key"}}
	}
	if err := first.recordCodexRequest(makeRecord("worker-concurrent")); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	runner := func(ctx context.Context, _ codexBillingJob) (relayprotocol.BillingRecord, error) {
		calls.Add(1)
		started <- struct{}{}
		select {
		case <-ctx.Done():
			return relayprotocol.BillingRecord{}, ctx.Err()
		case <-release:
			return relayprotocol.BillingRecord{Status: "matched", RawAmount: "50", RawUnit: "quota"}, nil
		}
	}
	first.setCodexBillingRunner(runner)
	second.setCodexBillingRunner(runner)
	first.wakeCodexBilling()
	second.wakeCodexBilling()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("billing worker did not claim the due request")
	}
	select {
	case <-started:
		t.Fatal("two workers queried the same leased billing row")
	case <-time.After(350 * time.Millisecond):
	}
	close(release)
	waitForBillingStatus(t, db, "worker-concurrent", "matched")
	if calls.Load() != 1 {
		t.Fatalf("worker calls = %d, want one", calls.Load())
	}

	first.setCodexBillingRunner(nil)
	second.setCodexBillingRunner(nil)
	if err := first.recordCodexRequest(makeRecord("worker-resume")); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE codex_relay_requests SET finished_at = DATE_SUB(UTC_TIMESTAMP(6), INTERVAL 9 SECOND) WHERE id = 'worker-resume'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE codex_relay_billing SET attempt = 1, lease_owner = 'abandoned', lease_until = DATE_SUB(UTC_TIMESTAMP(6), INTERVAL 1 SECOND), next_at = DATE_SUB(UTC_TIMESTAMP(6), INTERVAL 1 SECOND) WHERE request_id = 'worker-resume'`); err != nil {
		t.Fatal(err)
	}
	first.setCodexBillingRunner(func(context.Context, codexBillingJob) (relayprotocol.BillingRecord, error) {
		calls.Add(1)
		return relayprotocol.BillingRecord{Status: "matched", RawAmount: "75", RawUnit: "quota"}, nil
	})
	second.setCodexBillingRunner(first.billingRunnerSnapshot())
	first.wakeCodexBilling()
	waitForBillingStatus(t, db, "worker-resume", "matched")
	if calls.Load() != 2 {
		t.Fatalf("worker calls after lease recovery = %d, want two total", calls.Load())
	}
}

func waitForBillingStatus(t *testing.T, db *sql.DB, requestID, want string) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		var status string
		if err := db.QueryRow(`SELECT status FROM codex_relay_billing WHERE request_id = ?`, requestID).Scan(&status); err == nil && status == want {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	var status string
	_ = db.QueryRow(`SELECT status FROM codex_relay_billing WHERE request_id = ?`, requestID).Scan(&status)
	t.Fatalf("billing %q status = %q, want %q", requestID, status, want)
}

type billingWorkerProtocol struct{ *billingWorkerQuerier }

func (p *billingWorkerProtocol) Login(context.Context, relayprotocol.Credentials) (relayprotocol.LoginResult, error) {
	return relayprotocol.LoginResult{}, relayprotocol.ErrUnsupported
}
func (p *billingWorkerProtocol) Verify(context.Context, *relayprotocol.Session, string) error {
	return relayprotocol.ErrUnsupported
}
func (p *billingWorkerProtocol) Refresh(context.Context, *relayprotocol.Session) error {
	return relayprotocol.ErrUnauthorized
}
func (p *billingWorkerProtocol) Groups(context.Context, *relayprotocol.Session) ([]relayprotocol.Group, error) {
	return nil, relayprotocol.ErrUnsupported
}
func (p *billingWorkerProtocol) Keys(context.Context, *relayprotocol.Session, string) ([]relayprotocol.Key, error) {
	return nil, relayprotocol.ErrUnsupported
}
func (p *billingWorkerProtocol) Reveal(context.Context, *relayprotocol.Session, string, string) (string, error) {
	return "", relayprotocol.ErrUnsupported
}
func (p *billingWorkerProtocol) Create(context.Context, *relayprotocol.Session, string, string, string) (relayprotocol.Key, error) {
	return relayprotocol.Key{}, relayprotocol.ErrUnsupported
}
func (p *billingWorkerProtocol) Models(context.Context, string) ([]string, error) {
	return nil, relayprotocol.ErrUnsupported
}

type billingWorkerQuerier struct {
	called  chan struct{}
	request relayprotocol.BillingQuery
	session *relayprotocol.Session
	key     string
}

func (q *billingWorkerQuerier) QueryBilling(_ context.Context, session *relayprotocol.Session, key string, query relayprotocol.BillingQuery) (relayprotocol.BillingRecord, error) {
	q.request, q.session, q.key = query, session, key
	select {
	case q.called <- struct{}{}:
	default:
	}
	return relayprotocol.BillingRecord{Status: "matched", RawAmount: "12", RawUnit: "quota", Amount: "0.000024", Currency: "USD"}, nil
}

func TestCodexBillingWorkerUsesFrozenConnectionAndProtocolMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := make([]byte, 32)
	target := enrollTestDatabase(t, db, key)
	store, err := startTestStore(t, db, target, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.close)
	sessionBytes, err := json.Marshal(relayprotocol.Session{AccountID: "account-42", AccessToken: "session-token", ProtocolVersion: "v2"})
	if err != nil {
		t.Fatal(err)
	}
	connection, err := store.saveRelayConnection(relayConnection{Name: "Billing fixture", Provider: "newapi", PanelURL: "https://api.example.com", BaseURL: "https://api.example.com/v1", AccountID: "account-42", Session: sessionBytes})
	if err != nil {
		t.Fatal(err)
	}
	querier := &billingWorkerQuerier{called: make(chan struct{}, 1)}
	service := newRelayService(store)
	service.factory = func(string, string) (relayprotocol.Protocol, error) {
		return &billingWorkerProtocol{billingWorkerQuerier: querier}, nil
	}
	store.setCodexBillingRunner(service.runCodexBillingJob)
	identity := relayIdentity(connection.Provider, connection.PanelURL, connection.AccountID)
	finished := time.Now().UTC().Add(-3 * time.Second)
	record := responses.RequestRecord{ID: "billing-worker-protocol", Protocol: "responses", Model: "gpt-5.4", StartedAt: finished.Add(-time.Second), FinishedAt: finished, Status: "success",
		UpstreamRequest: responses.UpstreamRequest{ID: "upstream-request-42", Source: responses.NewAPIRequestIDHeader, IDStatus: "protocol", Forwarding: "forwarded"},
		CostSnapshot: responses.CostSnapshot{ConnectionID: connection.ID, Provider: connection.Provider, PanelURL: connection.PanelURL,
			BaseURL: connection.BaseURL, AccountIDHash: hex.EncodeToString(identity[:]), RemoteGroupID: "group-7", RemoteKeyID: "key-9"}}
	if err := store.recordCodexRequest(record); err != nil {
		t.Fatal(err)
	}
	select {
	case <-querier.called:
	case <-time.After(5 * time.Second):
		t.Fatal("service worker did not query billing")
	}
	if querier.request.RequestID != "upstream-request-42" || querier.request.RemoteKeyID != "key-9" || querier.session == nil || querier.session.AccessToken != "session-token" {
		t.Fatalf("billing query did not use the saved request identity and session: %+v, %+v", querier.request, querier.session)
	}
	waitForBillingStatus(t, db, record.ID, "matched")
}

func TestCodexBillingWorkerUsesNewAPIBrowserGroupKeyWithoutSessionMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := make([]byte, 32)
	target := enrollTestDatabase(t, db, key)
	store, err := startTestStore(t, db, target, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.close)
	fixture := seedNewAPIBrowserBillingFixture(t, store, db, "browser-key-billing", "unavailable", time.Now().UTC().Add(-3*time.Second))
	querier := &billingWorkerQuerier{called: make(chan struct{}, 1)}
	service := newRelayService(store)
	service.factory = func(platform, baseURL string) (relayprotocol.Protocol, error) {
		if platform != "newapi" || baseURL != fixture.connection.PanelURL {
			t.Fatalf("browser billing protocol = %q %q", platform, baseURL)
		}
		return &billingWorkerProtocol{billingWorkerQuerier: querier}, nil
	}
	store.setCodexBillingRunner(service.runCodexBillingJob)
	if err := db.QueryRow(`UPDATE codex_relay_billing SET status = 'pending', reason = NULL, next_at = DATE_SUB(UTC_TIMESTAMP(6), INTERVAL 1 SECOND)
		WHERE request_id = ?`, fixture.requestID).Err(); err != nil {
		t.Fatal(err)
	}
	store.wakeCodexBilling()
	select {
	case <-querier.called:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not query browser-imported New API billing")
	}
	if querier.key != fixture.apiKey || querier.session != nil || querier.request.RequestID != fixture.billingID || querier.request.RemoteKeyID != fixture.remoteKeyID {
		t.Fatalf("browser billing query used wrong credentials or identity: key=%q session=%+v query=%+v", querier.key, querier.session, querier.request)
	}
	waitForBillingStatus(t, db, fixture.requestID, "matched")
}

func TestLegacyNewAPIBrowserBillingRecheckIsOneTimeAndOutsideRetryWindowMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := make([]byte, 32)
	target := enrollTestDatabase(t, db, key)
	store, err := startTestStore(t, db, target, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.close)
	fixture := seedNewAPIBrowserBillingFixture(t, store, db, "browser-key-recheck", "expired", time.Now().UTC().Add(-time.Hour))
	if _, err := db.Exec(`DELETE FROM codex_relay_billing_recheck_runs WHERE run_key = 'newapi_generic_browser_key_v3'`); err != nil {
		t.Fatal(err)
	}
	if err := store.enqueueLegacyNewAPIBrowserBillingRechecks(); err != nil {
		t.Fatal(err)
	}
	var status, reason string
	if err := db.QueryRow(`SELECT status, reason FROM codex_relay_billing WHERE request_id = ?`, fixture.requestID).Scan(&status, &reason); err != nil {
		t.Fatal(err)
	}
	if status != "pending" || reason != codexBillingOneTimeKeyRecheckReason {
		t.Fatalf("legacy billing recheck state = %q %q", status, reason)
	}
	job, err := store.claimCodexBilling(time.Now(), store.instanceID)
	if err != nil || job == nil || job.RequestID != fixture.requestID || job.Reason != codexBillingOneTimeKeyRecheckReason {
		t.Fatalf("old one-time recheck claim = %+v, %v", job, err)
	}
	querier := &fakeBillingQuerier{result: relayprotocol.BillingRecord{Status: "not_found", Reason: "not_found"}}
	if err := store.processCodexBilling(context.Background(), *job, querier, nil, fixture.apiKey,
		relayprotocol.BillingQuery{RequestID: fixture.billingID, RemoteKeyID: fixture.remoteKeyID}); err != nil {
		t.Fatal(err)
	}
	if querier.calls != 1 {
		t.Fatalf("one-time recheck calls = %d", querier.calls)
	}
	if err := db.QueryRow(`SELECT status, reason FROM codex_relay_billing WHERE request_id = ?`, fixture.requestID).Scan(&status, &reason); err != nil {
		t.Fatal(err)
	}
	if status != "unavailable" || reason != "not_found" {
		t.Fatalf("one-time recheck result = %q %q", status, reason)
	}
	if err := store.enqueueLegacyNewAPIBrowserBillingRechecks(); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT status FROM codex_relay_billing WHERE request_id = ?`, fixture.requestID).Scan(&status); err != nil || status != "unavailable" {
		t.Fatalf("completed one-time recheck was reopened: %q %v", status, err)
	}
	job, err = store.claimCodexBilling(time.Now(), store.instanceID)
	if err != nil || job != nil {
		t.Fatalf("one-time recheck was claimed twice: %+v, %v", job, err)
	}
	if _, err := db.Exec(`UPDATE codex_relay_billing SET status = 'unavailable', reason = 'authorization_expired' WHERE request_id = ?`, fixture.requestID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM codex_relay_billing_recheck_runs WHERE run_key = 'newapi_generic_browser_key_v3'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE station_group_secrets SET ciphertext = ? WHERE group_id = ?`, []byte{0}, fixture.groupID); err != nil {
		t.Fatal(err)
	}
	if err := store.enqueueLegacyNewAPIBrowserBillingRechecks(); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT status, reason FROM codex_relay_billing WHERE request_id = ?`, fixture.requestID).Scan(&status, &reason); err != nil {
		t.Fatal(err)
	}
	if status != "unavailable" || reason != "authorization_expired" {
		t.Fatalf("billing with undecryptable original key was requeued: %q %q", status, reason)
	}
}

func TestLegacyNewAPIBrowserBillingRecheckIncludesExpiredPendingButSkipsActiveWindowMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := make([]byte, 32)
	target := enrollTestDatabase(t, db, key)
	store, err := startTestStore(t, db, target, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.close)
	stale := seedNewAPIBrowserBillingFixture(t, store, db, "browser-key-stale-pending", "pending", time.Now().UTC().Add(-time.Hour))
	staleRetry := seedNewAPIBrowserBillingFixture(t, store, db, "browser-key-stale-retrying", "pending", time.Now().UTC().Add(-time.Hour))
	if _, err := db.Exec(`UPDATE codex_relay_billing SET status = 'retrying', reason = 'network_failure' WHERE request_id = ?`, staleRetry.requestID); err != nil {
		t.Fatal(err)
	}
	active := seedNewAPIBrowserBillingFixture(t, store, db, "browser-key-active-pending", "pending", time.Now().UTC().Add(-time.Minute))
	previouslyRejected := seedNewAPIBrowserBillingFixture(t, store, db, "browser-key-previously-rejected", "pending", time.Now().UTC().Add(-time.Hour))
	if _, err := db.Exec(`UPDATE codex_relay_billing SET status = 'unavailable', reason = 'authorization_expired' WHERE request_id = ?`, previouslyRejected.requestID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM codex_relay_billing_recheck_runs WHERE run_key = 'newapi_generic_browser_key_v3'`); err != nil {
		t.Fatal(err)
	}
	if err := store.enqueueLegacyNewAPIBrowserBillingRechecks(); err != nil {
		t.Fatal(err)
	}
	var status, reason string
	if err := db.QueryRow(`SELECT status, reason FROM codex_relay_billing WHERE request_id = ?`, stale.requestID).Scan(&status, &reason); err != nil {
		t.Fatal(err)
	}
	if status != "pending" || reason != codexBillingOneTimeKeyRecheckReason {
		t.Fatalf("stale pending recheck = %q %q", status, reason)
	}
	if err := db.QueryRow(`SELECT status, reason FROM codex_relay_billing WHERE request_id = ?`, staleRetry.requestID).Scan(&status, &reason); err != nil {
		t.Fatal(err)
	}
	if status != "pending" || reason != codexBillingOneTimeKeyRecheckReason {
		t.Fatalf("stale retrying recheck = %q %q", status, reason)
	}
	if err := db.QueryRow(`SELECT status, COALESCE(reason, '') FROM codex_relay_billing WHERE request_id = ?`, active.requestID).Scan(&status, &reason); err != nil {
		t.Fatal(err)
	}
	if status != "pending" || reason != "" {
		t.Fatalf("active retry window was claimed by legacy recheck: %q %q", status, reason)
	}
	if err := db.QueryRow(`SELECT status, reason FROM codex_relay_billing WHERE request_id = ?`, previouslyRejected.requestID).Scan(&status, &reason); err != nil {
		t.Fatal(err)
	}
	if status != "pending" || reason != codexBillingOneTimeKeyRecheckReason {
		t.Fatalf("previous authorization rejection was not requeued once: %q %q", status, reason)
	}
}

type newAPIBrowserBillingFixture struct {
	requestID   string
	billingID   string
	remoteKeyID string
	apiKey      string
	groupID     int64
	connection  relayConnection
}

func seedNewAPIBrowserBillingFixture(t *testing.T, store *store, db *sql.DB, requestID, billingStatus string, finishedAt time.Time) newAPIBrowserBillingFixture {
	t.Helper()
	const provider = browserNewAPIProvider
	const panelURL = "https://newapi-billing-fixture.example"
	const baseURL = panelURL + "/v1"
	accountID := "browser-fixture-account-" + requestID
	const remoteGroupID = "remote-group-7"
	const remoteKeyID = "remote-key-9"
	const billingID = "request-id-42"
	const apiKey = "sk-browser-fixture-key"
	identity := relayIdentity(provider, panelURL, accountID)
	stationResult, err := db.Exec(`INSERT INTO stations (name, base_url, model, api_key) VALUES ('billing fixture', ?, 'gpt-5.4', '')`, baseURL)
	if err != nil {
		t.Fatal(err)
	}
	stationID, err := stationResult.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO relay_connections (station_id, identity_hash, name, provider, panel_url, base_url, account_id)
		VALUES (?, ?, 'billing fixture', ?, ?, ?, ?)`, stationID, identity[:], provider, panelURL, baseURL, accountID); err != nil {
		t.Fatal(err)
	}
	var connectionID int64
	if err := db.QueryRow(`SELECT id FROM relay_connections WHERE identity_hash = ?`, identity[:]).Scan(&connectionID); err != nil {
		t.Fatal(err)
	}
	groupResult, err := db.Exec(`INSERT INTO station_groups (station_id, position, name, model, multiplier) VALUES (?, 0, 'billing group', 'gpt-5.4', 1)`, stationID)
	if err != nil {
		t.Fatal(err)
	}
	groupID, err := groupResult.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	remoteHash := relayIdentity(remoteGroupID)
	if _, err := db.Exec(`INSERT INTO relay_group_bindings (group_id, connection_id, remote_id, remote_hash, remote_key_id, stable_id)
		VALUES (?, ?, ?, ?, ?, 1)`, groupID, connectionID, remoteGroupID, remoteHash[:], remoteKeyID); err != nil {
		t.Fatal(err)
	}
	sealed, err := store.encryptGroupKey(groupID, apiKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO station_group_secrets (group_id, ciphertext) VALUES (?, ?)`, groupID, sealed); err != nil {
		t.Fatal(err)
	}
	record := responses.RequestRecord{
		ID: requestID, Protocol: "responses", Model: "gpt-5.4", StartedAt: finishedAt.Add(-time.Second), FinishedAt: finishedAt,
		Status: "success", UpstreamRequest: responses.UpstreamRequest{ID: billingID, Source: responses.NewAPIRequestIDHeader,
			IDStatus: "protocol", Forwarding: "forwarded", HTTPStatus: 200},
		CostSnapshot: responses.CostSnapshot{StationID: stationID, StationName: "billing fixture", ConnectionID: connectionID,
			Provider: provider, PanelURL: panelURL, BaseURL: baseURL, AccountIDHash: hex.EncodeToString(identity[:]),
			RemoteGroupID: remoteGroupID, RemoteKeyID: remoteKeyID},
	}
	if err := store.recordCodexRequest(record); err != nil {
		t.Fatal(err)
	}
	if billingStatus != "pending" {
		if _, err := db.Exec(`UPDATE codex_relay_billing SET status = ?, reason = 'authorization_expired' WHERE request_id = ?`, billingStatus, requestID); err != nil {
			t.Fatal(err)
		}
	}
	connection := relayConnection{ID: connectionID, StationID: stationID, Provider: provider, PanelURL: panelURL, BaseURL: baseURL, AccountID: accountID}
	return newAPIBrowserBillingFixture{requestID: requestID, billingID: billingID, remoteKeyID: remoteKeyID,
		apiKey: apiKey, groupID: groupID, connection: connection}
}
