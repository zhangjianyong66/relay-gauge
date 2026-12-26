package relaygauge

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/go-sql-driver/mysql"
)

type databaseTarget struct {
	ServerUUID string `json:"server_uuid"`
	Database   string `json:"database"`
	Account    string `json:"account"`
	DatabaseID string `json:"database_id"`
}

func (t databaseTarget) validate() error {
	if t.ServerUUID == "" || t.Database == "" || t.Account == "" {
		return errors.New("请在 mysql.json 的 expected_target 中填写服务器 server_uuid、数据库名 database 和授权账户 account。")
	}
	id, err := hex.DecodeString(t.DatabaseID)
	if err != nil || len(id) != 16 || t.DatabaseID != strings.ToLower(t.DatabaseID) {
		return errors.New("expected_target 的数据库身份 database_id 应为 32 位小写十六进制编码。")
	}
	return nil
}

func (t databaseTarget) checkConnection(ctx context.Context, conn *sql.Conn) error {
	var server, database, account string
	if err := conn.QueryRowContext(ctx, "SELECT @@server_uuid, DATABASE(), CURRENT_USER()").Scan(&server, &database, &account); err != nil {
		if disconnected(err) {
			return err
		}
		return errors.New("无法读取 MySQL 服务器、数据库名和授权账户。")
	}
	return t.matchConnection(server, database, account)
}

func (t databaseTarget) matchConnection(server, database, account string) error {
	switch {
	case !strings.EqualFold(server, t.ServerUUID):
		return errors.New("MySQL 服务器 UUID 与预期不符。")
	case database != t.Database:
		return errors.New("MySQL 数据库名与预期不符。")
	case account != t.Account:
		return errors.New("MySQL 授权账户与预期不符。")
	}
	return nil
}

var errIdentityMissing = errors.New("缺少数据库身份，请在已确认的目标库登记。")

const identityCheck = "RelayGauge database key check v1"

func (s *store) checkIdentity(ctx context.Context, t databaseTarget) error {
	var id string
	var sealed []byte
	err := s.conn.QueryRowContext(ctx, "SELECT database_id, key_check FROM relaygauge_database_identity WHERE id = 1").Scan(&id, &sealed)
	var myErr *mysql.MySQLError
	switch {
	case errors.Is(err, sql.ErrNoRows), errors.As(err, &myErr) && myErr.Number == 1146:
		return errIdentityMissing
	case err != nil:
		return errors.New("无法读取数据库身份和主密钥校验密文。")
	}
	return s.matchIdentity(t, id, sealed)
}

func (s *store) matchIdentity(t databaseTarget, id string, sealed []byte) error {
	if id != t.DatabaseID {
		return errors.New("数据库身份与预期不符。")
	}
	value, err := s.openRelayValue("database-identity", []byte(id), sealed)
	if err != nil || string(value) != identityCheck {
		return errors.New("无法验证数据库校验密文，请核对主密钥。")
	}
	return nil
}

func (s *store) verifyDatabase(ctx context.Context, t databaseTarget) error {
	if err := t.checkConnection(ctx, s.conn); err != nil {
		return err
	}
	if err := s.checkDatabasePrivileges(ctx, t); err != nil {
		return err
	}
	if err := s.checkIdentity(ctx, t); err != nil {
		return err
	}
	s.target = t
	return nil
}

var requiredDatabasePrivileges = []string{"CREATE", "DELETE", "INSERT", "REFERENCES", "SELECT", "UPDATE"}

func databaseGrantPrivileges(grants []string, database string) map[string]bool {
	privileges := make(map[string]bool)
	for _, grant := range grants {
		upper := strings.ToUpper(grant)
		if !strings.HasPrefix(upper, "GRANT ") {
			continue
		}
		on := strings.Index(upper, " ON ")
		to := strings.LastIndex(upper, " TO ")
		if on < 0 || to <= on {
			continue
		}
		scope := strings.NewReplacer("`", "", "\\", "").Replace(grant[on+4 : to])
		if scope != database+".*" {
			continue
		}
		for _, privilege := range strings.Split(grant[len("GRANT "):on], ",") {
			privileges[strings.ToUpper(strings.TrimSpace(privilege))] = true
		}
	}
	return privileges
}

func (s *store) checkDatabasePrivileges(ctx context.Context, target databaseTarget) error {
	rows, err := s.conn.QueryContext(ctx, "SHOW GRANTS")
	if err != nil {
		return errors.New("无法核对 MySQL 数据库账号权限。")
	}
	defer rows.Close()
	var grants []string
	for rows.Next() {
		var grant string
		if err := rows.Scan(&grant); err != nil {
			return errors.New("无法读取 MySQL 数据库账号权限。")
		}
		grants = append(grants, grant)
	}
	if err := rows.Err(); err != nil {
		return errors.New("无法读取 MySQL 数据库账号权限。")
	}
	available := databaseGrantPrivileges(grants, target.Database)
	var missing []string
	for _, privilege := range requiredDatabasePrivileges {
		if !available[privilege] {
			missing = append(missing, privilege)
		}
	}
	if len(missing) > 0 {
		return errors.New("MySQL 账号缺少必需库级权限：" + strings.Join(missing, ", ") + "。请按部署文档补齐权限后重试。")
	}
	return nil
}

func (s *store) enrollIdentity(ctx context.Context, t databaseTarget) error {
	if err := s.verifyDatabase(ctx, t); !errors.Is(err, errIdentityMissing) {
		return err
	}
	_, err := s.lockInitialization(ctx, t.Database)
	defer discardConnection(s.conn)
	if err != nil {
		return err
	}
	// Another enrollment or the previous service may have finished before we acquired the lock.
	if err := s.checkIdentity(ctx, t); !errors.Is(err, errIdentityMissing) {
		return err
	}
	if err := s.verifyLegacyCredentials(ctx, s.conn); err != nil {
		return err
	}
	sealed, err := s.sealRelayValue("database-identity", []byte(t.DatabaseID), []byte(identityCheck))
	if err != nil {
		return err
	}
	if _, err := s.conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS relaygauge_database_identity (
		id TINYINT NOT NULL PRIMARY KEY, database_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		key_check VARBINARY(128) NOT NULL
	) ENGINE=InnoDB`); err != nil {
		return errors.New("无法创建数据库身份表。")
	}
	if _, err := s.conn.ExecContext(ctx, "INSERT INTO relaygauge_database_identity (id, database_id, key_check) VALUES (1, ?, ?)", t.DatabaseID, sealed); err != nil {
		return errors.New("无法登记数据库身份和主密钥校验密文。")
	}
	return s.checkIdentity(ctx, t)
}
