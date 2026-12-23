package modelcheck

import (
	"bytes"
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"

	"modelcheck/internal/openai"
)

func TestRunResultRequiresOwnerAndRunningStatusMySQL(t *testing.T) {
	db := newTestDatabase(t)
	masterKey := bytes.Repeat([]byte{29}, 32)
	target := enrollTestDatabase(t, db, masterKey)
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		<-t.Context().Done()
	}))
	t.Cleanup(upstream.Close)
	owner, err := startTestStore(t, db, target, masterKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(owner.close)
	other, err := startTestStore(t, db, target, masterKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(other.close)
	station, err := owner.saveStation(StationInput{
		Name: "生成测试", BaseURL: upstream.URL, Model: "gpt-5-mini", APIKey: "test-key",
	})
	if err != nil {
		t.Fatal(err)
	}
	ids, err := owner.startRuns([]int64{station.(stationView).ID})
	if err != nil || len(ids) != 1 {
		t.Fatalf("start run = %v, %v", ids, err)
	}
	runID := ids[0]
	assertRun := func(wantStatus string, wantError sql.NullString) {
		t.Helper()
		var instance, status string
		var message, html sql.NullString
		if err := db.QueryRow(`SELECT run_owners.instance_id, runs.status, runs.error, runs.html
			FROM runs JOIN run_owners ON run_owners.run_id = runs.id WHERE runs.id = ?`, runID).
			Scan(&instance, &status, &message, &html); err != nil {
			t.Fatal(err)
		}
		if instance != owner.instanceID || status != wantStatus || message != wantError || html.Valid {
			t.Fatalf("run = owner %q, status %q, error %+v, HTML %+v", instance, status, message, html)
		}
	}
	if err := other.writeRun(runID, "success", "foreign result", nil, openai.Metrics{}); err != nil {
		t.Fatal(err)
	}
	assertRun("running", sql.NullString{})
	if err := owner.transaction(func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "SELECT * FROM missing_generation_test_table")
		return err
	}); err == nil {
		t.Fatal("expected a MySQL statement error while the work session remained alive")
	}
	select {
	case <-owner.lost():
		t.Fatal("a MySQL statement error was mistaken for session loss")
	default:
	}
	assertRun("running", sql.NullString{})
	if err := owner.writeRun(runID, "error", nil, stoppedMessage, openai.Metrics{}); err != nil {
		t.Fatal(err)
	}
	assertRun("error", sql.NullString{String: stoppedMessage, Valid: true})
	retry, err := other.startRuns([]int64{station.(stationView).ID})
	if err != nil || len(retry) != 1 || retry[0] <= runID {
		t.Fatalf("retry run %d returned %v, %v", runID, retry, err)
	}
	if err := other.writeRun(retry[0], "success", "new result", nil, openai.Metrics{}); err != nil {
		t.Fatal(err)
	}
	if err := owner.writeRun(runID, "success", "late result", nil, openai.Metrics{}); err != nil {
		t.Fatal(err)
	}
	assertRun("error", sql.NullString{String: stoppedMessage, Valid: true})
	if html, err := other.preview(retry[0]); err != nil || html != "new result" {
		t.Fatalf("retry %d preview = %q, %v", retry[0], html, err)
	}
}
