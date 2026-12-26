package relaygauge

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"relaygauge/internal/relayprotocol"
)

func TestLeaseProbeRetriesErrorsBeforeStoppingInstance(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	s := &store{
		conn: &sql.Conn{}, leaseLost: make(chan struct{}), ctx: parent, cancel: cancel,
		instanceID:   "test-instance",
		discardLease: func(*sql.Conn) {},
		leaseCheck: func(context.Context, *sql.Conn, string) (sql.NullBool, error) {
			calls++
			if calls == 1 {
				return sql.NullBool{}, errors.New("temporary probe error")
			}
			return sql.NullBool{Bool: true, Valid: true}, nil
		},
	}

	s.checkLeaseLocked()
	if calls != 2 {
		t.Fatalf("lease probe calls = %d, want one retry", calls)
	}
	select {
	case <-s.lost():
		t.Fatal("instance was stopped after a transient probe error")
	default:
	}
	if err := parent.Err(); err != nil {
		t.Fatalf("instance context canceled after recovered probe: %v", err)
	}
}

func TestLeaseProbeStopsOnConfirmedLossOrRepeatedErrors(t *testing.T) {
	tests := []struct {
		name      string
		probe     func(int) (sql.NullBool, error)
		wantCalls int
	}{
		{
			name:      "confirmed lock loss",
			probe:     func(int) (sql.NullBool, error) { return sql.NullBool{Bool: false, Valid: true}, nil },
			wantCalls: 1,
		},
		{
			name:      "repeated probe errors",
			probe:     func(int) (sql.NullBool, error) { return sql.NullBool{}, errors.New("persistent probe error") },
			wantCalls: leaseProbeAttempts,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			s := &store{
				conn: &sql.Conn{}, leaseLost: make(chan struct{}), instanceID: "test-instance",
				discardLease: func(*sql.Conn) {},
				leaseCheck: func(context.Context, *sql.Conn, string) (sql.NullBool, error) {
					calls++
					return tc.probe(calls)
				},
			}
			s.checkLeaseLocked()
			if calls != tc.wantCalls {
				t.Fatalf("lease probe calls = %d, want %d", calls, tc.wantCalls)
			}
			select {
			case <-s.lost():
			default:
				t.Fatal("instance remained active after lease was unconfirmed")
			}
		})
	}
}

func TestStationKeyEncryption(t *testing.T) {
	withKey := func(fill byte) *store {
		block, err := aes.NewCipher(bytes.Repeat([]byte{fill}, 32))
		if err != nil {
			t.Fatal(err)
		}
		aead, err := cipher.NewGCM(block)
		if err != nil {
			t.Fatal(err)
		}
		return &store{cipher: aead}
	}
	s := withKey(1)
	const secret = "test-key-value"
	first, err := s.encryptKey(42, secret)
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.encryptKey(42, secret)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(first, second) || bytes.Contains(first, []byte(secret)) {
		t.Fatal("ciphertext should conceal the API key and use an independent nonce each time")
	}
	if value, err := s.decryptKey(42, first); err != nil || value != secret {
		t.Fatalf("API key round trip failed: %v", err)
	}
	if _, err := s.decryptKey(43, first); err == nil {
		t.Fatal("accepted ciphertext on a different station")
	}
	if _, err := withKey(2).decryptKey(42, first); err == nil {
		t.Fatal("accepted ciphertext under another master key")
	}
	first[len(first)-1] ^= 1
	if _, err := s.decryptKey(42, first); err == nil {
		t.Fatal("accepted modified ciphertext")
	}
}

func TestGroupKeyEncryption(t *testing.T) {
	block, err := aes.NewCipher(bytes.Repeat([]byte{5}, 32))
	if err != nil {
		t.Fatal(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	s := &store{cipher: aead}
	sealed, err := s.encryptGroupKey(12, "group-key")
	if err != nil {
		t.Fatal(err)
	}
	if key, err := s.decryptGroupKey(12, sealed); err != nil || key != "group-key" {
		t.Fatalf("group key round trip failed: %v", err)
	}
	if _, err := s.decryptGroupKey(13, sealed); err == nil {
		t.Fatal("accepted ciphertext on a different group")
	}
	if _, err := s.decryptKey(12, sealed); err == nil {
		t.Fatal("accepted group ciphertext as a station key")
	}
}

func TestGroupMultiplierValidationAndJSONDefaults(t *testing.T) {
	for _, value := range []float64{0, 1, 1.25, 0.00000001} {
		if err := validateMultiplier(value); err != nil {
			t.Errorf("accepted multiplier %v was rejected: %v", value, err)
		}
	}
	for _, value := range []float64{-1, 1.000000001, 10_000_000_000, math.Inf(1), math.NaN()} {
		if err := validateMultiplier(value); err == nil {
			t.Errorf("invalid multiplier %v was accepted", value)
		}
	}
	var omitted, zero GroupInput
	if err := json.Unmarshal([]byte(`{"name":"one","model":"m"}`), &omitted); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"name":"zero","model":"m","multiplier":0}`), &zero); err != nil {
		t.Fatal(err)
	}
	if omitted.Multiplier != 1 || zero.Multiplier != 0 {
		t.Fatalf("multiplier defaults = %v and %v, want 1 and 0", omitted.Multiplier, zero.Multiplier)
	}
	var cached GroupInput
	if err := json.Unmarshal([]byte(`{"name":"cached","model":"m","models":["gpt-5-mini","gpt-5"]}`), &cached); err != nil {
		t.Fatal(err)
	}
	if len(cached.Models) != 2 || cached.Models[0] != "gpt-5-mini" || cached.Models[1] != "gpt-5" {
		t.Fatalf("cached models were not decoded: %#v", cached.Models)
	}
	models, err := normalizeGroupModels([]string{"gpt-5-mini", "gpt-5-mini", "gpt-5"})
	if err != nil || len(models) != 2 || models[0] != "gpt-5-mini" || models[1] != "gpt-5" {
		t.Fatalf("model list normalization = %#v, %v", models, err)
	}
	if _, err := normalizeGroupModels([]string{"gpt-5-mini", "  "}); err == nil {
		t.Fatal("accepted an empty model ID in a cached list")
	}
}

// Opt in only on the runner's disposable instance, including disk runs.
func parallelDatabaseTest(t *testing.T) {
	t.Helper()
	if os.Getenv("RELAYGAUGE_TEST_PARALLEL_DB") == "1" {
		t.Parallel()
	}
}

func measureTestPhase(t *testing.T, phase string) func() {
	if os.Getenv("RELAYGAUGE_TEST_TIMINGS") != "1" {
		return func() {}
	}
	started := time.Now()
	return func() {
		t.Logf("test_phase %s %d", phase, time.Since(started).Microseconds())
	}
}

func newTestDatabase(t *testing.T) *sql.DB {
	t.Helper()
	return newTestDatabaseInZone(t, "")
}

func newTestDatabaseInZone(t *testing.T, zone string) *sql.DB {
	t.Helper()
	socket := os.Getenv("PELICAN_TEST_MYSQL_SOCKET")
	if socket == "" {
		t.Skip("run ./scripts/test.sh full for a disposable MySQL instance")
	}
	defer measureTestPhase(t, "create_database")()
	config := mysqlTestAdminConfig(t)
	config.Net, config.Addr = "unix", socket
	admin, err := sql.Open("mysql", config.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	config.DBName = "pelican_test_" + hex.EncodeToString(suffix)
	if _, err := admin.Exec("CREATE DATABASE " + config.DBName); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		defer measureTestPhase(t, "drop_database")()
		if _, err := admin.Exec("DROP DATABASE " + config.DBName); err != nil {
			t.Error(err)
		}
	})
	config.User, config.Passwd = config.DBName, hex.EncodeToString(suffix)
	account := "'" + config.User + "'@'localhost'"
	if _, err := admin.Exec("CREATE USER " + account + " IDENTIFIED BY '" + config.Passwd + "'"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		defer measureTestPhase(t, "drop_user")()
		if _, err := admin.Exec("DROP USER " + account); err != nil {
			t.Error(err)
		}
	})
	if _, err := admin.Exec("GRANT CREATE, SELECT, INSERT, UPDATE, DELETE, REFERENCES ON `" + mysqlGrantSchemaIdentifier(config.DBName) + "`.* TO " + account); err != nil {
		t.Fatal(err)
	}
	config.InterpolateParams = os.Getenv("RELAYGAUGE_TEST_INTERPOLATE") == "1"
	if zone != "" {
		config.Params = map[string]string{"time_zone": "'" + zone + "'"}
	}
	db, err := sql.Open("mysql", config.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func mysqlTestAdminConfig(t *testing.T) *mysql.Config {
	t.Helper()
	user := os.Getenv("PELICAN_TEST_MYSQL_USER")
	// Reject legacy shell exports before issuing any administrative SQL.
	root := os.TempDir()
	pid, err := os.ReadFile(filepath.Join(root, "mysqld.pid"))
	if err != nil || !strings.HasPrefix(filepath.Base(root), "relaygauge-test-") ||
		strings.TrimSpace(string(pid)) != os.Getenv("RELAYGAUGE_TEST_MYSQL_PID") ||
		os.Getenv("PELICAN_TEST_MYSQL_SOCKET") != filepath.Join(root, "mysql.sock") ||
		user != "relaygauge_test_admin" || os.Getenv("PELICAN_TEST_MYSQL_PASSWORD") == "" {
		t.Fatal("run ./scripts/test.sh full: expected the runner's private MySQL instance")
	}
	config := mysql.NewConfig()
	config.Net = "unix"
	config.Addr = os.Getenv("PELICAN_TEST_MYSQL_SOCKET")
	config.User = user
	config.Passwd = os.Getenv("PELICAN_TEST_MYSQL_PASSWORD")
	config.Collation = "utf8mb4_general_ci"
	config.ParseTime = true
	return config
}

func TestRelayStoreMySQL(t *testing.T) {
	db := newTestDatabase(t)
	masterKey := bytes.Repeat([]byte{23}, 32)
	expectedDB := enrollTestDatabase(t, db, masterKey)
	openStore := func() *store {
		t.Helper()
		s, err := startTestStore(t, db, expectedDB, masterKey)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.close)
		return s
	}
	s := openStore()
	const panelURL = "https://relay.example.com"
	const gatewayURL = "https://gateway.example.com/v1"
	const session = `{"session":"relay-session-value"}`
	const renewed = `{"session":"renewed-session-value"}`
	readState := func() benchmarkState {
		t.Helper()
		state, err := s.state()
		if err != nil {
			t.Fatal(err)
		}
		return state.(benchmarkState)
	}
	connection, err := s.saveRelayConnection(relayConnection{
		Name: "示例中转站", Provider: "new-api", PanelURL: panelURL, BaseURL: gatewayURL, AccountID: "42", Session: []byte(session),
	})
	if err != nil || connection.ID <= 0 || !connection.Connected || connection.StationID != 0 || len(connection.Session) != 0 {
		t.Fatalf("save connection did not return a safe unbound profile: %+v, %v", connection, err)
	}
	if state := readState(); len(state.Stations) != 0 || len(state.Runs) != 0 {
		t.Fatalf("opening a connection changed the workbench: %+v", state)
	}
	var ciphertext []byte
	if err := db.QueryRow(`SELECT session_ciphertext FROM relay_connections WHERE id = ?`, connection.ID).Scan(&ciphertext); err != nil {
		t.Fatal(err)
	}
	if len(ciphertext) <= len(session) || bytes.Contains(ciphertext, []byte(session)) {
		t.Fatal("relay session not protected by encryption")
	}
	if err := s.updateRelaySession(t.Context(), connection.ID, connection.Revision, []byte(renewed)); err != nil {
		t.Fatal(err)
	}
	loaded, err := s.loadRelayConnection(connection.ID)
	if err != nil || loaded.Revision != connection.Revision || string(loaded.Session) != renewed {
		t.Fatalf("renewed session did not round trip: %v", err)
	}

	first := relayGroupInput{ConnectionID: connection.ID, Revision: connection.Revision, RemoteID: "100", RemoteKeyID: "key-100",
		Name: "首组", Model: "gpt-5-mini", APIKey: "relay-group-key", Models: []string{"gpt-5-mini", "gpt-6.2-astra"}, Multiplier: 1.25, StableID: true}
	bad := first
	bad.Model = ""
	if _, err := s.saveRelayGroup(t.Context(), bad); err == nil || len(readState().Stations) != 0 {
		t.Fatalf("unsuccessful first group save left a station: %v", err)
	}
	saved, err := s.saveRelayGroup(t.Context(), first)
	if err != nil || saved.ID <= 0 || saved.Model != "gpt-5-mini" {
		t.Fatalf("first group save = %+v, %v", saved, err)
	}
	// MCP omits existing secrets. Only the exact account/group/key binding
	// can supply a local copy, even when upstream IDs coincide.
	service := newRelayService(s)
	mcpSession := &relayprotocol.Session{AccountID: connection.AccountID, MCP: &relayprotocol.MCPToken{}}
	panelProtocol, err := service.protocolFor("sub2api", panelURL, 0)
	if err != nil {
		t.Fatal(err)
	}
	mcp, err := relayprotocol.ForSession(panelProtocol, mcpSession)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		connectionID   int64
		groupID, keyID string
		want           bool
	}{
		{connection.ID, first.RemoteID, first.RemoteKeyID, true},
		{connection.ID + 1, first.RemoteID, first.RemoteKeyID, false},
		{connection.ID, "other-group", first.RemoteKeyID, false},
		{connection.ID, first.RemoteID, "other-key", false},
	} {
		value, err := service.relayKeySecret(t.Context(), mcp, mcpSession, tc.connectionID,
			relayprotocol.Key{ID: tc.keyID, GroupID: tc.groupID}, relayKeyOperation{})
		if tc.want && (err != nil || value != first.APIKey) ||
			!tc.want && (!errors.Is(err, relayNeedsPanel) || value != "") {
			t.Fatalf("unexpected local key resolution for %d/%s/%s: %v", tc.connectionID, tc.groupID, tc.keyID, err)
		}
	}
	state := readState()
	if len(state.Stations) != 1 || len(state.Runs) != 0 {
		t.Fatalf("first import should create one station and no run: %+v", state)
	}
	if station := state.Stations[0]; station.OfficialURL != panelURL || station.BaseURL != gatewayURL {
		t.Fatalf("station links do not match the imported addresses: %+v", station)
	}
	stationID := state.Stations[0].ID
	if err := s.saveGroupDefaultGenerationModel(detectionTarget{StationID: stationID, GroupID: saved.ID, Model: saved.Model}); err != nil {
		t.Fatal(err)
	}
	connections, err := s.listRelayConnections()
	if err != nil || len(connections) != 1 || connections[0].StationID != stationID || len(connections[0].Session) != 0 {
		t.Fatalf("imported station not linked: %+v, %v", connections, err)
	}
	conflict := connection
	conflict.ID, conflict.Revision, conflict.AccountID, conflict.StationID, conflict.Session = 0, 0, "other", stationID, []byte(session)
	if _, err := s.saveRelayConnection(conflict); err == nil {
		t.Fatal("another account claimed an associated station")
	}
	target, err := s.saveStation(StationInput{Name: "手工站点", BaseURL: "https://elsewhere.example.com", Model: "gpt-5-nano", APIKey: "manual-api-key"})
	if err != nil {
		t.Fatal(err)
	}
	conflict.StationID = target.(stationView).ID
	if _, err := s.saveRelayConnection(conflict); err == nil {
		t.Fatal("connected a relay account to a mismatched Base URL")
	}
	if manual := readState().Stations[1]; manual.ID != conflict.StationID || manual.OfficialURL != "" {
		t.Fatalf("manual station unexpectedly has an official URL: %+v", manual)
	}
	if _, err := db.Exec("UPDATE relay_connections SET panel_url = ? WHERE id = ?", "http://relay.example.com", connection.ID); err != nil {
		t.Fatal(err)
	}
	if station := readState().Stations[0]; station.OfficialURL != "" {
		t.Fatalf("an invalid panel address was exposed as the official URL: %+v", station)
	}
	if _, err := db.Exec("UPDATE relay_connections SET panel_url = ? WHERE id = ?", panelURL, connection.ID); err != nil {
		t.Fatal(err)
	}

	const preservedHTML = "<!doctype html><html>historic relay work</html>"
	res, err := db.Exec(`INSERT INTO runs (station_id, station_name, base_url, model, created_at, status, html)
		VALUES (?, ?, ?, ?, ?, 'success', ?)`, stationID, connection.Name, connection.BaseURL, saved.Model, "2026-12-07T00:00:00.000+00:00", preservedHTML)
	if err != nil {
		t.Fatal(err)
	}
	runID, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO run_groups (run_id, group_id, group_name, multiplier) VALUES (?, ?, ?, ?)`, runID, saved.ID, saved.Name, saved.Multiplier); err != nil {
		t.Fatal(err)
	}
	updated := first
	updated.Name, updated.Model, updated.Models, updated.Multiplier = "远端改名", "gpt-6.2-astra", []string{"gpt-6.2-astra"}, 2
	updated.RemoteKeyID, updated.APIKey = "replacement", "replacement-key"
	newGroup, err := s.saveRelayGroup(t.Context(), updated)
	if err != nil || newGroup.ID != saved.ID || newGroup.Model != saved.Model || newGroup.Name != updated.Name || !slices.Equal(newGroup.Models, updated.Models) {
		t.Fatalf("stable match did not preserve current model and history while updating group: %+v, %v", newGroup, err)
	}
	updated.ExpectedModel = "stale-model"
	if _, err := s.saveRelayGroup(t.Context(), updated); err == nil {
		t.Fatal("changed current model from a stale preview")
	}
	updated.ExpectedModel = saved.Model
	if group, err := s.saveRelayGroup(t.Context(), updated); err != nil || group.Model != "gpt-6.2-astra" {
		t.Fatalf("confirmed model change = %+v, %v", group, err)
	}
	state = readState()
	if group := state.Stations[0].Groups[0]; group.Model != updated.Model || group.DefaultGenerationModel != first.Model ||
		slices.Contains(group.Models, group.DefaultGenerationModel) {
		t.Fatalf("relay sync did not retain the default after the model disappeared from the catalog: %+v", group)
	}
	if len(state.Runs) != 1 || state.Runs[0].ID != runID || state.Runs[0].GroupID == nil || *state.Runs[0].GroupID != saved.ID ||
		state.Runs[0].GroupName != first.Name || state.Runs[0].Model != first.Model || state.Runs[0].Multiplier != first.Multiplier {
		t.Fatalf("import or update altered history: %+v", state.Runs)
	}

	if _, err := s.saveStation(StationInput{ID: &stationID, Name: connection.Name, BaseURL: "https://elsewhere.example.com", Groups: []GroupInput{
		{ID: saved.ID, Name: updated.Name, Model: "gpt-6.2-astra", APIKey: "move-key", Multiplier: 1},
	}}); err == nil {
		t.Fatal("manual save moved an imported group to another endpoint")
	}
	manual, err := s.saveStation(StationInput{ID: &stationID, Name: connection.Name, BaseURL: connection.BaseURL, Groups: []GroupInput{
		{ID: saved.ID, Name: updated.Name, Model: "gpt-6.2-astra", Multiplier: 2},
		{Name: "手工分组", Model: "gpt-5-nano", APIKey: "manually-entered-key", Multiplier: 1},
	}})
	if err != nil {
		t.Fatal(err)
	}
	manualGroupID := manual.(stationView).Groups[1].ID
	nameOnly := first
	nameOnly.StableID, nameOnly.RemoteID, nameOnly.Name, nameOnly.LocalGroupID = false, "named-group", "手工分组", manualGroupID
	if _, err := s.saveRelayGroup(t.Context(), nameOnly); !errors.Is(err, relayMatchRequired) {
		t.Fatalf("unconfirmed name match was accepted: %v", err)
	}
	nameOnly.LocalGroupID, nameOnly.Name = 0, "单独保存"
	third, err := s.saveRelayGroup(t.Context(), nameOnly)
	if err != nil || third.ID == manualGroupID {
		t.Fatalf("saving with a new local name = %+v, %v", third, err)
	}
	if err := s.syncRelayGroups(t.Context(), connection.ID, connection.Revision, []string{}); err != nil {
		t.Fatal(err)
	}
	state = readState()
	groups := state.Stations[0].Groups
	if len(groups) != 3 || !groups[0].RelayUnavailable || groups[1].RelayUnavailable || !groups[2].RelayUnavailable {
		t.Fatalf("revocation states affect wrong groups: %+v", groups)
	}
	if err := s.saveGroupDefaultGenerationModel(detectionTarget{StationID: stationID, GroupID: saved.ID, Model: updated.Model}); !errors.Is(err, errRelayGroupUnavailable) {
		t.Fatalf("saving a revoked group's default model = %v", err)
	}
	if _, err := s.startGroupRuns([]RunTarget{{StationID: stationID, GroupID: manualGroupID}, {StationID: stationID, GroupID: saved.ID}}); !errors.Is(err, errRelayGroupUnavailable) || len(readState().Runs) != 1 {
		t.Fatalf("revoked group added a generation task or altered run history: %v", err)
	}
	if html, err := s.preview(runID); err != nil || html != preservedHTML {
		t.Fatalf("revocation affected old HTML: %v", err)
	}
	nameOnly.RemoteID, nameOnly.LocalGroupID, nameOnly.ConfirmMatch = "named-group-renamed", third.ID, true
	if group, err := s.saveRelayGroup(t.Context(), nameOnly); err != nil || group.ID != third.ID || group.RelayUnavailable {
		t.Fatalf("explicitly confirmed name-only rename = %+v, %v", group, err)
	}
	bindings, err := s.listRelayBindings(connection.ID)
	if err != nil || len(bindings) != 2 || bindings[0].RemoteKeyID != updated.RemoteKeyID || bindings[1].RemoteID != nameOnly.RemoteID {
		t.Fatalf("bad relay binding metadata: %+v, %v", bindings, err)
	}
	separate := nameOnly
	separate.LocalGroupID, separate.CreateSeparate = 0, true
	if _, err := s.saveRelayGroup(t.Context(), separate); !errors.Is(err, relayMatchRequired) {
		t.Fatalf("duplicate requested local name was accepted: %v", err)
	}
	if groups := readState().Stations[0].Groups; groups[2].RelayUnavailable {
		t.Fatal("failed import archived the existing binding")
	}
	separate.Name = "另一个本地名称"
	separateGroup, err := s.saveRelayGroup(t.Context(), separate)
	if err != nil || separateGroup.ID == third.ID {
		t.Fatalf("explicitly requested separate name-only group: %+v, %v", separateGroup, err)
	}
	if groups := readState().Stations[0].Groups; len(groups) != 4 || !groups[2].RelayUnavailable || groups[3].RelayUnavailable {
		t.Fatalf("separate group did not retain previous visible configuration in unavailable state: %+v", groups)
	}

	op, created, err := s.beginRelayKeyOperation(t.Context(), connection.ID, connection.Revision, "new-remote", "operation-one")
	if err != nil || !created || op.Status != "unknown" {
		t.Fatalf("initial operation = %+v, %t, %v", op, created, err)
	}
	s.close()
	s = openStore()
	if group := readState().Stations[0].Groups[0]; group.DefaultGenerationModel != first.Model {
		t.Fatalf("restart lost the default generation model: %+v", group)
	}
	op, created, err = s.beginRelayKeyOperation(t.Context(), connection.ID, connection.Revision, "new-remote", "would-duplicate")
	if err != nil || created || op.ID != "operation-one" || op.Status != "unknown" {
		t.Fatalf("restart lost pending operation: %+v, %t, %v", op, created, err)
	}
	if err := s.completeRelayKeyOperation(t.Context(), connection.ID, op.ID, "created-key", ""); err != nil {
		t.Fatal(err)
	}
	op, err = s.loadRelayKeyOperation(connection.ID, "new-remote")
	if err != nil || op.Status != "unknown" || op.RemoteKeyID != "created-key" || op.APIKey != "" {
		t.Fatalf("unrevealed remote key was not recorded safely: %v", err)
	}
	const key = "key-from-remote"
	if err := s.completeRelayKeyOperation(t.Context(), connection.ID, op.ID, "created-key", key); err != nil {
		t.Fatal(err)
	}
	op, err = s.loadRelayKeyOperation(connection.ID, "new-remote")
	if err != nil || op.Status != "completed" || op.APIKey != key {
		t.Fatalf("completed remote key was not obtained: %v", err)
	}
	if err := db.QueryRow(`SELECT key_ciphertext FROM relay_key_operations WHERE operation_id = ?`, op.ID).Scan(&ciphertext); err != nil {
		t.Fatal(err)
	}
	if len(ciphertext) <= len(key) || bytes.Contains(ciphertext, []byte(key)) {
		t.Fatal("API Key for the completed operation was not protected by encryption")
	}
	createdGroup := first
	createdGroup.RemoteID, createdGroup.RemoteKeyID, createdGroup.APIKey, createdGroup.Name = "new-remote", op.RemoteKeyID, key, "新建测试 Key 的分组"
	if _, err := s.saveRelayGroup(t.Context(), createdGroup); err != nil {
		t.Fatal(err)
	}
	op, err = s.loadRelayKeyOperation(connection.ID, "new-remote")
	if err != nil || op.Status != "completed" || op.RemoteKeyID != createdGroup.RemoteKeyID || op.APIKey != "" {
		t.Fatalf("successfully saved group did not discard temporary Key ciphertext: %v", err)
	}
	if err := s.clearRelayKeyOperation(t.Context(), connection.ID, op.ID); err != nil {
		t.Fatal(err)
	}
	if _, created, err := s.beginRelayKeyOperation(t.Context(), connection.ID, connection.Revision, "new-remote", "new-operation"); err != nil || !created {
		t.Fatalf("cleared operation did not allow a new request: %v", err)
	}
	if err := s.disconnectRelayConnection(t.Context(), connection.ID); err != nil {
		t.Fatal(err)
	}
	loaded, err = s.loadRelayConnection(connection.ID)
	if err != nil || loaded.Connected || len(loaded.Session) != 0 || loaded.Revision == connection.Revision || loaded.StationID != stationID {
		t.Fatalf("disconnect did not remove the stored session: %v", err)
	}
	if _, err := s.saveRelayGroup(t.Context(), first); !errors.Is(err, relayConnectionChanged) {
		t.Fatalf("old connection preview saved after disconnect: %v", err)
	}
}

func TestStoreMySQL(t *testing.T) {
	db := newTestDatabase(t)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	masterKey := bytes.Repeat([]byte{11}, 32)
	expectedDB := enrollTestDatabase(t, db, masterKey)
	s, err := startTestStore(t, db, expectedDB, masterKey)
	if err != nil {
		t.Fatal(err)
	}
	s.close()

	const mockHTML = "<!doctype html><html><body><svg></svg></body></html>"
	expectedKey := "old-key"
	waiting := make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+expectedKey {
			t.Error("upstream did not receive the preserved API key")
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" {
			t.Errorf("upstream received unexpected request %s %s", r.Method, r.URL.Path)
		}
		var request generationResponsesRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || !request.valid() {
			t.Errorf("upstream did not receive a valid generation request: %v", err)
		}
		if request.Model == "gpt-5-wait-for-cancel" {
			waiting <- struct{}{}
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
				t.Error("shutdown did not cancel the upstream request")
			}
			return
		}
		writeGenerationStream(w, mockHTML)
	}))
	t.Cleanup(upstream.Close)
	exec("INSERT INTO stations (name, base_url, model, api_key) VALUES ('旧站点', ?, 'old-model', ?), ('长密钥', ?, 'long-key-model', ?)",
		upstream.URL, expectedKey, upstream.URL, strings.Repeat("a", 65535))
	exec(`INSERT INTO runs (station_id, station_name, base_url, model, created_at, status, html)
		VALUES (1, '旧站点', ?, 'old-model', '2026-12-06T00:00:00.000+00:00', 'success', ?),
		       (1, '旧站点', ?, 'old-model', '2026-12-06T00:00:00.000+00:00', 'running', NULL)`, upstream.URL, mockHTML, upstream.URL)
	s, err = startTestStore(t, db, expectedDB, masterKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	if _, err := s.startRuns([]int64{1}); !errors.Is(err, errGPTModelRequired) {
		t.Fatalf("generation for a historical non-GPT model returned %v", err)
	}
	if preview, err := s.preview(1); err != nil || preview != mockHTML {
		t.Fatalf("historical non-GPT result is unreadable: %v", err)
	}
	if _, err := s.saveStation(StationInput{Name: "不支持的模型", BaseURL: upstream.URL, Model: "claude-sonnet-4", APIKey: "new-key"}); !errors.Is(err, errGPTModelRequired) {
		t.Fatalf("non-GPT configuration returned %v", err)
	}
	var marker string
	var before []byte
	if err := db.QueryRow(`SELECT stations.api_key, station_secrets.ciphertext FROM stations
		JOIN station_secrets ON stations.id = station_secrets.station_id WHERE stations.id = 1`).Scan(&marker, &before); err != nil {
		t.Fatal(err)
	}
	if marker != encryptedKey || bytes.Contains(before, []byte(expectedKey)) {
		t.Fatal("legacy API key remained readable in database tables")
	}
	created, err := s.saveStation(StationInput{Name: "新站点", BaseURL: upstream.URL, Model: "gpt-5", APIKey: "new-key"})
	if err != nil {
		t.Fatal(err)
	}
	createdID := created.(stationView).ID
	if _, err := s.saveStation(StationInput{ID: &createdID, Name: "新站点", BaseURL: upstream.URL, Model: "gpt-5", APIKey: "rotated-key"}); err != nil {
		t.Fatal(err)
	}
	var rotated []byte
	if err := db.QueryRow("SELECT ciphertext FROM station_secrets WHERE station_id = ?", createdID).Scan(&rotated); err != nil {
		t.Fatal(err)
	}
	if key, err := s.decryptKey(createdID, rotated); err != nil || key != "rotated-key" {
		t.Fatalf("rotated API key did not persist: %v", err)
	}
	if legacy, err := s.preview(1); err != nil || legacy != mockHTML {
		t.Fatalf("legacy preview was lost: %v", err)
	}
	if _, err := s.preview(2); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unfinished run was available for preview: %v", err)
	}
	assertStatus := func(id int64, status, message string) {
		t.Helper()
		var gotStatus, gotMessage string
		if err := db.QueryRow("SELECT status, COALESCE(error, '') FROM runs WHERE id = ?", id).Scan(&gotStatus, &gotMessage); err != nil {
			t.Fatal(err)
		}
		if gotStatus != status || gotMessage != message {
			t.Fatalf("run %d = (%q, %q), want (%q, %q)", id, gotStatus, gotMessage, status, message)
		}
	}
	assertStatus(2, "error", restartedMessage)
	stationID := int64(1)
	if _, err := s.saveStation(StationInput{ID: &stationID, Name: "改名", BaseURL: upstream.URL, Model: "gpt-5"}); err != nil {
		t.Fatal(err)
	}
	var after []byte
	if err := db.QueryRow("SELECT ciphertext FROM station_secrets WHERE station_id = 1").Scan(&after); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("editing without an API key changed the saved secret: %v", err)
	}
	var defaultGroupID int64
	var storedGroupName, defaultGroupModel string
	var defaultMultiplier float64
	if err := db.QueryRow(`SELECT id, name, model, multiplier FROM station_groups
		WHERE station_id = 1 AND active = 1 ORDER BY position, id LIMIT 1`).Scan(
		&defaultGroupID, &storedGroupName, &defaultGroupModel, &defaultMultiplier); err != nil {
		t.Fatal(err)
	}
	if defaultGroupID <= 0 || storedGroupName != defaultGroupName || defaultGroupModel != "gpt-5" || defaultMultiplier != 1 {
		t.Fatalf("migrated default group = (%d, %q, %q, %v)", defaultGroupID, storedGroupName, defaultGroupModel, defaultMultiplier)
	}
	grouped, err := s.saveStation(StationInput{ID: &stationID, Name: "改名", BaseURL: upstream.URL, Groups: []GroupInput{
		{ID: defaultGroupID, Name: "主组", Model: "gpt-5", Models: []string{"gpt-5-mini", "gpt-5-nano"}, Multiplier: 1.25},
		{Name: "备用组", Model: "gpt-5", Models: []string{}, APIKey: expectedKey, Multiplier: 0.5},
	}})
	if err != nil {
		t.Fatal(err)
	}
	groups := grouped.(stationView).Groups
	if len(groups) != 2 || groups[0].ID <= 0 || groups[1].ID <= 0 || groups[0].Multiplier != 1.25 || groups[1].Multiplier != 0.5 {
		t.Fatalf("saved groups = %#v", groups)
	}
	if len(groups[0].Models) != 2 || groups[0].Models[0] != "gpt-5-mini" || groups[0].Models[1] != "gpt-5-nano" {
		t.Fatalf("saved model cache = %#v", groups[0].Models)
	}
	if err := s.saveGroupModels(stationID, groups[0].ID, upstream.URL, expectedKey, []string{"gpt-5", "gpt-5-mini"}); err != nil {
		t.Fatal(err)
	}
	if err := s.saveGroupModels(stationID, groups[0].ID, upstream.URL+"/changed", expectedKey, []string{"stale-model"}); err == nil {
		t.Fatal("cached models from another URL")
	}
	stateValue, err := s.state()
	if err != nil {
		t.Fatal(err)
	}
	stateAfterQuery := stateValue.(benchmarkState)
	var cachedGroup groupView
	for _, station := range stateAfterQuery.Stations {
		if station.ID == stationID {
			cachedGroup = station.Groups[0]
			break
		}
	}
	if len(cachedGroup.Models) != 2 || cachedGroup.Models[0] != "gpt-5" || cachedGroup.Models[1] != "gpt-5-mini" {
		t.Fatalf("refreshed model cache was not returned in state: %#v", cachedGroup.Models)
	}
	if key, err := s.lookupGroupKey(stationID, groups[1].ID, upstream.URL); err != nil || key != expectedKey {
		t.Fatalf("lookup saved group key: %v", err)
	}
	if _, err := s.lookupGroupKey(stationID, groups[1].ID, upstream.URL+"/changed"); err == nil {
		t.Fatal("group lookup accepted an address different from the saved Base URL")
	}
	expectedModel := groups[0].Model
	groupRunIDs, err := s.startGroupRuns([]RunTarget{
		{StationID: stationID, GroupID: groups[0].ID},
		{StationID: stationID, GroupID: groups[0].ID, ExpectedModel: &expectedModel},
		{StationID: stationID, GroupID: groups[1].ID},
	})
	if err != nil || len(groupRunIDs) != 2 {
		t.Fatalf("start runs for groups: %v, %v", groupRunIDs, err)
	}
	for _, id := range groupRunIDs {
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			preview, err := s.preview(id)
			if err == nil && preview == mockHTML {
				break
			}
			if time.Now().After(deadline) || !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("group run %d preview was unavailable: %v", id, err)
			}
		}
	}
	var snapshotName string
	var snapshotMultiplier float64
	if err := db.QueryRow("SELECT group_name, multiplier FROM run_groups WHERE run_id = ?", groupRunIDs[1]).Scan(&snapshotName, &snapshotMultiplier); err != nil {
		t.Fatal(err)
	}
	if snapshotName != "备用组" || snapshotMultiplier != 0.5 {
		t.Fatalf("group run snapshot = (%q, %v)", snapshotName, snapshotMultiplier)
	}
	if _, err := s.saveStation(StationInput{ID: &stationID, Name: "改名", BaseURL: upstream.URL, Groups: []GroupInput{
		{ID: groups[0].ID, Name: "主组改名", Model: "gpt-5-mini", Multiplier: 1.25},
	}}); err != nil {
		t.Fatal(err)
	}
	var beforeStaleRequest, afterStaleRequest int
	if err := db.QueryRow("SELECT COUNT(*) FROM runs").Scan(&beforeStaleRequest); err != nil {
		t.Fatal(err)
	}
	rejectedRunIDs, err := s.startGroupRuns([]RunTarget{
		{StationID: stationID, GroupID: groups[0].ID},
		{StationID: stationID, GroupID: groups[0].ID, ExpectedModel: &expectedModel},
	})
	var invalid validationError
	if len(rejectedRunIDs) != 0 || !errors.As(err, &invalid) || !strings.Contains(invalid.Error(), "分组模型已更改") {
		t.Fatalf("stale run request = %v, %v", rejectedRunIDs, err)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM runs").Scan(&afterStaleRequest); err != nil || afterStaleRequest != beforeStaleRequest {
		t.Fatalf("stale request changed run count from %d to %d: %v", beforeStaleRequest, afterStaleRequest, err)
	}
	var activeGroups int
	if err := db.QueryRow("SELECT COUNT(*) FROM station_groups WHERE station_id = 1 AND active = 1").Scan(&activeGroups); err != nil || activeGroups != 1 {
		t.Fatalf("active groups after removal = %d, err = %v", activeGroups, err)
	}
	if _, err := s.lookupGroupKey(stationID, groups[1].ID, upstream.URL); err == nil {
		t.Fatal("removed group remained available for key lookup")
	}
	if _, err := s.saveStation(StationInput{ID: &stationID, Name: "不要覆盖", BaseURL: upstream.URL, Groups: []GroupInput{
		{ID: groups[0].ID, Name: "回滚前", Model: "gpt-5", Multiplier: 1.25},
		{ID: 999999, Name: "不存在", Model: "gpt-5", APIKey: expectedKey, Multiplier: 1},
	}}); err == nil {
		t.Fatal("invalid group list was saved")
	}
	var savedStationName, savedGroupName string
	if err := db.QueryRow("SELECT name FROM stations WHERE id = 1").Scan(&savedStationName); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT name FROM station_groups WHERE id = ?", groups[0].ID).Scan(&savedGroupName); err != nil {
		t.Fatal(err)
	}
	if savedStationName != "改名" || savedGroupName != "主组改名" {
		t.Fatalf("failed save was not atomic: station=%q group=%q", savedStationName, savedGroupName)
	}
	if _, err := s.saveStation(StationInput{ID: &stationID, Name: "改名", BaseURL: upstream.URL + "/other", Groups: []GroupInput{
		{ID: groups[0].ID, Name: "主组改名", Model: "gpt-5", Multiplier: 1.25},
	}}); err == nil {
		t.Fatal("URL edit preserved an old group key without re-entry")
	}
	runIDs, err := s.startRuns([]int64{1, 1})
	if err != nil || len(runIDs) != 1 {
		t.Fatalf("start deduplicated runs: %v, %v", runIDs, err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		preview, err := s.preview(runIDs[0])
		if err == nil && preview == mockHTML {
			break
		}
		if time.Now().After(deadline) || !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("new run preview was unavailable: %v", err)
		}
	}
	assertStatus(runIDs[0], "success", "")
	view, err := s.state()
	if err != nil {
		t.Fatal(err)
	}
	runs := view.(benchmarkState).Runs
	for _, hiddenID := range []int64{1, 2, groupRunIDs[1]} {
		if slices.ContainsFunc(runs, func(run runView) bool { return run.ID == hiddenID }) {
			t.Errorf("legacy run %d should be hidden from the workbench", hiddenID)
		}
	}
	if preview, err := s.preview(groupRunIDs[1]); err != nil || preview != mockHTML {
		t.Fatalf("removed group's historical preview was lost: %v", err)
	}
	for _, want := range []struct {
		id         int64
		groupID    int64
		groupName  string
		multiplier float64
	}{
		{groupRunIDs[0], groups[0].ID, "主组", 1.25},
		{runIDs[0], groups[0].ID, "主组改名", 1.25},
	} {
		index := slices.IndexFunc(runs, func(run runView) bool { return run.ID == want.id })
		if index < 0 {
			t.Fatalf("missing run %d in state", want.id)
		}
		got := runs[index]
		if (got.GroupID == nil) != (want.groupID == 0) ||
			(got.GroupID != nil && *got.GroupID != want.groupID) ||
			got.GroupName != want.groupName || got.Multiplier != want.multiplier {
			gotJSON, _ := json.Marshal(got)
			t.Fatalf("run %d state = %s, want group ID %d, name %q, multiplier %v", want.id, gotJSON, want.groupID, want.groupName, want.multiplier)
		}
	}
	publicState, err := json.Marshal(view)
	if err != nil || bytes.Contains(publicState, []byte(expectedKey)) || bytes.Contains(publicState, []byte("api_key")) ||
		!bytes.Contains(publicState, fmt.Appendf(nil, `"group_id":%d`, groups[0].ID)) {
		t.Fatalf("public state failed JSON encoding, key secrecy or group ID checks: %v", err)
	}
	startBlockedRun := func(s *store, apiKey string) int64 {
		t.Helper()
		if _, err := s.saveStation(StationInput{ID: &stationID, Name: "改名", BaseURL: upstream.URL, Model: "gpt-5-wait-for-cancel", APIKey: apiKey}); err != nil {
			t.Fatal(err)
		}
		ids, err := s.startRuns([]int64{stationID})
		if err != nil || len(ids) != 1 {
			t.Fatalf("start cancellable run: %v, %v", ids, err)
		}
		select {
		case <-waiting:
		case <-time.After(5 * time.Second):
			t.Fatal("upstream did not receive cancellable run")
		}
		return ids[0]
	}
	stoppedRun := startBlockedRun(s, "")
	s.close()
	assertStatus(stoppedRun, "error", stoppedMessage)
	if wrong, err := startTestStore(t, db, expectedDB, bytes.Repeat([]byte{12}, 32)); err == nil {
		wrong.close()
		t.Fatal("store started with the wrong master key")
	} else if !strings.Contains(err.Error(), "主密钥") {
		t.Fatalf("unexpected error with the wrong master key: %v", err)
	}
	s, err = startTestStore(t, db, expectedDB, masterKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	readCachedModels := func() []string {
		t.Helper()
		state, err := s.state()
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range state.(benchmarkState).Stations {
			if item.ID == stationID {
				return item.Groups[0].Models
			}
		}
		t.Fatal("missing station after restart")
		return nil
	}
	if got := readCachedModels(); !slices.Equal(got, []string{"gpt-5", "gpt-5-mini"}) {
		t.Fatalf("cache after ordinary edits and restart = %v", got)
	}
	if err := s.saveGroupModels(stationID, defaultGroupID, upstream.URL, expectedKey, []string{}); err != nil {
		t.Fatal(err)
	}
	if got := readCachedModels(); got == nil || len(got) != 0 {
		t.Fatalf("empty refresh did not replace old list: %v", got)
	}
	if _, err := s.saveStation(StationInput{ID: &stationID, Name: "改名", BaseURL: upstream.URL, Model: "gpt-5", APIKey: "new-key"}); err != nil {
		t.Fatal(err)
	}
	if err := s.saveGroupModels(stationID, defaultGroupID, upstream.URL, expectedKey, []string{"old-key-model"}); err == nil {
		t.Fatal("accepted a late query result after key rotation")
	}
	orphanedRun := startBlockedRun(s, expectedKey)
	var sessionID int64
	if err := db.QueryRow("SELECT IS_USED_LOCK(?)", instanceLockPrefix+s.instanceID).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	exec(fmt.Sprintf("KILL CONNECTION %d", sessionID))
	if _, err := s.state(); err == nil {
		t.Fatal("old store accessed the database after losing its physical connection")
	}
	select {
	case <-s.lost():
	case <-time.After(5 * time.Second):
		t.Fatal("store did not report database session loss")
	}
	newInstance, err := startTestStore(t, db, expectedDB, masterKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(newInstance.close)
	assertStatus(orphanedRun, "error", stoppedMessage)
}

func readTestTarget(t *testing.T, db *sql.DB) databaseTarget {
	t.Helper()
	target := databaseTarget{DatabaseID: "2b274c65d147405381c91bbb7522ec93"}
	err := db.QueryRow("SELECT @@server_uuid, DATABASE(), CURRENT_USER()").Scan(&target.ServerUUID, &target.Database, &target.Account)
	if err != nil {
		t.Fatal(err)
	}
	return target
}

func enrollTestDatabase(t *testing.T, db *sql.DB, key []byte) databaseTarget {
	t.Helper()
	target := readTestTarget(t, db)
	s, err := connectStore(t.Context(), db, key)
	if err != nil {
		t.Fatal(err)
	}
	defer s.conn.Close()
	if err := s.enrollIdentity(t.Context(), target); err != nil {
		t.Fatal(err)
	}
	return target
}

func startTestStore(t *testing.T, db *sql.DB, target databaseTarget, key []byte) (*store, error) {
	t.Helper()
	return startTestStoreOnNode(t, db, target, key, "")
}

// Bind identity before startup launches the subscription scheduler.
func testNodePair(t *testing.T) (*store, *store, *sql.DB) {
	t.Helper()
	db := newTestDatabase(t)
	key := bytes.Repeat([]byte{73}, 32)
	target := enrollTestDatabase(t, db, key)
	open := func(id string) *store {
		t.Helper()
		s, err := startTestStoreOnNode(t, db, target, key, id)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.close)
		return s
	}
	return open("node-a"), open("node-b"), db
}

func startTestStoreOnNode(t *testing.T, db *sql.DB, target databaseTarget, key []byte, nodeID string) (*store, error) {
	t.Helper()
	s, err := connectStore(t.Context(), db, key)
	if err != nil {
		return nil, err
	}
	s.nodeID = nodeID
	if err := s.verifyDatabase(t.Context(), target); err != nil {
		s.conn.Close()
		return nil, err
	}
	defer measureTestPhase(t, "store_start")()
	if err := s.start(t.Context(), target.Database); err != nil {
		discardConnection(s.conn)
		return nil, err
	}
	return s, nil
}
