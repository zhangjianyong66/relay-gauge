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
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-sql-driver/mysql"
	"relaygauge/internal/dubiaspackage"
	"relaygauge/internal/fingerprint"
	"relaygauge/internal/logging"
	"relaygauge/internal/responses"
)

type mysqlSettings struct {
	Socket   string         `json:"unix_socket"`
	Database string         `json:"database"`
	User     string         `json:"user"`
	Password string         `json:"password"`
	Target   databaseTarget `json:"expected_target"`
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

func (config mysqlSettings) openDatabase() (*sql.DB, error) {
	return config.openPool(false, false)
}

func (config mysqlSettings) openPool(ranking, interpolate bool) (*sql.DB, error) {
	dsn := mysql.NewConfig()
	dsn.InterpolateParams = interpolate
	dsn.Net, dsn.Addr = "unix", config.Socket
	dsn.User, dsn.Passwd, dsn.DBName = config.User, config.Password, config.Database
	dsn.ParseTime = true
	dsn.Timeout, dsn.ReadTimeout, dsn.WriteTimeout = 8*time.Second, 25*time.Second, 25*time.Second
	if err := dsn.Apply(mysql.Charset("utf8mb4", ""), mysql.EnableCompression(ranking)); err != nil {
		return nil, err
	}
	connector, err := mysql.NewConnector(dsn)
	if err != nil {
		return nil, errors.New("无法配置 MySQL 连接")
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
	// Avoid a separate prepare round trip for each relay snapshot statement
	// over the SSH tunnel. Keep administrative commands on the original pool.
	runtimePool := !enroll && !checkOnly && !checkRanking && os.Getenv("RELAYGAUGE_RANKING_LEGACY") != "1"
	db, err := config.openPool(false, runtimePool)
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

	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	defer listener.Close()
	if os.Getenv("RELAYGAUGE_RANKING_LEGACY") != "1" {
		if pool, err := store.openRankingPool(startup, config); err == nil {
			defer pool.Close()
			store.rankingDB = pool
			// Older databases have no summary schema. They still benefit from compression.
			_ = pool.QueryRowContext(startup, "SELECT enabled FROM group_ranking_meta WHERE id=1 AND version=2").Scan(&store.rankingSummary)
		} else {
			slog.Warn("ranking.pool_unavailable", "event", "ranking.pool_unavailable")
		}
	}
	if err := store.start(startup, config.Target.Database); err != nil {
		return err
	}
	defer store.close()
	configureFingerprintRunner(store)
	if store.rankingSummary {
		store.group.Add(1)
		go store.scheduleRanking()
	}
	if err := store.bootstrapWorkspacePassword(dir); err != nil {
		return err
	}
	if err := store.bootstrapCodexRelay(dir); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	store.priceWake = make(chan struct{}, 1)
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
	packageDir := strings.TrimSpace(os.Getenv("RELAYGAUGE_FINGERPRINT_PACKAGE_DIR"))
	packageDigest := strings.TrimSpace(os.Getenv("RELAYGAUGE_FINGERPRINT_PACKAGE_DIGEST"))
	if packageDir == "" && packageDigest == "" {
		return
	}
	if packageDir == "" || packageDigest == "" {
		slog.Warn("fingerprint.package_disabled", "event", "fingerprint.package_disabled", "reason", "package directory and trusted digest are both required")
		return
	}
	if err := dubiaspackage.Verify(packageDir, packageDigest, true); err != nil {
		slog.Warn("fingerprint.package_disabled", "event", "fingerprint.package_disabled", "reason", "package verification failed")
		return
	}
	candidates, calibrated, err := fingerprint.PackageCandidates(packageDir)
	if err != nil || len(candidates) == 0 {
		slog.Warn("fingerprint.package_disabled", "event", "fingerprint.package_disabled", "reason", "package candidate index unavailable")
		return
	}
	metadata, err := fingerprint.PackageCandidateMetadata(packageDir)
	if err != nil || len(metadata) != len(candidates) {
		slog.Warn("fingerprint.package_disabled", "event", "fingerprint.package_disabled", "reason", "package candidate metadata unavailable")
		return
	}
	details := make([]fingerprintCandidateMetadata, len(metadata))
	for index, candidate := range metadata {
		details[index] = fingerprintCandidateMetadata{ID: candidate.ID, DisplayName: candidate.DisplayName, Family: candidate.Family, FamilyName: candidate.FamilyName}
	}
	version := strings.TrimSpace(os.Getenv("RELAYGAUGE_FINGERPRINT_PACKAGE_VERSION"))
	if version == "" {
		version = fingerprintSamplingVersion
	}
	store.installFingerprintPackage(fingerprintPackage{
		Version: version, Candidates: candidates, Metadata: details, Calibrated: calibrated,
		Directory: packageDir, Digest: packageDigest,
	})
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
	pool, err := config.openPool(true, true)
	if err != nil {
		return nil, err
	}
	pool.SetMaxIdleConns(2)
	pool.SetMaxOpenConns(4)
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
