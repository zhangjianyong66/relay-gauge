package relaygauge

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"relaygauge/internal/relaytransport"
	"relaygauge/internal/responses"
)

func TestCodexRequestSecondaryFailuresMySQL(t *testing.T) {
	check := func(t *testing.T, event, phase string, request func() int, status int) {
		t.Helper()
		previous := slog.Default()
		var output bytes.Buffer
		slog.SetDefault(slog.New(slog.NewJSONHandler(&output, nil)))
		defer slog.SetDefault(previous)
		if code := request(); code != status {
			t.Fatalf("unexpected business status %d", code)
		}
		var warning, completed string
		for _, line := range bytes.Split(bytes.TrimSpace(output.Bytes()), []byte{'\n'}) {
			var fields map[string]any
			if err := json.Unmarshal(line, &fields); err != nil {
				t.Fatal(err)
			}
			switch fields["event"] {
			case "codex.request_record_write_failed":
				t.Error("secondary failure reported as a snapshot failure")
			case "codex.request_completed":
				completed, _ = fields["request_id"].(string)
			case event:
				warning, _ = fields["request_id"].(string)
				if fields["storage_phase"] != phase || fields["error_type"] == nil || fields["error"] != nil {
					t.Error("missing diagnostic metadata or exposed raw error")
				}
				if phase == "notify_quality_paused" && (fields["mysql_code"] == nil || fields["sqlstate"] == nil) {
					t.Error("missing MySQL metadata")
				}
			}
		}
		if warning == "" || warning != completed {
			t.Fatalf("missing correlated %s", event)
		}
	}
	t.Run("selection", func(t *testing.T) {
		entry, database := openRelayTestStore(t)
		if _, err := database.Exec(`DELETE FROM pelican_trigger_settings`); err != nil {
			t.Fatal(err)
		}
		check(t, "codex.pelican_submit_failed", "pelican_channel_selected", func() int {
			return pelicanBusinessRequest(entry, detectionTarget{1, 1, qualityModel}, true, func() int { return 400 })
		}, 400)
	})
	t.Run("pause", func(t *testing.T) {
		database := newTestDatabase(t)
		enrollTestDatabase(t, database, bytes.Repeat([]byte{73}, 32))
		if _, err := database.Exec(`CREATE TABLE codex_quality_pauses (model VARCHAR(255) PRIMARY KEY, source_id BIGINT CHECK (source_id<0))`); err != nil {
			t.Fatal(err)
		}
		entry := secondRelayTestStore(t, database)
		group := saveCodexFixtureGroup(t, entry, "primary", qualityModel)
		saveCodexRoutePassingWork(t, entry, database, group, qualityModel)
		if err := entry.saveCodexModelRoute(qualityModel, group); err != nil {
			t.Fatal(err)
		}
		work := saveCodexRouteTestWork(t, database, group, qualityModel, "2026-12-08T01:00:00Z")
		if err := entry.saveDetectionJudgment(work, "fail"); err != nil {
			t.Fatal(err)
		}
		post := qualityRelay(t, entry, func(string) { t.Error("paused request reached upstream") })
		check(t, "codex.quality_notification_failed", "notify_quality_paused", func() int { return post().Code }, 503)
	})
}

func TestCodexRequestDetailsLegacySchemaMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := bytes.Repeat([]byte{73}, 32)
	target := enrollTestDatabase(t, db, key)
	if _, err := db.Exec(`CREATE TABLE codex_relay_requests (
		id VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY,
		model TEXT NOT NULL,
		group_id BIGINT NULL,
		group_name TEXT NOT NULL,
		started_at DATETIME(6) NOT NULL,
		finished_at DATETIME(6) NULL,
		status ENUM('running', 'success', 'error', 'disconnected') NOT NULL,
		error TEXT NULL,
		KEY codex_relay_requests_started (started_at),
		KEY codex_relay_requests_status (status, started_at)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`); err != nil {
		t.Fatal(err)
	}
	writeLegacy := func(id string) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO codex_relay_requests
			(id, model, group_id, group_name, started_at, finished_at, status)
			VALUES (?, 'gpt-5.4', 55, '旧线路', '2026-12-01 00:00:00.000001', '2026-12-01 00:00:07.000001', 'success')`, id); err != nil {
			t.Fatal(err)
		}
	}
	writeLegacy("before-upgrade")
	s, err := startTestStore(t, db, target, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	writeLegacy("during-upgrade")
	started := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	unmatched := responses.RequestRecord{ID: "unmatched", Protocol: "responses", Model: "gpt-5.4",
		StartedAt: started, FinishedAt: started.Add(time.Second), Status: "error", Error: "模型未配置中转分组。", ReasoningCaptured: true}
	if err := s.recordCodexRequest(unmatched); err != nil {
		t.Fatal(err)
	}
	var status, reason string
	if err := db.QueryRow(`SELECT status, error FROM codex_relay_requests WHERE id = ?`, unmatched.ID).Scan(&status, &reason); err != nil ||
		status != "error" || reason != unmatched.Error {
		t.Fatalf("legacy read of new request = %q, %q, error %v", status, reason, err)
	}

	second, err := startTestStore(t, db, target, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(second.close)
	items, err := second.listCodexRequests()
	if err != nil || len(items) != 3 {
		t.Fatalf("list requests after legacy upgrade: got %d rows, error %v", len(items), err)
	}
	if item := items[0]; item.ID != unmatched.ID || item.Protocol == nil || *item.Protocol != "responses" ||
		item.Node == nil || *item.Node != s.node || item.StationID != nil || item.StationName != nil || item.GroupID != 0 ||
		item.Error != unmatched.Error || item.FirstByteAt != nil || item.FirstByteMS != nil || item.OutputTPS != nil ||
		!item.ReasoningEffortRecorded || item.ReasoningEffort != nil {
		t.Fatalf("unmatched request = %+v", item)
	}
	if hostname, err := os.Hostname(); err == nil && hostname != "" && (s.node != hostname || second.node != hostname) {
		t.Fatalf("node names = %q and %q, want %q", s.node, second.node, hostname)
	}
	if s.instanceID == second.instanceID {
		t.Fatal("two stores share an instance identifier")
	}
	for _, item := range items[1:] {
		if item.Protocol != nil || item.Node != nil || item.StationID != nil || item.StationName != nil || item.GroupID != 55 ||
			item.GroupName != "旧线路" || item.DurationMS == nil || *item.DurationMS != 7000 ||
			item.ReasoningEffortRecorded || item.ReasoningEffort != nil ||
			item.FirstByteMS != nil || item.OutputTPS != nil || item.InputTokens != nil || item.OutputTokens != nil ||
			item.TotalTokens != nil || item.CachedTokens != nil || item.CostAmount != nil || item.CostUnit != nil {
			t.Fatalf("legacy request = %+v", item)
		}
		data, err := json.Marshal(item)
		if err != nil || !bytes.Contains(data, []byte(`"protocol":null`)) || bytes.Contains(data, []byte(`"station_id":`)) {
			t.Fatalf("legacy request JSON = %q, error %v", data, err)
		}
	}
}

func TestCodexRequestAttemptAuditMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	s, db := openRelayTestStore(t)
	started := time.Now().UTC()
	for _, id := range []string{"attempt-audit-1", "attempt-audit-2"} {
		record := responses.RequestRecord{
			ID: id, Protocol: "responses", Model: "gpt-6.3-astra",
			StartedAt: started, FinishedAt: started.Add(time.Second), Status: "success",
			RetryGroup: "sha256:fixture", RetryAttempt: 1, ToolCallCount: 2, ToolResultCount: 2,
			ContinuityStatus: "replayed_tool_history", FailureKind: "success",
		}
		if err := s.recordCodexRequest(record); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.recordCodexRequest(responses.RequestRecord{
		ID: "attempt-audit-2", Protocol: "responses", Model: "gpt-6.3-astra",
		StartedAt: started, FinishedAt: started.Add(time.Second), Status: "success",
		RetryGroup: "sha256:fixture", RetryAttempt: 1, ToolCallCount: 2, ToolResultCount: 2,
		ContinuityStatus: "replayed_tool_history", FailureKind: "success",
	}); err != nil {
		t.Fatal(err)
	}
	var group, status string
	var attempt, calls, results int
	if err := db.QueryRow(`SELECT retry_group, retry_attempt, tool_call_count, tool_result_count, continuity_status
		FROM codex_relay_request_attempts WHERE request_id='attempt-audit-1'`).Scan(&group, &attempt, &calls, &results, &status); err != nil {
		t.Fatal(err)
	}
	if group != "sha256:fixture" || attempt != 1 || calls != 2 || results != 2 || status != "replayed_tool_history" {
		t.Fatalf("attempt audit = group %q attempt %d calls %d results %d status %q", group, attempt, calls, results, status)
	}
	if err := db.QueryRow(`SELECT retry_attempt FROM codex_relay_request_attempts WHERE request_id='attempt-audit-2'`).Scan(&attempt); err != nil || attempt != 2 {
		t.Fatalf("second retry attempt = %d, error %v", attempt, err)
	}
	var attemptCount int
	if err := db.QueryRow(`SELECT attempt_count FROM codex_relay_request_attempt_groups WHERE retry_group='sha256:fixture'`).Scan(&attemptCount); err != nil || attemptCount != 2 {
		t.Fatalf("retry group count = %d, error %v", attemptCount, err)
	}
	items, err := s.listCodexRequests()
	if err != nil || len(items) != 2 {
		t.Fatalf("list request attempts = %d, error %v", len(items), err)
	}
	for _, item := range items {
		if item.RetryGroup == nil || *item.RetryGroup != group || item.RetryAttempt < 1 || item.RetryAttempt > 2 ||
			item.ToolCallCount != 2 || item.ToolResultCount != 2 || item.ContinuityStatus != status || item.FailureKind != "success" {
			t.Fatalf("request audit view = %+v", item)
		}
	}
}

func TestCodexRequestAttemptAuditConcurrentMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	s, db := openRelayTestStore(t)
	const attempts = 8
	started := time.Now().UTC()
	errCh := make(chan error, attempts)
	var wg sync.WaitGroup
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			errCh <- s.recordCodexRequest(responses.RequestRecord{
				ID: fmt.Sprintf("concurrent-attempt-%d", index), Protocol: "responses", Model: "gpt-6.3-astra",
				StartedAt: started, FinishedAt: started.Add(time.Second), Status: "success",
				RetryGroup: "sha256:concurrent-fixture", RetryAttempt: 1,
				ContinuityStatus: "complete", FailureKind: "success",
			})
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatal(err)
		}
	}
	var count, distinct, highest int
	if err := db.QueryRow(`SELECT COUNT(*), COUNT(DISTINCT retry_attempt), MAX(retry_attempt)
		FROM codex_relay_request_attempts WHERE retry_group='sha256:concurrent-fixture'`).Scan(&count, &distinct, &highest); err != nil {
		t.Fatal(err)
	}
	if count != attempts || distinct != attempts || highest != attempts {
		t.Fatalf("concurrent retry audit count/distinct/highest = %d/%d/%d, want %d/%d/%d", count, distinct, highest, attempts, attempts, attempts)
	}
	var groupCount int
	if err := db.QueryRow(`SELECT attempt_count FROM codex_relay_request_attempt_groups WHERE retry_group='sha256:concurrent-fixture'`).Scan(&groupCount); err != nil || groupCount != attempts {
		t.Fatalf("concurrent retry group count = %d, error %v", groupCount, err)
	}
}

// Both deployed station snapshots and early request-detail snapshots share the request ID.
func TestCodexRequestStationSnapshotCompatibilityMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	s, db := openRelayTestStore(t)
	if _, err := db.Exec(`INSERT INTO codex_relay_requests (id, model, group_name, started_at, status) VALUES
		('overview', 'gpt-5', 'Original', UTC_TIMESTAMP(6), 'success'),
		('details', 'gpt-5', 'Original', UTC_TIMESTAMP(6), 'success')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO codex_relay_request_stations (request_id, station_id, station_name)
		VALUES ('overview', 41, 'Overview station')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO codex_relay_request_details (request_id, protocol, node, station_id, station_name, output_tokens)
		VALUES ('details', 'responses', 'node', 72, 'Details station', 0)`); err != nil {
		t.Fatal(err)
	}
	items, err := s.listCodexRequests()
	if err != nil || len(items) != 2 {
		t.Fatalf("read both snapshots: rows=%d, error=%v", len(items), err)
	}
	for _, item := range items {
		wantID, wantName := int64(41), "Overview station"
		if item.ID == "details" {
			wantID, wantName = 72, "Details station"
			if item.OutputTokens == nil || *item.OutputTokens != 0 {
				t.Fatal("lost known zero output in historical detail")
			}
		} else if item.OutputTokens != nil {
			t.Fatal("older overview record unexpectedly reports usage")
		}
		if item.StationID == nil || *item.StationID != wantID || item.StationName == nil || *item.StationName != wantName {
			t.Fatalf("incorrect station snapshot for %s", item.ID)
		}
	}
}

func TestCodexRequestBillingReadModelMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	s, db := openRelayTestStore(t)
	started := time.Date(2026, 12, 15, 1, 0, 0, 0, time.UTC)
	if _, err := db.Exec(`INSERT INTO codex_relay_requests (id, model, group_name, started_at, finished_at, status)
		VALUES ('historical-billing', 'gpt-5.4', 'Old group', ?, ?, 'success')`, started, started.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var input, output int64 = 100_000, 10_000
	quote := "0.8"
	newRequest := func(id string, cost string) {
		t.Helper()
		record := responses.RequestRecord{
			ID: id, Protocol: "responses", Model: "gpt-5.4", StationID: 7, StationName: "Billing station",
			GroupID: 9, GroupName: "Billing group", StartedAt: started.Add(time.Minute),
			FinishedAt: started.Add(time.Minute + time.Second), Status: "success",
			InputTokens: &input, OutputTokens: &output, CostUnit: "USD",
			UpstreamRequest: responses.UpstreamRequest{ID: "upstream-" + id, Source: "X-Oneapi-Request-Id", IDStatus: "protocol", Forwarding: "forwarded"},
			CostSnapshot: responses.CostSnapshot{StationID: 7, ConnectionID: 11, Provider: "newapi", AccountIDHash: "account-hash",
				RemoteKeyID: "42", GroupMultiplier: &quote, Currency: "USD", InputPricePerMillion: "2.5",
				OutputPricePerMillion: "15", PriceVersion: "2026-12-11"},
		}
		if cost != "" {
			record.CostAmount = &cost
		}
		if err := s.recordCodexRequest(record); err != nil {
			t.Fatal(err)
		}
	}
	newRequest("pending-billing", "0.29")
	newRequest("matched-zero-billing", "0.99")
	obtainedAt := "2026-12-15 01:02:03.000000"
	if _, err := db.Exec(`UPDATE codex_relay_billing SET status = 'matched', raw_amount = '0', raw_unit = 'quota', amount = '0', currency = 'USD'
		WHERE request_id = 'matched-zero-billing'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE codex_relay_billing_metadata SET detail_id = 'bill-row-77', quota_per_unit = '500000', obtained_at = ?
		WHERE request_id = 'matched-zero-billing'`, obtainedAt); err != nil {
		t.Fatal(err)
	}

	items, err := s.listCodexRequests()
	if err != nil {
		t.Fatal(err)
	}
	byID := make(map[string]codexRelayRequestView, len(items))
	for _, item := range items {
		byID[item.ID] = item
	}
	if len(byID) != 3 {
		t.Fatalf("request count = %d, want 3", len(byID))
	}
	var old, pending, matched struct {
		Status       string  `json:"status"`
		Reason       *string `json:"reason"`
		Provider     *string `json:"provider"`
		RequestID    *string `json:"request_id"`
		DetailID     *string `json:"detail_id"`
		RawAmount    *string `json:"raw_amount"`
		RawUnit      *string `json:"raw_unit"`
		Quota        *string `json:"quota"`
		QuotaPerUnit *string `json:"quota_per_unit"`
		Amount       *string `json:"amount"`
		Currency     *string `json:"currency"`
		BillingType  *string `json:"billing_type"`
		ObtainedAt   *string `json:"obtained_at"`
	}
	decodeBilling := func(item codexRelayRequestView, out any) {
		t.Helper()
		data, err := json.Marshal(item.Billing)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, out); err != nil {
			t.Fatal(err)
		}
	}
	decodeBilling(byID["historical-billing"], &old)
	decodeBilling(byID["pending-billing"], &pending)
	decodeBilling(byID["matched-zero-billing"], &matched)
	if old.Status != "historical_uncollected" {
		t.Fatalf("old request billing = %+v", old)
	}
	if pending.Status != "pending" || pending.Provider == nil || *pending.Provider != "newapi" || pending.Amount != nil {
		t.Fatalf("pending request billing = %+v", pending)
	}
	if matched.Status != "matched" || matched.RawAmount == nil || *matched.RawAmount != "0" ||
		matched.RawUnit == nil || *matched.RawUnit != "quota" || matched.Quota == nil || *matched.Quota != "0" ||
		matched.QuotaPerUnit == nil || *matched.QuotaPerUnit != "500000" || matched.Amount == nil || *matched.Amount != "0" ||
		matched.Currency == nil || *matched.Currency != "USD" || matched.ObtainedAt == nil ||
		matched.RequestID == nil || *matched.RequestID != "upstream-matched-zero-billing" ||
		matched.DetailID == nil || *matched.DetailID != "bill-row-77" {
		t.Fatalf("matched request billing = %+v", matched)
	}
	if !byID["matched-zero-billing"].Comparable || byID["matched-zero-billing"].ExcludedReason != nil {
		t.Fatalf("zero matched bill should be comparable against positive standard cost: %+v", byID["matched-zero-billing"])
	}
}

func TestCodexRequestDetailsSnapshotAndRetryMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	s, db := openRelayTestStore(t)
	const model = "gpt-6.3-astra"
	group := saveCodexFixtureGroup(t, s, "original", model)
	replacement := saveCodexFixtureGroup(t, s, "replacement", model)
	saveCodexRoutePassingWork(t, s, db, group, model)
	saveCodexRoutePassingWork(t, s, db, replacement, model)
	key, _, err := s.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.saveCodexModelRoute(model, group); err != nil {
		t.Fatal(err)
	}
	upstream, err := s.responsesUpstream(key, model)
	if err != nil || upstream.StationID == 0 || upstream.StationName != "original" || upstream.GroupID != group || upstream.GroupName != "original" {
		t.Fatalf("original route snapshot = station %d %q, group %d %q, error %v",
			upstream.StationID, upstream.StationName, upstream.GroupID, upstream.GroupName, err)
	}
	started := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	requestedEffort := "low"
	running := responses.RequestRecord{ID: "the-request", Protocol: "responses", Model: model, StartedAt: started, Status: "running",
		StationID: upstream.StationID, StationName: upstream.StationName, GroupID: upstream.GroupID, GroupName: upstream.GroupName,
		ReasoningEffort: &requestedEffort, ReasoningCaptured: true}
	if err := s.recordCodexRequest(running); err != nil {
		t.Fatal(err)
	}
	items, err := s.listCodexRequests()
	if err != nil || len(items) != 1 || items[0].Status != "running" || items[0].FinishedAt != nil ||
		items[0].DurationMS != nil || items[0].FirstByteMS != nil || items[0].OutputTokens != nil || items[0].OutputTPS != nil ||
		!items[0].ReasoningEffortRecorded || items[0].ReasoningEffort == nil || *items[0].ReasoningEffort != "low" {
		t.Fatalf("list running request: %v, error %v", items, err)
	}
	var legacyID int64
	var legacyName string
	if err := db.QueryRow(`SELECT station_id, station_name FROM codex_relay_request_stations
		WHERE request_id = ?`, running.ID).Scan(&legacyID, &legacyName); err != nil ||
		legacyID != upstream.StationID || legacyName != upstream.StationName {
		t.Fatalf("old overview reader got station %d %q, error %v", legacyID, legacyName, err)
	}
	firstByte := running
	firstByte.FirstByteAt = started.Add(123456 * time.Microsecond)
	if err := s.recordCodexRequest(firstByte); err != nil {
		t.Fatal(err)
	}
	items, err = s.listCodexRequests()
	if err != nil || len(items) != 1 || items[0].Status != "running" || items[0].DurationMS != nil ||
		items[0].FirstByteMS != nil {
		t.Fatalf("running request unexpectedly persisted first-byte progress: %v, error %v", items, err)
	}
	lastOutputAt := started.Add(2 * time.Second)
	liveUpdate := firstByte
	liveUpdate.ReceivedBytes = 123
	liveUpdate.LastOutputAt = lastOutputAt
	if err := s.recordCodexRequest(liveUpdate); err != nil {
		t.Fatal(err)
	}
	items, err = s.listCodexRequests()
	var liveRows int
	if err == nil {
		err = db.QueryRow(`SELECT COUNT(*) FROM codex_relay_request_live_metrics WHERE request_id = ?`, running.ID).Scan(&liveRows)
	}
	if err != nil || len(items) != 1 || items[0].ReceivedBytes != 0 || items[0].LastOutputAt != nil || liveRows != 0 {
		t.Fatalf("running progress reached persistent storage: item %+v, live rows %d, error %v", items, liveRows, err)
	}
	if err := s.saveCodexModelRoute(model, replacement); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE stations SET name = 'renamed-station' WHERE id = ?`, upstream.StationID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE station_groups SET name = 'renamed-group' WHERE id = ?`, group); err != nil {
		t.Fatal(err)
	}

	var input, output, cached int64 = 25, 100, 0
	amount, free := "1.234567890123456789e-12", "0.00"
	finished := firstByte
	finished.Status = "success"
	finished.FinishedAt = started.Add(7 * time.Second)
	finished.InputTokens, finished.OutputTokens, finished.CachedTokens = &input, &output, &cached
	finished.CostAmount, finished.CostUnit = &amount, "CNY"
	zeroOutput := finished
	zeroOutput.ID = "zero-output"
	zeroOutput.StartedAt = started.Add(time.Minute)
	zeroOutput.FinishedAt = zeroOutput.StartedAt.Add(time.Nanosecond + time.Microsecond)
	zeroOutput.FirstByteAt = zeroOutput.StartedAt
	zeroOutput.OutputTokens, zeroOutput.TotalTokens = &cached, &input
	zeroOutput.CostAmount, zeroOutput.CostUnit = &free, ""
	noValidDuration := zeroOutput
	noValidDuration.ID = "instant"
	noValidDuration.StartedAt = started.Add(2 * time.Minute)
	noValidDuration.FinishedAt = noValidDuration.StartedAt
	noValidDuration.FirstByteAt = time.Time{}
	for _, record := range []responses.RequestRecord{finished, finished, running, zeroOutput, noValidDuration} {
		if err := s.recordCodexRequest(record); err != nil {
			t.Fatal(err)
		}
	}
	items, err = s.listCodexRequests()
	if err != nil || len(items) != 3 {
		t.Fatalf("list requests after retries: got %d rows, error %v", len(items), err)
	}
	item := items[2]
	if item.ID != running.ID || item.Status != "success" || item.StationID == nil || *item.StationID != upstream.StationID ||
		item.StationName == nil || *item.StationName != "original" || item.GroupID != group || item.GroupName != "original" ||
		item.FirstByteAt == nil || *item.FirstByteAt != "2026-12-03T00:00:00.123456Z" || item.FirstByteMS == nil || *item.FirstByteMS != 123.456 ||
		item.DurationMS == nil || *item.DurationMS != 7000 || item.OutputTPS == nil || math.Abs(*item.OutputTPS-100.0/7) > 1e-9 ||
		item.InputTokens == nil || *item.InputTokens != input || item.OutputTokens == nil || *item.OutputTokens != output ||
		item.CachedTokens == nil || *item.CachedTokens != 0 || item.TotalTokens != nil ||
		item.CostAmount == nil || *item.CostAmount != amount || item.CostUnit == nil || *item.CostUnit != "CNY" {
		t.Fatalf("completed request = %+v", item)
	}
	if item := items[1]; item.ID != zeroOutput.ID || item.OutputTPS == nil || *item.OutputTPS != 0 || item.TotalTokens == nil || *item.TotalTokens != input ||
		item.FirstByteMS == nil || *item.FirstByteMS != 0 || item.CostAmount == nil || *item.CostAmount != free || item.CostUnit != nil {
		t.Fatalf("zero output or cost = %+v", item)
	}
	if item := items[0]; item.ID != noValidDuration.ID || item.OutputTPS != nil || item.FirstByteMS != nil {
		t.Fatalf("throughput without positive duration = %+v", item)
	}
}

func TestCodexRequestEgressSnapshotMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	s, db := openRelayTestStore(t)
	const model = "gpt-6.3-astra"
	group := saveCodexFixtureGroup(t, s, "egress", model)
	saveCodexRoutePassingWork(t, s, db, group, model)
	key, _, err := s.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.saveCodexModelRoute(model, group); err != nil {
		t.Fatal(err)
	}
	direct, err := s.responsesUpstream(key, model)
	if err != nil || direct.EgressMode != "direct" || direct.ProxyNodeID != "" {
		t.Fatalf("direct route snapshot = mode %q, proxy %q, error %v", direct.EgressMode, direct.ProxyNodeID, err)
	}
	started := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	writeRequest := func(id string, upstream responses.Upstream, at time.Time) {
		t.Helper()
		record := responses.RequestRecord{ID: id, Protocol: "responses", Model: model,
			StationID: upstream.StationID, StationName: upstream.StationName, GroupID: upstream.GroupID, GroupName: upstream.GroupName,
			EgressMode: upstream.EgressMode, ProxyNodeID: upstream.ProxyNodeID, ProxyName: upstream.ProxyName,
			StartedAt: at, FinishedAt: at.Add(time.Second), Status: "success"}
		if err := s.recordCodexRequest(record); err != nil {
			t.Fatal(err)
		}
	}
	writeRequest("direct-egress", direct, started)

	proxyID := strings.Repeat("a", 64)
	if _, err := db.Exec(`INSERT INTO proxy_nodes (id, node_id, source_type, name, type, server, port, proxy_url)
		VALUES (?, ?, 'external', '我的代理', 'http-external', '127.0.0.1', 8080, 'http://127.0.0.1:8080')`, proxyID, s.nodeID); err != nil {
		t.Fatal(err)
	}
	if err := s.configureEgress(egressInput{StationID: direct.StationID, Mode: "fixed", ProxyID: proxyID}); err != nil {
		t.Fatal(err)
	}
	proxied, err := s.responsesUpstream(key, model)
	if err != nil || proxied.EgressMode != "proxy" || proxied.ProxyNodeID != proxyID || proxied.ProxyName != "我的代理" {
		t.Fatalf("proxy route snapshot = mode %q, id %q, name %q, error %v",
			proxied.EgressMode, proxied.ProxyNodeID, proxied.ProxyName, err)
	}
	if err := s.recordCodexRequest(responses.RequestRecord{
		ID: "proxy-egress", StartedAt: started.Add(time.Second), Status: "running", EgressMode: "pending",
	}); err != nil {
		t.Fatal(err)
	}
	writeRequest("proxy-egress", proxied, started.Add(time.Second))
	if _, err := db.Exec(`UPDATE proxy_nodes SET available = FALSE WHERE id = ?`, proxyID); err != nil {
		t.Fatal(err)
	}
	unavailable, err := s.responsesUpstream(key, model)
	if !errors.Is(err, relaytransport.ErrProxyUnavailable) || unavailable.EgressMode != "proxy" || unavailable.ProxyName != "我的代理" {
		t.Fatalf("unavailable proxy snapshot = mode %q, name %q, error %v", unavailable.EgressMode, unavailable.ProxyName, err)
	}

	if err := s.recordCodexRequest(responses.RequestRecord{
		ID: "failed-egress", Model: model, Status: "error", StartedAt: started, FinishedAt: started.Add(time.Second),
		EgressMode: unavailable.EgressMode, ProxyNodeID: unavailable.ProxyNodeID, ProxyName: unavailable.ProxyName,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE proxy_nodes SET name = '已改名' WHERE id = ?`, proxyID); err != nil {
		t.Fatal(err)
	}
	// Replaying a terminal record cannot change its original route.
	writeRequest("proxy-egress", direct, started.Add(time.Second))
	items, err := s.listCodexRequests()
	if err != nil || len(items) != 3 {
		t.Fatalf("read egress history: rows=%d, error=%v", len(items), err)
	}
	byID := make(map[string]codexRelayRequestView, len(items))
	for _, item := range items {
		byID[item.ID] = item
	}
	if byID["failed-egress"].ProxyName == nil || *byID["failed-egress"].ProxyName != "我的代理" ||
		byID["direct-egress"].EgressMode != "direct" || byID["direct-egress"].ProxyName != nil ||
		byID["proxy-egress"].EgressMode != "proxy" || byID["proxy-egress"].ProxyName == nil || *byID["proxy-egress"].ProxyName != "我的代理" ||
		byID["proxy-egress"].ProxyNodeID == nil || *byID["proxy-egress"].ProxyNodeID != proxyID {
		t.Fatalf("stored egress snapshots = %+v", byID)
	}
}

func TestCodexRequestDetailsWriteIsAtomicMySQL(t *testing.T) {
	s, db := openRelayTestStore(t)
	started := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	record := responses.RequestRecord{ID: "atomic-request", Protocol: strings.Repeat("x", 33), Model: "gpt-5.4",
		StartedAt: started, Status: "running"}
	if err := s.recordCodexRequest(record); err == nil {
		t.Fatal("a request with invalid details was accepted")
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM codex_relay_requests WHERE id = ?`, record.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("base table has %d rows for failed write, error %v", count, err)
	}
}

// The lock belongs to the processing connection. A replayed running update and a
// failed final write must both leave the live count correct.
func TestCodexRequestProcessingLockMySQL(t *testing.T) {
	s, db := openRelayTestStore(t)
	observer := &store{db: db}
	rec := responses.RequestRecord{ID: "processing-lock", Protocol: "responses", StartedAt: time.Now().UTC(), Status: "running"}
	check := func(want int64) {
		t.Helper()
		overview, err := observer.codexOverview(t.Context(), "", time.Now())
		if err != nil || overview.Active != want {
			t.Fatalf("active requests after %s: got %d, want %d, err %v", rec.ID, overview.Active, want, err)
		}
	}
	write := func() {
		t.Helper()
		if err := s.recordCodexRequest(rec); err != nil {
			t.Fatal(err)
		}
	}
	write()
	check(1)
	rec.Model = "gpt-5"
	write()
	write()
	rec.FinishedAt, rec.Status = time.Now().UTC(), "error"
	write()
	check(0)
	items, err := s.listCodexRequests()
	if err != nil || len(items) != 1 || items[0].Model != rec.Model {
		t.Fatalf("model after routing: %+v, %v", items, err)
	}
	rec.Status, rec.FinishedAt = "running", time.Time{}
	write()
	check(0)
	rec.ID = "failed-final-write"
	write()
	check(1)
	rec.Status, rec.FinishedAt, rec.Protocol = "success", time.Now().UTC(), strings.Repeat("x", 33)
	if err := s.recordCodexRequest(rec); err == nil {
		t.Fatal("expected final write to fail")
	} else if !strings.Contains(err.Error(), "phase=write_terminal_snapshot") ||
		!strings.Contains(err.Error(), "phase=write_request_details") {
		t.Fatalf("terminal write error lacks storage phase: %v", err)
	}
	check(0)
	rec.ID, rec.Status, rec.FinishedAt, rec.Protocol = "interrupted", "running", time.Time{}, "responses"
	write()
	check(1)
	s.close()
	waitForRequestUnlock(t, db, rec.ID)
	check(0)
}

// Closing the client socket returns before MySQL has necessarily processed
// the disconnect. Observe the lock without taking it or changing its owner.
func waitForRequestUnlock(t *testing.T, db *sql.DB, requestID string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	for {
		var released bool
		err := db.QueryRowContext(ctx, "SELECT IS_FREE_LOCK(CONCAT(?, LEFT(SHA2(?, 256), 40)))",
			codexRequestLockPrefix, requestID).Scan(&released)
		if err != nil {
			t.Fatalf("waiting for request %q lock release: %v", requestID, err)
		}
		if released {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestCodexRequestDetailsSnapshotRetryMySQL(t *testing.T) {
	db := newTestDatabase(t)
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "CREATE TABLE snapshot_retry(id INT PRIMARY KEY) ENGINE=InnoDB"); err != nil {
		t.Fatal(err)
	}
	attempts := 0
	err = requestSnapshotTransaction(ctx, conn, func(ctx context.Context, tx *sql.Tx) error {
		attempts++
		if _, err := tx.ExecContext(ctx, "INSERT INTO snapshot_retry VALUES (1)"); err != nil {
			return err
		}
		if attempts == 1 {
			return fmt.Errorf("station: %w", &mysql.MySQLError{Number: 1412})
		}
		return nil
	})
	if err != nil || attempts != 2 {
		t.Fatalf("attempts=%d err=%v", attempts, err)
	}
	attempts = 0
	err = requestSnapshotTransaction(ctx, conn, func(context.Context, *sql.Tx) error { attempts++; return &mysql.MySQLError{Number: 1062} })
	if err == nil || attempts != 1 {
		t.Fatalf("attempts=%d err=%v", attempts, err)
	}
}
