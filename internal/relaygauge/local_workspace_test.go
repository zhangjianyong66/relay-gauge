package relaygauge

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The ordinary database suite exercises fixture creation and cleanup without
// requiring a browser. Only the runner requests browser or interactive mode.
func TestLocalWorkspaceMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := make([]byte, 32)
	rand.Read(key)
	cfg := preflightTestTarget(t, db)
	cfg.Target = enrollTestDatabase(t, db, key)
	dir := t.TempDir()
	mode := os.Getenv("RELAYGAUGE_TEST_SESSION")
	var proxy []string
	if mode != "" {
		upstream, err := url.Parse(os.Getenv("RELAYGAUGE_TEST_UPSTREAM"))
		if err != nil || upstream.Scheme != "http" || upstream.Hostname() != "127.0.0.1" || upstream.Port() == "" {
			t.Fatal("需要本次启动的本地模拟上游")
		}
		proxy = []string{"HTTP_PROXY=" + upstream.String(), "HTTPS_PROXY=" + upstream.String(), "NO_PROXY="}
		dir = filepath.Join(filepath.Dir(cfg.Socket), "workspace")
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	password := rand.Text()
	writeWorkspaceConfig(t, dir, cfg, hex.EncodeToString(key), password)
	bench := launchTestWorkbench(t, currentWorkbench(t), dir, proxy)
	defer bench.stop()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()
	login, err := client.Post(bench.baseURL+"/api/login", "application/json", strings.NewReader(`{"password":"`+password+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	login.Body.Close()
	if login.StatusCode != http.StatusOK || len(login.Cookies()) != 1 {
		t.Fatal("独立工作台登录失败")
	}
	nodeID, err := readNodeID(filepath.Join(dir, nodeIDFileName))
	if err != nil {
		t.Fatal(err)
	}
	baseline := workspaceCounts(t, db)
	if mode == "serve" {
		fmt.Printf("临时工作台 %s/ 配置目录 %s 密码文件 %s\n", bench.baseURL, dir, filepath.Join(dir, "access-password"))
		for {
			select {
			case <-bench.done:
				t.Fatal("工作台异常退出")
			case <-time.After(200 * time.Millisecond):
				if _, err := os.Stat(filepath.Join(dir, "stop")); err == nil {
					return
				}
			}
		}
	}
	run := func(script string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), os.Getenv("RELAYGAUGE_TEST_PYTHON"), append([]string{"scripts/" + script}, args...)...)
		cmd.Dir = "../.."
		cmd.Env = append(workbenchEnvironment(), "RELAYGAUGE_TEST_WORKSPACE="+dir,
			"RELAYGAUGE_TEST_PORT="+strings.TrimPrefix(bench.baseURL, "http://127.0.0.1:"))
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("%s: %v", script, err)
		}
	}
	if mode == "accept" {
		const seed = "seed-codex-overview-fixture.py"
		run(seed, "seed")
		run("accept-browser.py", fmt.Sprintf("stations=%d", baseline[0]))
		run("accept-review.py")
		run("accept-desktop.py")
		run(seed, "clean")
		var remaining int
		if err := db.QueryRow("SELECT COUNT(*) FROM codex_relay_requests").Scan(&remaining); err != nil || remaining != 0 {
			t.Fatal("首页夹具未清理")
		}
	}
	fixture := filepath.Join(dir, "route.json")
	createLocalRouteFixture(t, db, nodeID, key, fixture)
	if mode == "accept" {
		run("accept-route.py", fixture)
	}
	cleanupLocalRouteFixture(t, db, nodeID, fixture)
	if workspaceCounts(t, db) != baseline {
		t.Fatal("工作台验收后站点、分组、连接数量与基线不符")
	}
	if mode == "accept" {
		checkLocalModelCatalog(t, db, key, client, bench.baseURL)
		t.Run("QualityOverride", checkQualityOverrideBrowser)
		t.Run("ServiceNodes", checkServiceNodeBrowser)
	}
}

func workspaceCounts(t *testing.T, db *sql.DB) [3]int {
	t.Helper()
	var counts [3]int
	if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM stations), (SELECT COUNT(*) FROM station_groups),
		(SELECT COUNT(*) FROM relay_connections)`).Scan(&counts[0], &counts[1], &counts[2]); err != nil {
		t.Fatal(err)
	}
	return counts
}

func checkLocalModelCatalog(t *testing.T, db *sql.DB, key []byte, client *http.Client, base string) {
	t.Helper()
	s, err := connectStore(t.Context(), db, key)
	if err != nil {
		t.Fatal(err)
	}
	defer s.conn.Close()
	input := sharedStationInput(1)
	input.Groups[0].APIKey = "fixture-upstream-key"
	saved, err := s.saveStation(input)
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	body := fmt.Sprintf(`{"station_id":%d,"group_id":%d,"base_url":%q}`, station.ID, station.Groups[0].ID, station.BaseURL)
	res, err := client.Post(base+"/api/models", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out struct {
		Models []string `json:"models"`
	}
	if res.StatusCode != http.StatusOK || json.NewDecoder(res.Body).Decode(&out) != nil || len(out.Models) == 0 {
		t.Fatalf("工作台未读取模拟上游模型目录: HTTP %d", res.StatusCode)
	}
}
