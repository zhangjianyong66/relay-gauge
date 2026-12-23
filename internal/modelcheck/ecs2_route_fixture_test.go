package modelcheck

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"modelcheck/internal/routeprobe"
)

type ecs2RouteFixture struct {
	Version        int     `json:"version"`
	NodeID         string  `json:"node_id"`
	StationID      int64   `json:"station_id"`
	StationName    string  `json:"station_name"`
	ConnectionID   int64   `json:"connection_id"`
	GroupIDs       []int64 `json:"group_ids"`
	RunIDs         []int64 `json:"run_ids"`
	ProxyID        string  `json:"proxy_id"`
	ProxyName      string  `json:"proxy_name"`
	OriginalRoutes *string `json:"original_routes"`
}

func TestECS2RouteFixture(t *testing.T) {
	action := os.Getenv("MODELCHECK_ECS2_FIXTURE_ACTION")
	if action != "create" && action != "cleanup" {
		t.Skip("run scripts/ecs2-route-fixture.sh to manage ECS2 route fixtures")
	}
	if os.Getenv("PELICAN_TEST_MYSQL_SOCKET") != "" {
		t.Fatal("ECS2 fixture operations cannot share a process with disposable MySQL tests")
	}
	socket := os.Getenv("MODELCHECK_ECS2_SOCKET")
	fixturePath := os.Getenv("MODELCHECK_ECS2_FIXTURE")
	if socket == "" || fixturePath == "" {
		t.Fatal("MODELCHECK_ECS2_SOCKET and MODELCHECK_ECS2_FIXTURE are required")
	}

	db, nodeID, key, target := openECS2FixtureDatabase(t, socket)
	defer db.Close()
	if action == "create" {
		createECS2RouteFixture(t, db, nodeID, key, target.Database, fixturePath)
		return
	}
	cleanupECS2RouteFixture(t, db, nodeID, target.Database, fixturePath)
}

func openECS2FixtureDatabase(t *testing.T, socket string) (*sql.DB, string, []byte, databaseTarget) {
	t.Helper()
	cfg, configDir := ecs2TestSettings(t, socket)
	db, err := cfg.openDatabase()
	if err != nil {
		t.Fatal(err)
	}
	keyRaw, err := os.ReadFile(filepath.Join(configDir, "master-key"))
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	key, err := hex.DecodeString(strings.TrimSpace(string(keyRaw)))
	if err != nil || len(key) != 32 {
		db.Close()
		t.Fatalf("主密钥无效: %v", err)
	}
	storedNodeID, err := os.ReadFile(filepath.Join(configDir, "node-id"))
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	nodeID := strings.TrimSpace(string(storedNodeID))
	if nodeID == "" {
		db.Close()
		t.Fatal("ECS2 node-id 为空")
	}
	store, err := connectStore(t.Context(), db, key)
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	store.nodeID = nodeID
	if err := store.verifyDatabase(t.Context(), cfg.Target); err != nil {
		store.conn.Close()
		db.Close()
		t.Fatal(err)
	}
	store.conn.Close()
	return db, nodeID, key, cfg.Target
}

func createECS2RouteFixture(t *testing.T, db *sql.DB, nodeID string, key []byte, databaseName, fixturePath string) {
	t.Helper()
	if !filepath.IsAbs(fixturePath) {
		t.Fatal("夹具路径必须是绝对路径")
	}
	if _, err := os.Stat(fixturePath); err == nil {
		t.Fatalf("夹具文件已存在，拒绝覆盖: %s", fixturePath)
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	store, err := connectStore(t.Context(), db, key)
	if err != nil {
		t.Fatal(err)
	}
	defer store.conn.Close()
	store.nodeID = nodeID

	marker := "route-autoselect-231-" + fmt.Sprint(time.Now().UTC().UnixNano())
	models := []struct {
		name, model, apiKey string
	}{
		{marker + " alpha", "gpt-5.5", "fixture-alpha-key"},
		{marker + " sol", "gpt-5.6-sol", "fixture-sol-key"},
	}
	proxyName := marker + " proxy"
	fixture := ecs2RouteFixture{Version: 1, NodeID: nodeID, StationName: marker, ProxyName: proxyName}
	err = store.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var original []byte
		// Lock the shared route row before creating any object so a concurrent
		// administrator change causes the whole fixture creation to roll back.
		original, err = lockCodexModelRoutes(ctx, tx)
		if err != nil {
			return err
		}
		fixture.OriginalRoutes = fixtureNullableBytesPointer(original)
		var routes map[string]int64
		if len(original) != 0 {
			if err := json.Unmarshal(original, &routes); err != nil {
				return fmt.Errorf("现有 Codex 路由不是有效 JSON: %w", err)
			}
		}
		if routes == nil {
			routes = map[string]int64{}
		}
		for _, item := range models {
			if _, exists := routes[item.model]; exists {
				return fmt.Errorf("模型 %s 已有路由，拒绝覆盖", item.model)
			}
		}

		result, err := tx.ExecContext(ctx, `INSERT INTO stations (name, base_url, model, api_key)
			VALUES (?, ?, ?, ?)`, marker, "https://route-autoselect-231.invalid/v1", models[0].model, encryptedKey)
		if err != nil {
			return err
		}
		fixture.StationID, err = result.LastInsertId()
		if err != nil || fixture.StationID <= 0 {
			return fmt.Errorf("创建夹具站点 ID 失败: %w", err)
		}
		stationKey, err := store.encryptKey(fixture.StationID, models[0].apiKey)
		if err != nil {
			return err
		}
		if err := saveSecret(ctx, tx, fixture.StationID, stationKey); err != nil {
			return err
		}

		connection := relayConnection{StationID: fixture.StationID, Name: marker, Provider: "newapi",
			PanelURL: "https://route-autoselect-231.invalid/v1", BaseURL: "https://route-autoselect-231.invalid/v1",
			AccountID: marker + "-account", Revision: 1}
		identity := relayIdentity(connection.Provider, connection.PanelURL, connection.AccountID)
		result, err = tx.ExecContext(ctx, `INSERT INTO relay_connections
			(station_id, identity_hash, name, provider, panel_url, base_url, account_id, revision)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, connection.StationID, identity[:], connection.Name, connection.Provider,
			connection.PanelURL, connection.BaseURL, connection.AccountID, connection.Revision)
		if err != nil {
			return err
		}
		fixture.ConnectionID, err = result.LastInsertId()
		if err != nil || fixture.ConnectionID <= 0 {
			return fmt.Errorf("创建夹具连接 ID 失败: %w", err)
		}
		connection.ID = fixture.ConnectionID
		session, err := store.sealRelayValue("session", relaySessionIdentity(connection), []byte(`{}`))
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE relay_connections SET session_ciphertext=? WHERE id=?", session, fixture.ConnectionID); err != nil {
			return err
		}

		for index, item := range models {
			result, err := tx.ExecContext(ctx, `INSERT INTO station_groups (station_id, position, name, model, multiplier)
				VALUES (?, ?, ?, ?, 1)`, fixture.StationID, index, item.name, item.model)
			if err != nil {
				return err
			}
			groupID, err := result.LastInsertId()
			if err != nil || groupID <= 0 {
				return fmt.Errorf("创建夹具分组 ID 失败: %w", err)
			}
			fixture.GroupIDs = append(fixture.GroupIDs, groupID)
			sealed, err := store.encryptGroupKey(groupID, item.apiKey)
			if err != nil {
				return err
			}
			if err := saveGroupSecret(ctx, tx, groupID, sealed); err != nil {
				return err
			}
			if err := saveGroupModelCache(ctx, tx, groupID, connection.BaseURL, []string{item.model}); err != nil {
				return err
			}
			remoteHash := relayIdentity(marker + "-remote-" + item.model)
			if _, err := tx.ExecContext(ctx, `INSERT INTO relay_group_bindings
				(group_id, connection_id, remote_id, remote_hash, remote_key_id, stable_id)
				VALUES (?, ?, ?, ?, ?, 1)`, groupID, fixture.ConnectionID, marker+"-remote-"+item.model,
				remoteHash[:], marker+"-key-"+item.model); err != nil {
				return err
			}
			if err := saveFullSyncQuote(ctx, tx, connection, groupID, 1); err != nil {
				return err
			}
			result, err = tx.ExecContext(ctx, `INSERT INTO runs
				(station_id, station_name, base_url, model, created_at, status, html)
				VALUES (?, ?, ?, ?, ?, 'success', '<svg/>')`, fixture.StationID, marker, connection.BaseURL,
				item.model, time.Now().UTC().Format(time.RFC3339Nano))
			if err != nil {
				return err
			}
			runID, err := result.LastInsertId()
			if err != nil || runID <= 0 {
				return fmt.Errorf("创建夹具作品 ID 失败: %w", err)
			}
			fixture.RunIDs = append(fixture.RunIDs, runID)
			if _, err := tx.ExecContext(ctx, `INSERT INTO run_groups (run_id, group_id, group_name, multiplier)
				VALUES (?, ?, ?, 1)`, runID, groupID, item.name); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO run_detection (run_id, judgment) VALUES (?, 'pass')`, runID); err != nil {
				return err
			}
			routes[item.model] = groupID
		}
		if err := writeCodexModelRoutes(ctx, tx, routes); err != nil {
			return err
		}

		proxyDigest := sha256.Sum256([]byte("route-fixture:" + nodeID + ":" + marker))
		fixture.ProxyID = hex.EncodeToString(proxyDigest[:])
		var existing int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM proxy_nodes WHERE id=?", fixture.ProxyID).Scan(&existing); err != nil {
			return err
		}
		if existing != 0 {
			return fmt.Errorf("代理节点 ID 已存在，拒绝覆盖: %s", fixture.ProxyID)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO proxy_nodes
			(id, node_id, source_type, name, type, server, port, tls, proxy_url, available)
			VALUES (?, ?, 'external', ?, 'http-external', '127.0.0.1', 9, FALSE, 'http://127.0.0.1:9', TRUE)`,
			fixture.ProxyID, nodeID, proxyName); err != nil {
			return err
		}
		egress := siteEgress{StationID: fixture.StationID, StationName: marker, Mode: "fixed",
			State: routeprobe.State{Current: fixture.ProxyID, Routes: map[string]*routeprobe.Route{
				fixture.ProxyID: {Name: proxyName},
			}}}
		return store.writeEgress(ctx, tx, egress)
	})
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.MarshalIndent(fixture, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(fixturePath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write(append(data, '\n')); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	t.Logf("ECS2 夹具已创建: station=%d groups=%v connection=%d proxy=%s fixture=%s", fixture.StationID, fixture.GroupIDs, fixture.ConnectionID, fixture.ProxyID, fixturePath)
}

func saveECS2FixturePassingWork(t *testing.T, store *store, db *sql.DB, groupID int64, model string) int64 {
	t.Helper()
	result, err := db.ExecContext(t.Context(), `INSERT INTO runs (station_id, station_name, base_url, model, created_at, status, html)
		SELECT s.id, s.name, s.base_url, ?, ?, 'success', '<svg/>'
		FROM station_groups g JOIN stations s ON s.id = g.station_id WHERE g.id = ?`, model, time.Now().UTC().Format(time.RFC3339Nano), groupID)
	if err != nil {
		t.Fatal(err)
	}
	runID, err := result.LastInsertId()
	if err != nil || runID <= 0 {
		t.Fatalf("创建夹具作品失败: run=%d err=%v", runID, err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO run_groups (run_id, group_id, group_name)
		SELECT ?, id, name FROM station_groups WHERE id = ?`, runID, groupID); err != nil {
		t.Fatal(err)
	}
	if err := store.saveDetectionJudgment(runID, "pass"); err != nil {
		t.Fatal(err)
	}
	return runID
}

func cleanupECS2RouteFixture(t *testing.T, db *sql.DB, nodeID, databaseName, fixturePath string) {
	t.Helper()
	data, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatal(err)
	}
	var fixture ecs2RouteFixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if fixture.Version != 1 || fixture.NodeID != nodeID || fixture.StationID <= 0 || fixture.ConnectionID <= 0 || len(fixture.GroupIDs) != 2 || len(fixture.RunIDs) != len(fixture.GroupIDs) || fixture.ProxyID == "" {
		t.Fatal("夹具 JSON 不完整或不属于当前 ECS2 节点")
	}

	ctx := t.Context()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	rollback := func() {
		_ = tx.Rollback()
	}
	defer rollback()
	var routeJSON sql.NullString
	if err := tx.QueryRowContext(ctx, "SELECT routes_json FROM codex_model_routes WHERE id=1 FOR UPDATE").Scan(&routeJSON); err != nil {
		t.Fatal(err)
	}
	expectedRoutes := make(map[string]int64)
	if fixture.OriginalRoutes != nil && *fixture.OriginalRoutes != "" {
		if err := json.Unmarshal([]byte(*fixture.OriginalRoutes), &expectedRoutes); err != nil {
			t.Fatal("夹具保存的原始 Codex 路由无效，拒绝清理")
		}
	}
	if expectedRoutes == nil {
		expectedRoutes = make(map[string]int64)
	}
	expectedRoutes["gpt-5.5"], expectedRoutes["gpt-5.6-sol"] = fixture.GroupIDs[0], fixture.GroupIDs[1]
	var currentRoutes map[string]int64
	if routeJSON.Valid && routeJSON.String != "" {
		if err := json.Unmarshal([]byte(routeJSON.String), &currentRoutes); err != nil {
			t.Fatal("当前 Codex 路由配置不是有效 JSON，拒绝清理")
		}
	}
	if currentRoutes == nil {
		currentRoutes = make(map[string]int64)
	}
	if !reflect.DeepEqual(currentRoutes, expectedRoutes) {
		t.Fatal("Codex 路由在验收期间发生额外变化，拒绝覆盖")
	}
	var stationName string
	if err := tx.QueryRowContext(ctx, "SELECT name FROM stations WHERE id=?", fixture.StationID).Scan(&stationName); err != nil {
		t.Fatal(err)
	}
	if stationName != fixture.StationName || !strings.HasPrefix(stationName, "route-autoselect-231-") {
		t.Fatalf("拒绝清理非夹具站点: id=%d name=%q", fixture.StationID, stationName)
	}
	var connectionStation int64
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(station_id,0) FROM relay_connections WHERE id=?", fixture.ConnectionID).Scan(&connectionStation); err != nil {
		t.Fatal(err)
	}
	if connectionStation != fixture.StationID {
		t.Fatalf("夹具连接不属于夹具站点: connection=%d station=%d", fixture.ConnectionID, connectionStation)
	}
	for _, groupID := range fixture.GroupIDs {
		var owner int64
		if err := tx.QueryRowContext(ctx, "SELECT station_id FROM station_groups WHERE id=?", groupID).Scan(&owner); err != nil {
			t.Fatal(err)
		}
		if owner != fixture.StationID {
			t.Fatalf("夹具分组不属于夹具站点: group=%d station=%d", groupID, owner)
		}
	}
	var proxyNode, proxyName string
	if err := tx.QueryRowContext(ctx, "SELECT node_id,name FROM proxy_nodes WHERE id=? FOR UPDATE", fixture.ProxyID).Scan(&proxyNode, &proxyName); err != nil {
		t.Fatal(err)
	}
	if proxyNode != nodeID || proxyName != fixture.ProxyName {
		t.Fatalf("拒绝清理非夹具代理: proxy=%s node=%s", fixture.ProxyID, proxyNode)
	}
	for _, runID := range fixture.RunIDs {
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM runs r JOIN run_groups g ON g.run_id=r.id WHERE r.id=? AND r.station_id=? AND g.group_id IN (?,?)`, runID, fixture.StationID, fixture.GroupIDs[0], fixture.GroupIDs[1]).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("拒绝清理非夹具作品: run=%d", runID)
		}
	}

	var externalProxyReferences int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM official_price_proxy_bindings WHERE node_id=? AND proxy_node_id=?`, nodeID, fixture.ProxyID).Scan(&externalProxyReferences); err != nil {
		t.Fatal(err)
	}
	if externalProxyReferences != 0 {
		t.Fatalf("代理节点已被其他功能引用，拒绝清理: references=%d", externalProxyReferences)
	}
	for _, item := range []struct {
		statement string
		args      []any
	}{
		{"DELETE FROM station_egress_settings WHERE node_id=? AND station_id=?", []any{nodeID, fixture.StationID}},
		{"DELETE FROM station_proxy_bindings WHERE node_id=? AND station_id=?", []any{nodeID, fixture.StationID}},
		{"DELETE FROM station_proxy_probe_targets WHERE node_id=? AND station_id=?", []any{nodeID, fixture.StationID}},
		{"DELETE FROM proxy_speed_results WHERE node_id=? AND proxy_node_id=?", []any{nodeID, fixture.ProxyID}},
	} {
		if _, err := tx.ExecContext(ctx, item.statement, item.args...); err != nil {
			if strings.Contains(err.Error(), "doesn't exist") {
				continue
			}
			t.Fatal(err)
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM proxy_nodes WHERE id=? AND node_id=? AND name=?", fixture.ProxyID, nodeID, fixture.ProxyName); err != nil {
		t.Fatal(err)
	}
	for _, runID := range fixture.RunIDs {
		for _, table := range []string{"generation_jobs", "auto_pelican_targets", "run_request_details", "run_detection", "run_generation_metrics", "run_generation_usage", "run_generation_upstream_ids", "run_owners", "run_groups"} {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE run_id=?", runID); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM runs WHERE id=? AND station_id=?", runID, fixture.StationID); err != nil {
			t.Fatal(err)
		}
	}
	for _, groupID := range fixture.GroupIDs {
		for _, statement := range []string{
			"DELETE FROM station_group_generation_settings WHERE group_id=?",
			"DELETE FROM station_group_models WHERE group_id=?",
			"DELETE FROM station_group_secrets WHERE group_id=?",
			"DELETE FROM relay_group_quotes WHERE group_id=?",
			"DELETE FROM relay_quote_times WHERE group_id=?",
			"DELETE FROM relay_group_bindings WHERE group_id=?",
			"DELETE FROM station_groups WHERE id=? AND station_id=?",
		} {
			var args []any
			if strings.Contains(statement, "station_groups WHERE") {
				args = []any{groupID, fixture.StationID}
			} else {
				args = []any{groupID}
			}
			if _, err := tx.ExecContext(ctx, statement, args...); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, statement := range []string{
		"DELETE FROM relay_browser_progress WHERE connection_id=?",
		"DELETE FROM relay_newapi_rechecks WHERE connection_id=?",
		"DELETE FROM relay_newapi_access WHERE connection_id=?",
		"DELETE FROM relay_nexotoken_access WHERE connection_id=?",
		"DELETE FROM browser_relay_panels WHERE connection_id=?",
	} {
		if _, err := tx.ExecContext(ctx, statement, fixture.ConnectionID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM relay_quote_checks WHERE connection_id=?", fixture.ConnectionID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM relay_quote_changes WHERE connection_id=?", fixture.ConnectionID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM relay_connections WHERE id=? AND station_id=?", fixture.ConnectionID, fixture.StationID); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		"DELETE FROM relay_station_sync_status WHERE station_id=?",
		"DELETE FROM station_generation_settings WHERE station_id=?",
		"DELETE FROM station_secrets WHERE station_id=?",
	} {
		if _, err := tx.ExecContext(ctx, statement, fixture.StationID); err != nil {
			t.Fatal(err)
		}
	}
	result, err := tx.ExecContext(ctx, "DELETE FROM stations WHERE id=? AND name=?", fixture.StationID, fixture.StationName)
	if err != nil {
		t.Fatal(err)
	}
	if affected, err := result.RowsAffected(); err != nil || affected != 1 {
		t.Fatalf("夹具站点未完整删除: affected=%d err=%v", affected, err)
	}
	if fixture.OriginalRoutes == nil {
		if _, err := tx.ExecContext(ctx, "UPDATE codex_model_routes SET routes_json=NULL WHERE id=1"); err != nil {
			t.Fatal(err)
		}
	} else if _, err := tx.ExecContext(ctx, "UPDATE codex_model_routes SET routes_json=? WHERE id=1", *fixture.OriginalRoutes); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(fixturePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	t.Logf("ECS2 夹具已清理: station=%d groups=%v connection=%d proxy=%s", fixture.StationID, fixture.GroupIDs, fixture.ConnectionID, fixture.ProxyID)
}

func fixtureNullableBytesPointer(value []byte) *string {
	if value == nil {
		return nil
	}
	copy := string(value)
	return &copy
}
