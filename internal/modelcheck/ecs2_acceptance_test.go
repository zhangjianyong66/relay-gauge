package modelcheck

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestECS2Acceptance never uses the disposable database test helpers.
func TestECS2Acceptance(t *testing.T) {
	socket := os.Getenv("MODELCHECK_ACCEPTANCE_SOCKET")
	if socket == "" {
		t.Skip("run scripts/accept-ecs2.sh for ECS2 acceptance")
	}
	if os.Getenv("PELICAN_TEST_MYSQL_SOCKET") != "" {
		t.Fatal("验收与临时库测试必须分开运行")
	}
	cfg, _ := ecs2TestSettings(t, socket)
	db, err := cfg.openDatabase()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := cfg.Target.checkConnection(ctx, conn); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := conn.QueryRowContext(ctx, "SELECT database_id FROM modelcheck_database_identity WHERE id=1").Scan(&id); err != nil || id != cfg.Target.DatabaseID {
		t.Fatal("测试库身份不匹配")
	}
	var stations, groups, connections int
	err = conn.QueryRowContext(ctx, "SELECT (SELECT COUNT(*) FROM stations), (SELECT COUNT(*) FROM station_groups), (SELECT COUNT(*) FROM relay_connections)").Scan(&stations, &groups, &connections)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("baseline stations=%d groups=%d connections=%d", stations, groups, connections)
}

func ecs2TestSettings(t *testing.T, socket string) (mysqlSettings, string) {
	t.Helper()
	dir := os.Getenv("MODELCHECK_BROWSER_TEST_LOCAL_CONFIG_DIR")
	if !filepath.IsAbs(dir) {
		t.Fatal("请指定独立测试配置目录的绝对路径")
	}
	name, user := os.Getenv("MODELCHECK_BROWSER_TEST_DATABASE"), os.Getenv("MODELCHECK_BROWSER_TEST_DB_USER")
	business := os.Getenv("MODELCHECK_DATABASE")
	valid := regexp.MustCompile(`^[A-Za-z0-9_]+$`)
	if business == "" || strings.EqualFold(name, business) || !strings.HasSuffix(name, "_test") || !valid.MatchString(strings.TrimSuffix(name, "_test")) || !valid.MatchString(user) {
		t.Fatal("需要独立的测试库和专用账号")
	}
	cfg, err := readMySQLSettings(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Database != name || cfg.User != user || cfg.Target.Database != name || cfg.Target.Account != user+"@localhost" || cfg.Target.DatabaseID == "" || cfg.Target.ServerUUID == "" {
		t.Fatal("拒绝连接非测试目标")
	}
	cfg.Socket = socket
	return cfg, dir
}
