package modelcheck

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"modelcheck/internal/proxysub"
	"modelcheck/internal/relaytransport"
)

func TestMedianLatencyMS(t *testing.T) {
	for _, test := range []struct {
		values []int64
		want   int64
	}{
		{values: []int64{10}, want: 10},
		{values: []int64{10, 20}, want: 15},
		{values: []int64{10, 20, 30}, want: 20},
		{values: []int64{10, 20, 30, 40}, want: 25},
	} {
		if got := medianLatencyMS(test.values); got != test.want {
			t.Errorf("medianLatencyMS(%v) = %d, want %d", test.values, got, test.want)
		}
	}
}

func TestValidateProxySubscriptionURL(t *testing.T) {
	for _, test := range []struct {
		value string
		valid bool
	}{
		{"https://subscription.example/path?token=secret", true},
		{"http://subscription.example/list", false},
		{"https://localhost/list", false},
		{"https://user:secret@subscription.example/list", false},
		{"https://127.0.0.1/list", false},
	} {
		err := validateProxySubscriptionURL(test.value)
		if (err == nil) != test.valid {
			t.Errorf("validateProxySubscriptionURL(%q) error = %v", test.value, err)
		}
	}
}

func TestProxySecretsUseNodeAndIdentityBoundAEAD(t *testing.T) {
	block, err := aes.NewCipher(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	store := &store{cipher: aead, nodeID: "node-a"}
	sealed, err := store.sealProxyValue("node", "persistent-node-id", []byte(`{"Username":"alice","Password":"secret"}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(sealed), "alice") || strings.Contains(string(sealed), "secret") {
		t.Fatal("node credentials were stored in plaintext")
	}
	opened, err := store.openProxyValue("node", "persistent-node-id", sealed)
	if err != nil || string(opened) != `{"Username":"alice","Password":"secret"}` {
		t.Fatalf("open proxy credential = %q, %v", opened, err)
	}
	if _, err := store.openProxyValue("node", "different-node-id", sealed); err == nil {
		t.Fatal("ciphertext authenticated under another persistent node ID")
	}
	store.nodeID = "node-b"
	if _, err := store.openProxyValue("node", "persistent-node-id", sealed); err == nil {
		t.Fatal("ciphertext authenticated under another ModelCheck node")
	}
}

func TestExternalAndBuiltInHTTPProxiesCarryRequestsWithoutDirectFallback(t *testing.T) {
	requests := make(chan string, 2)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Host
		w.WriteHeader(http.StatusNoContent)
	}))
	defer proxy.Close()

	for index, node := range []*proxysub.Node{
		{ID: "built-in-http-test", Type: "http", Server: "127.0.0.1", Port: uint16(testPort(t, proxy.URL))},
		{ID: "external-http-test", Type: "http-external", ProxyURL: proxy.URL},
	} {
		transport, err := stationNodeTransportSnapshot(node, false)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		request, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://upstream.example/v1/models", nil)
		response, err := transport.RoundTrip(request)
		cancel()
		if err != nil {
			t.Fatalf("proxy mode %d request failed: %v", index, err)
		}
		response.Body.Close()
		select {
		case host := <-requests:
			if host != "upstream.example" {
				t.Fatalf("proxy mode %d target host = %q", index, host)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("proxy mode %d did not receive request", index)
		}
	}

	failed, err := stationNodeTransportSnapshot(&proxysub.Node{
		ID: "unavailable-http-test", Type: "http", Server: "127.0.0.1", Port: 1,
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	request, _ := http.NewRequest(http.MethodGet, "http://upstream.example/v1/models", nil)
	if _, err := failed.RoundTrip(request); !errors.Is(err, relaytransport.ErrProxyUnavailable) {
		t.Fatalf("unavailable proxy error = %v", err)
	}
}

func TestBuiltInSOCKS5ProxyCarriesAuthenticatedRequest(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("upstream path = %q", r.URL.Path)
		}
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	proxyDone := make(chan error, 1)
	go func() {
		connection, err := listener.Accept()
		if err != nil {
			proxyDone <- err
			return
		}
		defer connection.Close()
		var greetingHeader [2]byte
		if _, err := io.ReadFull(connection, greetingHeader[:]); err != nil {
			proxyDone <- err
			return
		}
		methods := make([]byte, int(greetingHeader[1]))
		if _, err := io.ReadFull(connection, methods); err != nil {
			proxyDone <- err
			return
		}
		if _, err := connection.Write([]byte{5, 2}); err != nil {
			proxyDone <- err
			return
		}
		var authHeader [2]byte
		if _, err := io.ReadFull(connection, authHeader[:]); err != nil {
			proxyDone <- err
			return
		}
		username := make([]byte, int(authHeader[1]))
		if _, err := io.ReadFull(connection, username); err != nil {
			proxyDone <- err
			return
		}
		var passwordLength [1]byte
		if _, err := io.ReadFull(connection, passwordLength[:]); err != nil {
			proxyDone <- err
			return
		}
		password := make([]byte, int(passwordLength[0]))
		if _, err := io.ReadFull(connection, password); err != nil {
			proxyDone <- err
			return
		}
		if string(username) != "alice" || string(password) != "secret" {
			proxyDone <- errors.New("SOCKS5 credentials did not match")
			return
		}
		if _, err := connection.Write([]byte{1, 0}); err != nil {
			proxyDone <- err
			return
		}
		var requestHeader [4]byte
		if _, err := io.ReadFull(connection, requestHeader[:]); err != nil {
			proxyDone <- err
			return
		}
		if requestHeader[0] != 5 || requestHeader[1] != 1 {
			proxyDone <- errors.New("SOCKS5 request was not CONNECT")
			return
		}
		var address string
		switch requestHeader[3] {
		case 1:
			value := make([]byte, net.IPv4len)
			if _, err := io.ReadFull(connection, value); err != nil {
				proxyDone <- err
				return
			}
			address = net.IP(value).String()
		case 3:
			var length [1]byte
			if _, err := io.ReadFull(connection, length[:]); err != nil {
				proxyDone <- err
				return
			}
			value := make([]byte, int(length[0]))
			if _, err := io.ReadFull(connection, value); err != nil {
				proxyDone <- err
				return
			}
			address = string(value)
		default:
			proxyDone <- errors.New("unsupported SOCKS5 address type")
			return
		}
		var portBytes [2]byte
		if _, err := io.ReadFull(connection, portBytes[:]); err != nil {
			proxyDone <- err
			return
		}
		port := binary.BigEndian.Uint16(portBytes[:])
		upstreamConnection, err := net.Dial("tcp", net.JoinHostPort(address, strconv.Itoa(int(port))))
		if err != nil {
			proxyDone <- err
			return
		}
		defer upstreamConnection.Close()
		if _, err := connection.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0}); err != nil {
			proxyDone <- err
			return
		}
		go io.Copy(upstreamConnection, connection)
		_, err = io.Copy(connection, upstreamConnection)
		proxyDone <- err
	}()

	proxyAddress, err := net.ResolveTCPAddr("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	node := &proxysub.Node{
		ID: "built-in-socks5-test", Type: "socks5", Server: proxyAddress.IP.String(), Port: uint16(proxyAddress.Port),
		Username: "alice", Password: "secret",
	}
	transport, err := stationNodeTransportSnapshot(node, false)
	if err != nil {
		t.Fatal(err)
	}
	defer closeIdleConnections(transport)
	response, err := (&http.Client{Transport: transport, Timeout: 3 * time.Second}).Get(upstream.URL + "/v1/models")
	if err != nil {
		t.Fatalf("SOCKS5 request failed: %v", err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("SOCKS5 response status = %d", response.StatusCode)
	}
	if err := <-proxyDone; err != nil {
		t.Fatalf("SOCKS5 proxy stream failed: %v", err)
	}
}

func TestBuiltInTLSHTTPProxyUsesVerifiedTLSConnection(t *testing.T) {
	requests := make(chan string, 1)
	proxy := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.URL.String()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer proxy.Close()

	proxyAddress, err := net.ResolveTCPAddr("tcp", proxy.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	node := &proxysub.Node{ID: "built-in-tls-http-test", Type: "http", Server: proxyAddress.IP.String(), Port: uint16(proxyAddress.Port), TLS: true}
	transport, err := stationNodeTransportSnapshot(node, false)
	if err != nil {
		t.Fatal(err)
	}
	wrapped, ok := transport.(redactedProxyRoundTripper)
	if !ok {
		t.Fatalf("transport type = %T", transport)
	}
	httpTransport, ok := wrapped.next.(*http.Transport)
	if !ok {
		t.Fatalf("proxy transport type = %T", wrapped.next)
	}
	roots := x509.NewCertPool()
	roots.AddCert(proxy.Certificate())
	httpTransport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	defer httpTransport.CloseIdleConnections()

	response, err := (&http.Client{Transport: transport, Timeout: 3 * time.Second}).Get("http://target.example/v1/models")
	if err != nil {
		t.Fatalf("TLS HTTP proxy request failed: %v", err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("TLS HTTP proxy status = %d", response.StatusCode)
	}
	if got := <-requests; got != "http://target.example/v1/models" {
		t.Fatalf("TLS HTTP proxy received URL %q", got)
	}
}

func testPort(t *testing.T, endpoint string) int {
	t.Helper()
	parsed, err := url.Parse(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func TestBoundMissingProxyNodeFailsClosed(t *testing.T) {
	db := newTestDatabase(t)
	key := []byte("01234567890123456789012345678901")
	target := enrollTestDatabase(t, db, key)
	store, err := startTestStore(t, db, target, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.close)

	result, err := db.ExecContext(t.Context(), `INSERT INTO stations (name, base_url, model, api_key)
		VALUES ('dangling proxy binding', 'https://api.example.com', 'gpt-test', '')`)
	if err != nil {
		t.Fatal(err)
	}
	stationID, err := result.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO station_egress_settings (node_id, station_id, current_proxy_node_id,mode,blocked,config_version,sequence_no,fingerprint,snapshot,due_at)
 VALUES (?, ?, ?,'fixed',0,1,0,'','{}',0)`, store.nodeID, stationID, strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}

	if _, err := store.stationTransport(stationID, false); err == nil ||
		(!errors.Is(err, relaytransport.ErrNoRoute) && !errors.Is(err, relaytransport.ErrProxyUnavailable)) {
		t.Fatalf("missing bound proxy node transport error = %v", err)
	}
}

func TestLegacyProxySettingsRemainRollbackSnapshotAndAreNotBoundOnStartupMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := []byte("01234567890123456789012345678901")
	target := enrollTestDatabase(t, db, key)
	first, err := startTestStore(t, db, target, key)
	if err != nil {
		t.Fatal(err)
	}
	stationResult, err := first.saveStationGroups(StationInput{
		Name: "legacy proxy station", BaseURL: "https://api.example.com",
		Groups: []GroupInput{{Name: "default", Model: "gpt-5.4", APIKey: "sample-secret", Multiplier: 1}},
	})
	if err != nil {
		first.close()
		t.Fatal(err)
	}
	stationID := stationResult.(stationView).ID
	const legacyProxyURL = "http://127.0.0.1:7890"
	if _, err := db.ExecContext(t.Context(), `INSERT INTO upstream_proxy_settings (node_id, proxy_url) VALUES (?, ?)`, first.nodeID, legacyProxyURL); err != nil {
		first.close()
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO station_upstream_proxy_settings (node_id, station_id, enabled) VALUES (?, ?, TRUE)`, first.nodeID, stationID); err != nil {
		first.close()
		t.Fatal(err)
	}
	first.close()

	upgraded, err := startTestStore(t, db, target, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(upgraded.close)
	var savedProxyURL string
	if err := db.QueryRowContext(t.Context(), `SELECT proxy_url FROM upstream_proxy_settings WHERE node_id = ?`, upgraded.nodeID).Scan(&savedProxyURL); err != nil || savedProxyURL != legacyProxyURL {
		t.Fatalf("legacy proxy URL after upgrade = %q, %v", savedProxyURL, err)
	}
	var legacySwitch bool
	if err := db.QueryRowContext(t.Context(), `SELECT enabled FROM station_upstream_proxy_settings WHERE node_id = ? AND station_id = ?`, upgraded.nodeID, stationID).Scan(&legacySwitch); err != nil || !legacySwitch {
		t.Fatalf("legacy station switch after upgrade = %t, %v", legacySwitch, err)
	}
	var bindingCount int
	if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM station_proxy_bindings WHERE node_id = ? AND station_id = ?`, upgraded.nodeID, stationID).Scan(&bindingCount); err != nil || bindingCount != 0 {
		t.Fatalf("new proxy binding count after upgrade = %d, %v", bindingCount, err)
	}
	view, err := upgraded.proxyManagement()
	if err != nil {
		t.Fatal(err)
	}
	var legacyNode *proxyNodeView
	for index := range view.Nodes {
		if view.Nodes[index].Source == "external" && view.Nodes[index].Server == "127.0.0.1" && view.Nodes[index].Port == 7890 {
			legacyNode = &view.Nodes[index]
			break
		}
	}
	if legacyNode == nil || !legacyNode.Available {
		t.Fatalf("legacy external proxy node missing after upgrade: %+v", view.Nodes)
	}
	for _, binding := range view.Bindings {
		if binding.StationID == stationID && binding.ProxyNodeID != "" {
			t.Fatalf("legacy station was automatically bound to the new proxy node: %+v", binding)
		}
	}
}

func TestCreateProxySubscriptionKeepsSavedViewAfterInitialRefreshFailure(t *testing.T) {
	db := newTestDatabase(t)
	key := []byte("01234567890123456789012345678901")
	target := enrollTestDatabase(t, db, key)
	store, err := startTestStore(t, db, target, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.close)
	store.proxySubscriptionFetcher = func(context.Context, string) ([]byte, error) {
		return nil, errors.New("upstream unavailable")
	}

	view, err := store.createProxySubscription(t.Context(), proxySubscriptionInput{
		Name: "failed initial refresh", URL: "https://subscription.example/list",
	})
	if err != nil {
		t.Fatalf("saved subscription creation returned error: %v", err)
	}
	if len(view.Subscriptions) != 1 || view.Subscriptions[0].Status != "error" || view.Subscriptions[0].LastError == "" {
		t.Fatalf("initial refresh failure was not included in the saved subscription view: %+v", view.Subscriptions)
	}
	var subscriptions int
	if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM proxy_subscriptions WHERE node_id = ?`, store.nodeID).Scan(&subscriptions); err != nil {
		t.Fatal(err)
	}
	if subscriptions != 1 {
		t.Fatalf("saved subscription count = %d, want 1", subscriptions)
	}
}

func TestProxyManagementReadsRefreshTimeWithRuntimeMySQLConfig(t *testing.T) {
	adminDB := newTestDatabase(t)
	key := []byte("01234567890123456789012345678901")
	target := enrollTestDatabase(t, adminDB, key)
	config := preflightTestTarget(t, adminDB)
	runtimeDB, err := config.openDatabase()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { runtimeDB.Close() })
	store, err := startTestStore(t, runtimeDB, target, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.close)
	store.proxySubscriptionFetcher = func(context.Context, string) ([]byte, error) {
		return nil, errors.New("upstream unavailable")
	}

	view, err := store.createProxySubscription(t.Context(), proxySubscriptionInput{
		Name: "runtime database config", URL: "https://subscription.example/list",
	})
	if err != nil {
		t.Fatalf("create subscription using runtime MySQL config: %v", err)
	}
	if len(view.Subscriptions) != 1 || view.Subscriptions[0].LastRefreshAt == nil {
		t.Fatalf("subscription refresh timestamp was not read using runtime MySQL config: %+v", view.Subscriptions)
	}
}

func TestVLESSSubscriptionMySQL(t *testing.T) {
	s, db := openRelayTestStore(t)
	const uuid = "a21733fb-66df-4ecc-b722-004f8c76fe76"
	body := "vless://" + uuid + "@proxy.example:443?type=tcp&security=none&encryption=none#A"
	s.proxySubscriptionFetcher = func(context.Context, string) ([]byte, error) { return []byte(body), nil }
	view, err := s.createProxySubscription(t.Context(), proxySubscriptionInput{Name: "test", URL: "https://example.com/sub"})
	if err != nil || len(view.Nodes) != 1 || !view.Nodes[0].Unencrypted {
		t.Fatalf("import: %v %+v", err, view.Nodes)
	}
	id := view.Nodes[0].ID
	raw, err := json.Marshal(view)
	if err != nil || strings.Contains(string(raw), uuid) {
		t.Fatal("management leaked credential")
	}
	var sealed []byte
	if err := db.QueryRow("SELECT secret_ciphertext FROM proxy_nodes WHERE id=?", id).Scan(&sealed); err != nil || strings.Contains(string(sealed), uuid) {
		t.Fatal("missing or plaintext credentials")
	}
	if err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		n, err := s.loadProxyNodeByID(ctx, tx, id)
		if err != nil {
			return err
		}
		if n.VLESS == nil || n.VLESS.UUID != uuid {
			return errors.New("credential mismatch")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	result, err := db.Exec("INSERT INTO stations (name,base_url,model,api_key) VALUES ('vless','https://example.com','test','')")
	if err != nil {
		t.Fatal(err)
	}
	station, err := result.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.configureEgress(egressInput{StationID: station, Mode: "fixed", ProxyID: id}); err != nil {
		t.Fatal(err)
	}
	body += "\nvless://invalid"
	if s.refreshProxySubscription(t.Context(), view.Subscriptions[0].ID) == nil {
		t.Fatal("invalid refresh succeeded")
	}
	after, err := s.proxyManagement()
	if err != nil || len(after.Nodes) != 1 || after.Nodes[0].ID != id || !after.Nodes[0].Available || after.Bindings[0].ProxyNodeID != id {
		t.Fatalf("refresh lost binding: %v", err)
	}
	for _, relay := range []bool{true, false} {
		if _, err := s.stationTransport(station, relay); err != nil {
			t.Fatal(err)
		}
	}
}
