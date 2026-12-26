package relaygauge

import (
	"testing"
	"time"
)

func TestCodexPeriodAllBoundsMySQL(t *testing.T) {
	a, b, _ := testNodePair(t)
	get := historyReader(t, a)
	read := func(scope string) codexPeriodResult {
		t.Helper()
		var result codexPeriodResult
		get("/api/codex/overview/period?period=all&scope="+scope, true, 200, &result)
		return result
	}
	first := time.Date(2026, 12, 14, 16, 0, 0, 123456000, time.UTC)
	middle, last := first.Add(time.Minute), first.Add(2*time.Minute)
	codexOverviewFixture(t, a, "early", first.Add(-time.Hour), time.Time{}, "running", nil)
	codexOverviewFixture(t, b, "late", last.Add(time.Hour), time.Time{}, "running", nil)
	if v := read("all"); v.From != nil || v.To != nil || v.Requests.Total != 0 || len(v.Trend) != 0 {
		t.Fatal("running requests created a history window")
	}

	codexOverviewFixture(t, b, "first", first, last, "error", nil)
	codexOverviewFixture(t, a, "middle", middle, middle, "success", nil)
	codexOverviewFixture(t, b, "last", last, last, "disconnected", nil)
	all := read("all")
	if all.From == nil || !all.From.Equal(first) || all.To == nil || !all.To.Equal(last.Add(time.Microsecond)) ||
		all.Requests != (codexRequestSummary{Total: 3, Success: 1, Error: 1, Disconnected: 1}) {
		t.Fatal("all-node bounds must include the earliest and latest terminal starts across statuses")
	}
	current := read("current")
	if current.From == nil || !current.From.Equal(middle) || current.To == nil || !current.To.Equal(middle.Add(time.Microsecond)) || current.Requests.Total != 1 {
		t.Fatal("other nodes changed the current node's history window")
	}
}
