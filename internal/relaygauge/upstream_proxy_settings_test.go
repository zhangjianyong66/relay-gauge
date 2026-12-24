package relaygauge

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/relaytransport"
)

func TestValidateUpstreamProxyURL(t *testing.T) {
	for _, test := range []struct {
		value string
		valid bool
	}{
		{"", true},
		{" http://127.0.0.1:7890 ", true},
		{"http://proxy.example:8080", true},
		{"https://proxy.example:8080", false},
		{"http://user:password@proxy.example:8080", false},
		{"http://proxy.example:8080/path", false},
	} {
		_, err := validateUpstreamProxyURL(test.value)
		if (err == nil) != test.valid {
			t.Errorf("validateUpstreamProxyURL(%q) error = %v", test.value, err)
		}
	}
}

type closeTrackingRoundTripper struct {
	closedIdle atomic.Int32
}

func (transport *closeTrackingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
}

func (transport *closeTrackingRoundTripper) CloseIdleConnections() {
	transport.closedIdle.Add(1)
}

func TestProxyTransportCacheBoundsEntriesAndRecyclesIdleConnections(t *testing.T) {
	cache := newProxyTransportCache(2)
	created := make(map[string]*closeTrackingRoundTripper)
	get := func(key string) http.RoundTripper {
		t.Helper()
		transport, err := cache.getOrCreate(key, func() (http.RoundTripper, error) {
			createdTransport := &closeTrackingRoundTripper{}
			created[key] = createdTransport
			return createdTransport, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return transport
	}

	firstSnapshot := get("http:first")
	get("relay:second")
	get("http:third")

	if cache.len() != 2 {
		t.Fatalf("cache entries = %d, want 2", cache.len())
	}
	if got := created["http:first"].closedIdle.Load(); got != 1 {
		t.Fatalf("evicted transport idle close count = %d, want 1", got)
	}
	request, _ := http.NewRequest(http.MethodGet, "https://target.example/path", nil)
	if _, err := firstSnapshot.RoundTrip(request); err != nil {
		t.Fatalf("evicted snapshot request error = %v", err)
	}
	cache.retireExcept("third")
	if got := created["relay:second"].closedIdle.Load(); got != 1 {
		t.Fatalf("retired transport idle close count = %d, want 1", got)
	}
	if got := created["http:third"].closedIdle.Load(); got != 0 {
		t.Fatalf("current transport idle close count = %d, want 0", got)
	}
}

func TestStationTransportSnapshotFailsClosedAndPassesThroughByDefault(t *testing.T) {
	direct, err := stationTransportSnapshot(false, "", true)
	if err != nil || direct != safeRelayTransport {
		t.Fatalf("default station transport = %T, %v", direct, err)
	}
	missing, err := stationTransportSnapshot(true, "", true)
	if err != nil {
		t.Fatal(err)
	}
	request, _ := http.NewRequest(http.MethodGet, "https://target.example/path", nil)
	if _, err := missing.RoundTrip(request); !errors.Is(err, relaytransport.ErrProxyNotConfigured) {
		t.Fatalf("enabled station without address error = %v", err)
	}
	proxy, err := stationTransportSnapshot(true, "http://127.0.0.1:1", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := proxy.RoundTrip(request); !errors.Is(err, relaytransport.ErrProxyUnavailable) {
		t.Fatalf("unreachable proxy error = %v", err)
	}
}

func TestProxyBindingsPersistPerNodeAndStationMySQL(t *testing.T) {
	proxyARequests := make(chan string, 2)
	proxyBRequests := make(chan string, 1)
	proxyA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyARequests <- r.Host
		w.WriteHeader(http.StatusForbidden)
	}))
	defer proxyA.Close()
	proxyB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyBRequests <- r.Host
		w.WriteHeader(http.StatusForbidden)
	}))
	defer proxyB.Close()

	s, other, sqlDB := testNodePair(t)
	s.node, other.node = "A local node", "B local node"
	created, err := s.saveStationGroups(StationInput{
		Name: "proxy fixture", BaseURL: "https://relay.example/v1",
		Groups: []GroupInput{{Name: "default", Model: "gpt-5", APIKey: "sample-secret", Multiplier: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	stationID := created.(stationView).ID
	secondCreated, err := s.saveStationGroups(StationInput{
		Name: "second fixture", BaseURL: "https://second.example/v1",
		Groups: []GroupInput{{Name: "default", Model: "gpt-5", APIKey: "sample-secret", Multiplier: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	secondStationID := secondCreated.(stationView).ID

	viewA, err := s.createProxyEndpoint(proxyEndpointInput{Name: "external endpoint A", URL: proxyA.URL})
	if err != nil {
		t.Fatal(err)
	}
	if len(viewA.Nodes) != 1 {
		t.Fatalf("node A proxies = %d, want 1", len(viewA.Nodes))
	}
	if err := s.configureEgress(egressInput{StationID: stationID, Mode: "fixed", ProxyID: viewA.Nodes[0].ID}); err != nil {
		t.Fatal(err)
	}
	stateValue, err := s.state()
	state := stateValue.(benchmarkState)
	if err != nil || len(state.Stations) != 2 || !state.Stations[0].UseUpstreamProxy || state.Stations[1].UseUpstreamProxy {
		t.Fatalf("node A station bindings = %+v, %v", state.Stations, err)
	}
	request, _ := http.NewRequest(http.MethodGet, "https://target.example/path", nil)
	transport, err := s.stationTransport(stationID, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := transport.RoundTrip(request); !errors.Is(err, relaytransport.ErrProxyUnavailable) {
		t.Fatalf("node A bound request error = %v", err)
	}
	if got := <-proxyARequests; got != "target.example:443" {
		t.Fatalf("node A CONNECT target = %q", got)
	}
	if _, err := s.saveWorkspaceSettings("", detectionTimeoutSettings{Total: 6 * time.Minute, Idle: time.Minute}, nil); err != nil {
		t.Fatal(err)
	}
	updated := created.(stationView)
	updated.ID = stationID
	if _, err := s.saveStationGroups(StationInput{
		ID: &updated.ID, Name: updated.Name, BaseURL: updated.BaseURL,
		Groups: []GroupInput{{Name: "default", Model: "gpt-5", APIKey: "sample-secret", Multiplier: 1}},
	}); err != nil {
		t.Fatal(err)
	}
	stateValue, err = s.state()
	state = stateValue.(benchmarkState)
	if err != nil || !state.Stations[0].UseUpstreamProxy || state.Stations[1].UseUpstreamProxy {
		t.Fatalf("node A bindings after station update = %+v, %v", state.Stations, err)
	}

	s = other
	settings, err := s.workspaceSettings()
	if err != nil || settings.ProxyURL != "" || settings.NodeName != "B local node" {
		t.Fatalf("node B workspace settings = %+v, %v", settings, err)
	}
	stateValue, err = s.state()
	state = stateValue.(benchmarkState)
	if err != nil || len(state.Stations) != 2 || state.Stations[0].UseUpstreamProxy || state.Stations[1].UseUpstreamProxy {
		t.Fatalf("node B initial station bindings = %+v, %v", state.Stations, err)
	}
	viewB, err := s.createProxyEndpoint(proxyEndpointInput{Name: "external endpoint B", URL: proxyB.URL})
	if err != nil {
		t.Fatal(err)
	}
	if len(viewB.Nodes) != 1 {
		t.Fatalf("node B proxies = %d, want 1", len(viewB.Nodes))
	}
	if err := s.configureEgress(egressInput{StationID: secondStationID, Mode: "fixed", ProxyID: viewB.Nodes[0].ID}); err != nil {
		t.Fatal(err)
	}
	nodeBTransport, err := s.stationTransport(secondStationID, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := nodeBTransport.RoundTrip(request); !errors.Is(err, relaytransport.ErrProxyUnavailable) {
		t.Fatalf("node B bound request error = %v", err)
	}
	if got := <-proxyBRequests; got != "target.example:443" {
		t.Fatalf("node B CONNECT target = %q", got)
	}
	stateValue, err = s.state()
	state = stateValue.(benchmarkState)
	if err != nil || state.Stations[0].UseUpstreamProxy || !state.Stations[1].UseUpstreamProxy {
		t.Fatalf("node B station bindings = %+v, %v", state.Stations, err)
	}

	if _, err := sqlDB.Exec(`DELETE FROM stations WHERE id = ?`, stationID); err != nil {
		t.Fatal(err)
	}
	var remaining int
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM station_egress_settings WHERE station_id = ?`, stationID).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("proxy bindings after station delete = %d, %v", remaining, err)
	}
}

func TestSiteEgressDefaultsDirectAndIgnoresLegacyBindingMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := []byte("01234567890123456789012345678901")
	target := enrollTestDatabase(t, db, key)
	store, err := startTestStore(t, db, target, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.close)
	created, err := store.saveStationGroups(StationInput{
		Name: "legacy binding fixture", BaseURL: "https://relay.example/v1",
		Groups: []GroupInput{{Name: "default", Model: "gpt-5", APIKey: "sample-secret", Multiplier: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	stationID := created.(stationView).ID
	proxy, err := store.createProxyEndpoint(proxyEndpointInput{Name: "old binding", URL: "http://127.0.0.1:7890"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO station_proxy_bindings(node_id, station_id, proxy_node_id) VALUES(?, ?, ?)`,
		store.nodeID, stationID, proxy.Nodes[0].ID); err != nil {
		t.Fatal(err)
	}
	snap, err := store.stationTransport(stationID, true)
	if err != nil || snap != safeRelayTransport {
		t.Fatalf("legacy binding overrode direct: %T, %v", snap, err)
	}
}
