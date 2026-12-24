package relaygauge

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
)

const passwordIterations = 600_000

func passwordDigest(password string, salt []byte) []byte {
	// The parameters above meet the fixed bounds of pbkdf2.Key.
	digest, _ := pbkdf2.Key(sha256.New, password, salt, passwordIterations, sha256.Size)
	return digest
}

func validWorkspacePassword(password string) bool {
	return strings.TrimSpace(password) != "" && !strings.ContainsAny(password, "\r\n")
}

func (s *store) bootstrapWorkspacePassword(dir string) error {
	return s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var present int
		err := tx.QueryRowContext(ctx, "SELECT id FROM workspace_password WHERE id = 1").Scan(&present)
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		data, err := os.ReadFile(filepath.Join(dir, "access-password"))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return errors.New("首次启动请在私有配置目录提供 access-password")
			}
			return err
		}
		password := strings.TrimRight(string(data), "\r\n")
		if !validWorkspacePassword(password) {
			return errors.New("access-password 必须包含有效的访问密码")
		}
		var salt [16]byte
		rand.Read(salt[:])
		_, err = tx.ExecContext(ctx, "INSERT INTO workspace_password (id, salt, digest) VALUES (1, ?, ?) ON DUPLICATE KEY UPDATE id = id",
			salt[:], passwordDigest(password, salt[:]))
		return err
	})
}

func (s *store) verifyWorkspaceLogin(client netip.Addr, password string) (int, error) {
	source := sha256.Sum256([]byte(client.String()))
	sourceID := hex.EncodeToString(source[:])
	status := http.StatusUnauthorized
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		// Each shard is locked across instances, and expired entries can be
		// removed without changing the workbench database account's grants.
		if _, err := tx.ExecContext(ctx, "INSERT INTO workspace_login_limits (shard, failures) VALUES (?, '{}') ON DUPLICATE KEY UPDATE shard = shard", source[0]); err != nil {
			return err
		}
		var now int64
		var data []byte
		if err := tx.QueryRowContext(ctx, `SELECT failures, CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(6)) * 1000000 AS UNSIGNED)
			FROM workspace_login_limits WHERE shard = ? FOR UPDATE`, source[0]).Scan(&data, &now); err != nil {
			return err
		}
		failures := make(map[string][]int64)
		if err := json.Unmarshal(data, &failures); err != nil {
			return err
		}
		trimLoginFailures(failures, now)
		if len(failures[sourceID]) >= loginLimit {
			status = http.StatusTooManyRequests
			return nil
		}
		var salt, digest []byte
		if err := tx.QueryRowContext(ctx, "SELECT salt, digest FROM workspace_password WHERE id = 1 FOR SHARE").Scan(&salt, &digest); err != nil {
			return err
		}
		if subtle.ConstantTimeCompare(passwordDigest(password, salt), digest) == 1 {
			status = http.StatusOK
			delete(failures, sourceID)
		} else {
			failures[sourceID] = append(failures[sourceID], now)
		}
		data, err := json.Marshal(failures)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE workspace_login_limits SET failures = ? WHERE shard = ?", data, source[0])
		return err
	})
	return status, err
}

func trimLoginFailures(failures map[string][]int64, now int64) {
	cutoff := now - loginWindow.Microseconds()
	for source, attempts := range failures {
		for len(attempts) > 0 && attempts[0] <= cutoff {
			attempts = attempts[1:]
		}
		if len(attempts) == 0 {
			delete(failures, source)
		} else {
			failures[source] = attempts
		}
	}
}

func (s *store) changeWorkspacePassword(current, next string) error {
	if !validWorkspacePassword(next) {
		return validationError("请输入有效的新访问密码。")
	}
	return s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var oldSalt, digest []byte
		if err := tx.QueryRowContext(ctx, "SELECT salt, digest FROM workspace_password WHERE id = 1 FOR UPDATE").Scan(&oldSalt, &digest); err != nil {
			return err
		}
		if subtle.ConstantTimeCompare(passwordDigest(current, oldSalt), digest) != 1 {
			return validationError("当前访问密码有误。")
		}
		var salt [16]byte
		rand.Read(salt[:])
		_, err := tx.ExecContext(ctx, "UPDATE workspace_password SET salt = ?, digest = ? WHERE id = 1", salt[:], passwordDigest(next, salt[:]))
		return err
	})
}
