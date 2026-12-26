package relaygauge

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"relaygauge/internal/logging"
	"relaygauge/internal/openai"
	"relaygauge/internal/relayprotocol"
	"relaygauge/internal/validation"
)

const (
	workerCount        = 4
	storeTimeout       = 20 * time.Second
	leaseInterval      = 30 * time.Second
	leaseProbeAttempts = 3
	leaseProbeTimeout  = 3 * time.Second
	// Legacy API keys only admit printable ASCII, so the marker cannot match one.
	encryptedKey       = "[已加密]"
	keyVersion         = 1
	restartedMessage   = "服务重启时任务尚未完成。"
	stoppedMessage     = "执行实例已停止"
	instanceLockPrefix = "relaygauge:instance:"
)

var errStoreUnavailable = errors.New("数据库会话已断开。")

type validationError = validation.Error

type StationInput struct {
	ID      *int64       `json:"id"`
	Name    string       `json:"name"`
	BaseURL string       `json:"base_url"`
	Model   string       `json:"model"`
	APIKey  string       `json:"api_key"`
	Groups  []GroupInput `json:"groups"`
}

type GroupInput struct {
	ID         int64    `json:"id"`
	Name       string   `json:"name"`
	Model      string   `json:"model"`
	Models     []string `json:"models"`
	APIKey     string   `json:"api_key"`
	Multiplier float64  `json:"multiplier"`
}

type stationView struct {
	ID                int64       `json:"id"`
	Name              string      `json:"name"`
	BaseURL           string      `json:"base_url"`
	GenerationBaseURL string      `json:"generation_base_url,omitempty"`
	OfficialURL       string      `json:"official_url,omitempty"`
	Imported          bool        `json:"imported"`
	UseUpstreamProxy  bool        `json:"use_upstream_proxy"`
	EgressMode        string      `json:"egress_mode"`
	EgressNode        string      `json:"egress_node,omitempty"`
	Model             string      `json:"model"`
	Groups            []groupView `json:"groups"`
}

type groupView struct {
	ID                     int64    `json:"id"`
	Name                   string   `json:"name"`
	Model                  string   `json:"model"`
	Models                 []string `json:"models"`
	DefaultGenerationModel string   `json:"default_generation_model"`
	Multiplier             float64  `json:"multiplier"`
	RelayUnavailable       bool     `json:"relay_unavailable"`
	CodexRoutable          bool     `json:"codex_routable"`
}

type runView struct {
	ID                int64   `json:"id"`
	StationID         int64   `json:"station_id"`
	StationName       string  `json:"station_name"`
	GroupID           *int64  `json:"group_id"`
	GroupName         string  `json:"group_name"`
	Multiplier        float64 `json:"group_multiplier"`
	Model             string  `json:"model"`
	Automatic         *bool   `json:"-"`
	NodeName          string  `json:"-"`
	EgressMode        string  `json:"-"`
	ProxyName         string  `json:"-"`
	EstimateAmount    string  `json:"-"`
	InputAmount       string  `json:"-"`
	CacheAmount       string  `json:"-"`
	OutputAmount      string  `json:"-"`
	Currency          string  `json:"-"`
	EstimateNote      string  `json:"-"`
	priceRate         *priceRate
	CreatedAt         string          `json:"created_at"`
	Status            string          `json:"status"`
	Error             *string         `json:"error"`
	Judgment          *string         `json:"judgment"`
	Metrics           *openai.Metrics `json:"metrics,omitempty"`
	PelicanReasons    []string        `json:"pelican_reasons,omitempty"`
	UpstreamRequestID string          `json:"-"`
}

type benchmarkState struct {
	Stations             []stationView         `json:"stations"`
	Runs                 []runView             `json:"runs"`
	Prompt               string                `json:"prompt"`
	DetectionConclusions []detectionConclusion `json:"detection_conclusions"`
	PelicanDemands       []pelicanDemand       `json:"pelican_demands,omitempty"`
}

type runTask struct {
	id              int64
	stationID       int64
	groupID         int64
	baseURL         string
	model           string
	apiKey          string
	requestIDHeader string
	relay           bool
	route           egressSnapshot
	owner           *store
	totalTimeout    time.Duration
	idleTimeout     time.Duration
	autoRetries     int
	autoGeneration  uint64
}

type store struct {
	workbench         workbenchMonitor
	leaseConnectionID int64
	cipher            cipher.AEAD

	// Work transactions use the same physical MySQL connection as the named lock.
	// Losing the lease cuts off writes and releases locks on in-flight requests.
	connMu                sync.Mutex
	conn                  *sql.Conn
	db                    *sql.DB
	rankingDB             *sql.DB
	rankingSummary        bool
	summaryReadDisabled   bool
	summaryWorkerDisabled bool
	selectiveReads        bool
	poolFallback          bool
	allowPoolFallback     bool
	fallbackUntil         atomic.Int64
	guard                 *databaseGuard
	target                databaseTarget
	nodeID                string
	serviceNodes          []serviceNode
	instanceID            string
	node                  string
	leaseLost             chan struct{}
	leaseWake             chan struct{}
	leaseCheck            func(context.Context, *sql.Conn, string) (sql.NullBool, error)
	discardLease          func(*sql.Conn)
	ctx                   context.Context
	cancel                context.CancelFunc

	queueMu                  sync.Mutex
	schedulerWake            chan struct{}
	autoWake                 chan struct{}
	reminderWake             chan struct{}
	feishuWake               chan struct{}
	rankingWake              chan struct{}
	proxyWake                chan struct{}
	pendingTasks             map[int64]runTask
	fingerprintPackage       fingerprintPackage
	fingerprintPackages      map[string]fingerprintPackage
	fingerprintNodes         string
	fingerprintVerifyMu      sync.Mutex
	fingerprintPending       map[int64]fingerprintTask
	fingerprintCancels       map[int64]context.CancelFunc
	fingerprintRunner        fingerprintRunner
	closed                   bool
	group                    sync.WaitGroup
	closeOnce                sync.Once
	quoteHintMu              sync.Mutex
	quoteHints               map[int64]quoteHint
	proxyRefreshMu           sync.Mutex
	probes                   probeScheduler
	speedMu                  sync.Mutex
	speedJobs                map[string]string
	proxySubscriptionFetcher func(context.Context, string) ([]byte, error)
	priceWake                chan struct{}
	nextEstimateSweep        time.Time
}

func storeCipher(masterKey []byte) (cipher.AEAD, error) {
	if len(masterKey) != 32 {
		return nil, errors.New("加密主密钥必须是 32 字节。")
	}
	block, err := aes.NewCipher(masterKey)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func connectStore(ctx context.Context, db *sql.DB, masterKey []byte) (*store, error) {
	aead, err := storeCipher(masterKey)
	if err != nil {
		return nil, err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		var failure identityFailure
		if errors.As(err, &failure) {
			return nil, failure
		}
		return nil, errors.New("无法连接 MySQL，请核对 socket、数据库名和授权账户。")
	}
	s := &store{conn: conn, db: db, cipher: aead, leaseLost: make(chan struct{})}
	if err := conn.Raw(func(raw any) error {
		if c, ok := raw.(*guardedConn); ok {
			s.guard = c.guard
		}
		return nil
	}); err != nil {
		conn.Close()
		return nil, err
	}
	return s, nil
}

// The initialization lock has the same name as the legacy single-instance lock.
// It serializes migrations and prevents upgrading while the old service is running.
func (s *store) lockInitialization(ctx context.Context, database string) (string, error) {
	digest := sha256.Sum256([]byte(database))
	name := fmt.Sprintf("pelican-benchmark:%x", digest[:20])
	return name, s.acquireLock(ctx, name, int(storeTimeout/time.Second))
}

func (s *store) acquireLock(ctx context.Context, name string, waitSeconds int) error {
	var acquired sql.NullInt64
	if err := s.conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, ?)", name, waitSeconds).Scan(&acquired); err != nil {
		return err
	}
	if !acquired.Valid || acquired.Int64 != 1 {
		return errors.New("无法取得 MySQL 工作锁，请检查是否仍在运行旧版服务或数据库初始化。")
	}
	return nil
}

func (s *store) start(ctx context.Context, database string) error {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return err
	}
	s.instanceID = fmt.Sprintf("%x", id)
	s.node, _ = os.Hostname()
	if s.node == "" {
		s.node = s.instanceID
	}
	// Keep this run's lock on its work connection until shutdown or disconnect.
	// A partially initialized session must release both locks, even on timeout.
	if err := s.acquireLock(ctx, instanceLockPrefix+s.instanceID, 0); err != nil {
		discardConnection(s.conn)
		return err
	}
	if err := s.conn.QueryRowContext(ctx, "SELECT CONNECTION_ID()").Scan(&s.leaseConnectionID); err != nil {
		discardConnection(s.conn)
		return err
	}
	initializationLock, err := s.lockInitialization(ctx, database)
	if err == nil {
		err = s.initialize(ctx)
	}
	if err == nil {
		err = s.ensureLegacyProxyNode(ctx)
	}
	if err == nil {
		err = releaseLock(ctx, s.conn, initializationLock)
	}
	if err != nil {
		discardConnection(s.conn)
		return err
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.leaseWake = make(chan struct{}, 1)
	s.proxyWake = make(chan struct{}, 1)
	s.priceWake = make(chan struct{}, 1)
	s.rankingWake = make(chan struct{}, 1)
	s.schedulerWake = make(chan struct{}, 1)
	s.autoWake = make(chan struct{}, 1)
	s.reminderWake = make(chan struct{}, 1)
	s.feishuWake = make(chan struct{}, 1)
	s.pendingTasks = make(map[int64]runTask)
	s.fingerprintPending = make(map[int64]fingerprintTask)
	s.fingerprintPackages = make(map[string]fingerprintPackage)
	s.fingerprintCancels = make(map[int64]context.CancelFunc)
	s.probes.init()
	if err := s.markInterruptedProbes(); err != nil {
		return err
	}
	s.group.Add(4)
	go s.scheduleProbes()
	go s.scheduleGenerations()
	s.group.Go(func() { runBackground(s.ctx, s.autoWake, s.autoPelicanTick) })
	s.group.Go(func() { runBackground(s.ctx, s.reminderWake, s.reminderTick) })
	s.group.Go(func() { runBackground(s.ctx, nil, s.instanceTick) })
	go s.scheduleProxySubscriptions()
	go s.watchLease()
	return nil
}

func (s *store) initialize(ctx context.Context) error {
	if err := s.initCodexQuality(ctx); err != nil {
		return err
	}
	// Keep the existing TEXT column and store the larger authenticated ciphertext separately.
	// Existing application grants can create the new table without ALTER permissions.
	for _, query := range []string{
		`CREATE TABLE IF NOT EXISTS workbench_versions (
 id TINYINT NOT NULL PRIMARY KEY, config BIGINT NOT NULL DEFAULT 0,
 works BIGINT NOT NULL DEFAULT 0, reviews BIGINT NOT NULL DEFAULT 0) ENGINE=InnoDB`,
		`INSERT IGNORE INTO workbench_versions(id) VALUES(1)`,
		`CREATE TABLE IF NOT EXISTS stations (
			id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
			name TEXT NOT NULL,
			base_url TEXT NOT NULL,
			model TEXT NOT NULL,
			api_key TEXT NOT NULL
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS runs (
			id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
			station_id BIGINT NOT NULL,
			station_name TEXT NOT NULL,
			base_url TEXT NOT NULL,
			model TEXT NOT NULL,
			created_at VARCHAR(32) NOT NULL,
			status ENUM('running', 'success', 'error') NOT NULL,
			error TEXT,
			html LONGTEXT
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS station_secrets (
			station_id BIGINT NOT NULL PRIMARY KEY,
			ciphertext MEDIUMBLOB NOT NULL
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS station_groups (
			id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
			station_id BIGINT NOT NULL,
			position INT NOT NULL,
			name TEXT NOT NULL,
			model TEXT NOT NULL,
			multiplier DECIMAL(18,8) NOT NULL DEFAULT 1,
			active TINYINT(1) NOT NULL DEFAULT 1,
			KEY station_groups_station_active (station_id, active, position, id)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS station_group_secrets (
			group_id BIGINT NOT NULL PRIMARY KEY,
			ciphertext MEDIUMBLOB NOT NULL
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS station_group_models (
			group_id BIGINT NOT NULL PRIMARY KEY,
			base_url TEXT NOT NULL,
			models_json LONGTEXT NOT NULL
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS station_group_generation_settings (
			group_id BIGINT NOT NULL PRIMARY KEY,
			default_model TEXT NOT NULL
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS model_settings (
			id TINYINT NOT NULL PRIMARY KEY,
			default_model TEXT NOT NULL
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS detection_timeout_settings (
			node_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY,
			total_timeout_ms BIGINT NOT NULL,
			idle_timeout_ms BIGINT NOT NULL
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS upstream_proxy_settings (
			node_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY,
			proxy_url TEXT NOT NULL
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS station_upstream_proxy_settings (
			node_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			station_id BIGINT NOT NULL,
			enabled BOOLEAN NOT NULL,
			PRIMARY KEY (node_id, station_id),
			KEY upstream_proxy_station (station_id),
			CONSTRAINT station_proxy_settings_station_fk FOREIGN KEY (station_id) REFERENCES stations (id) ON DELETE CASCADE
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS proxy_subscriptions (
			id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
			node_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			name VARCHAR(256) NOT NULL,
			url_ciphertext MEDIUMBLOB NOT NULL,
			auto_refresh_hours INT NOT NULL DEFAULT 0,
			status VARCHAR(24) NOT NULL DEFAULT 'pending',
			last_refresh_at DATETIME(3) NULL,
			last_error TEXT NULL,
			created_at DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
			KEY proxy_subscriptions_node (node_id, id)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS proxy_nodes (
			id CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY,
			node_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			subscription_id BIGINT NULL,
			source_type VARCHAR(16) NOT NULL DEFAULT 'subscription',
			name VARCHAR(256) NOT NULL,
			type VARCHAR(16) NOT NULL,
			server VARCHAR(253) NOT NULL,
			port INT NOT NULL,
			tls BOOLEAN NOT NULL DEFAULT FALSE,
			proxy_url TEXT NULL,
			secret_ciphertext MEDIUMBLOB NULL,
			available BOOLEAN NOT NULL DEFAULT TRUE,
			KEY proxy_nodes_subscription (subscription_id),
			KEY proxy_nodes_node (node_id),
			CONSTRAINT proxy_nodes_subscription_fk FOREIGN KEY (subscription_id) REFERENCES proxy_subscriptions (id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		egressDDL,
		`CREATE TABLE IF NOT EXISTS station_proxy_bindings (
			node_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			station_id BIGINT NOT NULL,
			proxy_node_id CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			PRIMARY KEY (node_id, station_id),
			KEY station_proxy_binding_station (station_id),
			KEY station_proxy_binding_node (proxy_node_id),
			CONSTRAINT station_proxy_binding_station_fk FOREIGN KEY (station_id) REFERENCES stations (id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS station_proxy_probe_targets (
			node_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			station_id BIGINT NOT NULL,
			url TEXT NOT NULL,
			PRIMARY KEY (node_id, station_id),
			CONSTRAINT proxy_probe_station_fk FOREIGN KEY (station_id) REFERENCES stations (id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS proxy_speed_results (
			node_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			proxy_node_id CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			kind VARCHAR(12) NOT NULL,
			result_json TEXT NOT NULL,
			PRIMARY KEY (node_id,proxy_node_id,kind)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS proxy_probe_results (
			node_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			target_type VARCHAR(16) NOT NULL,
			target_id VARCHAR(160) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			success_count INT NOT NULL,
			sample_count INT NOT NULL,
			median_ms BIGINT NULL,
			status_code INT NULL,
			last_error TEXT NULL,
			tested_at DATETIME(3) NOT NULL,
			PRIMARY KEY (node_id, target_type, target_id)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS workspace_password (
			id TINYINT NOT NULL PRIMARY KEY,
			salt BINARY(16) NOT NULL,
			digest BINARY(32) NOT NULL
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS workspace_login_limits (
			shard TINYINT UNSIGNED NOT NULL PRIMARY KEY,
			failures MEDIUMBLOB NOT NULL
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS codex_relay_settings (
			id TINYINT NOT NULL PRIMARY KEY,
			group_id BIGINT NULL,
			key_digest BINARY(32) NULL
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS codex_client_secret (
			id TINYINT NOT NULL PRIMARY KEY,
			key_digest BINARY(32) NULL,
			ciphertext BLOB NULL
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS codex_model_routes (
				id TINYINT NOT NULL PRIMARY KEY,
				routes_json LONGTEXT NULL
			) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS codex_model_route_channels (
			model VARCHAR(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
			position INT UNSIGNED NOT NULL,
			group_id BIGINT NOT NULL,
			PRIMARY KEY (model, position),
			UNIQUE KEY codex_model_route_channel_group (model, group_id),
			KEY codex_model_route_channel_group_id (group_id)
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS codex_quality_pauses (
			model VARCHAR(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL PRIMARY KEY,
			source_id BIGINT NOT NULL
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS codex_model_route_health (
			model VARCHAR(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
			group_id BIGINT NOT NULL,
			failure_count INT UNSIGNED NOT NULL DEFAULT 0,
			window_started_at DATETIME(6) NULL,
			frozen_at DATETIME(6) NULL,
			frozen_until DATETIME(6) NULL,
			freeze_reason VARCHAR(64) NULL,
			updated_at DATETIME(6) NOT NULL,
			PRIMARY KEY (model, group_id),
			KEY codex_model_route_health_frozen (frozen_until)
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS codex_relay_requests (
			id VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY,
			model TEXT NOT NULL,
			group_id BIGINT NULL,
			group_name TEXT NOT NULL,
			started_at DATETIME(6) NOT NULL,
			finished_at DATETIME(6) NULL,
			status ENUM('running', 'success', 'error', 'disconnected') NOT NULL,
			error TEXT NULL,
			KEY codex_relay_requests_started (started_at),
			KEY codex_relay_requests_status (status, started_at),
			KEY codex_relay_requests_finished (status, finished_at)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS codex_relay_interruptions (
			request_id VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS codex_relay_active_progress (
			request_id VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY,
			first_byte_at DATETIME(6) NULL,
			received_bytes BIGINT NOT NULL,
			last_output_at DATETIME(6) NULL,
			updated_at DATETIME(6) NOT NULL
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS codex_relay_cli_requests (
			request_id VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS codex_relay_request_attempts (
			request_id VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY,
			retry_group VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NULL,
			retry_attempt INT UNSIGNED NOT NULL DEFAULT 0,
			tool_call_count INT UNSIGNED NOT NULL DEFAULT 0,
			tool_result_count INT UNSIGNED NOT NULL DEFAULT 0,
			continuity_status VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			failure_kind VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '',
			KEY codex_relay_request_attempt_group (retry_group)
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS codex_relay_request_attempt_groups (
			retry_group VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY,
			attempt_count INT UNSIGNED NOT NULL,
			updated_at DATETIME(6) NOT NULL
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS codex_relay_request_stations (
			request_id VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY,
			station_id BIGINT NOT NULL,
			station_name TEXT NOT NULL
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS codex_relay_request_egress (
			request_id VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY,
			mode VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			proxy_node_id CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL,
			proxy_name TEXT NULL
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS codex_relay_request_reasoning (
			request_id VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY,
			reasoning_effort TEXT NULL
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS codex_relay_request_upstreams (
			request_id VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY,
			upstream_id VARBINARY(256) NULL,
			id_source VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL,
			id_status VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			forwarding VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			http_status SMALLINT UNSIGNED NULL
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS codex_relay_request_costs (
			request_id VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY,
			connection_id BIGINT NULL,
			provider VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL,
			panel_origin TEXT NULL, gateway_base_url TEXT NULL, account_id_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL,
			remote_group_id TEXT NULL, remote_key_id TEXT NULL,
			group_multiplier DECIMAL(18,8) NULL, quote_captured_at DATETIME(6) NULL,
			currency VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NULL,
			price_version VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL,
			input_price_per_million DECIMAL(30,12) NULL, output_price_per_million DECIMAL(30,12) NULL,
			long_context TINYINT(1) NOT NULL DEFAULT 0, long_context_threshold BIGINT NULL,
			long_context_input_multiplier DECIMAL(18,8) NULL, long_context_output_multiplier DECIMAL(18,8) NULL,
			standard_amount TEXT NULL, estimate_amount TEXT NULL, estimate_reason VARCHAR(64) NULL,
			estimate_recorded TINYINT(1) NOT NULL DEFAULT 0
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS codex_relay_billing (
			request_id VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY,
			status ENUM('pending','retrying','matched','unavailable','conflict','expired') NOT NULL,
			reason VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL,
			attempt INT NOT NULL DEFAULT 0,
			next_at DATETIME(6) NOT NULL,
			lease_owner CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL,
			lease_until DATETIME(6) NULL,
			lease_version BIGINT NOT NULL DEFAULT 0,
			billing_id VARBINARY(256) NULL,
			billing_source VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL,
			station_id BIGINT NULL, connection_id BIGINT NULL,
			provider VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL,
			account_id_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL,
			remote_key_id TEXT NULL,
			raw_amount TEXT NULL, raw_unit VARCHAR(32) NULL,
			amount TEXT NULL, currency VARCHAR(16) NULL, billing_type VARCHAR(32) NULL,
			UNIQUE KEY codex_billing_identity (billing_source, billing_id),
			KEY codex_billing_due (status, next_at, lease_until)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS codex_relay_billing_metadata (
			request_id VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY,
			billing_request_id VARBINARY(256) NULL,
			billing_source VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL,
			station_id BIGINT NULL,
			connection_id BIGINT NULL,
			provider VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL,
			account_id_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL,
			remote_key_id TEXT NULL,
			detail_id VARBINARY(256) NULL,
			quota_per_unit TEXT NULL,
			obtained_at DATETIME(6) NULL
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS codex_relay_billing_identity (
			scope_hash BINARY(32) NOT NULL PRIMARY KEY,
			request_id VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			identity_kind VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			station_id BIGINT NULL,
			connection_id BIGINT NULL,
			provider VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL,
			account_id_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL,
			remote_key_id TEXT NULL,
			billing_source VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL,
			billing_id VARBINARY(256) NOT NULL,
			KEY codex_billing_identity_request (request_id)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		// Keep the early details schema readable during upgrades. New station snapshots use the stations table above.
		`CREATE TABLE IF NOT EXISTS codex_relay_request_nodes (
 request_id VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
 node_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 KEY service_node_requests(node_id)
 ) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS codex_relay_request_details (
			request_id VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY,
			protocol VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			node TEXT NOT NULL,
			station_id BIGINT NULL,
			station_name TEXT NULL,
			first_byte_at DATETIME(6) NULL,
			input_tokens BIGINT NULL,
			output_tokens BIGINT NULL,
			total_tokens BIGINT NULL,
			cached_tokens BIGINT NULL,
			cost_amount TEXT NULL,
			cost_unit TEXT NULL
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS codex_relay_request_routes (
			request_id VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY,
			position INT UNSIGNED NULL,
			auto_switched BOOLEAN NOT NULL DEFAULT FALSE,
			route_reason TEXT NULL
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS station_generation_settings (
			station_id BIGINT NOT NULL PRIMARY KEY,
			base_url TEXT NULL
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS generation_scheduler (
			id TINYINT NOT NULL PRIMARY KEY
		) ENGINE=InnoDB`,
		`INSERT IGNORE INTO generation_scheduler (id) VALUES (1)`,
		`CREATE TABLE IF NOT EXISTS model_fingerprint_runs (
			id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
			submission_id CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			source_work_id BIGINT NULL,
			station_id BIGINT NOT NULL,
			group_id BIGINT NOT NULL,
			model TEXT CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
			initiator VARCHAR(32) CHARACTER SET ascii NOT NULL,
			accepted_instance CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			base_url TEXT NOT NULL,
			source_egress_json TEXT NOT NULL,
			sampling_egress_json TEXT NOT NULL,
			parameters_json TEXT NOT NULL,
			question_set_sha256 CHAR(64) CHARACTER SET ascii NOT NULL,
			package_version VARCHAR(128) CHARACTER SET ascii NOT NULL,
			price_json TEXT NOT NULL,
			result_json LONGTEXT NULL,
			queue_timeout_ms BIGINT NOT NULL,
			total_timeout_ms BIGINT NOT NULL,
			idle_timeout_ms BIGINT NOT NULL,
			status ENUM('queued','running','success','error') NOT NULL,
			error TEXT NULL,
			created_at TIMESTAMP(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
			started_at TIMESTAMP(3) NULL,
			finished_at TIMESTAMP(3) NULL,
			UNIQUE KEY fingerprint_submission (submission_id),
			KEY fingerprint_work_history (source_work_id, id),
			KEY fingerprint_queue (status, id),
			KEY fingerprint_group_active (group_id, status)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS model_fingerprint_cancel_requests (
			run_id BIGINT NOT NULL PRIMARY KEY,
			created_at TIMESTAMP(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3)
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS model_fingerprint_control (
			id TINYINT NOT NULL PRIMARY KEY,
			enabled BOOLEAN NOT NULL DEFAULT TRUE,
			package_version VARCHAR(128) CHARACTER SET ascii NULL,
			package_digest CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL,
			updated_at TIMESTAMP(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3)
		) ENGINE=InnoDB`,
		`INSERT IGNORE INTO model_fingerprint_control (id) VALUES (1)`,
		`CREATE TABLE IF NOT EXISTS model_fingerprint_stops (
 run_id BIGINT PRIMARY KEY,
 reason VARCHAR(128) NOT NULL
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS model_fingerprint_releases (
            version VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
            digest CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
            nodes TEXT CHARACTER SET ascii NOT NULL,
            previous_version VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NULL,
            activated BOOLEAN NOT NULL DEFAULT FALSE,
            revoked BOOLEAN NOT NULL DEFAULT FALSE
        ) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS model_fingerprint_active_nodes (
            node_id VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
            instance_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL
        ) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS model_fingerprint_ready (
            node_id VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
            instance_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
            version VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
            rollback_vote BOOLEAN NOT NULL,
            checked_at TIMESTAMP(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3)
        ) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS auto_pelican_settings (
            id TINYINT NOT NULL PRIMARY KEY,
            enabled BOOLEAN NOT NULL DEFAULT FALSE,
            interval_minutes INT NOT NULL DEFAULT 5,
            next_check_ms BIGINT NOT NULL DEFAULT 0
        ) ENGINE=InnoDB`,
		`INSERT IGNORE INTO auto_pelican_settings (id) VALUES (1)`,
		`CREATE TABLE IF NOT EXISTS pelican_trigger_settings (
			id TINYINT NOT NULL PRIMARY KEY,
			validity_minutes INT NOT NULL DEFAULT 120,
			cooldown_minutes INT NOT NULL DEFAULT 15
		) ENGINE=InnoDB`,
		`INSERT IGNORE INTO pelican_trigger_settings (id) VALUES (1)`,
		`CREATE TABLE IF NOT EXISTS pelican_review_settings (
			id TINYINT NOT NULL PRIMARY KEY,
			pass_slowdown BOOLEAN NOT NULL DEFAULT TRUE,
			pending_limit BOOLEAN NOT NULL DEFAULT TRUE
		) ENGINE=InnoDB`,
		`INSERT IGNORE INTO pelican_review_settings (id) VALUES (1)`,
		`CREATE TABLE IF NOT EXISTS pelican_recovery_settings (
			id TINYINT NOT NULL PRIMARY KEY,
			enabled BOOLEAN NOT NULL DEFAULT TRUE
		) ENGINE=InnoDB`,
		`INSERT IGNORE INTO pelican_recovery_settings (id) VALUES (1)`,
		pelicanProgressSchema,
		pelicanRecoverySchema,
		`CREATE TABLE IF NOT EXISTS auto_pelican_request_settings (
			id TINYINT NOT NULL PRIMARY KEY,
			mode VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'time',
			request_threshold INT UNSIGNED NOT NULL DEFAULT 200,
			retry_count INT UNSIGNED NOT NULL DEFAULT 3,
			request_count BIGINT UNSIGNED NOT NULL DEFAULT 0
		) ENGINE=InnoDB`,
		`INSERT IGNORE INTO auto_pelican_request_settings (id) VALUES (1)`,
		feishuSchema,
		`CREATE TABLE IF NOT EXISTS notification_subscriptions (
			channel VARCHAR(16) CHARACTER SET ascii NOT NULL PRIMARY KEY,
			enabled BOOLEAN NOT NULL,
			events_json TEXT NOT NULL
		) ENGINE=InnoDB`,
		reviewReminderQueueSchema,
		reviewReminderSettingsSchema,
		`INSERT IGNORE INTO review_reminder_settings (id) VALUES (1)`,
		`CREATE TABLE IF NOT EXISTS desktop_notification_claims (
			notification_id BIGINT NOT NULL PRIMARY KEY
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS notification_trigger_sets (
			run_id BIGINT NOT NULL PRIMARY KEY,
			reasons JSON NOT NULL
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS notification_triggers (
			run_id BIGINT NOT NULL PRIMARY KEY,
			reason VARCHAR(16) CHARACTER SET ascii NOT NULL
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS workspace_notifications (
			id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
			kind VARCHAR(40) CHARACTER SET ascii NOT NULL,
			source_id BIGINT NOT NULL,
			outcome VARCHAR(16) CHARACTER SET ascii NOT NULL,
			created_at TIMESTAMP(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
			read_at TIMESTAMP(3) NULL,
			UNIQUE KEY notification_source (kind, source_id),
			KEY notification_unread (read_at, id)
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS generation_jobs (
			group_id BIGINT NOT NULL PRIMARY KEY,
			run_id BIGINT NOT NULL UNIQUE,
			instance_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			phase ENUM('queued', 'running', 'finished') NOT NULL,
			KEY generation_phase_order (phase, run_id)
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS auto_pelican_targets (
            id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
            station_id BIGINT NOT NULL,
            group_id BIGINT NOT NULL,
            model TEXT CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
            instance_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
            run_id BIGINT NULL,
            KEY auto_target_group (group_id),
            KEY auto_target_run (run_id)
        ) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS pelican_demand_details (
			target_id BIGINT NOT NULL PRIMARY KEY,
			reasons JSON NOT NULL,
			created_at TIMESTAMP(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
			last_used_at TIMESTAMP(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
			run_id BIGINT NULL UNIQUE
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS pelican_backoffs (
			station_id BIGINT NOT NULL,
			group_id BIGINT NOT NULL,
			model_digest BINARY(32) NOT NULL,
			failures BIGINT UNSIGNED NOT NULL,
			retry_at DATETIME(3) NOT NULL,
			PRIMARY KEY (station_id, group_id, model_digest)
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS run_owners (
			run_id BIGINT NOT NULL PRIMARY KEY,
			instance_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			KEY run_owners_instance (instance_id)
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS run_groups (
			run_id BIGINT NOT NULL PRIMARY KEY,
			group_id BIGINT NOT NULL,
			group_name TEXT NOT NULL,
			multiplier DECIMAL(18,8) NOT NULL DEFAULT 1
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS auto_pelican_generations (
			id TINYINT NOT NULL PRIMARY KEY,
			generation BIGINT UNSIGNED NOT NULL DEFAULT 0
		) ENGINE=InnoDB`,
		`INSERT IGNORE INTO auto_pelican_generations (id) VALUES (1)`,
		// Keep the runs status enum compatible with installations using the existing database grants.
		`CREATE TABLE IF NOT EXISTS run_request_details (
            run_id BIGINT NOT NULL PRIMARY KEY, automatic BOOLEAN NOT NULL DEFAULT FALSE,
            node_name VARCHAR(255) NOT NULL, egress_mode VARCHAR(16) NOT NULL, proxy_name VARCHAR(255) NOT NULL DEFAULT '', price_json TEXT NULL
        ) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS run_detection (
			run_id BIGINT NOT NULL PRIMARY KEY,
			judgment ENUM('pass', 'fail') NULL,
			timed_out TINYINT(1) NOT NULL DEFAULT 0
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS run_generation_metrics (
			run_id BIGINT NOT NULL PRIMARY KEY, started_at_ms BIGINT NOT NULL, last_output_at_ms BIGINT NULL, first_text_ms BIGINT NULL, duration_ms BIGINT NULL, character_count BIGINT NOT NULL, output_tokens BIGINT NULL, failure_kind VARCHAR(32) NOT NULL
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS run_generation_usage (
            run_id BIGINT NOT NULL PRIMARY KEY, input_tokens BIGINT NULL, cached_tokens BIGINT NULL, total_tokens BIGINT NULL
        ) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS run_generation_upstream_ids (
			run_id BIGINT NOT NULL PRIMARY KEY, request_id VARBINARY(256) NOT NULL
		) ENGINE=InnoDB`,
	} {
		if _, err := s.conn.ExecContext(ctx, query); err != nil {
			return err
		}
	}

	if err := s.initPrices(ctx); err != nil {
		return err
	}
	if err := s.createRelayTables(ctx); err != nil {
		return err
	}
	return inTransaction(ctx, s.conn, func(ctx context.Context, tx *sql.Tx) error {
		if err := lockGenerationScheduler(ctx, tx); err != nil {
			return err
		}
		if err := s.migrateSecrets(ctx, tx); err != nil {
			return err
		}
		if err := s.migrateGroups(ctx, tx); err != nil {
			return err
		}
		if err := migratePelicanSettings(ctx, tx); err != nil {
			return err
		}
		// Legacy runs have no owner. For newer runs, the session lock is the
		// proof that their original worker can still commit a result.
		interrupted, err := tx.ExecContext(ctx, `UPDATE runs LEFT JOIN run_owners ON run_owners.run_id = runs.id
			SET runs.status = 'error', runs.html = NULL,
				runs.error = IF(run_owners.run_id IS NULL, ?, ?)
			WHERE runs.status = 'running' AND (run_owners.run_id IS NULL
				OR IS_FREE_LOCK(CONCAT(CAST(? AS CHAR CHARACTER SET ascii), run_owners.instance_id)) = 1)`,
			restartedMessage, stoppedMessage, instanceLockPrefix)
		if err != nil {
			return err
		}
		if n, err := interrupted.RowsAffected(); err != nil {
			return err
		} else if n > 0 {
			if _, err := tx.ExecContext(ctx, worksChanged); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE run_generation_metrics m JOIN runs r ON r.id = m.run_id
			JOIN run_owners o ON o.run_id = r.id
			SET m.duration_ms = GREATEST(0, CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3)) * 1000 AS SIGNED) - m.started_at_ms),
				m.failure_kind = 'cancelled'
			WHERE r.status = 'error' AND r.error IN (?, ?) AND m.duration_ms IS NULL
				AND IS_FREE_LOCK(CONCAT(CAST(? AS CHAR CHARACTER SET ascii), o.instance_id)) = 1`,
			restartedMessage, stoppedMessage, instanceLockPrefix)
		if err != nil {
			return err
		}
		if err := finishInterruptedPelicanRuns(ctx, tx, ""); err != nil {
			return err
		}
		if err := notifyInterruptedRuns(ctx, tx, ""); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE generation_jobs JOIN runs ON runs.id = generation_jobs.run_id
			SET phase = 'finished' WHERE phase <> 'finished' AND runs.status <> 'running'`)
		return err
	})
}

func (s *store) migrateSecrets(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT stations.id, stations.api_key, station_secrets.ciphertext
		FROM stations LEFT JOIN station_secrets ON stations.id = station_secrets.station_id FOR UPDATE`)
	if err != nil {
		return err
	}
	defer rows.Close()

	legacy := make(map[int64][]byte)
	for rows.Next() {
		var id int64
		var value string
		var sealed []byte
		if err := rows.Scan(&id, &value, &sealed); err != nil {
			return err
		}
		if value == encryptedKey {
			if _, err := s.decryptKey(id, sealed); err != nil {
				return err
			}
			continue
		}
		if sealed != nil || value == "" || !validAPIKey(value) {
			return fmt.Errorf("站点 %d 的 API Key 存储格式无效。", id)
		}
		sealed, err = s.encryptKey(id, value)
		if err != nil {
			return err
		}
		legacy[id] = sealed
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	for id, sealed := range legacy {
		if err := saveSecret(ctx, tx, id, sealed); err != nil {
			return err
		}
	}
	return nil
}

func keyAAD(stationID int64) []byte {
	return binary.BigEndian.AppendUint64([]byte("pelican-benchmark/stations/api-key/v1/"), uint64(stationID))
}

func (s *store) encryptKey(stationID int64, apiKey string) ([]byte, error) {
	nonce := make([]byte, s.cipher.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	prefix := append([]byte{keyVersion}, nonce...)
	return s.cipher.Seal(prefix, nonce, []byte(apiKey), keyAAD(stationID)), nil
}

func (s *store) decryptKey(stationID int64, sealed []byte) (string, error) {
	headerSize := 1 + s.cipher.NonceSize()
	if len(sealed) < headerSize+s.cipher.Overhead() || sealed[0] != keyVersion {
		return "", fmt.Errorf("站点 %d 的 API Key 密文格式无效。", stationID)
	}
	value, err := s.cipher.Open(nil, sealed[1:headerSize], sealed[headerSize:], keyAAD(stationID))
	if err != nil {
		return "", fmt.Errorf("无法解密站点 %d 的 API Key，请检查加密主密钥。", stationID)
	}
	if len(value) == 0 || !validAPIKey(string(value)) {
		return "", fmt.Errorf("站点 %d 的 API Key 存储格式无效。", stationID)
	}
	return string(value), nil
}

func saveSecret(ctx context.Context, tx *sql.Tx, id int64, sealed []byte) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO station_secrets (station_id, ciphertext) VALUES (?, ?)
		ON DUPLICATE KEY UPDATE ciphertext = ?`, id, sealed, sealed); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "UPDATE stations SET api_key = ? WHERE id = ?", encryptedKey, id)
	return err
}

func (s *store) state() (any, error) {
	state := benchmarkState{Stations: []stationView{}, Runs: []runView{}, Prompt: fixedPrompt}
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if err := s.loadWorkbenchConfig(ctx, tx, &state, nil); err != nil {
			return err
		}
		var err error
		state.PelicanDemands, err = s.pendingPelicanDemands(ctx, tx, false)
		if err != nil {
			return err
		}

		return loadRunDetails(ctx, tx, &state, 0)
	})
	state.DetectionConclusions = detectionConclusions(state.Runs)
	return state, err
}

func (s *store) workConfig(ctx context.Context, db workbenchReader) (any, error) {
	state := benchmarkState{Stations: []stationView{}}
	var version int64
	if err := s.loadWorkbenchConfig(ctx, db, &state, &version); err != nil {
		return nil, err
	}
	return map[string]any{"stations": state.Stations, "prompt": fixedPrompt, "config": version}, nil
}

// One row per station and active group keeps URLs and node settings off group
// rows. NULL positions sort each station before its groups; a NULL station ID
// carries the version even for an empty catalog. Legacy state omits that row.
func (s *store) loadWorkbenchConfig(ctx context.Context, db workbenchReader, state *benchmarkState, version *int64) error {
	const catalog = `SELECT s.id sid,NULL gid,NULL pos,BINARY s.name,BINARY s.model,
 s.base_url,c.panel_url,d.base_url,COALESCE(e.mode,'direct'),p.name,e.current_proxy_node_id IS NOT NULL,
 NULL,NULL,NULL,NULL,NULL
 FROM stations s LEFT JOIN relay_connections c ON c.station_id=s.id
 LEFT JOIN station_generation_settings d ON d.station_id=s.id
 LEFT JOIN station_egress_settings e ON e.node_id=? AND e.station_id=s.id
 LEFT JOIN proxy_nodes p ON p.node_id=e.node_id AND p.id=e.current_proxy_node_id
 UNION ALL SELECT g.station_id,g.id,g.position,BINARY g.name,BINARY g.model,
 NULL,NULL,NULL,NULL,NULL,NULL,
 g.multiplier,COALESCE(m.models_json,'[]'),d.default_model,b.unavailable,
 b.unavailable=0 AND b.remote_key_id<>'' AND m.group_id IS NOT NULL AND k.group_id IS NOT NULL
 FROM stations s JOIN station_groups g ON g.station_id=s.id
 LEFT JOIN station_group_models m ON m.group_id=g.id AND BINARY s.base_url=BINARY m.base_url
 LEFT JOIN station_group_generation_settings d ON d.group_id=g.id
 LEFT JOIN relay_group_bindings b ON b.group_id=g.id
 LEFT JOIN station_group_secrets k ON k.group_id=g.id WHERE g.active=1`
	const marker = ` UNION ALL SELECT NULL,config,NULL,'','',NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL
 FROM workbench_versions WHERE id=1`
	const order = ` ORDER BY sid,pos,gid`
	query := catalog + order
	if version != nil {
		query = catalog + marker + order
	}
	rows, err := db.QueryContext(ctx, query, s.nodeID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var station *stationView
	var config sql.NullInt64
	var sid, gid, position sql.NullInt64
	var name, model string
	var base, panel, generation, mode, node, defaultModel sql.NullString
	var proxy, unavailable, routable sql.NullBool
	var multiplier sql.NullFloat64
	var modelsJSON sql.RawBytes
	for rows.Next() {
		if err := rows.Scan(&sid, &gid, &position, &name, &model,
			&base, &panel, &generation, &mode, &node, &proxy,
			&multiplier, &modelsJSON, &defaultModel, &unavailable, &routable); err != nil {
			return err
		}
		switch {
		case !sid.Valid:
			config = gid
		case !gid.Valid:
			origin, _ := relayprotocol.PanelOrigin(panel.String)
			state.Stations = append(state.Stations, stationView{
				ID: sid.Int64, Name: name, Model: model, BaseURL: base.String, GenerationBaseURL: generation.String,
				OfficialURL: origin, Imported: panel.Valid, UseUpstreamProxy: proxy.Bool, EgressMode: mode.String,
				EgressNode: node.String, Groups: []groupView{},
			})
			station = &state.Stations[len(state.Stations)-1]
		default:
			if station == nil || station.ID != sid.Int64 {
				return errors.New("分组与站点不匹配。")
			}
			group := groupView{ID: gid.Int64, Name: name, Model: model, Multiplier: multiplier.Float64,
				DefaultGenerationModel: defaultModel.String, RelayUnavailable: unavailable.Bool}
			if err := json.Unmarshal(modelsJSON, &group.Models); err != nil {
				return fmt.Errorf("分组 %d 的模型列表缓存格式无效：%w", group.ID, err)
			}
			group.Models = filterGPTModels(group.Models)
			group.CodexRoutable = routable.Bool && len(group.Models) > 0
			if len(station.Groups) == 0 {
				station.Model = group.Model
			}
			station.Groups = append(station.Groups, group)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if version != nil {
		if !config.Valid {
			return sql.ErrNoRows
		}
		*version = config.Int64
	}
	return nil
}

// Only the legacy state reader passes zero (all works).
func loadRunDetails(ctx context.Context, tx *sql.Tx, state *benchmarkState, id int64) error {
	query := `SELECT runs.id, runs.station_id, runs.station_name, run_groups.group_id,
			run_groups.group_name, run_groups.multiplier, runs.model, runs.created_at,
			CASE WHEN generation_jobs.phase = 'queued' THEN 'queued'
				WHEN runs.status = 'error' AND run_detection.timed_out = 1 THEN 'timeout'
			ELSE runs.status END, runs.error, run_detection.judgment, demand.reasons,
			m.started_at_ms, m.last_output_at_ms, m.first_text_ms, m.duration_ms,
			COALESCE(m.character_count, 0), m.output_tokens, COALESCE(m.failure_kind, ''), ru.input_tokens, ru.cached_tokens, ru.total_tokens, COALESCE(upstream.request_id, ''), COALESCE(rd.automatic,0), COALESCE(rd.node_name,''), COALESCE(rd.egress_mode,''), COALESCE(rd.proxy_name,''), rd.price_json
			FROM runs JOIN run_groups ON runs.id = run_groups.run_id
			LEFT JOIN generation_jobs ON generation_jobs.run_id = runs.id
			LEFT JOIN pelican_demand_details demand ON demand.run_id = runs.id
			LEFT JOIN run_detection ON run_detection.run_id = runs.id
			LEFT JOIN run_generation_metrics m ON m.run_id = runs.id
            LEFT JOIN run_generation_usage ru ON ru.run_id = runs.id
            LEFT JOIN run_generation_upstream_ids upstream ON upstream.run_id = runs.id
            LEFT JOIN run_request_details rd ON rd.run_id = runs.id
			JOIN station_groups ON station_groups.id = run_groups.group_id AND station_groups.station_id = runs.station_id
			LEFT JOIN relay_group_bindings ON relay_group_bindings.group_id = station_groups.id
			WHERE (station_groups.active = 1 OR relay_group_bindings.group_id IS NOT NULL)`
	var args []any
	if id != 0 {
		query += " AND runs.id = ?"
		args = append(args, id)
	} else {
		query += " ORDER BY runs.id DESC"
	}
	runs, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer runs.Close()
	for runs.Next() {
		var item runView
		var started sql.NullInt64
		var metrics openai.Metrics
		var automatic sql.NullBool
		var reasons []byte
		var priceJSON sql.NullString
		if err := runs.Scan(&item.ID, &item.StationID, &item.StationName, &item.GroupID, &item.GroupName, &item.Multiplier,
			&item.Model, &item.CreatedAt, &item.Status, &item.Error, &item.Judgment, &reasons,
			&started, &metrics.LastOutputAtMS, &metrics.FirstTextMS, &metrics.DurationMS,
			&metrics.Characters, &metrics.OutputTokens, &metrics.FailureKind, &metrics.InputTokens, &metrics.CachedTokens, &metrics.TotalTokens, &item.UpstreamRequestID, &automatic, &item.NodeName, &item.EgressMode, &item.ProxyName, &priceJSON); err != nil {
			return err
		}
		if reasons != nil {
			if err := json.Unmarshal(reasons, &item.PelicanReasons); err != nil {
				return err
			}
		}
		if started.Valid {
			metrics.StartedAtMS = started.Int64
			item.Metrics = &metrics
		}
		if automatic.Valid {
			item.Automatic = &automatic.Bool
		}
		if priceJSON.Valid {
			var rate priceRate
			if json.Unmarshal([]byte(priceJSON.String), &rate) == nil {
				item.priceRate = &rate
			}
		}
		if item.priceRate != nil && item.Metrics != nil && item.Metrics.InputTokens != nil && item.Metrics.OutputTokens != nil {
			quote := strconv.FormatFloat(item.Multiplier, 'f', -1, 64)
			cache := item.Metrics.CachedTokens
			if cache == nil {
				item.EstimateNote = "缓存用量未回报，按 0 Token 缓存估算"
			}
			snap := item.priceRate.snapshot()
			snap.Model, snap.GroupMultiplier, snap.CachedTokens = item.Model, &quote, cache
			estimate := estimateCodexRequestCost(snap, item.Metrics.InputTokens, item.Metrics.OutputTokens)
			if estimate.EstimateAmount != nil {
				item.EstimateAmount, item.Currency = *estimate.EstimateAmount, estimate.Currency
				item.InputAmount, item.CacheAmount, item.OutputAmount = estimate.Basis.InputAmount, estimate.Basis.CacheAmount, estimate.Basis.OutputAmount
			}
		}
		if item.Status == "error" && item.Error != nil && openai.IsLegacyTimeoutMessage(*item.Error) {
			item.Status = "timeout"
		}
		state.Runs = append(state.Runs, item)
	}
	return runs.Err()
}

func (s *store) saveStation(input StationInput) (any, error) {
	return s.saveStationGroups(input)
}

func (s *store) startRuns(stationIDs []int64) ([]int64, error) {
	if len(stationIDs) == 0 {
		return nil, validationError("请选择至少一个有效站点。")
	}
	ids := make([]int64, 0, len(stationIDs))
	arguments := make([]any, 0, len(stationIDs))
	seen := make(map[int64]bool, len(stationIDs))
	for _, id := range stationIDs {
		if id <= 0 {
			return nil, validationError("请选择至少一个有效站点。")
		}
		if !seen[id] {
			ids = append(ids, id)
			arguments = append(arguments, id)
			seen[id] = true
		}
	}

	targets := make([]RunTarget, 0, len(ids))
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		placeholders := strings.Repeat("?,", len(arguments)-1) + "?"
		rows, err := tx.QueryContext(ctx, `SELECT station_id, id FROM station_groups
			WHERE active = 1 AND station_id IN (`+placeholders+`) ORDER BY station_id, position, id`, arguments...)
		if err != nil {
			return err
		}
		firstGroups := make(map[int64]int64, len(ids))
		for rows.Next() {
			var stationID, groupID int64
			if err := rows.Scan(&stationID, &groupID); err != nil {
				rows.Close()
				return err
			}
			if _, exists := firstGroups[stationID]; !exists {
				firstGroups[stationID] = groupID
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if len(firstGroups) != len(ids) {
			return validationError("指定站点不存在。")
		}
		for _, id := range ids {
			targets = append(targets, RunTarget{StationID: id, GroupID: firstGroups[id]})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.startGroupRuns(targets)
}

func (s *store) completeRun(task runTask) {
	var html string
	var metrics openai.Metrics
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var unavailable bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM relay_group_bindings
			WHERE group_id = ? AND unavailable = 1)`, task.groupID).Scan(&unavailable); err != nil {
			return err
		}
		if unavailable {
			return errRelayGroupUnavailable
		}
		return nil
	})
	if err != nil {
		if !errors.Is(err, errRelayGroupUnavailable) {
			err = errors.New("无法检查分组的访问状态，请重新生成。")
		}
	} else {
		html, metrics, err = s.generateWithProgress(task)
		for retry := 0; err != nil && retry < task.autoRetries && s.ctx.Err() == nil; retry++ {
			if !s.prepareAutoPelicanRetry(task) {
				break
			}
			html, metrics, err = s.generateWithProgress(task)
		}
	}
	status := "success"
	var output, message any = html, nil
	if err != nil {
		if s.ctx.Err() != nil {
			return
		}
		status, output, message = "error", nil, err.Error()
		if openai.IsTimeout(err) {
			status = "timeout"
		}
	}

	for _, delay := range []time.Duration{0, time.Second, 2 * time.Second} {
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-s.ctx.Done():
				return
			}
		}
		if err := s.writeRun(task.id, status, output, message, metrics); err == nil {
			return
		}
	}
	metrics.FailureKind = "save_failed"
	if err := s.writeRun(task.id, "error", nil, "保存运行结果失败，请重新生成。", metrics); err != nil {
		slog.Error("generation.result_write_failed", "event", "generation.result_write_failed", "run_id", task.id, "error", err.Error())
	}
}

func (s *store) writeRun(id int64, status string, html, message any, metrics openai.Metrics) error {
	outcome := status
	timedOut := status == "timeout"
	if timedOut {
		status = "error"
	}
	err := s.workbenchWrite(context.Background(), worksChanged, func(ctx context.Context, tx *sql.Tx) error {
		if err := lockGenerationScheduler(ctx, tx); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE runs JOIN run_owners ON run_owners.run_id = runs.id
			SET runs.status = ?, runs.error = ?, runs.html = ?
			WHERE runs.id = ? AND runs.status = 'running' AND run_owners.instance_id = ?`,
			status, message, html, id, s.instanceID)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil || changed == 0 {
			return err
		}
		if metrics.StartedAtMS != 0 {
			if err := saveGenerationMetrics(ctx, tx, id, metrics); err != nil {
				return err
			}
		}
		if timedOut {
			if _, err := tx.ExecContext(ctx, "INSERT INTO run_detection (run_id, timed_out) VALUES (?, 1)", id); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_notifications (kind, source_id, outcome)
			VALUES ('detection', ?, ?)`, id, outcome); err != nil {
			return err
		}
		if outcome == "success" {
			if err := scheduleReviewReminder(ctx, tx, id); err != nil {
				return err
			}
		}
		if err := finishPelicanRun(ctx, tx, id, outcome); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE generation_jobs SET phase = 'finished' WHERE run_id = ?", id)
		return err
	})
	if err == nil {
		s.wakeScheduler()
		signalBackground(s.reminderWake)
		signalBackground(s.feishuWake)
	}
	return err
}

func (s *store) preview(runID int64) (string, error) {
	if runID <= 0 {
		return "", sql.ErrNoRows
	}
	var html string
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, "SELECT html FROM runs WHERE id = ? AND status = 'success'", runID).Scan(&html)
	})
	return html, err
}

func (s *store) transaction(action func(context.Context, *sql.Tx) error) error {
	return s.withConnection(func(ctx context.Context, conn *sql.Conn) error {
		return inTransaction(ctx, conn, action)
	})
}

func inTransaction(ctx context.Context, conn *sql.Conn, action func(context.Context, *sql.Tx) error) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := action(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *store) withConnection(action func(context.Context, *sql.Conn) error) error {
	start := time.Now()
	s.connMu.Lock()
	defer s.connMu.Unlock()
	s.observeWait("work", start)
	if s.conn == nil || s.guard != nil && s.guard.ctx.Err() != nil {
		return errStoreUnavailable
	}
	ctx, cancel := context.WithTimeout(context.Background(), storeTimeout)
	err := action(ctx, s.conn)
	cancel()
	var invalid validationError
	if err != nil && !errors.Is(err, sql.ErrNoRows) && !errors.As(err, &invalid) {
		// Startup migrations run before cancel is installed. Preserve their
		// original database error instead of probing the run lease prematurely.
		if s.cancel != nil {
			s.checkLeaseLocked()
		}
	}
	return err
}

func (s *store) lost() <-chan struct{} { return s.leaseLost }

func (s *store) watchLease() {
	defer s.group.Done()
	var rejected <-chan struct{}
	if s.guard != nil {
		rejected = s.guard.ctx.Done()
	}
	ticker := time.NewTicker(leaseInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-rejected:
			s.connMu.Lock()
			if s.conn != nil {
				s.loseLeaseLocked("identity_mismatch", nil, 0)
			}
			s.connMu.Unlock()
			return
		case <-ticker.C:
		case <-s.leaseWake:
		}
		s.connMu.Lock()
		s.checkLeaseLocked()
		s.connMu.Unlock()
	}
}

func (s *store) checkLeaseLocked() {
	if s.conn == nil {
		return
	}
	probe := s.leaseCheck
	if probe == nil {
		probe = func(ctx context.Context, conn *sql.Conn, lockName string) (sql.NullBool, error) {
			var owned sql.NullBool
			err := conn.QueryRowContext(ctx, "SELECT IS_USED_LOCK(?) = CONNECTION_ID()", lockName).Scan(&owned)
			return owned, err
		}
	}
	lockName := instanceLockPrefix + s.instanceID
	var lastErr error
	for attempt := 1; attempt <= leaseProbeAttempts; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), leaseProbeTimeout)
		owned, err := probe(ctx, s.conn, lockName)
		cancel()
		if err == nil {
			if owned.Valid && owned.Bool {
				if attempt > 1 {
					slog.Info("instance.lease_probe_recovered", "event", "instance.lease_probe_recovered", "attempts", attempt)
				}
				return
			}
			s.loseLeaseLocked("lock_not_owned", nil, attempt)
			return
		}
		lastErr = err
		if attempt == leaseProbeAttempts {
			break
		}
		timer := time.NewTimer(time.Duration(attempt) * 100 * time.Millisecond)
		if s.ctx != nil {
			select {
			case <-s.ctx.Done():
				if !timer.Stop() {
					<-timer.C
				}
				return
			case <-timer.C:
			}
		} else {
			<-timer.C
		}
	}
	s.loseLeaseLocked("probe_failed", lastErr, leaseProbeAttempts)
}

func (s *store) loseLeaseLocked(reason string, err error, attempts int) {
	attrs := []any{"event", "instance.lease_lost", "reason", reason, "attempts", attempts}
	if err != nil {
		attrs = append(attrs, logging.ErrorAttrs(err)...)
	}
	slog.Error("instance.lease_lost", attrs...)
	if s.guard != nil {
		// Fail closed even for a station session or read borrowed before loss.
		s.guard.stop(errStoreUnavailable)
	}
	if s.discardLease != nil {
		s.discardLease(s.conn)
	} else {
		discardConnection(s.conn)
	}
	s.conn = nil
	if s.cancel != nil {
		s.cancel()
	}
	close(s.leaseLost)
}

func (s *store) close() {
	s.closeOnce.Do(func() {
		s.queueMu.Lock()
		s.closed = true
		s.pendingTasks = nil
		s.fingerprintPending = nil
		s.cancel()
		s.queueMu.Unlock()
		s.group.Wait()

		s.connMu.Lock()
		defer s.connMu.Unlock()
		if s.conn != nil && s.guard != nil && s.guard.ctx.Err() != nil {
			discardConnection(s.conn)
			s.conn = nil
		}
		if s.conn != nil {
			ctx, cancel := context.WithTimeout(context.Background(), storeTimeout)
			err := inTransaction(ctx, s.conn, func(ctx context.Context, tx *sql.Tx) error {
				if err := lockGenerationScheduler(ctx, tx); err != nil {
					return err
				}
				return failInstanceRuns(ctx, tx, s.instanceID)
			})
			if err != nil {
				slog.Error("generation.interruption_write_failed", "event", "generation.interruption_write_failed", "error", err.Error())
			}
			cancel()
			discardConnection(s.conn)
			s.conn = nil
		}
	})
}

func releaseLock(ctx context.Context, conn *sql.Conn, name string) error {
	var released sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT RELEASE_LOCK(?)", name).Scan(&released); err != nil {
		return err
	}
	if !released.Valid || released.Int64 != 1 {
		return errors.New("MySQL 工作锁已丢失。")
	}
	return nil
}

func discardConnection(conn *sql.Conn) {
	// sql.Conn.Close alone returns an open MySQL session to the pool.
	// Discarding the physical session releases all of its named locks.
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	_ = conn.Close()
}
