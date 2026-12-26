package relaygauge

import (
	"database/sql"
	"testing"
	"time"
)

type historyListResponse struct {
	HistoryPage
	Requests []requestSummary
}

func historyListWriter(t *testing.T, db *sql.DB) func(string, ...any) {
	return func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHistoryListBoundaryMySQL(t *testing.T) {
	s, db := openRelayTestStore(t)
	exec := historyListWriter(t, db)
	at := time.Now().UTC().Add(-time.Minute)
	exec(`INSERT INTO codex_relay_requests(id,model,group_name,started_at,status) VALUES
 ('a','m','g',?,'running'),('b','m','g',?,'disconnected'),('c','m','g',?,'disconnected'),
 ('d','m','g',?,'error'),('e','m','g',?,'success')`, at, at, at, at, at)
	exec(`INSERT INTO codex_relay_requests(id,model,group_name,started_at,status)
 WITH RECURSIVE nums AS (SELECT 1 AS n UNION ALL SELECT n+1 FROM nums WHERE n<18)
 SELECT CONCAT('s',LPAD(n,2,'0')),'m','g',?,'success' FROM nums`, at)
	// A legacy invalid ENUM value must not be inferred as a success.
	exec(`INSERT IGNORE INTO codex_relay_requests(id,model,group_name,started_at,status) VALUES('bad','m','g',?,'')`, at)
	exec(`INSERT INTO codex_relay_interruptions(request_id) VALUES('b')`)
	get := historyReader(t, s)
	const path = "/api/codex/requests?summary=1"
	var page historyListResponse
	get(path, false, 200, &page)
	if page.Total != 22 || page.Snapshot == "" || page.PageSize != 10 || len(page.Requests) != 10 || page.Requests[0].ID != "s18" {
		t.Fatal("first page must count only terminals, including recovered interruptions")
	}
	boundary, err := time.Parse(time.RFC3339Nano, page.AsOf)
	if err != nil {
		t.Fatal(err)
	}
	// Neither a terminal exactly at the upper bound nor a newer running
	// request belongs to this snapshot. The latter must not be deducted twice.
	exec(`INSERT INTO codex_relay_requests(id,model,group_name,started_at,status) VALUES
 ('new','m','g',?,'error'),('pending','m','g',?,'running')`, boundary, boundary.Add(time.Microsecond))
	exec(`INSERT INTO codex_cache_estimates(request_id,basis,calculated_at) VALUES('new','{}',UTC_TIMESTAMP(6))`)
	last := path + "&page=3&snapshot=" + page.Snapshot
	get(last, false, 200, &page)
	if page.Total != 22 || len(page.Requests) != 2 || page.Requests[0].ID != "c" || page.Requests[0].Status != "disconnected" ||
		page.Requests[1].ID != "b" || page.Requests[1].Status != "interrupted" {
		t.Fatal("jump to last page lost the recovered interruption")
	}
	exec(`UPDATE codex_relay_requests SET status='success' WHERE id='a'`)
	get(last, false, 409, nil)
}

func TestHistoryListClassificationAndBackfillMySQL(t *testing.T) {
	s, other, db := testNodePair(t)
	exec := historyListWriter(t, db)
	at := time.Now().UTC().Add(-time.Minute)
	exec(`INSERT INTO codex_relay_requests(id,model,group_name,started_at,status) VALUES
 ('a','m','g',?,'error'),('b','m','g',?,'error'),('c','m','g',?,'success')`, at, at, at)
	exec(`INSERT INTO codex_relay_request_nodes(request_id,node_id) VALUES('a',?),('c',?)`, s.nodeID, s.nodeID)
	get := historyReader(t, s)
	const path = "/api/codex/requests?summary=1&scope=all"
	var page historyListResponse
	const localErrors = "/api/codex/requests?summary=1&scope=current&status=error"
	historyReader(t, other)(localErrors, false, 200, &page)
	if page.Total != 0 || len(page.Requests) != 0 {
		t.Fatal("peer must not see local or unassigned errors")
	}
	get(localErrors, false, 200, &page)
	if page.Total != 1 || len(page.Requests) != 1 || page.Requests[0].ID != "a" {
		t.Fatal("error filter must still exclude unknown node ownership")
	}
	get(path+"&status=error", false, 200, &page)
	if page.Total != 2 || len(page.Requests) != 2 {
		t.Fatal("global error filter must exclude successes")
	}
	get(path, false, 200, &page)
	if page.Total != 3 || len(page.Requests) != 3 {
		t.Fatal("global history lost a terminal")
	}
	// Same total and success count, different terminal classification.
	exec(`UPDATE codex_relay_requests SET status='disconnected' WHERE id='a'`)
	get(path+"&snapshot="+page.Snapshot, false, 409, nil)
	get(path, true, 200, &page)
	exec(`INSERT INTO codex_cache_estimates(request_id,basis,calculated_at) VALUES('c','{"version":2,"amount":"0"}',UTC_TIMESTAMP(6))`)
	get(path+"&snapshot="+page.Snapshot, false, 409, nil)
	get(path, true, 200, &page)
	if len(page.Requests) != 3 || page.Requests[0].Estimate == nil || page.Requests[0].Estimate.Amount == nil || *page.Requests[0].Estimate.Amount != "0" {
		t.Fatal("refresh lost valid zero from cache backfill")
	}
	// A price fill may leave an existing cache basis untouched.
	exec(`INSERT INTO official_price_backfills(request_id,model,version,kind,at,observed_at,input_price,output_price)
 VALUES('c','m','v1','fixture',UTC_TIMESTAMP(6),'2026-01-01T00:00:00Z','1','2')`)
	get(path+"&snapshot="+page.Snapshot, false, 409, nil)
}
