package relaygauge

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"database/sql"
	"strings"
	"testing"
)

func seedLegacyNewAPIChannelSettings(t *testing.T, s *store, origin, token string) {
	t.Helper()
	sealed, err := s.sealRelayValue(newAPIChannelTokenKind, []byte(origin), []byte(token))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(t.Context(), `CREATE TABLE IF NOT EXISTS newapi_channel_settings (
		id TINYINT NOT NULL PRIMARY KEY,
		origin TEXT NOT NULL,
		token_ciphertext MEDIUMBLOB NULL
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(t.Context(), `INSERT INTO newapi_channel_settings (id, origin, token_ciphertext)
		VALUES (1, ?, ?)`, origin, sealed); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyLegacyCredentialsMySQL(t *testing.T) {
	original := legacyCredentialTestStore(t, 7)
	wrong := legacyCredentialTestStore(t, 8)
	const secret = "legacy-test-credential"
	const origin = "https://newapi.example.com"
	connection := relayConnection{ID: 9, Provider: "new-api", PanelURL: "https://relay.example.com", AccountID: "31"}
	const operationID = "verification-test-operation"

	t.Run("fresh and Python databases", func(t *testing.T) {
		db := newTestDatabase(t)
		conn := legacyCredentialTestReadOnlyConnection(t, db)
		if err := original.verifyLegacyCredentials(t.Context(), conn); err != nil {
			t.Fatalf("verify an empty database: %v", err)
		}
		if _, err := db.Exec(`CREATE TABLE stations (id BIGINT PRIMARY KEY, api_key TEXT NOT NULL)`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO stations VALUES (1, ?)`, secret); err != nil {
			t.Fatal(err)
		}
		if err := original.verifyLegacyCredentials(t.Context(), conn); err != nil {
			t.Fatalf("verify a plaintext-only database: %v", err)
		}
		var stationKey string
		if err := db.QueryRow(`SELECT api_key FROM stations WHERE id = 1`).Scan(&stationKey); err != nil || stationKey != secret {
			t.Fatalf("plaintext fixture changed during verification: %v", err)
		}
	})

	create := func(sealed []byte, err error) []byte {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return sealed
	}
	for _, fixture := range []struct {
		name          string
		createTable   string
		insert        string
		insertMissing string
		args          []any
	}{
		{
			name:        "站点 API Key",
			createTable: `CREATE TABLE station_secrets (station_id BIGINT PRIMARY KEY, ciphertext MEDIUMBLOB NOT NULL)`,
			insert:      `INSERT INTO station_secrets VALUES (1, ?)`,
			args:        []any{create(original.encryptKey(1, secret))},
		},
		{
			name:        "分组 API Key",
			createTable: `CREATE TABLE station_group_secrets (group_id BIGINT PRIMARY KEY, ciphertext MEDIUMBLOB NOT NULL)`,
			insert:      `INSERT INTO station_group_secrets VALUES (1, ?)`,
			args:        []any{create(original.encryptGroupKey(1, secret))},
		},
		{
			name: "中转站会话",
			createTable: `CREATE TABLE relay_connections (id BIGINT PRIMARY KEY, provider VARCHAR(32) NOT NULL,
				panel_url TEXT NOT NULL, account_id TEXT NOT NULL, session_ciphertext MEDIUMBLOB NULL)`,
			insert:        `INSERT INTO relay_connections VALUES (?, ?, ?, ?, ?)`,
			insertMissing: `INSERT INTO relay_connections VALUES (1, '', '', '', NULL)`,
			args: []any{connection.ID, connection.Provider, connection.PanelURL, connection.AccountID,
				create(original.sealRelayValue("session", relaySessionIdentity(connection), []byte(secret)))},
		},
		{
			name: "中转站待确认 API Key",
			createTable: `CREATE TABLE relay_key_operations (operation_id VARBINARY(128) PRIMARY KEY,
				connection_id BIGINT NOT NULL, key_ciphertext MEDIUMBLOB NULL)`,
			insert:        `INSERT INTO relay_key_operations VALUES (?, ?, ?)`,
			insertMissing: `INSERT INTO relay_key_operations VALUES ('cleared', 1, NULL)`,
			args: []any{operationID, connection.ID,
				create(original.sealRelayValue("key-operation", relayOperationIdentity(connection.ID, operationID), []byte(secret)))},
		},
		{
			name:          "New API 管理令牌",
			createTable:   `CREATE TABLE newapi_channel_settings (id TINYINT PRIMARY KEY, origin TEXT NOT NULL, token_ciphertext MEDIUMBLOB NULL)`,
			insert:        `UPDATE newapi_channel_settings SET origin = ?, token_ciphertext = ? WHERE id = 1`,
			insertMissing: `INSERT INTO newapi_channel_settings VALUES (1, '', NULL)`,
			args:          []any{origin, create(original.sealRelayValue(newAPIChannelTokenKind, []byte(origin), []byte(secret)))},
		},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			db := newTestDatabase(t)
			if _, err := db.Exec(fixture.createTable); err != nil {
				t.Fatal(err)
			}
			conn := legacyCredentialTestReadOnlyConnection(t, db)
			if fixture.insertMissing != "" {
				if _, err := db.Exec(fixture.insertMissing); err != nil {
					t.Fatal(err)
				}
				if err := original.verifyLegacyCredentials(t.Context(), conn); err != nil {
					t.Fatalf("verify a missing optional credential: %v", err)
				}
			}
			if _, err := db.Exec(fixture.insert, fixture.args...); err != nil {
				t.Fatal(err)
			}
			if err := original.verifyLegacyCredentials(t.Context(), conn); err != nil {
				t.Fatalf("verify with original key: %v", err)
			}
			err := wrong.verifyLegacyCredentials(t.Context(), conn)
			if err == nil || !strings.Contains(err.Error(), fixture.name) || !strings.Contains(err.Error(), "主密钥") || strings.Contains(err.Error(), secret) {
				t.Fatalf("expected a safe key mismatch for %s: %v", fixture.name, err)
			}
		})
	}

	t.Run("mixed keys", func(t *testing.T) {
		db := newTestDatabase(t)
		conn := legacyCredentialTestReadOnlyConnection(t, db)
		if _, err := db.Exec(`CREATE TABLE station_group_secrets (group_id BIGINT PRIMARY KEY, ciphertext MEDIUMBLOB NOT NULL)`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO station_group_secrets VALUES (1, ?), (2, ?)`,
			create(original.encryptGroupKey(1, secret)), create(wrong.encryptGroupKey(2, secret))); err != nil {
			t.Fatal(err)
		}
		if err := original.verifyLegacyCredentials(t.Context(), conn); err == nil {
			t.Fatal("verification accepted a second group with a different key")
		}
	})
}

func legacyCredentialTestReadOnlyConnection(t *testing.T, db *sql.DB) *sql.Conn {
	t.Helper()
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if _, err := conn.ExecContext(t.Context(), "SET SESSION TRANSACTION READ ONLY"); err != nil {
		t.Fatal(err)
	}
	return conn
}

func legacyCredentialTestStore(t *testing.T, key byte) *store {
	t.Helper()
	block, err := aes.NewCipher(bytes.Repeat([]byte{key}, 32))
	if err != nil {
		t.Fatal(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	return &store{cipher: aead}
}
