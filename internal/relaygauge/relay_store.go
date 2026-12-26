package relaygauge

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"relaygauge/internal/openai"
	"relaygauge/internal/relayprotocol"
)

type relayConnection struct {
	Personal   bool  `json:"personal,omitempty"`
	ResumeAt   int64 `json:"resume_at,omitempty"`
	Recoveries int   `json:"recoveries,omitempty"`

	ID        int64  `json:"id"`
	StationID int64  `json:"station_id"`
	Name      string `json:"name"`
	Provider  string `json:"provider"`
	PanelURL  string `json:"panel_url"`
	BaseURL   string `json:"base_url"`
	AccountID string `json:"account_id"`
	Revision  int64  `json:"revision"`
	Session   []byte `json:"-"`
	Connected bool   `json:"connected"`
}

type relayBinding struct {
	RemoteID     string  `json:"remote_id"`
	RemoteKeyID  string  `json:"remote_key_id"`
	LocalGroupID int64   `json:"local_group_id"`
	Name         string  `json:"name"`
	Model        string  `json:"model"`
	Unavailable  bool    `json:"unavailable"`
	Multiplier   float64 `json:"-"`
}

type relayGroupInput struct {
	ConnectionID               int64
	Revision                   int64
	LocalGroupID               int64
	RemoteID                   string
	RemoteKeyID                string
	Name                       string
	Model                      string
	ExpectedModel              string
	CurrentModel               string
	APIKey                     string
	Models                     []string
	Multiplier                 float64
	StableID                   bool
	ConfirmMatch               bool
	CreateSeparate             bool
	Browser                    bool
	BrowserBatch               bool
	BrowserExpectedMultiplier  float64
	BrowserMultiplierMissing   bool
	BrowserCatalog             []browserRelayPresentGroup
	BrowserStationName         string
	BrowserStationID           int64
	BrowserConfirmLocalGroupID int64
	BrowserOperationGroupID    string
	BrowserSnapshotKeys        []string
	BrowserGateway             string
	BrowserVersion             string
	BrowserGatewayChecks       map[int64]browserGatewayCheck
}

type relayKeyOperation struct {
	ID          string
	Status      string
	RemoteKeyID string
	APIKey      string
}

// Current IDs namespace new Key names. Historical IDs retain their original
// remote Key prefix so an interrupted creation can be recovered without duplicating it.
const (
	relayNamedOperationPrefix       = "relaygauge-named-"
	legacyRelayNamedOperationPrefix = "named-"
)

func (operation relayKeyOperation) dedicatedName() string {
	if suffix, ok := strings.CutPrefix(operation.ID, relayNamedOperationPrefix); ok {
		return relayprotocol.DedicatedKeyPrefix + suffix
	}
	if suffix, ok := strings.CutPrefix(operation.ID, legacyRelayNamedOperationPrefix); ok {
		return relayprotocol.LegacyDedicatedKeyPrefix + suffix
	}
	return ""
}

func (operation relayKeyOperation) matches(key relayprotocol.Key) bool {
	name := operation.dedicatedName()
	return name != "" && key.Name == name && (operation.RemoteKeyID == "" || operation.RemoteKeyID == key.ID)
}

func (operation relayKeyOperation) awaitingDiscovery() bool {
	return operation.Status == "unknown" && operation.RemoteKeyID == "" && operation.dedicatedName() != ""
}

const (
	relayConnectionChanged = validationError("中转站连接已更改，请重新登录或刷新预览。")
	relaySessionRequired   = validationError("请先重新登录中转站。")
	relayMatchRequired     = validationError("请选择并确认关联的本地分组，或填写一个新的分组名称。")
)

func (s *store) createRelayTables(ctx context.Context) error {
	for _, query := range []string{
		`CREATE TABLE IF NOT EXISTS codex_relay_request_live_metrics (
			request_id VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY,
			received_characters BIGINT NOT NULL DEFAULT 0,
			last_output_at DATETIME(6) NULL
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS codex_relay_request_usage (
			request_id VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY,
			input_status ENUM('missing', 'valid', 'invalid') NOT NULL,
			cached_status ENUM('missing', 'valid', 'invalid') NOT NULL
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS relay_browser_quota (
			origin_hash BINARY(32) PRIMARY KEY, state LONGBLOB NOT NULL
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS relay_browser_progress (
			connection_id BIGINT PRIMARY KEY, expires_ms BIGINT NOT NULL, pending BOOLEAN NOT NULL, state LONGBLOB NOT NULL
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS relay_station_sync_status (
			station_id BIGINT NOT NULL PRIMARY KEY,
			source VARCHAR(16) NOT NULL,
			updated_us BIGINT NOT NULL,
			success_us BIGINT NULL,
			results LONGBLOB NOT NULL
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS relay_sync_batch (
			id TINYINT NOT NULL PRIMARY KEY,
			state LONGBLOB NOT NULL
		) ENGINE=InnoDB`,
		`INSERT INTO relay_sync_batch (id, state) VALUES (1, '') ON DUPLICATE KEY UPDATE id = id`,
		`CREATE TABLE IF NOT EXISTS relay_connections (
			id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
			station_id BIGINT NULL UNIQUE,
			identity_hash BINARY(32) NOT NULL UNIQUE,
			name TEXT NOT NULL,
			provider VARCHAR(32) NOT NULL,
			panel_url TEXT NOT NULL,
			base_url TEXT NOT NULL,
			account_id TEXT NOT NULL,
			revision BIGINT NOT NULL DEFAULT 1,
			session_ciphertext MEDIUMBLOB NULL
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS relay_nexotoken_access (
 connection_id BIGINT PRIMARY KEY, ciphertext MEDIUMBLOB NOT NULL, verified_ms BIGINT NOT NULL,
 issue VARCHAR(64) NOT NULL DEFAULT '', reuse_only BOOLEAN NOT NULL DEFAULT 0,
 FOREIGN KEY (connection_id) REFERENCES relay_connections(id) ON DELETE CASCADE
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS relay_newapi_access (
 connection_id BIGINT PRIMARY KEY, ciphertext MEDIUMBLOB NOT NULL, verified_ms BIGINT NOT NULL,
 issue VARCHAR(64) NOT NULL DEFAULT '', billing VARCHAR(64) NOT NULL DEFAULT 'ready',
 billing_after BIGINT NOT NULL DEFAULT 0
 ) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS relay_newapi_rechecks (
 request_id VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
 connection_id BIGINT NOT NULL, queued BOOLEAN NOT NULL DEFAULT 0, KEY by_connection(connection_id)
 ) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS browser_relay_panels (
			connection_id BIGINT NOT NULL PRIMARY KEY,
			version VARCHAR(64) NOT NULL
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS relay_group_bindings (
			group_id BIGINT NOT NULL PRIMARY KEY,
			connection_id BIGINT NOT NULL,
			remote_id TEXT NOT NULL,
			remote_hash BINARY(32) NULL,
			remote_key_id TEXT NOT NULL,
			stable_id TINYINT(1) NOT NULL,
			unavailable TINYINT(1) NOT NULL DEFAULT 0,
			UNIQUE KEY relay_group_identity (connection_id, stable_id, remote_hash)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		quoteChecksDDL, quoteChangesDDL,
		`CREATE TABLE IF NOT EXISTS relay_quote_times (
 group_id BIGINT PRIMARY KEY, multiplier DECIMAL(18,8) NOT NULL, updated_at DATETIME(6) NOT NULL
 ) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS relay_group_quotes (
			group_id BIGINT NOT NULL PRIMARY KEY,
			multiplier DECIMAL(18,8) NOT NULL
		) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS relay_key_operations (
			operation_id VARBINARY(128) NOT NULL PRIMARY KEY,
			connection_id BIGINT NOT NULL,
			active_group_hash BINARY(32) NULL,
			status ENUM('unknown', 'completed', 'cleared') NOT NULL,
			remote_key_id TEXT NOT NULL,
			key_ciphertext MEDIUMBLOB NULL,
			UNIQUE KEY relay_active_key_operation (connection_id, active_group_hash)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		// An obsolete log-only permission failure must not block sync or quotes.
		`UPDATE relay_newapi_access SET issue='' WHERE issue='用量 · 查看'`,
		`CREATE TABLE IF NOT EXISTS codex_relay_billing_recheck_runs (
			run_key VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY,
			created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6)
		) ENGINE=InnoDB`,
	} {
		if _, err := s.conn.ExecContext(ctx, query); err != nil {
			return err
		}
	}
	return nil
}

const relayConnectionFields = `id, COALESCE(station_id, 0), name, provider, panel_url, base_url, account_id, revision`

func scanRelayConnection(row interface{ Scan(...any) error }, tail any) (relayConnection, error) {
	var connection relayConnection
	err := row.Scan(&connection.ID, &connection.StationID, &connection.Name, &connection.Provider,
		&connection.PanelURL, &connection.BaseURL, &connection.AccountID, &connection.Revision, tail)
	return connection, err
}

func (s *store) listRelayConnections() ([]relayConnection, error) {
	connections := []relayConnection{}
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT `+relayConnectionFields+`, session_ciphertext IS NOT NULL FROM relay_connections ORDER BY id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var connected bool
			connection, err := scanRelayConnection(rows, &connected)
			if err != nil {
				return err
			}
			connection.Connected = connected
			connections = append(connections, connection)
		}
		return rows.Err()
	})
	return connections, err
}

func (s *store) loadRelayConnection(id int64) (relayConnection, error) {
	var connection relayConnection
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var sealed []byte
		var err error
		connection, err = scanRelayConnection(tx.QueryRowContext(ctx, `SELECT `+relayConnectionFields+`, session_ciphertext
			FROM relay_connections WHERE id = ?`, id), &sealed)
		if err != nil || sealed == nil {
			return err
		}
		connection.Connected = true
		connection.Session, err = s.openRelayValue("session", relaySessionIdentity(connection), sealed)
		return err
	})
	return connection, err
}

func relayIdentity(values ...string) [32]byte {
	digest := sha256.New()
	for _, value := range values {
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(len(value)))
		digest.Write(length[:])
		digest.Write([]byte(value))
	}
	return [32]byte(digest.Sum(nil))
}

func relaySessionIdentity(connection relayConnection) []byte {
	identity := relayIdentity(connection.Provider, connection.PanelURL, connection.AccountID)
	return binary.BigEndian.AppendUint64(identity[:], uint64(connection.ID))
}

func relayOperationIdentity(connectionID int64, operationID string) []byte {
	return append(binary.BigEndian.AppendUint64(nil, uint64(connectionID)), operationID...)
}

func (s *store) sealRelayValue(kind string, identity, value []byte) ([]byte, error) {
	nonce := make([]byte, s.cipher.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	aad := append([]byte("pelican-benchmark/relay/"+kind+"/v1/"), identity...)
	return s.cipher.Seal(append([]byte{keyVersion}, nonce...), nonce, value, aad), nil
}

func (s *store) openRelayValue(kind string, identity, sealed []byte) ([]byte, error) {
	headerSize := 1 + s.cipher.NonceSize()
	if len(sealed) < headerSize+s.cipher.Overhead() || sealed[0] != keyVersion {
		return nil, errors.New("中转站凭据密文格式无效。")
	}
	aad := append([]byte("pelican-benchmark/relay/"+kind+"/v1/"), identity...)
	value, err := s.cipher.Open(nil, sealed[1:headerSize], sealed[headerSize:], aad)
	if err != nil {
		return nil, errors.New("无法解密中转站凭据，请检查加密主密钥。")
	}
	return value, nil
}

func (s *store) saveRelayConnection(input relayConnection) (relayConnection, error) {
	if input.ID < 0 || input.StationID < 0 || len(input.Session) == 0 {
		return relayConnection{}, validationError("中转站连接参数无效。")
	}
	for _, field := range []struct{ label, value string }{
		{"站点名称", input.Name}, {"面板地址", input.PanelURL}, {"账号编号", input.AccountID}, {"Base URL", input.BaseURL},
	} {
		if err := validateGroupText(field.label, field.value); err != nil {
			return relayConnection{}, err
		}
	}
	if input.Provider == "" || len(input.Provider) > 32 {
		return relayConnection{}, validationError("中转站类型无效。")
	}
	if _, err := openai.ChatEndpoint(input.BaseURL); err != nil {
		return relayConnection{}, validationError(err.Error())
	}
	identity := relayIdentity(input.Provider, input.PanelURL, input.AccountID)
	var connection relayConnection
	err := s.workbenchWrite(context.Background(), configChanged, func(ctx context.Context, tx *sql.Tx) error {
		var previousSession []byte
		previous, err := scanRelayConnection(tx.QueryRowContext(ctx, `SELECT `+relayConnectionFields+`, session_ciphertext
			FROM relay_connections WHERE identity_hash = ? FOR UPDATE`, identity[:]), &previousSession)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if input.ID != 0 && input.ID != previous.ID {
			return validationError("请使用原中转站账号重新连接。")
		}
		if input.Revision != 0 && input.Revision != previous.Revision {
			return relayConnectionChanged
		}
		connection = input
		connection.Session = nil
		connection.Connected = true
		if previous.ID != 0 {
			connection.ID = previous.ID
			if previous.StationID != 0 {
				if input.StationID != 0 && input.StationID != previous.StationID {
					return validationError("该账号已关联其他工作台站点。")
				}
				connection.StationID = previous.StationID
			}
		}
		var stationID sql.NullInt64
		if connection.StationID != 0 {
			if _, err := relayStationURL(ctx, tx, connection); err != nil {
				return err
			}
			var owner int64
			err := tx.QueryRowContext(ctx, `SELECT id FROM relay_connections WHERE station_id = ?`, connection.StationID).Scan(&owner)
			if err == nil && owner != connection.ID {
				return validationError("该工作台站点已关联其他中转站账号。")
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			stationID = sql.NullInt64{Int64: connection.StationID, Valid: true}
		}
		if connection.ID == 0 {
			result, err := tx.ExecContext(ctx, `INSERT INTO relay_connections
				(station_id, identity_hash, name, provider, panel_url, base_url, account_id)
				VALUES (?, ?, ?, ?, ?, ?, ?)`, stationID, identity[:], connection.Name, connection.Provider,
				connection.PanelURL, connection.BaseURL, connection.AccountID)
			if err != nil {
				return err
			}
			connection.ID, err = result.LastInsertId()
			if err != nil {
				return err
			}
		}
		connection.Revision = previous.Revision + 1
		session, err := s.preserveRelayPanelSession(connection, input.Session, previousSession)
		if err != nil {
			return err
		}
		sealed, err := s.sealRelayValue("session", relaySessionIdentity(connection), session)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE relay_connections SET station_id = ?, name = ?, base_url = ?, revision = ?,
			session_ciphertext = ? WHERE id = ?`, stationID, connection.Name, connection.BaseURL, connection.Revision, sealed, connection.ID)
		return err
	})
	return connection, err
}

// The caller holds the connection row lock. Only the previous session for this
// connection's verified identity can contribute panel credentials.
func (s *store) preserveRelayPanelSession(connection relayConnection, current, previous []byte) ([]byte, error) {
	if connection.Provider != "sub2api" || len(previous) == 0 {
		return current, nil
	}
	var session relayprotocol.Session
	if err := json.Unmarshal(current, &session); err != nil {
		return nil, err
	}
	if session.MCP == nil || session.AccountID != connection.AccountID {
		return current, nil
	}
	old, err := s.openRelayValue("session", relaySessionIdentity(connection), previous)
	if err != nil {
		return nil, err
	}
	var prior relayprotocol.Session
	if err := json.Unmarshal(old, &prior); err != nil {
		return nil, err
	}
	if prior.AccountID != session.AccountID {
		return current, nil
	}
	panel := prior.Panel
	if prior.MCP == nil {
		panel = &relayprotocol.PanelSession{AccessToken: prior.AccessToken, RefreshToken: prior.RefreshToken, ExpiresAt: prior.ExpiresAt}
	}
	if panel == nil || panel.AccessToken == "" || (panel.RefreshToken == "" && !panel.ExpiresAt.IsZero() && !time.Now().Before(panel.ExpiresAt)) {
		return current, nil
	}
	session.Panel = panel
	return json.Marshal(session)
}

func relayStationURL(ctx context.Context, tx *sql.Tx, connection relayConnection) (string, error) {
	var localURL string
	err := tx.QueryRowContext(ctx, `SELECT base_url FROM stations WHERE id = ? FOR UPDATE`, connection.StationID).Scan(&localURL)
	if errors.Is(err, sql.ErrNoRows) {
		return "", validationError("指定站点不存在。")
	}
	if err != nil {
		return "", err
	}
	localEndpoint, err := openai.ChatEndpoint(localURL)
	remoteEndpoint, remoteErr := openai.ChatEndpoint(connection.BaseURL)
	if err != nil || remoteErr != nil || localEndpoint != remoteEndpoint {
		return "", validationError("工作台站点的 Base URL 与中转站不一致。")
	}
	return localURL, nil
}

func requireRelayConnection(ctx context.Context, tx *sql.Tx, id, revision int64) (relayConnection, error) {
	return requireRelayConnectionMode(ctx, tx, id, revision, false)
}

func requireRelayConnectionMode(ctx context.Context, tx *sql.Tx, id, revision int64, browser bool) (relayConnection, error) {
	var connected bool
	connection, err := scanRelayConnection(tx.QueryRowContext(ctx, `SELECT `+relayConnectionFields+`, session_ciphertext IS NOT NULL
		FROM relay_connections WHERE id = ? FOR UPDATE`, id), &connected)
	if err != nil {
		return relayConnection{}, err
	}
	if connection.Revision != revision {
		return relayConnection{}, relayConnectionChanged
	}
	if browser && !isBrowserRelayConnection(connection) && !isLegacyBrowserRelayConnection(connection) {
		return relayConnection{}, relayConnectionChanged
	}
	if !connected && !browser {
		return relayConnection{}, relaySessionRequired
	}
	return connection, nil
}

func (s *store) updateRelaySession(parent context.Context, id, revision int64, session []byte) error {
	if len(session) == 0 {
		return relaySessionRequired
	}
	return s.relayStationTransaction(parent, func(ctx context.Context, tx *sql.Tx) error {
		connection, err := requireRelayConnection(ctx, tx, id, revision)
		if err != nil {
			return err
		}
		sealed, err := s.sealRelayValue("session", relaySessionIdentity(connection), session)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE relay_connections SET session_ciphertext = ? WHERE id = ?`, sealed, id)
		return err
	})
}

func (s *store) disconnectRelayConnection(parent context.Context, id int64) error {
	return s.relayStationTransaction(parent, func(ctx context.Context, tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE relay_connections SET session_ciphertext = NULL, revision = revision + 1 WHERE id = ?`, id)
		if err != nil {
			return err
		}
		rows, err := result.RowsAffected()
		if err == nil && rows == 0 {
			return sql.ErrNoRows
		}
		return err
	})
}

func (s *store) listRelayBindings(connectionID int64) ([]relayBinding, error) {
	bindings := []relayBinding{}
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT remote_id, remote_key_id, group_id, name, model, unavailable
			FROM relay_group_bindings JOIN station_groups ON group_id = station_groups.id
			WHERE connection_id = ? AND remote_hash IS NOT NULL ORDER BY station_groups.position, group_id`, connectionID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var binding relayBinding
			if err := rows.Scan(&binding.RemoteID, &binding.RemoteKeyID, &binding.LocalGroupID, &binding.Name, &binding.Model, &binding.Unavailable); err != nil {
				return err
			}
			bindings = append(bindings, binding)
		}
		return rows.Err()
	})
	return bindings, err
}

func (s *store) lookupRelayKeySecret(connectionID int64, groupID, keyID string) (string, error) {
	var secret string
	groupHash := relayIdentity(groupID)
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var localGroupID int64
		var sealed []byte
		err := tx.QueryRowContext(ctx, `SELECT bindings.group_id, secrets.ciphertext
			FROM relay_group_bindings AS bindings
			JOIN station_groups AS sg ON sg.id = bindings.group_id AND sg.active = 1
			JOIN station_group_secrets AS secrets ON secrets.group_id = bindings.group_id
			WHERE bindings.connection_id = ? AND bindings.remote_hash = ? AND BINARY bindings.remote_key_id = ?`,
			connectionID, groupHash[:], keyID).Scan(&localGroupID, &sealed)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		secret, err = s.decryptGroupKey(localGroupID, sealed)
		return err
	})
	return secret, err
}

func (s *store) relayLocalGroups(stationID int64) ([]groupView, error) {
	groups := []groupView{}
	if stationID == 0 {
		return groups, nil
	}
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT id, name, model, multiplier FROM station_groups
			WHERE station_id = ? AND active = 1 ORDER BY position, id`, stationID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var group groupView
			if err := rows.Scan(&group.ID, &group.Name, &group.Model, &group.Multiplier); err != nil {
				return err
			}
			groups = append(groups, group)
		}
		return rows.Err()
	})
	return groups, err
}

func (s *store) syncRelayGroups(parent context.Context, connectionID, revision int64, remoteIDs []string) error {
	return s.syncRelayGroupsMode(parent, connectionID, revision, remoteIDs, false)
}

func (s *store) syncRelayGroupsMode(parent context.Context, connectionID, revision int64, remoteIDs []string, browser bool) error {
	remoteGroups := make(map[string]bool, len(remoteIDs))
	for _, id := range remoteIDs {
		remoteGroups[id] = true
	}
	var changed bool
	err := s.workbenchWrite(parent, configChanged, func(ctx context.Context, tx *sql.Tx) error {
		connection, err := requireRelayConnectionMode(ctx, tx, connectionID, revision, browser)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT group_id, remote_id FROM relay_group_bindings WHERE connection_id = ? AND unavailable = 0`, connectionID)
		if err != nil {
			return err
		}
		defer rows.Close()
		var missing []int64
		for rows.Next() {
			var groupID int64
			var remoteID string
			if err := rows.Scan(&groupID, &remoteID); err != nil {
				return err
			}
			if !remoteGroups[remoteID] {
				missing = append(missing, groupID)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, id := range missing {
			if _, err := tx.ExecContext(ctx, `UPDATE relay_group_bindings SET unavailable = 1 WHERE group_id = ?`, id); err != nil {
				return err
			}
		}
		changed = len(missing) > 0
		if changed {
			return invalidateProbeInputs(ctx, tx, connection.StationID)
		}
		return nil
	})
	if err == nil && changed {
		s.probes.invalidate(false)
		signalBackground(s.autoWake)
	}
	return err
}

func (s *store) matchBrowserRelayGroup(connection relayConnection, input relayGroupInput) (relayBinding, error) {
	var binding relayBinding
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		current, err := requireRelayConnectionMode(ctx, tx, connection.ID, connection.Revision, true)
		if err != nil {
			return err
		}
		if current.StationID == 0 && connection.StationID != 0 && genericBrowserProvider(current.Provider) {
			current.StationID, current.BaseURL = connection.StationID, connection.BaseURL
		}
		connection = current
		if input.BrowserBatch && (connection.StationID == 0 || connection.StationID != input.BrowserStationID || connection.BaseURL != input.BrowserGateway) {
			return relayConnectionChanged
		}
		if connection.StationID == 0 {
			if input.BrowserConfirmLocalGroupID != 0 {
				return browserRelayGroupConflict
			}
			return nil
		}
		if _, err := relayStationURL(ctx, tx, connection); err != nil {
			return err
		}
		binding, err = matchBrowserRelayGroup(ctx, tx, connection, input, relayIdentity(input.RemoteID))
		return err
	})
	return binding, err
}

func matchBrowserRelayGroup(ctx context.Context, tx *sql.Tx, connection relayConnection, input relayGroupInput, remoteHash [32]byte) (relayBinding, error) {
	var binding relayBinding
	if connection.StationID == 0 {
		return binding, nil
	}
	err := tx.QueryRowContext(ctx, `SELECT sg.id, sg.model, b.remote_id, b.remote_key_id, sg.multiplier
		FROM relay_group_bindings AS b JOIN station_groups AS sg ON sg.id = b.group_id
		WHERE b.connection_id = ? AND b.stable_id = 1 AND b.remote_hash = ? AND sg.station_id = ?`,
		connection.ID, remoteHash[:], connection.StationID).Scan(&binding.LocalGroupID, &binding.Model, &binding.RemoteID, &binding.RemoteKeyID, &binding.Multiplier)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return binding, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT sg.id, sg.model, COALESCE(b.connection_id, 0), COALESCE(b.remote_id, ''),
		COALESCE(b.remote_key_id, ''), COALESCE(b.stable_id, 0), sg.multiplier
		FROM station_groups AS sg LEFT JOIN relay_group_bindings AS b ON b.group_id = sg.id
		WHERE sg.station_id = ? AND sg.active = 1 AND BINARY sg.name = ? AND sg.id <> ?
		AND NOT (? AND COALESCE(b.connection_id, 0) = ?)
		ORDER BY sg.id LIMIT 2`, connection.StationID, input.Name, binding.LocalGroupID,
		connection.Provider == nexoTokenBrowserSite.provider, connection.ID)
	if err != nil {
		return binding, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return binding, err
		}
		if input.BrowserConfirmLocalGroupID != 0 && input.BrowserConfirmLocalGroupID != binding.LocalGroupID {
			return relayBinding{}, browserRelayGroupConflict
		}
		return binding, nil
	}
	var candidate relayBinding
	var owner int64
	var stable bool
	if err := rows.Scan(&candidate.LocalGroupID, &candidate.Model, &owner, &candidate.RemoteID, &candidate.RemoteKeyID, &stable, &candidate.Multiplier); err != nil {
		return binding, err
	}
	if rows.Next() || binding.LocalGroupID != 0 {
		return relayBinding{}, browserRelayGroupConflict
	}
	if err := rows.Err(); err != nil {
		return binding, err
	}
	if connection.Provider != nexoTokenBrowserSite.provider && input.BrowserBatch && input.BrowserCatalog != nil &&
		(owner == 0 || (owner == connection.ID && stable)) &&
		(input.BrowserConfirmLocalGroupID == 0 || input.BrowserConfirmLocalGroupID == candidate.LocalGroupID) {
		var sameName int
		for _, group := range input.BrowserCatalog {
			if candidate.RemoteID != "" && candidate.RemoteID == group.bindingID(connection) {
				return relayBinding{}, browserRelayGroupConflict
			}
			if group.Name == input.Name {
				sameName++
			}
		}
		if sameName == 1 {
			return candidate, nil
		}
		return relayBinding{}, browserRelayGroupConflict
	}
	if owner == 0 {
		if input.BrowserConfirmLocalGroupID == candidate.LocalGroupID {
			return candidate, nil
		}
		return candidate, browserRelayGroupConflict
	}
	// Earlier extension versions used the group name as its ID. A Key
	// still listed under the same account and group proves the mapping.
	if owner == connection.ID && isBrowserRelayConnection(connection) && stable &&
		strings.HasPrefix(input.RemoteID, "sub2api:") && candidate.RemoteID == input.Name &&
		(input.BrowserConfirmLocalGroupID == 0 || input.BrowserConfirmLocalGroupID == candidate.LocalGroupID) &&
		slices.Contains(input.BrowserSnapshotKeys, candidate.RemoteKeyID) {
		return candidate, nil
	}
	return relayBinding{}, browserRelayGroupConflict
}

func (s *store) saveRelayGroup(parent context.Context, input relayGroupInput) (groupView, error) {
	if input.ConnectionID <= 0 || input.Revision <= 0 || input.LocalGroupID < 0 ||
		(input.CreateSeparate && (input.StableID || input.LocalGroupID != 0)) {
		return groupView{}, validationError("导入分组参数无效。")
	}
	for _, field := range []struct{ label, value string }{
		{"远端分组编号", input.RemoteID}, {"远端 Key 编号", input.RemoteKeyID},
	} {
		if err := validateGroupText(field.label, field.value); err != nil {
			return groupView{}, err
		}
	}
	if input.APIKey == "" || !validAPIKey(input.APIKey) {
		return groupView{}, validationError("远端 API Key 无效。")
	}
	if err := validateMultiplier(input.Multiplier); err != nil {
		return groupView{}, err
	}
	models, err := normalizeGroupModels(input.Models)
	if err != nil {
		return groupView{}, err
	}
	remoteHash := relayIdentity(input.RemoteID)
	group := groupView{Name: strings.TrimSpace(input.Name), Model: strings.TrimSpace(input.Model), Models: models, Multiplier: input.Multiplier}
	if err := validateGroupText("分组名称", group.Name); err != nil {
		return groupView{}, err
	}
	err = s.workbenchWrite(parent, configChanged, func(ctx context.Context, tx *sql.Tx) error {
		connection, err := requireRelayConnectionMode(ctx, tx, input.ConnectionID, input.Revision, input.Browser)
		if err != nil {
			return err
		}
		if input.BrowserBatch && (connection.StationID == 0 || connection.StationID != input.BrowserStationID || connection.BaseURL != input.BrowserGateway) {
			return relayConnectionChanged
		}
		if input.Browser && genericBrowserProvider(connection.Provider) && connection.StationID != input.BrowserStationID {
			if connection.StationID != 0 {
				return relayConnectionChanged
			}
			site, ok := genericSiteFromURLs(strings.TrimSuffix(connection.Provider, "-generic-browser"), connection.PanelURL, input.BrowserGateway)
			if !ok {
				return relayConnectionChanged
			}
			stationID, gateway, err := findBrowserRelayStation(ctx, tx, site, input.BrowserStationID)
			if err != nil {
				return err
			}
			if err := checkGenericStationOwner(ctx, tx, site, connection.ID); err != nil {
				return err
			}
			var owner int64
			err = tx.QueryRowContext(ctx, `SELECT id FROM relay_connections WHERE station_id = ? FOR UPDATE`, stationID).Scan(&owner)
			if err == nil {
				return browserRelayStationConflict
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE relay_connections SET station_id = ?, base_url = ? WHERE id = ?`, stationID, gateway, connection.ID); err != nil {
				return err
			}
			connection.StationID, connection.BaseURL = stationID, gateway
		}
		baseURL := connection.BaseURL
		if connection.StationID != 0 {
			baseURL, err = relayStationURL(ctx, tx, connection)
			if err != nil {
				return err
			}
		}
		if input.Browser {
			var binding relayBinding
			binding, err = matchBrowserRelayGroup(ctx, tx, connection, input, remoteHash)
			group.ID = binding.LocalGroupID
			if err == nil && group.ID != input.LocalGroupID {
				return browserRelayGroupConflict
			}
		} else {
			group.ID, err = matchRelayGroup(ctx, tx, input, remoteHash)
		}
		if err != nil {
			return err
		}

		position := 0
		if group.ID != 0 {
			var currentModel string
			var currentMultiplier float64
			var stationID int64
			err := tx.QueryRowContext(ctx, `SELECT station_id, model, position, multiplier FROM station_groups WHERE id = ? FOR UPDATE`, group.ID).
				Scan(&stationID, &currentModel, &position, &currentMultiplier)
			if errors.Is(err, sql.ErrNoRows) || (err == nil && stationID != connection.StationID) {
				return validationError("指定分组不属于该站点。")
			}
			if err != nil {
				return err
			}
			if input.BrowserBatch && currentMultiplier != input.BrowserExpectedMultiplier {
				return validationError("分组倍率已更改，请刷新后重新同步。")
			}
			if input.ExpectedModel == "" {
				group.Model = currentModel
			} else if input.ExpectedModel != currentModel {
				return validationError("分组模型已更改，请刷新后重新确认。")
			}
		} else if input.ExpectedModel != "" {
			return validationError("确认更换模型时需要关联已有分组。")
		}
		if err := validateGPTModel(group.Model); err != nil {
			return err
		}

		if connection.StationID == 0 {
			if input.Browser {
				site, ok := browserRelaySiteForConnection(connection)
				if genericBrowserProvider(connection.Provider) {
					site, ok = genericSiteFromURLs(site.id, connection.PanelURL, input.BrowserGateway)
				}
				if !ok {
					return relayConnectionChanged
				}
				stationID, _, err := findBrowserRelayStation(ctx, tx, site, 0)
				if err != nil {
					return err
				}
				if stationID != 0 {
					return browserRelayStationConflict
				}
				if genericBrowserProvider(connection.Provider) {
					if err := checkGenericStationOwner(ctx, tx, site, connection.ID); err != nil {
						return err
					}
					baseURL = site.gateway
				}
			}
			name := connection.Name
			if input.BrowserStationName != "" {
				name = input.BrowserStationName
			}
			result, err := tx.ExecContext(ctx, `INSERT INTO stations (name, base_url, model, api_key) VALUES (?, ?, ?, ?)`,
				name, baseURL, group.Model, encryptedKey)
			if err != nil {
				return err
			}
			connection.StationID, err = result.LastInsertId()
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE relay_connections SET station_id = ?, base_url = ? WHERE id = ?`, connection.StationID, baseURL, connection.ID); err != nil {
				return err
			}
		} else if input.BrowserGateway != "" && connection.BaseURL != input.BrowserGateway {
			if err := s.updateBrowserGateway(ctx, tx, connection, input, baseURL); err != nil {
				return err
			}
			baseURL = input.BrowserGateway
		}
		if input.BrowserVersion != "" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO browser_relay_panels (connection_id, version)
				VALUES (?, ?) ON DUPLICATE KEY UPDATE version = VALUES(version)`, connection.ID, input.BrowserVersion); err != nil {
				return err
			}
		}
		if input.BrowserStationName != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE stations SET name = ? WHERE id = ? AND BINARY name <> ?`,
				input.BrowserStationName, connection.StationID, input.BrowserStationName); err != nil {
				return err
			}
			if connection.Name != input.BrowserStationName {
				if _, err := tx.ExecContext(ctx, `UPDATE relay_connections SET name = ? WHERE id = ?`,
					input.BrowserStationName, connection.ID); err != nil {
					return err
				}
			}
		}
		var sameName bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM station_groups AS sg
			LEFT JOIN relay_group_bindings AS b ON b.group_id = sg.id WHERE sg.station_id = ? AND sg.id <> ?
			AND sg.active = 1 AND BINARY sg.name = ? AND NOT (? AND COALESCE(b.connection_id, 0) = ?))`,
			connection.StationID, group.ID, group.Name, input.Browser && connection.Provider == nexoTokenBrowserSite.provider,
			connection.ID).Scan(&sameName); err != nil {
			return err
		}
		if sameName {
			return relayMatchRequired
		}

		if group.ID == 0 {
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(position) + 1, 0) FROM station_groups
				WHERE station_id = ? AND active = 1`, connection.StationID).Scan(&position); err != nil {
				return err
			}
			result, err := tx.ExecContext(ctx, `INSERT INTO station_groups (station_id, position, name, model, multiplier)
				VALUES (?, ?, ?, ?, ?)`, connection.StationID, position, group.Name, group.Model, group.Multiplier)
			if err != nil {
				return err
			}
			group.ID, err = result.LastInsertId()
			if err != nil {
				return err
			}
		} else if _, err := tx.ExecContext(ctx, `UPDATE station_groups SET name = ?, model = ?, multiplier = ?, active = 1 WHERE id = ?`,
			group.Name, group.Model, group.Multiplier, group.ID); err != nil {
			return err
		}

		if !input.BrowserMultiplierMissing {
			if err := saveFullSyncQuote(ctx, tx, connection, group.ID, group.Multiplier); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO relay_group_bindings (group_id, connection_id, remote_id, remote_hash, remote_key_id, stable_id)
			VALUES (?, ?, ?, ?, ?, ?) ON DUPLICATE KEY UPDATE remote_id = VALUES(remote_id), remote_hash = VALUES(remote_hash),
			remote_key_id = VALUES(remote_key_id), stable_id = VALUES(stable_id), unavailable = 0`,
			group.ID, connection.ID, input.RemoteID, remoteHash[:], input.RemoteKeyID, input.StableID); err != nil {
			return err
		}
		sealed, err := s.encryptGroupKey(group.ID, input.APIKey)
		if err != nil {
			return err
		}
		if err := saveGroupSecret(ctx, tx, group.ID, sealed); err != nil {
			return err
		}
		operationHash := remoteHash
		if input.BrowserOperationGroupID != "" {
			operationHash = relayIdentity(input.BrowserOperationGroupID)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE relay_key_operations SET key_ciphertext = NULL
			WHERE connection_id = ? AND active_group_hash = ? AND status = 'completed' AND BINARY remote_key_id = ?`,
			connection.ID, operationHash[:], input.RemoteKeyID); err != nil {
			return err
		}
		if group.Models != nil {
			if err := saveGroupModelCache(ctx, tx, group.ID, baseURL, group.Models); err != nil {
				return err
			}
		} else {
			group.Models, err = loadGroupModelCache(ctx, tx, group.ID, baseURL)
			if err != nil {
				return err
			}
		}
		if group.Models == nil {
			group.Models = []string{}
		}

		var firstGroupID int64
		if err := tx.QueryRowContext(ctx, `SELECT id FROM station_groups WHERE station_id = ? AND active = 1 ORDER BY position, id LIMIT 1`,
			connection.StationID).Scan(&firstGroupID); err != nil {
			return err
		}
		if err := invalidateProbeInputs(ctx, tx, connection.StationID); err != nil {
			return err
		}
		if group.ID == firstGroupID {
			if _, err := tx.ExecContext(ctx, `UPDATE stations SET model = ? WHERE id = ?`, group.Model, connection.StationID); err != nil {
				return err
			}
			return s.mirrorStationKey(ctx, tx, connection.StationID, input.APIKey)
		}
		return nil
	})
	if err == nil {
		s.probes.invalidate(false)
		signalBackground(s.autoWake)
	}
	return group, err
}

func matchRelayGroup(ctx context.Context, tx *sql.Tx, input relayGroupInput, remoteHash [32]byte) (int64, error) {
	var matchingID int64
	err := tx.QueryRowContext(ctx, `SELECT group_id FROM relay_group_bindings WHERE connection_id = ? AND remote_hash = ? AND stable_id = ?`,
		input.ConnectionID, remoteHash[:], input.StableID).Scan(&matchingID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if matchingID != 0 {
		if input.CreateSeparate {
			_, err := tx.ExecContext(ctx, `UPDATE relay_group_bindings SET remote_hash = NULL, unavailable = 1 WHERE group_id = ?`, matchingID)
			return 0, err
		}
		if (input.LocalGroupID != 0 && input.LocalGroupID != matchingID) ||
			(!input.StableID && (!input.ConfirmMatch || input.LocalGroupID != matchingID)) {
			return 0, relayMatchRequired
		}
		return matchingID, nil
	}
	if input.LocalGroupID == 0 {
		return 0, nil
	}
	if !input.ConfirmMatch {
		return 0, relayMatchRequired
	}
	var owner int64
	var stable, unavailable bool
	err = tx.QueryRowContext(ctx, `SELECT connection_id, stable_id, unavailable FROM relay_group_bindings WHERE group_id = ?`, input.LocalGroupID).
		Scan(&owner, &stable, &unavailable)
	if err == nil && (owner != input.ConnectionID || stable || !unavailable) {
		return 0, validationError("该本地分组已关联其他远端分组。")
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	return input.LocalGroupID, nil
}

func (s *store) beginRelayKeyOperation(parent context.Context, connectionID, revision int64, remoteGroupID, operationID string) (relayKeyOperation, bool, error) {
	return s.beginRelayKeyOperationMode(parent, connectionID, revision, remoteGroupID, operationID, "")
}

func (s *store) beginRelayKeyOperationMode(parent context.Context, connectionID, revision int64, remoteGroupID, operationID, apiKey string) (relayKeyOperation, bool, error) {
	return s.beginRelayKeyOperationWithConnectionMode(parent, connectionID, revision, remoteGroupID, operationID, apiKey, apiKey != "")
}

func (s *store) beginRelayKeyOperationWithConnectionMode(parent context.Context, connectionID, revision int64, remoteGroupID, operationID, apiKey string, browser bool) (relayKeyOperation, bool, error) {
	if len(operationID) == 0 || len(operationID) > 128 || !validAPIKey(operationID) {
		return relayKeyOperation{}, false, validationError("中转站 Key 创建操作编号无效。")
	}
	if err := validateGroupText("远端分组编号", remoteGroupID); err != nil {
		return relayKeyOperation{}, false, err
	}
	var operation relayKeyOperation
	var created bool
	err := s.relayStationTransaction(parent, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := requireRelayConnectionMode(ctx, tx, connectionID, revision, browser); err != nil {
			return err
		}
		var err error
		operation, err = s.readRelayKeyOperation(ctx, tx, connectionID, remoteGroupID)
		if err != nil || operation.ID != "" {
			return err
		}
		var sealed []byte
		if apiKey != "" {
			sealed, err = s.sealRelayValue("key-operation", relayOperationIdentity(connectionID, operationID), []byte(apiKey))
			if err != nil {
				return err
			}
		}
		identity := relayIdentity(remoteGroupID)
		if _, err := tx.ExecContext(ctx, `INSERT INTO relay_key_operations (operation_id, connection_id, active_group_hash, status, remote_key_id, key_ciphertext)
			VALUES (?, ?, ?, 'unknown', '', ?)`, operationID, connectionID, identity[:], sealed); err != nil {
			return err
		}
		operation = relayKeyOperation{ID: operationID, Status: "unknown", APIKey: apiKey}
		created = true
		return nil
	})
	return operation, created && err == nil, err
}

func (s *store) loadRelayKeyOperation(connectionID int64, remoteGroupID string) (relayKeyOperation, error) {
	var operation relayKeyOperation
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var err error
		operation, err = s.readRelayKeyOperation(ctx, tx, connectionID, remoteGroupID)
		return err
	})
	return operation, err
}

func (s *store) readRelayKeyOperation(ctx context.Context, tx *sql.Tx, connectionID int64, remoteGroupID string) (relayKeyOperation, error) {
	identity := relayIdentity(remoteGroupID)
	var operation relayKeyOperation
	var sealed []byte
	err := tx.QueryRowContext(ctx, `SELECT operation_id, status, remote_key_id, key_ciphertext FROM relay_key_operations
		WHERE connection_id = ? AND active_group_hash = ?`, connectionID, identity[:]).
		Scan(&operation.ID, &operation.Status, &operation.RemoteKeyID, &sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return relayKeyOperation{}, nil
	}
	if err != nil || sealed == nil {
		return operation, err
	}
	key, err := s.openRelayValue("key-operation", relayOperationIdentity(connectionID, operation.ID), sealed)
	operation.APIKey = string(key)
	return operation, err
}

func (s *store) completeRelayKeyOperation(parent context.Context, connectionID int64, operationID, remoteKeyID, apiKey string) error {
	if err := validateGroupText("远端 Key 编号", remoteKeyID); err != nil {
		return err
	}
	if !validAPIKey(apiKey) {
		return validationError("远端 API Key 无效。")
	}
	return s.relayStationTransaction(parent, func(ctx context.Context, tx *sql.Tx) error {
		var currentKeyID, status string
		if err := tx.QueryRowContext(ctx, `SELECT remote_key_id, status FROM relay_key_operations
			WHERE connection_id = ? AND operation_id = ? AND active_group_hash IS NOT NULL FOR UPDATE`, connectionID, operationID).
			Scan(&currentKeyID, &status); err != nil {
			return err
		}
		if currentKeyID != "" && currentKeyID != remoteKeyID {
			return validationError("中转站返回的 Key 与待确认记录不一致。")
		}
		if status == "completed" {
			return nil
		}
		var sealed []byte
		if apiKey != "" {
			var err error
			sealed, err = s.sealRelayValue("key-operation", relayOperationIdentity(connectionID, operationID), []byte(apiKey))
			if err != nil {
				return err
			}
			status = "completed"
		}
		_, err := tx.ExecContext(ctx, `UPDATE relay_key_operations SET remote_key_id = ?, key_ciphertext = ?, status = ?
			WHERE connection_id = ? AND operation_id = ?`, remoteKeyID, sealed, status, connectionID, operationID)
		return err
	})
}

func (s *store) clearRelayKeyOperation(parent context.Context, connectionID int64, operationID string) error {
	return s.relayStationTransaction(parent, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE relay_key_operations SET active_group_hash = NULL, status = 'cleared', key_ciphertext = NULL
			WHERE connection_id = ? AND operation_id = ?`, connectionID, operationID)
		return err
	})
}
