package relaygauge

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-sql-driver/mysql"

	"relaygauge/internal/dbtraffic"
	"relaygauge/internal/logging"
	"relaygauge/internal/responses"
)

type mysqlSettings struct {
	guard        *databaseGuard
	waitObserver func(string, time.Duration)
	meter        *dbtraffic.Meter
	Socket       string         `json:"unix_socket"`
	Database     string         `json:"database"`
	User         string         `json:"user"`
	Password     string         `json:"password"`
	Target       databaseTarget `json:"expected_target"`
}

func readMySQLSettings(dir string) (mysqlSettings, error) {
	var config mysqlSettings
	data, err := os.ReadFile(filepath.Join(dir, "mysql.json"))
	if err != nil {
		return config, err
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return config, errors.New("mysql.json 格式错误")
	}
	if !filepath.IsAbs(config.Socket) || config.Database == "" || config.User == "" || config.Password == "" {
		return config, errors.New("请在 mysql.json 中填写 unix_socket、database、user 和 password")
	}
	return config, config.Target.validate()
}

func (config *mysqlSettings) startTrafficReporting() func() {
	config.meter = new(dbtraffic.Meter)
	return config.meter.StartReporting()
}

func (config mysqlSettings) openDatabase() (*sql.DB, error) {
	return config.openPool(false, false)
}

func (config mysqlSettings) openPool(ranking, interpolate bool) (*sql.DB, error) {
	return config.newPool(ranking, ranking, interpolate)
}

func (config mysqlSettings) newPool(ranking, compress, interpolate bool) (*sql.DB, error) {
	dsn := mysql.NewConfig()
	dsn.InterpolateParams = interpolate
	dsn.Net, dsn.Addr = "unix", config.Socket
	dsn.User, dsn.Passwd, dsn.DBName = config.User, config.Password, config.Database
	dsn.ParseTime = true
	dsn.Timeout, dsn.ReadTimeout, dsn.WriteTimeout = 8*time.Second, 25*time.Second, 25*time.Second
	if err := dsn.Apply(mysql.EnableCompression(compress)); err != nil {
		return nil, err
	}
	if config.meter == nil {
		config.meter = new(dbtraffic.Meter)
	}
	lifetime := context.Background()
	if config.guard != nil {
		lifetime = config.guard.ctx
		dsn.Logger = config.guard
	}
	connector, err := config.meter.Connector(lifetime, dsn, ranking)
	if err != nil {
		return nil, errors.New("无法配置 MySQL 连接")
	}
	if config.guard != nil {
		connector = &guardedConnector{Connector: connector, guard: config.guard, slots: make(chan struct{}, 4)}
	}
	return sql.OpenDB(connector), nil
}

func Run(addr, dir string, secure, checkOnly, enroll bool) error {
	return runService(addr, dir, secure, checkOnly, enroll, false)
}

// CheckRankings validates a backfill without starting schedulers or enabling reads.
func CheckRankings(dir string) error {
	return runService("", dir, false, false, false, true)
}

func relayTimeoutFromEnv(name string) (time.Duration, error) {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return 0, nil // Use the proxy default.
	}
	d, err := time.ParseDuration(value)
	if err != nil || d <= 0 {
		return 0, errors.New(name + " 必须为带单位的正时长，例如 30s 或 2m")
	}
	return d, nil
}

func runService(addr, dir string, secure, checkOnly, enroll, checkRanking bool) error {
	if checkOnly && enroll {
		return errors.New("-check-db 和 -init-db-identity 不能同时使用")
	}
	config, err := readMySQLSettings(dir)
	if err != nil {
		return err
	}
	keyFile, err := os.ReadFile(filepath.Join(dir, "master-key"))
	if err != nil {
		return err
	}
	key, err := hex.DecodeString(strings.TrimSpace(string(keyFile)))
	if err != nil || len(key) != 32 {
		return errors.New("主密钥 master-key 应为 32 字节随机数的十六进制编码")
	}
	defer config.startTrafficReporting()()
	var db *sql.DB
	var policy connectionPolicy
	if checkOnly || checkRanking || enroll {
		db, err = config.openDatabase()
	} else {
		policy, err = connectionPolicyFromEnv()
		if err != nil {
			return err
		}
		db, err = config.openRuntimePool(policy, key)
	}
	if err != nil {
		return err
	}
	defer db.Close()
	startup, cancel := context.WithTimeout(context.Background(), storeTimeout)
	defer cancel()
	store, err := connectStore(startup, db, key)
	if err != nil {
		return err
	}
	defer store.conn.Close()
	if enroll {
		if err := store.enrollIdentity(startup, config.Target); err != nil {
			return err
		}
		slog.Info("database.identity_enrolled", "event", "database.identity_enrolled")
		return nil
	}
	if err := store.verifyDatabase(startup, config.Target); err != nil {
		return err
	}
	if checkRanking {
		pool, err := store.openRankingPool(startup, config)
		if err != nil {
			return err
		}
		defer pool.Close()
		return verifyRankings(startup, pool)
	}
	if checkOnly {
		slog.Info("database.identity_verified", "event", "database.identity_verified")
		return nil
	}
	relayIdle, err := relayTimeoutFromEnv("RELAYGAUGE_RELAY_IDLE_TIMEOUT")
	if err != nil {
		return err
	}
	relayTotal, err := relayTimeoutFromEnv("RELAYGAUGE_RELAY_TOTAL_TIMEOUT")
	if err != nil {
		return err
	}
	store.nodeID, err = loadOrCreateNodeID(dir)
	if err != nil {
		return err
	}

	store.serviceNodes, err = loadServiceNodes(dir, store.nodeID)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	defer listener.Close()
	if err := store.configureRanking(startup, config, policy); err != nil {
		return err
	}
	if store.rankingDB != nil && store.rankingDB != db {
		defer store.rankingDB.Close()
	}
	if err := store.start(startup, config.Target.Database); err != nil {
		return err
	}
	defer store.close()
	configureFingerprintRunner(store)
	store.startRankingWorker()
	if err := store.bootstrapWorkspacePassword(dir); err != nil {
		return err
	}
	if err := store.bootstrapCodexRelay(dir); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	store.group.Add(1)
	go store.schedulePrices()
	handler := newHandler(store, secure)
	handler.responses.SetTimeouts(relayIdle, relayTotal)
	handler.responses.SetCapabilityProfile(os.Getenv("RELAYGAUGE_CODEX_CAPABILITY_PROFILE"))
	store.group.Add(1)
	go store.recoverCodexRequests()
	base, interrupt := context.WithCancelCause(context.Background())
	defer interrupt(nil)
	server := &http.Server{
		BaseContext:       func(net.Listener) context.Context { return base },
		Handler:           logging.HTTP(handler, slog.Default()),
		ReadHeaderTimeout: 8 * time.Second, ReadTimeout: 20 * time.Second,
		WriteTimeout: 45 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32 << 10,
	}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	slog.Info("http.server_listening", "event", "http.server_listening", "address", listener.Addr().String())
	var cause error
	select {
	case <-ctx.Done():
	case <-store.lost():
		cause = errors.New("MySQL 工作会话中断，需要重新连接")
	case cause = <-done:
	}
	if err := handler.relays.shutdown(server, interrupt, 3*time.Second); err != nil {
		return errors.Join(cause, err)
	}
	return cause
}

func configureFingerprintRunner(store *store) {
	path := strings.TrimSpace(os.Getenv("RELAYGAUGE_FINGERPRINT_RELEASES"))
	if path == "" {
		return
	}
	var catalog struct {
		Nodes    []string `json:"nodes"`
		Packages []struct {
			Version   string `json:"version"`
			Directory string `json:"directory"`
			Digest    string `json:"digest"`
			Reviewed  bool   `json:"reviewed"`
			Replayed  bool   `json:"replayed"`
		} `json:"packages"`
	}
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &catalog) != nil {
		slog.Warn("fingerprint.catalog_invalid", "event", "fingerprint.catalog_invalid")
		return
	}
	slices.Sort(catalog.Nodes)
	if !slices.Contains(catalog.Nodes, store.nodeID) {
		return
	}
	for index, node := range catalog.Nodes {
		if len(node) > 32 || !fingerprintVersion.MatchString(node) || index > 0 && node == catalog.Nodes[index-1] {
			return
		}
	}
	packages := make(map[string]fingerprintPackage)
	for _, item := range catalog.Packages {
		if _, exists := packages[item.Version]; exists {
			return
		}
		if !item.Reviewed || !item.Replayed || !fingerprintVersion.MatchString(item.Version) || !filepath.IsAbs(item.Directory) {
			continue
		}
		packages[item.Version] = fingerprintPackage{Version: item.Version, Digest: strings.ToLower(item.Digest), Directory: item.Directory}
	}
	store.queueMu.Lock()
	defer store.queueMu.Unlock()
	store.fingerprintPackages = packages
	store.fingerprintNodes = strings.Join(catalog.Nodes, ",")
}

// Serialize admission with shutdown so no Add can race the final Wait.
type relayDrain struct {
	mu       sync.Mutex
	stopping bool
	active   sync.WaitGroup
}

func (d *relayDrain) enter() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopping {
		return false
	}
	d.active.Add(1)
	return true
}

func (d *relayDrain) shutdown(server *http.Server, interrupt context.CancelCauseFunc, grace time.Duration) error {
	d.mu.Lock()
	d.stopping = true
	d.mu.Unlock()
	deadline, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	err := server.Shutdown(deadline)
	if err == nil {
		return nil
	}
	// Publish the cancellation cause before Close breaks client sockets.
	interrupt(responses.ErrServiceStopping)
	closeErr := server.Close()
	done := make(chan struct{})
	go func() { d.active.Wait(); close(done) }()
	select {
	case <-done:
		if errors.Is(err, context.DeadlineExceeded) {
			return closeErr
		}
		return errors.Join(err, closeErr)
	case <-time.After(storeTimeout):
		return errors.Join(err, closeErr, errors.New("等待中转请求保存结束状态超时"))
	}
}

func (s *store) openRankingPool(ctx context.Context, config mysqlSettings) (*sql.DB, error) {
	return s.rankingPool(ctx, config, connectionPolicy{Interpolate: true, BulkCompress: "ranking", RankingOpen: 4, RankingIdle: 2})
}

func (s *store) rankingPool(ctx context.Context, config mysqlSettings, p connectionPolicy) (*sql.DB, error) {
	pool, err := config.newPool(true, p.BulkCompress != "off", p.Interpolate)
	if err != nil {
		return nil, err
	}
	p.tune(pool, p.RankingOpen, p.RankingIdle)
	conn, err := pool.Conn(ctx)
	if err == nil {
		probe := &store{conn: conn, cipher: s.cipher}
		err = probe.verifyDatabase(ctx, config.Target)
		conn.Close()
	}
	if err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}
