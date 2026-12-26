package relaygauge

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"relaygauge/internal/responses"
)

func TestSaveRelayQuoteRefreshesTimeAndKeepsZero(t *testing.T) {
	parallelDatabaseTest(t)
	_, db := openRelayTestStore(t)
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec("INSERT INTO relay_group_quotes(group_id,multiplier) VALUES(900001,0)"); err != nil {
		t.Fatal(err)
	}
	changed, err := saveRelayQuote(context.Background(), tx, 12, 900001, 0, "manual")
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("equal quote changed")
	}
	changed, err = saveRelayQuote(context.Background(), tx, 12, 900001, .5, "manual")
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("changed quote not recorded")
	}
	var value float64
	if err = tx.QueryRow("SELECT multiplier FROM relay_group_quotes WHERE group_id=900001").Scan(&value); err != nil {
		t.Fatal(err)
	}
	if value != .5 {
		t.Fatalf("value=%v", value)
	}
}

func TestQuoteCheckTransportsAndPausedSyncMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	store, db := openRelayTestStore(t)
	s := newRelayService(store)
	c := seedQuoteConnection(t, store, db)
	setJob := func(status string) {
		t.Helper()
		state, err := json.Marshal(storedRelaySyncJob{ID: "batch", Status: status, Active: []relaySyncStation{{ConnectionID: c.ID}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("UPDATE relay_sync_batch SET state=? WHERE id=1", state); err != nil {
			t.Fatal(err)
		}
	}
	req := quoteRequest{ConnectionID: c.ID}
	check := func(personal bool) quoteOutcome {
		t.Helper()
		out, err := s.startQuote(t.Context(), req, "workspace", personal)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	setJob("running")
	if check(false).Task != nil {
		t.Fatal("full sync must take priority")
	}
	setJob("paused")
	task := check(false).Task
	if task == nil || task.Reason != "periodic" {
		t.Fatalf("paused sync blocked scheduled check: %+v", task)
	}
	if check(false).Task != nil {
		t.Fatal("duplicate check claimed")
	}
	zero := 0.0
	result := quoteResult{ConnectionID: c.ID, TaskID: task.TaskID, AccountID: c.AccountID, OfficialAccountID: "42",
		Groups: []browserRelayGroup{{ID: "remote-group-7", OfficialID: "remote-group-7", Name: "remote name", Multiplier: &zero}}}
	if _, err := s.finishQuote(t.Context(), result, "other"); err == nil {
		t.Fatal("another workspace completed task")
	}
	out, err := s.finishQuote(t.Context(), result, "workspace")
	if err != nil || out.Verified != 1 || out.Changed != 1 {
		t.Fatalf("browser result %+v err %v", out, err)
	}
	if _, err := s.finishQuote(t.Context(), result, "workspace"); err == nil {
		t.Fatal("replayed completion")
	}
	statuses, err := store.quoteStatuses()
	if err != nil || len(statuses) != 1 {
		t.Fatal("missing quote status", err)
	}
	q := statuses[0]
	if q.Ready || q.Personal || q.Due-q.Checked != quoteInterval || q.Cooldown-q.Checked != quoteCooldown || check(false).Task != nil {
		t.Fatalf("schedule after successful check: %+v", q)
	}
	assertGroup := func(want float64) {
		t.Helper()
		var name string
		var value, quote float64
		if err := db.QueryRow("SELECT g.name,g.multiplier,q.multiplier FROM station_groups g JOIN relay_group_quotes q ON q.group_id=g.id WHERE g.station_id=?", c.StationID).Scan(&name, &value, &quote); err != nil || name != "billing group" || value != want || quote != want {
			t.Fatalf("group %q value %v quote %v err %v", name, value, quote, err)
		}
	}
	assertGroup(0)
	req.StationID = c.StationID
	task = check(false).Task
	if task == nil {
		t.Fatal("manual recheck was blocked")
	}
	result.TaskID = task.TaskID
	result.Groups[0].Multiplier = nil
	if out, err = s.finishQuote(t.Context(), result, "workspace"); err != nil || out.Failure != "missing_quote" {
		t.Fatalf("missing quote %+v err %v", out, err)
	}
	if len(out.Missing) != 1 || out.Missing[0] != "billing group" {
		t.Fatalf("missing group not identified: %+v", out)
	}
	assertGroup(0)
	for _, code := range []string{"site_permission_denied", "device_verification_required", "not_ready", "site_timeout"} {
		task = check(false).Task
		if task == nil {
			t.Fatal("manual retry blocked")
		}
		failed := quoteResult{ConnectionID: c.ID, TaskID: task.TaskID, Failure: code}
		out, err = s.finishQuote(t.Context(), failed, "workspace")
		if err != nil || out.Failure != code {
			t.Fatalf("lost %q: %+v, %v", code, out, err)
		}
		statuses, err = store.quoteStatuses()
		if err != nil || statuses[0].Failure != code || statuses[0].Checked != q.Checked {
			t.Fatalf("bad status: %+v, %v", statuses, err)
		}
	}
	sealed, err := store.sealRelayValue("newapi-access", relaySessionIdentity(c), []byte("nap_fixture"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO relay_newapi_access(connection_id,ciphertext,verified_ms) VALUES(?,?,1)", c.ID, sealed); err != nil {
		t.Fatal(err)
	}
	mockPersonal(t, s, func(r *http.Request) (int, string) {
		if r.Method != "GET" {
			t.Errorf("unexpected method %s", r.Method)
		}
		switch r.URL.Path {
		case "/api/user/self":
			return 200, `{"success":true,"data":{"id":42}}`
		case "/api/user/self/groups":
			return 200, `{"success":true,"data":{"remote-group-7":{"ratio":0.035}}}`
		}
		return 0, ""
	})
	if out = check(true); out.Task != nil || out.Verified != 1 || out.Changed != 1 {
		t.Fatalf("server result %+v", out)
	}
	assertGroup(.035)
}

func seedQuoteConnection(t *testing.T, store *store, db *sql.DB) relayConnection {
	t.Helper()
	const provider = browserNewAPIProvider
	const panelURL = "https://newapi-billing-fixture.example"
	const baseURL = panelURL + "/v1"
	accountID := browserAccountID("newapi", "42")
	const remoteGroupID = "remote-group-7"
	const remoteKeyID = "remote-key-9"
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
	connection := relayConnection{ID: connectionID, StationID: stationID, Provider: provider, PanelURL: panelURL, BaseURL: baseURL, AccountID: accountID}
	return connection
}

func TestQuoteResponseEvidenceMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	store, db := openRelayTestStore(t)
	service := newRelayService(store)
	c := seedQuoteConnection(t, store, db)
	identity := relayIdentity(c.Provider, c.PanelURL, c.AccountID)
	var group int64
	if err := db.QueryRow("SELECT id FROM station_groups WHERE station_id=?", c.StationID).Scan(&group); err != nil {
		t.Fatal(err)
	}
	quote, amount := "1", "99"
	now := time.Now().UTC().Add(-time.Minute)
	if _, err := db.Exec(`INSERT INTO relay_quote_checks(connection_id,revision,checked_ms,due_ms,reason) VALUES(?,1,?,?,'sync')`, c.ID, now.Add(-time.Hour).UnixMilli(), now.UnixMilli()+quoteInterval); err != nil {
		t.Fatal(err)
	}
	snap := responses.CostSnapshot{Provider: c.Provider, StationID: c.StationID, ConnectionID: c.ID,
		RemoteGroupID: "remote-group-7", AccountIDHash: hex.EncodeToString(identity[:]), QuoteCapturedAt: now, GroupMultiplier: &quote}
	evidence := responses.QuoteEvidence{Verified: true, StationID: c.StationID, ConnectionID: c.ID, Provider: c.Provider,
		RemoteGroupID: snap.RemoteGroupID, AccountIDHash: snap.AccountIDHash, Basis: responses.AccountGroupRate, Multiplier: "0"}
	check := func() *quoteTask {
		t.Helper()
		out, err := service.startQuote(t.Context(), quoteRequest{ConnectionID: c.ID}, "workspace", false)
		if err != nil {
			t.Fatal(err)
		}
		return out.Task
	}
	count := 0
	send := func(e *responses.QuoteEvidence) {
		t.Helper()
		count++
		if err := store.recordCodexRequest(responses.RequestRecord{ID: fmt.Sprintf("evidence-%d", count), Model: "gpt-5", Protocol: "responses",
			StationID: c.StationID, GroupID: group, StartedAt: now, FinishedAt: now.Add(time.Second), Status: "success",
			CostSnapshot: snap, CostAmount: &amount, CostUnit: "USD", QuoteEvidence: e}); err != nil {
			t.Fatal(err)
		}
	}
	send(nil)
	for _, change := range []func(*responses.QuoteEvidence){
		func(e *responses.QuoteEvidence) { e.Verified = false },
		func(e *responses.QuoteEvidence) { e.StationID++ },
		func(e *responses.QuoteEvidence) { e.ConnectionID++ },
		func(e *responses.QuoteEvidence) { e.Provider = "other" },
		func(e *responses.QuoteEvidence) { e.RemoteGroupID = "other" },
		func(e *responses.QuoteEvidence) { e.AccountIDHash = "other" },
		func(e *responses.QuoteEvidence) { e.Basis = "dynamic" },
		func(e *responses.QuoteEvidence) { e.Basis = "base" },
		func(e *responses.QuoteEvidence) { e.Multiplier = "1.000" },
		func(e *responses.QuoteEvidence) { e.Multiplier = "-1" },
		func(e *responses.QuoteEvidence) { e.Multiplier = "?" },
	} {
		e := evidence
		change(&e)
		send(&e)
	}
	if check() != nil {
		t.Fatal("unrelated or untrusted evidence triggered a check")
	}
	send(&evidence)
	send(&evidence)
	task := check()
	if task == nil || task.Reason != "deviation" || check() != nil {
		t.Fatal("expected one independent check")
	}
	var value float64
	if err := db.QueryRow("SELECT multiplier FROM station_groups WHERE id=?", group).Scan(&value); err != nil || value != 1 {
		t.Fatal("response overwrote quote", err)
	}
	price := 0.5
	out, err := service.finishQuote(t.Context(), quoteResult{ConnectionID: c.ID, TaskID: task.TaskID, AccountID: c.AccountID, OfficialAccountID: "42",
		Groups: []browserRelayGroup{{ID: snap.RemoteGroupID, OfficialID: snap.RemoteGroupID, Name: "group", Multiplier: &price}}}, "workspace")
	if err != nil || out.Changed != 1 {
		t.Fatal("official confirmation failed", err)
	}
	if err := db.QueryRow("SELECT group_multiplier FROM codex_relay_request_costs WHERE request_id=?", fmt.Sprintf("evidence-%d", count)).Scan(&value); err != nil || value != 1 {
		t.Fatal("changed history", err)
	}
	states, err := store.quoteStatuses()
	if err != nil || len(states) != 1 || states[0].Deviation || states[0].Ready || states[0].Cooldown-states[0].Checked != quoteCooldown || states[0].Due-states[0].Checked != quoteInterval {
		t.Fatal("invalid check schedule", err)
	}
	snap.QuoteCapturedAt = time.UnixMilli(states[0].Checked + 1)
	quote = "0.5"
	send(&evidence)
	if check() != nil {
		t.Fatal("cooldown bypassed")
	}
	if _, err := db.Exec("UPDATE relay_quote_checks SET cooldown_ms=0 WHERE connection_id=?", c.ID); err != nil {
		t.Fatal(err)
	}
	if task := check(); task == nil || task.Reason != "deviation" {
		t.Fatal("new hint lost during cooldown")
	}
}
