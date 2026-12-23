package modelcheck

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/go-sql-driver/mysql"
)

const newAPIChannelTokenKind = "newapi-channel-token"

// verifyLegacyCredentials checks historical credential formats before the
// database gets its key verifier. A fresh or plaintext-only database has no
// historical ciphertext to authenticate.
func (s *store) verifyLegacyCredentials(ctx context.Context, conn *sql.Conn) error {
	for _, source := range []struct {
		name  string
		query string
		valid func(*sql.Rows) bool
	}{
		{"站点 API Key", `SELECT station_id, ciphertext FROM station_secrets`, func(row *sql.Rows) bool {
			var stationID int64
			var sealed []byte
			if err := row.Scan(&stationID, &sealed); err != nil {
				return false
			}
			_, err := s.decryptKey(stationID, sealed)
			return err == nil
		}},
		{"分组 API Key", `SELECT group_id, ciphertext FROM station_group_secrets`, func(row *sql.Rows) bool {
			var groupID int64
			var sealed []byte
			if err := row.Scan(&groupID, &sealed); err != nil {
				return false
			}
			_, err := s.decryptGroupKey(groupID, sealed)
			return err == nil
		}},
		{"中转站会话", `SELECT id, provider, panel_url, account_id, session_ciphertext
			FROM relay_connections WHERE session_ciphertext IS NOT NULL`, func(row *sql.Rows) bool {
			var connection relayConnection
			var sealed []byte
			if err := row.Scan(&connection.ID, &connection.Provider, &connection.PanelURL, &connection.AccountID, &sealed); err != nil {
				return false
			}
			_, err := s.openRelayValue("session", relaySessionIdentity(connection), sealed)
			return err == nil
		}},
		{"中转站待确认 API Key", `SELECT connection_id, operation_id, key_ciphertext
			FROM relay_key_operations WHERE key_ciphertext IS NOT NULL`, func(row *sql.Rows) bool {
			var connectionID int64
			var operationID string
			var sealed []byte
			if err := row.Scan(&connectionID, &operationID, &sealed); err != nil {
				return false
			}
			_, err := s.openRelayValue("key-operation", relayOperationIdentity(connectionID, operationID), sealed)
			return err == nil
		}},
		{"New API 个人访问令牌", `SELECT c.id,c.provider,c.panel_url,c.account_id,a.ciphertext
 FROM relay_newapi_access a JOIN relay_connections c ON c.id=a.connection_id`, func(row *sql.Rows) bool {
			var c relayConnection
			var sealed []byte
			if err := row.Scan(&c.ID, &c.Provider, &c.PanelURL, &c.AccountID, &sealed); err != nil {
				return false
			}
			value, err := s.openRelayValue("newapi-access", relaySessionIdentity(c), sealed)
			return err == nil && len(value) > 0
		}},
		{"NexoToken 全局访问令牌", `SELECT c.id,c.provider,c.panel_url,c.account_id,a.ciphertext
 FROM relay_nexotoken_access a JOIN relay_connections c ON c.id=a.connection_id`, func(row *sql.Rows) bool {
			var c relayConnection
			var sealed []byte
			if err := row.Scan(&c.ID, &c.Provider, &c.PanelURL, &c.AccountID, &sealed); err != nil {
				return false
			}
			value, err := s.openRelayValue("nexotoken-access", relaySessionIdentity(c), sealed)
			return err == nil && len(value) > 0
		}},
		{"New API 管理令牌", `SELECT origin, token_ciphertext FROM newapi_channel_settings
			WHERE token_ciphertext IS NOT NULL`, func(row *sql.Rows) bool {
			var origin string
			var sealed []byte
			if err := row.Scan(&origin, &sealed); err != nil || origin == "" {
				return false
			}
			value, err := s.openRelayValue(newAPIChannelTokenKind, []byte(origin), sealed)
			return err == nil && len(value) > 0
		}},
	} {
		if err := verifyLegacyCredentialRows(ctx, conn, source.name, source.query, source.valid); err != nil {
			return err
		}
	}
	return nil
}

func verifyLegacyCredentialRows(ctx context.Context, conn *sql.Conn, name, query string, valid func(*sql.Rows) bool) error {
	rows, err := conn.QueryContext(ctx, query)
	if err != nil {
		const mysqlNoSuchTable = 1146
		var serverError *mysql.MySQLError
		if errors.As(err, &serverError) && serverError.Number == mysqlNoSuchTable {
			return nil
		}
		return fmt.Errorf("读取%s密文失败，请检查数据库结构和读取权限。", name)
	}
	defer rows.Close()
	for rows.Next() {
		if !valid(rows) {
			return fmt.Errorf("无法解密%s，请核对原加密主密钥和库中密文。", name)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("读取%s密文失败，请检查数据库连接。", name)
	}
	return nil
}
