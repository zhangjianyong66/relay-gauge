package modelcheck

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const nodeIDFileName = "node-id"

func loadOrCreateNodeID(configDir string) (string, error) {
	path := filepath.Join(configDir, nodeIDFileName)
	if id, err := readNodeID(path); err == nil {
		return id, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}

	var randomID [16]byte
	if _, err := rand.Read(randomID[:]); err != nil {
		return "", fmt.Errorf("生成节点 ID 失败: %w", err)
	}
	id := hex.EncodeToString(randomID[:])

	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return readNodeID(path)
		}
		return "", fmt.Errorf("创建节点 ID 文件失败: %w", err)
	}

	writeErr := func() error {
		if _, err := file.WriteString(id + "\n"); err != nil {
			return err
		}
		if err := file.Sync(); err != nil {
			return err
		}
		return file.Close()
	}()
	if writeErr != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return "", fmt.Errorf("保存节点 ID 失败: %w", writeErr)
	}
	return id, nil
}

func readNodeID(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(data))
	decoded, err := hex.DecodeString(id)
	if err != nil || len(decoded) != 16 {
		return "", errors.New("节点 ID 文件格式错误，请删除该文件后重启以重新生成")
	}
	return id, nil
}
