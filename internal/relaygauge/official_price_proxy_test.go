package relaygauge

import (
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"relaygauge/internal/proxysub"
)

func TestPriceFetchRequiresProxy(t *testing.T) {
	if _, err := fetchPrices(t.Context(), nil); err == nil {
		t.Fatal("missing proxy accepted")
	}
	if _, err := fetchPrices(t.Context(), failingRoundTripper{err: errors.New("private-proxy-detail")}); err == nil || strings.Contains(err.Error(), "private-proxy-detail") {
		t.Fatalf("proxy failure not sanitized: %v", err)
	}
	seen := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Method + " " + r.Host
		w.WriteHeader(407)
	}))
	defer server.Close()
	transport, err := stationNodeTransportSnapshot(&proxysub.Node{ID: server.URL, Type: "http-external", ProxyURL: server.URL}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = fetchPrices(t.Context(), transport); err == nil {
		t.Fatal("proxy rejection was ignored")
	}
	select {
	case got := <-seen:
		if got != "CONNECT developers.openai.com:443" {
			t.Fatal(got)
		}
	default:
		t.Fatal("missing proxy connection")
	}
}

func TestPriceProxyClaimsMySQL(t *testing.T) {
	_, db := openRelayTestStore(t)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	checkPriceClaims(t, tx)
}

func checkPriceClaims(t *testing.T, tx *sql.Tx) {
	ctx := t.Context()
	a, b := &store{nodeID: "price-a"}, &store{nodeID: "price-b"}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("UPDATE official_price_sync_runs SET lease_until=NULL, attempt=0, next_at=UTC_TIMESTAMP(6) WHERE id=1")
	if c, err := a.claimPriceCheck(ctx, tx, false); err != nil || c != nil {
		t.Fatal("unbound worker claimed task", err)
	}
	if _, err := b.claimPriceCheck(ctx, tx, true); err == nil {
		t.Fatal("manual check without binding")
	}
	for _, s := range []*store{a, b} {
		exec(`INSERT INTO proxy_nodes(id,node_id,source_type,name,type,server,port,proxy_url) VALUES(?,?,'external','test','http-external','127.0.0.1',8080,'http://127.0.0.1:8080')`, s.nodeID, s.nodeID)
		exec("INSERT INTO official_price_proxy_bindings(node_id,proxy_node_id) VALUES(?,?)", s.nodeID, s.nodeID)
	}
	first, err := a.claimPriceCheck(ctx, tx, false)
	if err != nil || first == nil || first.transport == nil {
		t.Fatal("no automatic check", err)
	}
	if c, err := b.claimPriceCheck(ctx, tx, false); err != nil || c != nil {
		t.Fatal("second worker claimed leased task", err)
	}
	if _, err := b.claimPriceCheck(ctx, tx, true); err == nil {
		t.Fatal("manual check displaced running check")
	}
	exec("UPDATE official_price_sync_runs SET lease_until=NULL,next_at=UTC_TIMESTAMP(6)+INTERVAL 1 DAY WHERE id=1")
	second, err := b.claimPriceCheck(ctx, tx, true)
	if err != nil || second == nil || second.transport == nil || second.transport == first.transport {
		t.Fatal("manual check did not use current node", err)
	}
	exec("UPDATE proxy_nodes SET available=0 WHERE id=?", b.nodeID)
	exec("UPDATE official_price_sync_runs SET lease_until=NULL,next_at=UTC_TIMESTAMP(6) WHERE id=1")
	if c, err := b.claimPriceCheck(ctx, tx, false); err != nil || c != nil {
		t.Fatal("unavailable proxy claimed", err)
	}
}
