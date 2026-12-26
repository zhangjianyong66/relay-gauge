package relaygauge

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"relaygauge/internal/responses"
)

func TestCacheEstimate(t *testing.T) {
	rate := priceRate{Input: "8", Output: "40", Cached: "0.4", LongInput: "16", LongOutput: "60", LongCached: "0.7", Threshold: 272000}
	for _, tc := range []struct {
		i, k, o     int64
		quote, want string
	}{
		{100000, 0, 10000, "0.035", "0.042"},
		{100000, 50000, 10000, "0.038", "0.03116"},
		{272000, 272000, 0, "1", "0.1088"},
		{272001, 272001, 1, "1", "0.1904607"},
		{272001, 1, 10, "0", "0"},
	} {
		s := rate.snapshot()
		s.CachedTokens = &tc.k
		s.GroupMultiplier = &tc.quote
		got := estimateCodexRequestCost(s, &tc.i, &tc.o)
		s.CachedTokens = nil
		full := estimateCodexRequestCost(s, &tc.i, &tc.o)
		if got.EstimateAmount == nil || *got.EstimateAmount != tc.want || *got.StandardAmount != *full.StandardAmount || full.Basis.Warning != "cache_usage_missing" {
			t.Fatalf("%+v: %+v", tc, got)
		}
	}
	s := rate.snapshot()
	q := "1"
	s.GroupMultiplier = &q
	i, o := int64(100), int64(0)
	for _, k := range []int64{-1, 101} {
		s.CachedTokens = &k
		if got := estimateCodexRequestCost(s, &i, &o); got.EstimateAmount != nil || got.StandardAmount == nil || got.Reason != "cache_usage_invalid" {
			t.Fatal(got)
		}
	}
	s.CachedTokens = &i
	s.CachedPrice = ""
	if got := estimateCodexRequestCost(s, &i, &o); got.Basis.Warning != "cache_price_missing" || *got.EstimateAmount != "0.0008" {
		t.Fatal(got)
	}
}

func TestCacheEstimateHistoryMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	s, db := openRelayTestStore(t)
	const model = "gpt-6.2-sol"
	id := saveCodexFixtureGroup(t, s, "estimates", model)
	saveCodexRoutePassingWork(t, s, db, id, model)
	if err := s.saveCodexModelRoute(model, id); err != nil {
		t.Fatal(err)
	}
	key, _, err := s.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`UPDATE official_model_prices SET data=JSON_SET(data,'$.active.cached','0.1') WHERE model=?`, model); err != nil {
		t.Fatal(err)
	}
	up, err := s.responsesUpstream(key, model)
	if err != nil || up.CostSnapshot.QuoteUpdatedAt == "" || up.CostSnapshot.CachedPrice != "0.1" {
		t.Fatal(err, "missing snapshot")
	}
	in, out, k := int64(100000), int64(10000), int64(50000)
	now := time.Now()
	r := responses.RequestRecord{ID: "est", StationID: up.StationID, GroupID: id, Model: model, StartedAt: now, FinishedAt: now.Add(time.Second), Status: "success", InputTokens: &in, OutputTokens: &out, CachedTokens: &k, CostSnapshot: up.CostSnapshot}
	if err = s.recordCodexRequest(r); err != nil {
		t.Fatal(err)
	}
	var got string
	if err = db.QueryRow("SELECT estimate_amount FROM codex_relay_request_costs WHERE request_id='est'").Scan(&got); err != nil || got != "0.205" {
		t.Fatal(err, got)
	}
	if _, err = db.Exec("DELETE FROM codex_cache_estimates WHERE request_id='est'"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE codex_relay_request_costs SET estimate_amount='0.3' WHERE request_id='est'"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE relay_group_quotes SET multiplier=0.035 WHERE group_id=?", id); err != nil {
		t.Fatal(err)
	}
	for _, want := range []int{1, 0} {
		if err = s.transaction(func(ctx context.Context, tx *sql.Tx) error {
			n, err := s.backfillCacheEstimates(ctx, tx)
			if n != want {
				t.Errorf("filled %d want %d", n, want)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err = s.withConnection(func(ctx context.Context, conn *sql.Conn) error {
		items, err := queryCodexRequests(ctx, conn, " WHERE r.id=?", "est")
		if err != nil {
			return err
		}
		if len(items) != 1 || items[0].EstimateBasis == nil || *items[0].Estimate.Amount != "0.205" || *items[0].EstimateBasis.Original != "0.3" || *items[0].StandardCost.Amount != "0.3" {
			t.Errorf("history mismatch %+v", items)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	period, err := s.codexPeriod(t.Context(), "", "all", "", "", "", time.Now())
	if err != nil || len(period.Estimates) != 1 || period.Estimates[0].Amount != "0.205" {
		t.Fatalf("summary ignored cache backfill: %+v %v", period.Estimates, err)
	}
	zero, one := "0", "1"
	r.ID, r.CostSnapshot.Currency, r.CostSnapshot.GroupMultiplier = "free", "CNY", &zero
	if err = s.recordCodexRequest(r); err != nil {
		t.Fatal(err)
	}
	in, out, k = 1, 0, 0
	r.ID, r.CostSnapshot.Currency, r.CostSnapshot.GroupMultiplier = "tiny", "USD", &one
	r.CostSnapshot.InputPricePerMillion = "0.000000000001"
	if err = s.recordCodexRequest(r); err != nil {
		t.Fatal(err)
	}
	period, err = s.codexPeriod(t.Context(), "", "all", "", "", "", time.Now())
	if err != nil || period.Estimated != 3 || len(period.Estimates) != 2 ||
		period.Estimates[0] != (codexPeriodEstimate{Currency: "CNY", Amount: "0", Requests: 1}) ||
		period.Estimates[1] != (codexPeriodEstimate{Currency: "USD", Amount: "0.205000000000000001", Requests: 2}) {
		t.Fatalf("currency totals or sample counts lost: %+v %v", period.Estimates, err)
	}
}
