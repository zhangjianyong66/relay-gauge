package modelcheck

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"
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

func TestQuoteDeviationQueryRunsWithNoComparableBillingMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	_, db := openRelayTestStore(t)
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	deviated, err := quoteDeviation(context.Background(), tx, 0, time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if deviated {
		t.Fatal("empty billing history triggered quote recheck")
	}
}

func TestQuoteDeviationUsesNewestThreeConsecutiveComparableBillsMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	s, db := openRelayTestStore(t)
	groupID := saveCodexFixtureGroup(t, s, "quote-deviation", "gpt-5.4")
	var connectionID int64
	var remoteID string
	if err := db.QueryRow(`SELECT connection_id,remote_id FROM relay_group_bindings WHERE group_id=?`, groupID).
		Scan(&connectionID, &remoteID); err != nil {
		t.Fatal(err)
	}
	var identity []byte
	if err := db.QueryRow(`SELECT identity_hash FROM relay_connections WHERE id=?`, connectionID).Scan(&identity); err != nil {
		t.Fatal(err)
	}
	accountHash := hex.EncodeToString(identity)
	if _, err := db.Exec(`UPDATE relay_group_quotes SET multiplier=.035 WHERE group_id=?`, groupID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE relay_quote_times SET multiplier=.035 WHERE group_id=?`, groupID); err != nil {
		t.Fatal(err)
	}
	basis, err := json.Marshal(estimateBasis{Version: 2, Quote: strPointer("0.035"),
		InputPrice: "1", OutputPrice: "1", Amount: strPointer("0.001")})
	if err != nil {
		t.Fatal(err)
	}
	var quoteAt time.Time
	if err := db.QueryRow(`SELECT updated_at FROM relay_quote_times WHERE group_id=?`, groupID).Scan(&quoteAt); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 4; i++ {
		id := fmt.Sprintf("quote-deviation-%d", i)
		started := quoteAt.Add(time.Duration(i) * time.Second)
		if _, err := db.Exec(`INSERT INTO codex_relay_requests(id,model,group_id,group_name,started_at,finished_at,status)
 VALUES(?,?,?, ?,?,?,'success')`, id, "gpt-5.4", groupID, "quote-deviation", started, started.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO codex_relay_request_costs(request_id,connection_id,account_id_hash,remote_group_id,
 group_multiplier,quote_captured_at,currency) VALUES(?,?,?,?,.035,?,'USD')`, id, connectionID, accountHash, remoteID, started); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO codex_cache_estimates(request_id,basis,calculated_at) VALUES(?,?,?)`, id, string(basis), started); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO codex_relay_request_details(request_id,protocol,node,input_tokens,output_tokens,total_tokens,cached_tokens)
 VALUES(?,'responses','test',1000,0,1000,0)`, id); err != nil {
			t.Fatal(err)
		}
		billingID := []byte(id)
		if _, err := db.Exec(`INSERT INTO codex_relay_billing(request_id,status,next_at,billing_id,connection_id,account_id_hash,amount,currency)
 VALUES(?,'matched',?, ?,?,?,?,'USD')`, id, started, billingID, connectionID, accountHash, "0.0009"); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want bool) {
		t.Helper()
		tx, err := db.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		got, err := quoteDeviation(context.Background(), tx, connectionID, 0)
		if err != nil || got != want {
			t.Fatalf("quoteDeviation=%v err=%v, want %v", got, err, want)
		}
	}
	check(true)
	// The newest sample changes direction, so the previous same-direction
	// rows must not combine with older billing history.
	if _, err := db.Exec(`UPDATE codex_relay_billing SET amount='0.0012' WHERE request_id='quote-deviation-4'`); err != nil {
		t.Fatal(err)
	}
	check(false)
	// A zero invoice amount is non-comparable and also breaks the streak.
	if _, err := db.Exec(`UPDATE codex_relay_billing SET amount='0' WHERE request_id='quote-deviation-4'`); err != nil {
		t.Fatal(err)
	}
	check(false)
	if _, err := db.Exec(`UPDATE codex_relay_billing SET amount='0.00098' WHERE request_id='quote-deviation-4'`); err != nil {
		t.Fatal(err)
	}
	check(false)
	if _, err := db.Exec(`UPDATE codex_relay_billing SET amount='0.0009' WHERE request_id='quote-deviation-4'`); err != nil {
		t.Fatal(err)
	}
	check(true)
}

func strPointer(value string) *string { return &value }

func TestQuoteCheckTransportsAndPausedSyncMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	store, db := openRelayTestStore(t)
	s := newRelayService(store)
	f := seedNewAPIBrowserBillingFixture(t, store, db, "quote-check", "expired", time.Now().UTC())
	c := f.connection
	c.AccountID = browserAccountID("newapi", "42")
	identity := relayIdentity(c.Provider, c.PanelURL, c.AccountID)
	if _, err := db.Exec("UPDATE relay_connections SET account_id=?,identity_hash=? WHERE id=?", c.AccountID, identity[:], c.ID); err != nil {
		t.Fatal(err)
	}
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
