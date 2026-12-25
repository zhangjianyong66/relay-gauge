package relaygauge

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	preflightAccessPassword = "workbench-preflight-password"
	preflightStoredToken    = "existing-channel-token"
	preflightChannelOrigin  = "https://channel.example.com"
	preflightHistoricalHTML = "<!doctype html><html>existing workbench output</html>"
)

func preflightTestTarget(t *testing.T, db *sql.DB) mysqlSettings {
	t.Helper()
	target := readTestTarget(t, db)
	return mysqlSettings{
		Socket:   os.Getenv("PELICAN_TEST_MYSQL_SOCKET"),
		Database: target.Database,
		User:     target.Database,
		Password: strings.TrimPrefix(target.Database, "pelican_test_"),
		Target:   target,
	}
}

func writePreflightTestConfig(t *testing.T, config mysqlSettings, key string) string {
	t.Helper()
	dir := t.TempDir()
	writeWorkspaceConfig(t, dir, config, key, preflightAccessPassword)
	return dir
}

func writeWorkspaceConfig(t *testing.T, dir string, config mysqlSettings, key, password string) {
	t.Helper()
	data, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		"mysql.json": string(data), "master-key": key, "access-password": password,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func preflightTestRows(t *testing.T, db *sql.DB, query string) []string {
	t.Helper()
	rows, err := db.Query(query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var values []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			t.Fatal(err)
		}
		values = append(values, value)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return values
}

// All current-version subprocesses use the same build. Historical pairs
// supplied to sharedTestBinaries are independent of this executable.
var workbenchBuildDir string

var buildWorkbench = sync.OnceValues(func() (string, error) {
	dir, err := os.MkdirTemp("", "relaygauge-build-")
	if err != nil {
		return "", err
	}
	workbenchBuildDir = dir
	bin := filepath.Join(dir, "relaygauge")
	build := exec.Command("go", "build", "-o", bin, "./cmd/relaygauge")
	build.Dir = "../.."
	if output, err := build.CombinedOutput(); err != nil {
		return "", fmt.Errorf("build workbench: %w\n%s", err, output)
	}
	return bin, nil
})

func currentWorkbench(t *testing.T) string {
	t.Helper()
	defer measureTestPhase(t, "build")()
	bin, err := buildWorkbench()
	if err != nil {
		t.Fatal(err)
	}
	return bin
}

func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "fingerprint-score" {
		runTestFingerprintScore()
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "fingerprint-verify" {
		runTestFingerprintVerify()
		return
	}
	code := m.Run()
	if workbenchBuildDir != "" {
		if err := os.RemoveAll(workbenchBuildDir); err != nil {
			fmt.Fprintln(os.Stderr, err)
			code = 1
		}
	}
	os.Exit(code)
}

func TestDatabasePreflightProcessMySQL(t *testing.T) {
	db, otherDB := newTestDatabase(t), newTestDatabase(t)
	config, other := preflightTestTarget(t, db), preflightTestTarget(t, otherDB)
	key, wrongKey := strings.Repeat("ab", 32), strings.Repeat("fe", 32)
	bin := currentWorkbench(t)
	adminConfig := mysqlTestAdminConfig(t)
	adminConfig.Net, adminConfig.Addr = "unix", config.Socket
	admin, err := sql.Open("mysql", adminConfig.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	execSQL := func(db *sql.DB, query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	// Both accounts can connect to both schemas so a mismatched target reaches the identity checks.
	execSQL(admin, fmt.Sprintf("GRANT CREATE, SELECT, INSERT, UPDATE, DELETE, REFERENCES ON `%s`.* TO '%s'@'localhost'", mysqlGrantSchemaIdentifier(other.Database), config.User))
	execSQL(admin, fmt.Sprintf("GRANT CREATE, SELECT, INSERT, UPDATE, DELETE, REFERENCES ON `%s`.* TO '%s'@'localhost'", mysqlGrantSchemaIdentifier(config.Database), other.User))
	rawKey, err := hex.DecodeString(key)
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := connectStore(t.Context(), db, rawKey)
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.conn.Close()
	if err := legacy.start(t.Context(), config.Database); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(legacy.close)
	if slices.Contains(preflightTestRows(t, db, "SHOW TABLES"), "newapi_channel_settings") {
		t.Fatal("fresh workbench created the retired New API target settings table")
	}
	seedLegacyNewAPIChannelSettings(t, legacy, preflightChannelOrigin, preflightStoredToken)
	legacy.close()
	// A normal startup would create the missing table, migrate the plaintext key and interrupt the running row.
	execSQL(admin, "DROP TABLE `"+config.Database+"`.station_generation_settings")
	execSQL(db, `INSERT INTO stations (id, name, base_url, model, api_key)
		VALUES (1, 'legacy station', 'https://relay.example.com/v1', 'gpt-5-mini', 'legacy-preflight-api-key')`)
	execSQL(db, `INSERT INTO runs (id, station_id, station_name, base_url, model, created_at, status, html)
		VALUES (1, 1, 'legacy station', 'https://relay.example.com/v1', 'gpt-5-mini', '2026-12-01', 'running', NULL),
		(2, 1, 'legacy station', 'https://relay.example.com/v1', 'gpt-5-mini', '2026-12-01', 'success', ?)`, preflightHistoricalHTML)

	readOnlyQueries := []string{
		"SHOW TABLES",
		"SELECT JSON_ARRAY(id, name, base_url, model, api_key) FROM stations ORDER BY id",
		"SELECT JSON_ARRAY(station_id, HEX(ciphertext)) FROM station_secrets ORDER BY station_id",
		"SELECT JSON_ARRAY(id, status, error, html) FROM runs ORDER BY id",
		"SELECT JSON_ARRAY(id, origin, HEX(token_ciphertext)) FROM newapi_channel_settings ORDER BY id",
	}
	snapshot := func() [][]string {
		var state [][]string
		for _, query := range readOnlyQueries {
			state = append(state, preflightTestRows(t, db, query))
		}
		return state
	}
	assertSnapshot := func(t *testing.T, before [][]string) {
		t.Helper()
		for i, query := range readOnlyQueries {
			if after := preflightTestRows(t, db, query); !slices.Equal(after, before[i]) {
				t.Errorf("database changed for %s", query)
			}
		}
		if tables := preflightTestRows(t, otherDB, "SHOW TABLES"); len(tables) != 0 {
			t.Errorf("startup created tables in the other database: %v", tables)
		}
	}
	secrets := []string{key, wrongKey, config.Password, other.Password, preflightAccessPassword, preflightStoredToken}
	run := func(t *testing.T, dir, reason string, flags ...string) {
		t.Helper()
		// An occupied address confirms preflight exits before even binding a listener.
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
		defer cancel()
		args := append([]string{"-config-dir", dir, "-listen", listener.Addr().String()}, flags...)
		output, err := exec.CommandContext(ctx, bin, args...).CombinedOutput()
		for secretIndex, secret := range secrets {
			if strings.Contains(string(output), secret) {
				redacted := string(output)
				for _, value := range secrets {
					redacted = strings.ReplaceAll(redacted, value, "[credential]")
				}
				t.Fatalf("process exposed credential entry %d in its output: %s", secretIndex, redacted)
			}
		}
		var exit *exec.ExitError
		switch {
		case reason == "" && err == nil:
		case reason != "" && ctx.Err() == nil && errors.As(err, &exit) && exit.ExitCode() == 1 &&
			strings.Contains(string(output), reason) && workbenchListeningAddress(output) == "":
		default:
			t.Fatalf("process %v with expected diagnostic %q: %v\n%s", flags, reason, err, output)
		}
	}
	goodDir := writePreflightTestConfig(t, config, key)
	badKeyDir := writePreflightTestConfig(t, config, wrongKey)
	before := snapshot()
	run(t, goodDir, "缺少数据库身份")
	run(t, goodDir, "缺少数据库身份", "-check-db")
	run(t, badKeyDir, "主密钥", "-init-db-identity")
	assertSnapshot(t, before)
	run(t, goodDir, "", "-init-db-identity")
	before[0] = append(before[0], "relaygauge_database_identity")
	slices.Sort(before[0])
	assertSnapshot(t, before)
	readOnlyQueries = append(readOnlyQueries, "SELECT JSON_ARRAY(id, database_id, HEX(key_check)) FROM relaygauge_database_identity ORDER BY id")
	before = snapshot()
	run(t, goodDir, "", "-check-db")
	assertSnapshot(t, before)
	account := "'" + config.User + "'@'localhost'"
	schema := "`" + mysqlGrantSchemaIdentifier(config.Database) + "`.*"
	execSQL(admin, "REVOKE DELETE ON "+schema+" FROM "+account)
	run(t, goodDir, "必需库级权限：DELETE", "-check-db")
	execSQL(admin, "GRANT DELETE ON "+schema+" TO "+account)
	run(t, goodDir, "", "-check-db")

	for _, tc := range []struct {
		reason string
		change func(*mysqlSettings)
	}{
		{"服务器", func(c *mysqlSettings) { c.Target.ServerUUID = "00000000-0000-0000-0000-000000000000" }},
		{"数据库名", func(c *mysqlSettings) { c.Database = other.Database }},
		{"授权账户", func(c *mysqlSettings) { c.User, c.Password = other.User, other.Password }},
		{"数据库身份", func(c *mysqlSettings) { c.Target.DatabaseID = strings.Repeat("b2", 16) }},
		{"主密钥", nil},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			dir := badKeyDir
			if tc.change != nil {
				bad := config
				tc.change(&bad)
				dir = writePreflightTestConfig(t, bad, key)
			}
			run(t, dir, tc.reason)
			run(t, dir, tc.reason, "-check-db")
			run(t, dir, tc.reason, "-init-db-identity")
			assertSnapshot(t, before)
		})
	}

	baseURL := startPreflightTestWorkbench(t, bin, goodDir)
	before = snapshot()
	run(t, badKeyDir, "主密钥", "-listen", "127.0.0.1:0")
	run(t, goodDir, "", "-check-db")
	assertPreflightTestWorkbench(t, baseURL)
	assertSnapshot(t, before)
}

func startPreflightTestWorkbench(t *testing.T, binary, dir string) string {
	t.Helper()
	baseURL, _ := spawnPreflightTestWorkbench(t, binary, dir)
	return baseURL
}

func spawnPreflightTestWorkbench(t *testing.T, binary, dir string) (string, func()) {
	t.Helper()
	bench := launchTestWorkbench(t, binary, dir, nil)
	return bench.baseURL, bench.stop
}

type testWorkbench struct {
	baseURL string
	logPath string
	process *os.Process
	done    <-chan struct{}
	stop    func()
}

func launchTestWorkbench(t *testing.T, binary, dir string, env []string) testWorkbench {
	t.Helper()
	defer measureTestPhase(t, "process_start")()
	logFile, err := os.CreateTemp(t.TempDir(), "workbench-*.log")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { logFile.Close() })
	cmd := exec.Command(binary, "-config-dir", dir, "-listen", "127.0.0.1:0")
	cmd.Env = append(workbenchEnvironment(), env...)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait()
		close(done)
	}()
	stopProcess := sync.OnceValue(func() error {
		signalErr := cmd.Process.Signal(os.Interrupt)
		select {
		case <-done:
			return errors.Join(signalErr, waitErr)
		case <-time.After(5 * time.Second):
			cmd.Process.Kill()
			<-done
			return fmt.Errorf("workbench did not stop after interrupt: %w", waitErr)
		}
	})
	t.Cleanup(func() { _ = stopProcess() })
	stop := func() {
		t.Helper()
		if err := stopProcess(); err != nil {
			output, _ := os.ReadFile(logFile.Name())
			t.Fatalf("workbench did not shut down normally: %v\n%s", err, output)
		}
	}
	deadline := time.After(12 * time.Second)
	poll := time.NewTicker(25 * time.Millisecond)
	defer poll.Stop()
	for {
		output, err := os.ReadFile(logFile.Name())
		if err != nil {
			t.Fatal(err)
		}
		if address := workbenchListeningAddress(output); address != "" {
			return testWorkbench{baseURL: "http://" + address, logPath: logFile.Name(), process: cmd.Process, done: done, stop: stop}
		}
		select {
		case <-done:
			output, _ := os.ReadFile(logFile.Name())
			t.Fatalf("workbench exited during startup: %s", output)
		case <-deadline:
			t.Fatalf("workbench did not serve HTTP: %s", output)
		case <-poll.C:
		}
	}
}

// The server and browser only need their own configuration, never the
// temporary instance's administrative credentials or deployment settings.
func workbenchEnvironment() []string {
	var env []string
	for _, pair := range os.Environ() {
		key, _, _ := strings.Cut(pair, "=")
		if !strings.HasPrefix(key, "PELICAN_") && !strings.HasPrefix(key, "RELAYGAUGE_") && !strings.HasPrefix(key, "MYSQL_") {
			env = append(env, pair)
		}
	}
	return env
}

func workbenchListeningAddress(output []byte) string {
	if _, after, ok := strings.Cut(string(output), "工作台正在监听 "); ok {
		if address, _, complete := strings.Cut(after, "\n"); complete {
			return strings.TrimSpace(address)
		}
	}
	for _, line := range strings.Split(string(output), "\n") {
		var entry struct {
			Event   string `json:"event"`
			Address string `json:"address"`
		}
		if json.Unmarshal([]byte(line), &entry) == nil && entry.Event == "http.server_listening" && entry.Address != "" {
			return entry.Address
		}
	}
	return ""
}

func assertPreflightTestWorkbench(t *testing.T, baseURL string) {
	t.Helper()
	client := &http.Client{Timeout: 3 * time.Second}
	login, err := client.Post(baseURL+"/api/login", "application/json", strings.NewReader(`{"password":"`+preflightAccessPassword+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	login.Body.Close()
	if login.StatusCode != http.StatusOK || len(login.Cookies()) != 1 {
		t.Fatalf("original workbench password was rejected: %s", login.Status)
	}
	for _, tc := range []struct {
		path string
		code int
		want string
	}{
		{"/api/newapi/channel-settings", http.StatusNotFound, ""},
		{"/api/runs/2/preview", http.StatusOK, preflightHistoricalHTML},
	} {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.AddCookie(login.Cookies()[0])
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil || response.StatusCode != tc.code || !strings.Contains(string(body), tc.want) {
			t.Fatalf("healthy workbench %s: %s, %v, %s", tc.path, response.Status, err, body)
		}
	}
}
