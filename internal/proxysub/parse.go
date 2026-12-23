// Package proxysub parses the supported, directly usable subset of Mihomo
// proxy subscription formats.
package proxysub

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

var ErrUnsupported = errors.New("订阅包含不支持的代理或格式")

// Node contains the connection settings required by a standard-library
// HTTP transport. Secret fields must only be persisted in encrypted form.
type Node struct {
	ID       string       `json:"id"`
	Name     string       `json:"name"`
	Type     string       `json:"type"`
	Server   string       `json:"server"`
	Port     uint16       `json:"port"`
	Username string       `json:"username,omitempty"`
	Password string       `json:"password,omitempty"`
	TLS      bool         `json:"tls,omitempty"`
	ProxyURL string       `json:"-"`
	VLESS    *VLESSConfig `json:"-"`
}

// VLESSConfig contains the VLESS outbound parameters. It is persisted only
// inside the encrypted proxy-node secret and is never returned by management APIs.
type VLESSConfig struct {
	UUID        string `json:"uuid"`
	Network     string `json:"network"`
	Security    string `json:"security"`
	Encryption  string `json:"encryption"`
	Flow        string `json:"flow,omitempty"`
	ServerName  string `json:"server_name,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
	PublicKey   string `json:"public_key,omitempty"`
	ShortID     string `json:"short_id,omitempty"`
	WSHost      string `json:"ws_host,omitempty"`
	WSPath      string `json:"ws_path,omitempty"`
}

type yamlNode struct {
	Name     string `yaml:"name"`
	Type     string `yaml:"type"`
	Server   string `yaml:"server"`
	Port     int    `yaml:"port"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
	TLS      bool   `yaml:"tls"`
}

// Parse accepts exactly one of a Mihomo proxies YAML document, newline
// separated proxy URIs, or a base64 encoded newline separated URI list.
// Any invalid or unsupported entry fails the entire document.
func Parse(body []byte) ([]Node, error) {
	content := strings.TrimSpace(string(body))
	if content == "" {
		return nil, fmt.Errorf("%w: empty subscription", ErrUnsupported)
	}
	if looksLikeYAMLSubscription(content) {
		return parseYAML([]byte(content))
	}
	if nodes, err := parseLines(content); err == nil {
		return nodes, nil
	} else if strings.Contains(content, "://") {
		return nil, err
	}
	decoded, err := base64.StdEncoding.DecodeString(stripBase64Whitespace(content))
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(stripBase64Whitespace(content))
	}
	if err == nil {
		if nodes, parseErr := parseLines(string(decoded)); parseErr == nil {
			return nodes, nil
		} else {
			return nil, parseErr
		}
	}
	return nil, fmt.Errorf("%w: expected YAML, URI lines, or base64 URI lines", ErrUnsupported)
}

func parseYAML(body []byte) ([]Node, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(body))
	var document yaml.Node
	if err := decoder.Decode(&document); err != nil || len(document.Content) != 1 {
		return nil, fmt.Errorf("%w: invalid YAML proxies list", ErrUnsupported)
	}
	var trailing yaml.Node
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, fmt.Errorf("%w: subscription must contain exactly one YAML document", ErrUnsupported)
	}
	root := document.Content[0]
	if root.Kind != yaml.MappingNode || len(root.Content) != 2 {
		return nil, fmt.Errorf("%w: YAML root must contain only a proxies list", ErrUnsupported)
	}
	if root.Content[0].Value != "proxies" || root.Content[0].Kind != yaml.ScalarNode {
		return nil, fmt.Errorf("%w: YAML root must contain only a proxies list", ErrUnsupported)
	}
	proxyList := root.Content[1]
	if proxyList.Kind != yaml.SequenceNode || len(proxyList.Content) == 0 {
		return nil, fmt.Errorf("%w: invalid YAML proxies list", ErrUnsupported)
	}
	nodes := make([]Node, 0, len(proxyList.Content))
	for index, itemNode := range proxyList.Content {
		if itemNode.Kind != yaml.MappingNode || len(itemNode.Content)%2 != 0 {
			return nil, fmt.Errorf("%w: proxy %d: expected a YAML mapping", ErrUnsupported, index+1)
		}
		if err := validateYAMLNodeFields(itemNode, index+1); err != nil {
			return nil, err
		}
		var item yamlNode
		if err := itemNode.Decode(&item); err != nil {
			return nil, fmt.Errorf("%w: proxy %d: invalid field value", ErrUnsupported, index+1)
		}
		if item.Port < 0 || item.Port > 65535 {
			return nil, fmt.Errorf("%w: proxy %d: port is outside the valid range", ErrUnsupported, index+1)
		}
		node, err := normalize(Node{Name: item.Name, Type: item.Type, Server: item.Server, Port: uint16(item.Port), Username: item.Username, Password: item.Password, TLS: item.TLS})
		if err != nil {
			return nil, fmt.Errorf("%w: proxy %d: %v", ErrUnsupported, index+1, err)
		}
		nodes = append(nodes, node)
	}
	return deduplicate(nodes), nil
}

func validateYAMLNodeFields(node *yaml.Node, index int) error {
	allowed := map[string]struct{}{
		"name": {}, "type": {}, "server": {}, "port": {},
		"username": {}, "password": {}, "tls": {},
	}
	seen := make(map[string]struct{}, len(node.Content)/2)
	for keyIndex := 0; keyIndex < len(node.Content); keyIndex += 2 {
		key := node.Content[keyIndex]
		if key.Kind != yaml.ScalarNode || key.Tag != "!!str" {
			return fmt.Errorf("%w: proxy %d: YAML field names must be strings", ErrUnsupported, index)
		}
		if _, exists := seen[key.Value]; exists {
			return fmt.Errorf("%w: proxy %d: duplicate YAML field", ErrUnsupported, index)
		}
		seen[key.Value] = struct{}{}
		if _, exists := allowed[key.Value]; !exists {
			return fmt.Errorf("%w: proxy %d: unsupported YAML field", ErrUnsupported, index)
		}
	}
	return nil
}

func looksLikeYAMLSubscription(content string) bool {
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "%") || line == "---" {
			continue
		}
		key, _, hasValue := strings.Cut(line, ":")
		return hasValue && strings.TrimSpace(key) == "proxies"
	}
	return false
}

func parseLines(content string) ([]Node, error) {
	lines := strings.Split(content, "\n")
	nodes := make([]Node, 0, len(lines))
	for index, line := range lines {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
			continue
		}
		node, err := parseURI(line)
		if err != nil {
			return nil, fmt.Errorf("%w: URI line %d: %v", ErrUnsupported, index+1, err)
		}
		nodes = append(nodes, node)
	}
	if len(nodes) == 0 {
		return nil, fmt.Errorf("%w: no proxy URI entries", ErrUnsupported)
	}
	return deduplicate(nodes), nil
}

func parseURI(raw string) (Node, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return Node{}, errors.New("代理 URI 格式无效")
	}
	typeName := strings.ToLower(parsed.Scheme)
	if typeName == "vless" {
		return parseVLESSURI(parsed)
	}
	if typeName != "http" && typeName != "https" && typeName != "socks5" && typeName != "socks5h" {
		return Node{}, errors.New("不支持该代理协议")
	}
	host := parsed.Hostname()
	port, err := strconv.ParseUint(parsed.Port(), 10, 16)
	if err != nil || port == 0 || host == "" || parsed.Path != "" || parsed.RawQuery != "" || parsed.ForceQuery {
		return Node{}, errors.New("proxy URI must contain a host and port without path or query")
	}
	username := parsed.User.Username()
	password, _ := parsed.User.Password()
	tls := typeName == "https"
	if tls {
		typeName = "http"
	}
	if strings.HasPrefix(typeName, "socks5") {
		typeName = "socks5"
	}
	return normalize(Node{Name: parsed.Fragment, Type: typeName, Server: host, Port: uint16(port), Username: username, Password: password, TLS: tls})
}

func parseVLESSURI(parsed *url.URL) (Node, error) {
	if parsed.Path != "" || parsed.RawQuery == "" || parsed.User == nil || parsed.Hostname() == "" {
		return Node{}, errors.New("VLESS 地址缺少必要参数")
	}
	port, err := strconv.ParseUint(parsed.Port(), 10, 16)
	if err != nil || port == 0 {
		return Node{}, errors.New("VLESS 端口无效")
	}
	if _, hasPassword := parsed.User.Password(); hasPassword {
		return Node{}, errors.New("VLESS 用户信息只能包含 UUID")
	}
	uuid := strings.ToLower(parsed.User.Username())
	if !validUUID(uuid) {
		return Node{}, errors.New("VLESS UUID 无效")
	}
	query, err := url.ParseQuery(parsed.RawQuery)
	if err != nil {
		return Node{}, errors.New("VLESS 参数无效")
	}
	allowed := map[string]bool{
		"group": true, "type": true, "encryption": true, "security": true, "flow": true,
		"sni": true, "fp": true, "pbk": true, "sid": true, "path": true, "host": true,
	}
	settings := make(map[string]string, len(query))
	for key, values := range query {
		if !allowed[key] || len(values) != 1 {
			return Node{}, errors.New("VLESS 包含不支持或重复的参数")
		}
		settings[key] = values[0]
	}
	for key, value := range settings {
		if len(value) > 4096 || strings.ContainsAny(value, "\x00\r\n") {
			return Node{}, fmt.Errorf("VLESS 参数 %s 无效", key)
		}
	}

	network := strings.ToLower(settings["type"])
	if network == "" {
		network = "tcp"
	}
	if network == "raw" {
		network = "tcp"
	}
	security := strings.ToLower(settings["security"])
	if security == "" {
		security = "none"
	}
	encryption := strings.ToLower(settings["encryption"])
	if encryption == "" {
		encryption = "none"
	}
	config := &VLESSConfig{
		UUID: uuid, Network: network, Security: security, Encryption: encryption,
		Flow: settings["flow"], ServerName: strings.TrimSpace(settings["sni"]),
		Fingerprint: strings.ToLower(strings.TrimSpace(settings["fp"])),
		PublicKey:   strings.TrimSpace(settings["pbk"]), ShortID: strings.ToLower(strings.TrimSpace(settings["sid"])),
		WSHost: strings.TrimSpace(settings["host"]), WSPath: settings["path"],
	}
	if config.Network == "ws" {
		config.Network = "websocket"
	}
	if config.Security == "reality" && config.Fingerprint == "" {
		config.Fingerprint = "chrome"
	}
	config.PublicKey = strings.TrimRight(config.PublicKey, "=")
	if config.Network == "websocket" && config.WSPath == "" {
		config.WSPath = "/"
	}
	return normalize(Node{
		Name: parsed.Fragment, Type: "vless", Server: parsed.Hostname(), Port: uint16(port),
		TLS: security == "tls", VLESS: config,
	})
}

func validUUID(value string) bool {
	if len(value) != 36 || value[8] != '-' || value[13] != '-' || value[18] != '-' || value[23] != '-' {
		return false
	}
	for index, char := range value {
		if index == 8 || index == 13 || index == 18 || index == 23 {
			continue
		}
		if !((char >= '0' && char <= '9') || (char >= 'a' && char <= 'f')) {
			return false
		}
	}
	return true
}

func normalize(node Node) (Node, error) {
	node.Type = strings.ToLower(strings.TrimSpace(node.Type))
	node.Server = strings.TrimSuffix(strings.ToLower(strings.Trim(strings.TrimSpace(node.Server), "[]")), ".")
	node.Name = strings.TrimSpace(node.Name)
	if node.Type != "http" && node.Type != "socks5" && node.Type != "vless" {
		return Node{}, errors.New("only http, socks5, and supported VLESS nodes are accepted")
	}
	if node.Server == "" || strings.ContainsAny(node.Server, " /\\?#@") || node.Port == 0 {
		return Node{}, errors.New("server and port are required")
	}
	if ip := net.ParseIP(node.Server); ip != nil {
		node.Server = ip.String()
	} else {
		if !validHostname(node.Server) {
			return Node{}, errors.New("代理主机名无效")
		}
	}
	if len(node.Username) > 256 || len(node.Password) > 1024 || len(node.Name) > 256 {
		return Node{}, errors.New("代理字段过长")
	}
	if node.Type == "socks5" && node.TLS {
		return Node{}, errors.New("socks5 TLS wrapping is unsupported")
	}
	if node.Type == "vless" {
		if err := node.VLESS.Validate(); err != nil {
			return Node{}, err
		}
		identity, err := json.Marshal(struct {
			Type, Server string
			Port         uint16
			Config       *VLESSConfig
		}{node.Type, node.Server, node.Port, node.VLESS})
		if err != nil {
			return Node{}, err
		}
		digest := sha256.Sum256(identity)
		node.ID = hex.EncodeToString(digest[:])
		return node, nil
	}
	identity, err := json.Marshal(struct {
		Type, Server string
		Port         uint16
		Username     string
		Password     string
		TLS          bool
	}{node.Type, node.Server, node.Port, node.Username, node.Password, node.TLS})
	if err != nil {
		return Node{}, err
	}
	digest := sha256.Sum256(identity)
	node.ID = hex.EncodeToString(digest[:])
	return node, nil
}

// Validate checks the exact combinations understood by the outbound adapter.
func (c *VLESSConfig) Validate() error {
	if c == nil || !validUUID(c.UUID) || c.Encryption != "none" {
		return errors.New("VLESS 身份或加密参数无效")
	}
	if c.ServerName != "" && !validHostname(c.ServerName) {
		return errors.New("VLESS SNI 无效")
	}
	switch {
	case c.Network == "tcp" && c.Security == "none" && c.Flow == "":
		if c.ServerName != "" || c.Fingerprint != "" {
			return errors.New("纯 TCP 不支持 TLS 参数")
		}
	case c.Network == "websocket" && c.Security == "tls" && c.Flow == "":
		if c.Fingerprint != "" || c.WSHost != "" && !validHostname(c.WSHost) {
			return errors.New("WebSocket Host 或指纹无效")
		}
		path, err := url.ParseRequestURI(c.WSPath)
		if err != nil || !strings.HasPrefix(c.WSPath, "/") || strings.Contains(c.WSPath, "#") || path.Query().Has("ed") {
			return errors.New("WebSocket 路径无效或包含不支持的早期数据参数")
		}
	case c.Network == "tcp" && c.Security == "reality" && c.Flow == "xtls-rprx-vision":
		if c.ServerName == "" {
			return errors.New("REALITY 缺少 SNI")
		}
		switch c.Fingerprint {
		case "chrome", "firefox", "safari", "ios", "edge":
		default:
			return errors.New("REALITY 指纹不支持")
		}
		key, err := base64.RawURLEncoding.DecodeString(c.PublicKey)
		if err != nil || len(key) != 32 {
			return errors.New("REALITY 公钥无效")
		}
		if _, err := hex.DecodeString(c.ShortID); err != nil || len(c.ShortID) > 16 {
			return errors.New("REALITY Short ID 无效")
		}
	default:
		return errors.New("不支持该 VLESS 传输、安全和流控组合")
	}
	if c.Security != "reality" && (c.PublicKey != "" || c.ShortID != "") {
		return errors.New("多余的 REALITY 参数")
	}
	if c.Network != "websocket" && (c.WSHost != "" || c.WSPath != "") {
		return errors.New("多余的 WebSocket 参数")
	}
	return nil
}

func validHostname(s string) bool {
	if len(s) > 253 {
		return false
	}
	for _, part := range strings.Split(s, ".") {
		if len(part) == 0 || len(part) > 63 || part[0] == '-' || part[len(part)-1] == '-' {
			return false
		}
		for _, r := range part {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
				return false
			}
		}
	}
	return true
}

func deduplicate(nodes []Node) []Node {
	seen := make(map[string]struct{}, len(nodes))
	result := make([]Node, 0, len(nodes))
	for _, node := range nodes {
		if _, exists := seen[node.ID]; exists {
			continue
		}
		seen[node.ID] = struct{}{}
		result = append(result, node)
	}
	return result
}

func stripBase64Whitespace(value string) string {
	return strings.Map(func(r rune) rune {
		if r == ' ' || r == '\n' || r == '\r' || r == '\t' {
			return -1
		}
		return r
	}, value)
}
