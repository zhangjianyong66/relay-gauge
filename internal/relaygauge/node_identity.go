package relaygauge

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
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

type serviceNode struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	URL  string `json:"url"`
}

func loadServiceNodes(dir, current string) ([]serviceNode, error) {
	path := filepath.Join(dir, "service-nodes.json")
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("service-nodes.json 必须为仅所有者可读写的普通文件")
	}
	data, err := os.ReadFile(path)
	var nodes []serviceNode
	if err != nil || json.Unmarshal(data, &nodes) != nil {
		return nil, errors.New("无法读取服务节点配置，请检查 service-nodes.json")
	}
	ids, hosts := map[string]bool{}, map[string]bool{}
	for i, n := range nodes {
		decoded, err := hex.DecodeString(n.ID)
		if err != nil || len(decoded) != 16 || ids[n.ID] || strings.TrimSpace(n.Name) == "" {
			return nil, errors.New("服务节点 ID 或名称无效，ID 不得重复")
		}
		raw := strings.TrimSuffix(n.URL, "/")
		origin, secure, ok := canonicalOrigin(raw)
		u, _ := url.Parse(origin)
		host := u.Hostname()
		port, _ := strconv.Atoi(u.Port())
		// Cookies are scoped to hosts, not ports. Only accept distinct, fixed HTTPS origins.
		if !ok || !secure || strings.ContainsAny(raw, "?#%\\") || strings.HasSuffix(raw, ":") || hosts[host] || !validServiceHost(host) || u.Port() != "" && (port < 1 || port > 65535) {
			return nil, errors.New("服务节点入口必须为主机名互不相同的 HTTPS 根地址")
		}
		ids[n.ID], hosts[host] = true, true
		nodes[i].URL = origin
	}
	if !ids[current] {
		return nil, errors.New("服务节点配置中缺少本机 node-id")
	}
	return nodes, nil
}

func validServiceHost(host string) bool {
	if _, err := netip.ParseAddr(host); err == nil {
		return true
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return len(host) <= 253 && host[len(host)-1] >= 'a' && host[len(host)-1] <= 'z'
}
