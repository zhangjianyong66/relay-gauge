package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"
)

func TestOfficialPriceBackfillPreservesSnapshotsMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	s, db := openRelayTestStore(t)
	const model = "gpt-backfill-fixture"
	raw, err := json.Marshal(map[string]any{"active": priceRate{Input: "8", Output: "40"}, "version": "backfill-test", "kind": "confirmed", "observed_at": "2026-12-17T12:00:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO official_model_prices(model,data) VALUES (?,?)`, model, raw); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"no-cost", "no-price", "priced", "zero-priced", "partial-priced", "missing-usage", "running"} {
		status := "success"
		if id == "running" {
			status = "running"
		}
		if _, err := db.Exec(`INSERT INTO codex_relay_requests(id,model,group_name,started_at,finished_at,status) VALUES (?,?, 'fixture', UTC_TIMESTAMP(6),UTC_TIMESTAMP(6),?)`, id, model, status); err != nil {
			t.Fatal(err)
		}
		var input any = 100000
		if id == "missing-usage" {
			input = nil
		}
		if _, err := db.Exec(`INSERT INTO codex_relay_request_details(request_id,protocol,node,input_tokens,output_tokens) VALUES (?,'responses','fixture',?,10000)`, id, input); err != nil {
			t.Fatal(err)
		}
		if id == "no-cost" {
			continue
		}
		var price, amount any
		switch id {
		case "priced":
			price = "99"
			amount = "77"
		case "zero-priced":
			price = "0"
			amount = "0"
		case "partial-priced":
			price = "3"
		}
		if _, err := db.Exec(`INSERT INTO codex_relay_request_costs(request_id,group_multiplier,input_price_per_million,standard_amount,estimate_recorded) VALUES (?,0.5,?,?,1)`, id, price, amount); err != nil {
			t.Fatal(err)
		}
	}
	run := func() int {
		t.Helper()
		n := 0
		if err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
			var err error
			n, err = s.backfillPrices(ctx, tx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := run(); n != 2 {
		t.Fatalf("filled %d requests, want 2", n)
	}
	if n := run(); n != 0 {
		t.Fatalf("replay filled %d requests", n)
	}
	var standard string
	var estimate, reason sql.NullString
	if err := db.QueryRow(`SELECT standard_amount,estimate_amount,estimate_reason FROM codex_relay_request_costs WHERE request_id='no-price'`).Scan(&standard, &estimate, &reason); err != nil {
		t.Fatal(err)
	}
	if standard != "1.2" || estimate.String != "0.6" || reason.Valid {
		t.Fatalf("filled amounts %q %v %v", standard, estimate, reason)
	}
	if err := db.QueryRow(`SELECT standard_amount,estimate_amount,estimate_reason FROM codex_relay_request_costs WHERE request_id='no-cost'`).Scan(&standard, &estimate, &reason); err != nil {
		t.Fatal(err)
	}
	if standard != "1.2" || estimate.Valid || reason.String != "group_quote_missing" {
		t.Fatalf("legacy amounts %q %v %v", standard, estimate, reason)
	}
	for id, want := range map[string]string{"priced": "77", "zero-priced": "0"} {
		if err := db.QueryRow(`SELECT standard_amount FROM codex_relay_request_costs WHERE request_id=?`, id).Scan(&standard); err != nil || standard != want {
			t.Fatalf("snapshot %s changed to %q, %v", id, standard, err)
		}
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM official_price_backfills WHERE model=? AND kind='confirmed'`, model).Scan(&count); err != nil || count != 2 {
		t.Fatalf("provenance count %d, %v", count, err)
	}
	var items []codexRelayRequestView
	if err := s.withConnection(func(ctx context.Context, conn *sql.Conn) error {
		var err error
		items, err = queryCodexRequests(ctx, conn, " WHERE r.id = ?", "no-price")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].PriceBackfill == nil || items[0].PriceBackfill.Version != "backfill-test" {
		t.Fatalf("missing provenance %+v", items)
	}
}
