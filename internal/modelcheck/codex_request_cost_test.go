package modelcheck

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"modelcheck/internal/responses"
)

func TestRequestEstimateUsesTheCapturedPriceAndMultiplier(t *testing.T) {
	inputTokens, outputTokens := int64(100_000), int64(10_000)
	multiplier := "0.8"
	snapshot := codexRequestCostSnapshot{
		Model:                       "gpt-5.4",
		Currency:                    "USD",
		InputPricePerMillion:        "2.50",
		OutputPricePerMillion:       "15",
		LongContext:                 true,
		LongContextThreshold:        272_000,
		LongContextInputMultiplier:  "2",
		LongContextOutputMultiplier: "1.5",
		GroupMultiplier:             &multiplier,
	}

	got := estimateCodexRequestCost(snapshot, &inputTokens, &outputTokens)
	if got.StandardAmount == nil || *got.StandardAmount != "0.4" {
		t.Fatalf("standard amount = %v, want 0.4", got.StandardAmount)
	}
	if got.EstimateAmount == nil || *got.EstimateAmount != "0.32" {
		t.Fatalf("estimated amount = %v, want 0.32", got.EstimateAmount)
	}
	if got.Currency != "USD" || got.Reason != "" {
		t.Fatalf("estimate metadata = %+v, want USD with no exclusion reason", got)
	}
}

func TestRequestEstimateUsesTheCapturedLongContextTier(t *testing.T) {
	inputTokens, outputTokens := int64(272_001), int64(10_000)
	multiplier := "1"
	snapshot := codexRequestCostSnapshot{
		Currency: "USD", InputPricePerMillion: "2.5", OutputPricePerMillion: "15",
		LongContext: true, LongContextThreshold: 272_000,
		LongContextInputMultiplier: "2", LongContextOutputMultiplier: "1.5", GroupMultiplier: &multiplier,
	}
	got := estimateCodexRequestCost(snapshot, &inputTokens, &outputTokens)
	if got.StandardAmount == nil || *got.StandardAmount != "1.585005" || got.EstimateAmount == nil || *got.EstimateAmount != "1.585005" {
		t.Fatalf("long-context estimate = %+v, want 1.585005 USD", got)
	}
	snapshot.LongContextThreshold = 272_001
	got = estimateCodexRequestCost(snapshot, &inputTokens, &outputTokens)
	if got.StandardAmount == nil || *got.StandardAmount != "0.8300025" {
		t.Fatalf("threshold-inclusive standard cost = %v, want 0.8300025", got.StandardAmount)
	}
}

func TestProxyCarriesTheSelectedCostSnapshotIntoRequestRecords(t *testing.T) {
	multiplier := "0.8"
	want := responses.CostSnapshot{StationID: 11, StationName: "selected station", ConnectionID: 19,
		Provider: "newapi", RemoteGroupID: "remote-group", RemoteKeyID: "remote-key", GroupMultiplier: &multiplier}
	proxy := responses.NewProxy(func(string) error { return nil }, func(_, model string) (responses.Upstream, error) {
		if model == "" {
			return responses.Upstream{}, responses.ErrUnconfigured
		}
		return responses.Upstream{BaseURL: "https://unused.example/v1", APIKey: "fixture", Models: []string{model}, CostSnapshot: want}, nil
	}, relayTestTransport(func(request *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"status":"completed","output":[]}`)), Request: request}, nil
	}))
	var records []responses.RequestRecord
	proxy.SetRecorder(func(record responses.RequestRecord) error {
		records = append(records, record)
		return nil
	})
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5.4","stream":false}`))
	request.Header.Set("Authorization", "Bearer fixture-client")
	result := httptest.NewRecorder()
	proxy.ServeHTTP(result, request)
	if result.Code != http.StatusOK || len(records) < 2 {
		t.Fatalf("proxy status %d with %d request records", result.Code, len(records))
	}
	terminal := records[len(records)-1]
	if terminal.CostSnapshot.ConnectionID != want.ConnectionID || terminal.CostSnapshot.Provider != want.Provider ||
		terminal.CostSnapshot.GroupMultiplier == nil || *terminal.CostSnapshot.GroupMultiplier != *want.GroupMultiplier {
		t.Fatalf("proxy request record lost selected fee snapshot: %+v", terminal.CostSnapshot)
	}
}

func TestResponsesUpstreamCapturesTheSelectedCostSnapshotMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	s, db := openRelayTestStore(t)
	const model = "gpt-6.2-astra"
	groupID := saveCodexFixtureGroup(t, s, "snapshot", model)
	saveCodexRoutePassingWork(t, s, db, groupID, model)
	if _, err := db.Exec(`UPDATE relay_group_quotes SET multiplier = '0.8' WHERE group_id = ?`, groupID); err != nil {
		t.Fatal(err)
	}
	if err := s.saveCodexModelRoute(model, groupID); err != nil {
		t.Fatal(err)
	}
	clientKey, _, err := s.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	upstream, err := s.responsesUpstream(clientKey, model)
	if err != nil {
		t.Fatal(err)
	}

	snapshot := upstream.CostSnapshot
	if snapshot.StationID != upstream.StationID || snapshot.StationName != upstream.StationName || snapshot.ConnectionID == 0 ||
		snapshot.Provider != "newapi" || snapshot.PanelURL != "https://snapshot.fixture.example" || snapshot.BaseURL != "https://snapshot.fixture.example/v1" ||
		snapshot.AccountIDHash == "" || snapshot.RemoteGroupID != "snapshot" || snapshot.RemoteKeyID != "snapshot-id" {
		t.Fatalf("route cost identity snapshot = %+v", snapshot)
	}
	if snapshot.GroupMultiplier == nil || *snapshot.GroupMultiplier != "0.80000000" || snapshot.Currency != "USD" ||
		snapshot.InputPricePerMillion != "8" || snapshot.OutputPricePerMillion != "40" || !snapshot.LongContext ||
		snapshot.LongContextThreshold != 272_000 || snapshot.LongContextInputMultiplier != "2" || snapshot.LongContextOutputMultiplier != "1.5" ||
		snapshot.QuoteCapturedAt.IsZero() || snapshot.PriceVersion != officialPriceVersion {
		t.Fatalf("route price snapshot = %+v", snapshot)
	}
	if _, err := db.Exec(`UPDATE relay_group_quotes SET multiplier = '0.4' WHERE group_id = ?`, groupID); err != nil {
		t.Fatal(err)
	}
	zero := int64(0)
	if got := estimateCodexRequestCost(codexRequestCostSnapshot{
		Currency: snapshot.Currency, InputPricePerMillion: snapshot.InputPricePerMillion,
		OutputPricePerMillion: snapshot.OutputPricePerMillion, LongContext: snapshot.LongContext,
		LongContextThreshold: snapshot.LongContextThreshold, LongContextInputMultiplier: snapshot.LongContextInputMultiplier,
		LongContextOutputMultiplier: snapshot.LongContextOutputMultiplier, GroupMultiplier: snapshot.GroupMultiplier,
	}, &zero, &zero); got.EstimateAmount == nil || *got.EstimateAmount != "0" {
		t.Fatalf("captured zero-use estimate = %+v", got)
	}
}

func TestCodexRequestCostSnapshotPersistsOnceWithIndependentEstimateMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	s, db := openRelayTestStore(t)
	const model = "gpt-6.2-astra"
	groupID := saveCodexFixtureGroup(t, s, "persist", model)
	saveCodexRoutePassingWork(t, s, db, groupID, model)
	if _, err := db.Exec(`UPDATE relay_group_quotes SET multiplier = '0.8' WHERE group_id = ?`, groupID); err != nil {
		t.Fatal(err)
	}
	if err := s.saveCodexModelRoute(model, groupID); err != nil {
		t.Fatal(err)
	}
	clientKey, _, err := s.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	upstream, err := s.responsesUpstream(clientKey, model)
	if err != nil {
		t.Fatal(err)
	}
	input, output, total := int64(100_000), int64(10_000), int64(110_000)
	reportedAmount, reportedUnit := "0.29", "USD"
	started := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	legacy := responses.RequestRecord{ID: "legacy-cost", Model: model, StartedAt: started.Add(-time.Hour),
		FinishedAt: started.Add(-time.Hour + time.Second), Status: "success", CostAmount: &reportedAmount, CostUnit: reportedUnit}
	if err := s.recordCodexRequest(legacy); err != nil {
		t.Fatal(err)
	}
	record := responses.RequestRecord{
		ID: "cost-snapshot", Protocol: "responses", Model: model, StartedAt: started,
		FinishedAt: started.Add(time.Second), Status: "success",
		StationID: upstream.StationID, StationName: upstream.StationName,
		GroupID: upstream.GroupID, GroupName: upstream.GroupName,
		InputTokens: &input, OutputTokens: &output, TotalTokens: &total,
		CostAmount: &reportedAmount, CostUnit: reportedUnit, CostSnapshot: upstream.CostSnapshot,
	}
	if err := s.recordCodexRequest(record); err != nil {
		t.Fatal(err)
	}
	var storedQuote, storedStandard, storedEstimate string
	if err := db.QueryRow(`SELECT group_multiplier, standard_amount, estimate_amount
		FROM codex_relay_request_costs WHERE request_id = ?`, record.ID).Scan(&storedQuote, &storedStandard, &storedEstimate); err != nil {
		t.Fatal(err)
	}
	if storedQuote != "0.80000000" || storedStandard != "1.2" || storedEstimate != "0.96" {
		t.Fatalf("stored snapshot and estimate = %q, %q, %q", storedQuote, storedStandard, storedEstimate)
	}

	changedInput, changedReport, changedQuote := int64(200_000), "0.30", "0.4"
	record.InputTokens, record.CostAmount = &changedInput, &changedReport
	record.CostSnapshot.GroupMultiplier = &changedQuote
	if err := s.recordCodexRequest(record); err != nil {
		t.Fatal(err)
	}
	requests, err := s.listCodexRequests()
	if err != nil || len(requests) != 2 || requests[0].InputTokens == nil || *requests[0].InputTokens != input ||
		requests[0].CostAmount == nil || *requests[0].CostAmount != reportedAmount {
		t.Fatalf("request replay replaced known usage or upstream report: %+v, error %v", requests, err)
	}
	encoded, err := json.Marshal(requests)
	if err != nil {
		t.Fatal(err)
	}
	var apiRows []struct {
		ID           string          `json:"id"`
		Estimate     json.RawMessage `json:"estimate"`
		StandardCost json.RawMessage `json:"standard_cost"`
	}
	if err := json.Unmarshal(encoded, &apiRows); err != nil {
		t.Fatal(err)
	}
	if len(apiRows) != 2 || !bytes.Contains(apiRows[0].Estimate, []byte(`"amount":"0.96"`)) ||
		!bytes.Contains(apiRows[0].StandardCost, []byte(`"amount":"1.2"`)) ||
		apiRows[1].ID != legacy.ID || string(apiRows[1].Estimate) != "null" || string(apiRows[1].StandardCost) != "null" {
		t.Fatalf("request fee API = %s", encoded)
	}
	if err := db.QueryRow(`SELECT group_multiplier, standard_amount, estimate_amount
		FROM codex_relay_request_costs WHERE request_id = ?`, record.ID).Scan(&storedQuote, &storedStandard, &storedEstimate); err != nil {
		t.Fatal(err)
	}
	if storedQuote != "0.80000000" || storedStandard != "1.2" || storedEstimate != "0.96" {
		t.Fatalf("replay replaced original pricing snapshot or estimate: %q, %q, %q", storedQuote, storedStandard, storedEstimate)
	}
}

func TestRequestEstimatePreservesZeroAndReportsMissingInputs(t *testing.T) {
	zero := int64(0)
	multiplier := "0"
	snapshot := codexRequestCostSnapshot{
		Model:                       "gpt-5.4",
		Currency:                    "USD",
		InputPricePerMillion:        "2.50",
		OutputPricePerMillion:       "15",
		LongContextThreshold:        272_000,
		LongContextInputMultiplier:  "2",
		LongContextOutputMultiplier: "1.5",
		GroupMultiplier:             &multiplier,
	}
	got := estimateCodexRequestCost(snapshot, &zero, &zero)
	if got.StandardAmount == nil || *got.StandardAmount != "0" || got.EstimateAmount == nil || *got.EstimateAmount != "0" {
		t.Fatalf("zero costs = %+v, want explicit zero values", got)
	}
	missing := estimateCodexRequestCost(snapshot, &zero, nil)
	if missing.StandardAmount != nil || missing.EstimateAmount != nil || missing.Reason != "usage_missing" {
		t.Fatalf("missing usage = %+v, want usage_missing without amounts", missing)
	}
	snapshot.GroupMultiplier = nil
	missing = estimateCodexRequestCost(snapshot, &zero, &zero)
	if missing.StandardAmount == nil || *missing.StandardAmount != "0" || missing.EstimateAmount != nil || missing.Reason != "group_quote_missing" {
		t.Fatalf("missing quote = %+v, want standard zero and group_quote_missing", missing)
	}
}
