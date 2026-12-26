package relaygauge

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"relaygauge/internal/proxysub"
	"relaygauge/internal/relaytransport"
)

const maxProxySubscriptionBytes = 2 << 20

type proxySubscriptionInput struct {
	Name             string `json:"name"`
	URL              string `json:"url"`
	AutoRefreshHours int    `json:"auto_refresh_hours"`
}

type proxyEndpointInput struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

type proxySubscriptionView struct {
	ID               int64   `json:"id"`
	Name             string  `json:"name"`
	URL              string  `json:"url"`
	AutoRefreshHours int     `json:"auto_refresh_hours"`
	Status           string  `json:"status"`
	LastRefreshAt    *string `json:"last_refresh_at,omitempty"`
	LastError        string  `json:"last_error,omitempty"`
	NodeCount        int     `json:"node_count"`
}

type proxyCredentials struct {
	Username, Password string
	VLESS              *proxysub.VLESSConfig `json:",omitempty"`
}

type proxyNodeView struct {
	SubscriptionID *int64       `json:"subscription_id,omitempty"`
	Latency        *speedResult `json:"latency,omitempty"`
	Download       *speedResult `json:"download,omitempty"`
	Network        string       `json:"network,omitempty"`
	Security       string       `json:"security,omitempty"`
	Unencrypted    bool         `json:"unencrypted,omitempty"`
	ID             string       `json:"id"`
	Source         string       `json:"source"`
	Name           string       `json:"name"`
	Type           string       `json:"type"`
	Server         string       `json:"server"`
	Port           int          `json:"port"`
	TLS            bool         `json:"tls,omitempty"`
	Available      bool         `json:"available"`
}

type proxyBindingView struct {
	StationID   int64  `json:"station_id"`
	StationName string `json:"station_name"`
	BaseURL     string `json:"base_url"`

	ProxyNodeID    string `json:"proxy_node_id,omitempty"`
	ProxyName      string `json:"proxy_name,omitempty"`
	ProxyType      string `json:"proxy_type,omitempty"`
	ProxyAvailable bool   `json:"proxy_available"`
}

type proxyManagementView struct {
	Subscriptions []proxySubscriptionView `json:"subscriptions"`
	Nodes         []proxyNodeView         `json:"nodes"`
	Bindings      []proxyBindingView      `json:"bindings"`
}

func (s *store) proxyManagement() (proxyManagementView, error) {
	result := proxyManagementView{Subscriptions: []proxySubscriptionView{}, Nodes: []proxyNodeView{}, Bindings: []proxyBindingView{}}
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		subscriptions, err := tx.QueryContext(ctx, `SELECT subscriptions.id, subscriptions.name,
			subscriptions.url_ciphertext, subscriptions.auto_refresh_hours, subscriptions.status,
			subscriptions.last_refresh_at, COALESCE(subscriptions.last_error, ''),
			(SELECT COUNT(*) FROM proxy_nodes nodes WHERE nodes.subscription_id = subscriptions.id)
			FROM proxy_subscriptions subscriptions WHERE subscriptions.node_id = ? ORDER BY subscriptions.id`, s.nodeID)
		if err != nil {
			return err
		}
		for subscriptions.Next() {
			var view proxySubscriptionView
			var sealed []byte
			var refreshed sql.NullTime
			if err := subscriptions.Scan(&view.ID, &view.Name, &sealed, &view.AutoRefreshHours, &view.Status, &refreshed, &view.LastError, &view.NodeCount); err != nil {
				subscriptions.Close()
				return err
			}
			rawURL, err := s.openProxyValue("subscription", fmt.Sprintf("%d", view.ID), sealed)
			if err != nil {
				subscriptions.Close()
				return err
			}
			view.URL = maskSubscriptionURL(string(rawURL))
			if refreshed.Valid {
				formatted := refreshed.Time.UTC().Format(time.RFC3339Nano)
				view.LastRefreshAt = &formatted
			}
			result.Subscriptions = append(result.Subscriptions, view)
		}
		if err := subscriptions.Err(); err != nil {
			subscriptions.Close()
			return err
		}
		if err := subscriptions.Close(); err != nil {
			return err
		}
		nodes, err := tx.QueryContext(ctx, `SELECT nodes.id, nodes.source_type, nodes.name, nodes.type, nodes.server, nodes.port, nodes.tls, nodes.available, nodes.secret_ciphertext, nodes.subscription_id, lat.result_json, downres.result_json
			FROM proxy_nodes nodes LEFT JOIN proxy_subscriptions subscriptions ON subscriptions.id = nodes.subscription_id
			LEFT JOIN proxy_speed_results lat ON lat.proxy_node_id=nodes.id AND lat.node_id=nodes.node_id AND lat.kind='latency'
 LEFT JOIN proxy_speed_results downres ON downres.proxy_node_id=nodes.id AND downres.node_id=nodes.node_id AND downres.kind='download'
 WHERE nodes.node_id = ? ORDER BY COALESCE(subscriptions.id, 0), nodes.name, nodes.id`, s.nodeID)
		if err != nil {
			return err
		}
		for nodes.Next() {
			var node proxyNodeView
			var sealed []byte
			var lat, down []byte
			if err := nodes.Scan(&node.ID, &node.Source, &node.Name, &node.Type, &node.Server, &node.Port, &node.TLS, &node.Available, &sealed, &node.SubscriptionID, &lat, &down); err != nil {
				nodes.Close()
				return err
			}
			if lat != nil {
				if err := json.Unmarshal(lat, &node.Latency); err != nil {
					nodes.Close()
					return err
				}
			}
			if down != nil {
				if err := json.Unmarshal(down, &node.Download); err != nil {
					nodes.Close()
					return err
				}
			}
			if node.Type == "vless" {
				creds, err := s.proxyCredentials(node.ID, sealed)
				if err != nil || creds.VLESS.Validate() != nil {
					nodes.Close()
					return errors.New("VLESS 配置无效。")
				}
				node.Network, node.Security = creds.VLESS.Network, creds.VLESS.Security
				node.Unencrypted = node.Security == "none"
			}
			result.Nodes = append(result.Nodes, node)
		}
		if err := nodes.Err(); err != nil {
			nodes.Close()
			return err
		}
		if err := nodes.Close(); err != nil {
			return err
		}
		bindings, err := tx.QueryContext(ctx, `SELECT stations.id, stations.name, stations.base_url,
			bindings.current_proxy_node_id, nodes.name, nodes.type, nodes.available FROM stations
			LEFT JOIN station_egress_settings bindings
			ON bindings.node_id = ? AND bindings.station_id = stations.id LEFT JOIN proxy_nodes nodes
			ON nodes.node_id=bindings.node_id AND nodes.id = bindings.current_proxy_node_id ORDER BY stations.name, stations.id`, s.nodeID)
		if err != nil {
			return err
		}
		for bindings.Next() {
			var binding proxyBindingView
			var nodeID, nodeName, nodeType sql.NullString
			var nodeAvailable sql.NullBool
			if err := bindings.Scan(&binding.StationID, &binding.StationName, &binding.BaseURL, &nodeID, &nodeName, &nodeType, &nodeAvailable); err != nil {
				bindings.Close()
				return err
			}
			if nodeID.Valid {
				binding.ProxyNodeID, binding.ProxyName, binding.ProxyType = nodeID.String, nodeName.String, nodeType.String
				binding.ProxyAvailable = nodeAvailable.Valid && nodeAvailable.Bool
			}
			result.Bindings = append(result.Bindings, binding)
		}
		if err := bindings.Err(); err != nil {
			bindings.Close()
			return err
		}
		if err := bindings.Close(); err != nil {
			return err
		}
		return nil
	})
	return result, err
}

func (s *store) createProxySubscription(ctx context.Context, input proxySubscriptionInput) (proxyManagementView, error) {
	input.Name = strings.TrimSpace(input.Name)
	input.URL = strings.TrimSpace(input.URL)
	if err := validateSubscriptionFields(input); err != nil {
		return proxyManagementView{}, err
	}
	if err := validateProxySubscriptionURL(input.URL); err != nil {
		return proxyManagementView{}, err
	}
	sealed, err := s.sealProxyValue("subscription", "pending", []byte(input.URL))
	if err != nil {
		return proxyManagementView{}, err
	}
	s.proxyRefreshMu.Lock()
	defer s.proxyRefreshMu.Unlock()
	var id int64
	err = s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `INSERT INTO proxy_subscriptions
			(node_id, name, url_ciphertext, auto_refresh_hours, status) VALUES (?, ?, ?, ?, 'pending')`,
			s.nodeID, input.Name, sealed, input.AutoRefreshHours)
		if err != nil {
			return err
		}
		id, err = result.LastInsertId()
		if err != nil {
			return err
		}
		// Re-encrypt with the persistent subscription ID as authenticated context.
		sealed, err = s.sealProxyValue("subscription", fmt.Sprintf("%d", id), []byte(input.URL))
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE proxy_subscriptions SET url_ciphertext = ? WHERE id = ? AND node_id = ?`, sealed, id, s.nodeID)
		return err
	})
	if err != nil {
		return proxyManagementView{}, err
	}
	defer signalBackground(s.proxyWake)
	if refreshErr := s.refreshProxySubscriptionLocked(ctx, id, false); refreshErr != nil {
		if _, savedFailure := refreshErr.(validationError); !savedFailure {
			return proxyManagementView{}, refreshErr
		}
	}
	return s.proxyManagement()
}

func (s *store) refreshProxySubscription(parent context.Context, subscriptionID int64) error {
	s.proxyRefreshMu.Lock()
	defer s.proxyRefreshMu.Unlock()
	defer signalBackground(s.proxyWake)
	return s.refreshProxySubscriptionLocked(parent, subscriptionID, false)
}
func (s *store) refreshProxySubscriptionLocked(parent context.Context, subscriptionID int64, automatic bool) error {
	if parent == nil {
		parent = context.Background()
	}
	var rawURL string
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var sealed []byte
		query := `SELECT url_ciphertext FROM proxy_subscriptions WHERE id = ? AND node_id = ?`
		if automatic {
			query += ` AND auto_refresh_hours>0 AND (last_refresh_at IS NULL OR TIMESTAMPADD(HOUR,auto_refresh_hours,last_refresh_at)<=UTC_TIMESTAMP(3))`
		}
		if err := tx.QueryRowContext(ctx, query, subscriptionID, s.nodeID).Scan(&sealed); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return validationError("订阅不存在。")
			}
			return err
		}
		value, err := s.openProxyValue("subscription", fmt.Sprintf("%d", subscriptionID), sealed)
		rawURL = string(value)
		return err
	})
	if err != nil {
		return err
	}
	var body []byte
	if s.proxySubscriptionFetcher != nil {
		body, err = s.proxySubscriptionFetcher(parent, rawURL)
	} else {
		body, err = fetchProxySubscriptionBody(parent, rawURL)
	}
	if err != nil {
		return s.recordProxyRefreshFailure(subscriptionID)
	}
	nodes, err := proxysub.Parse(body)
	if err != nil {
		failure := "本次未导入任何节点。" + strings.Replace(err.Error(), "URI line ", "URI 行号 ", 1)
		return s.recordProxyRefreshFailureWithMessage(subscriptionID, failure)
	}
	return s.commitProxyRefresh(subscriptionID, nodes)
}

func fetchProxySubscriptionBody(ctx context.Context, rawURL string) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Transport: relaytransport.New(), Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("subscription server returned status %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxProxySubscriptionBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxProxySubscriptionBytes {
		return nil, errors.New("subscription response exceeds size limit")
	}
	return body, nil
}

func (s *store) scheduleProxySubscriptions() {
	defer s.group.Done()
	runBackground(s.ctx, s.proxyWake, func() (time.Time, error) {
		var due []int64
		var next time.Time
		err := s.withConnection(func(ctx context.Context, c *sql.Conn) error {
			rows, err := c.QueryContext(ctx, `SELECT id,COALESCE(TIMESTAMPDIFF(MICROSECOND,UTC_TIMESTAMP(3),
    TIMESTAMPADD(HOUR,auto_refresh_hours,last_refresh_at)),0) AS wait_us
    FROM proxy_subscriptions WHERE node_id=? AND auto_refresh_hours>0 ORDER BY wait_us,id LIMIT 8`, s.nodeID)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var id, us int64
				if err := rows.Scan(&id, &us); err != nil {
					return err
				}
				if us > 0 {
					next = time.Now().Add(time.Duration(us) * time.Microsecond)
					break
				}
				due = append(due, id)
			}
			return rows.Err()
		})
		if err != nil || len(due) == 0 {
			return next, err
		}
		for _, id := range due {
			if s.ctx.Err() != nil {
				return time.Time{}, s.ctx.Err()
			}
			// Recheck the deadline under the manual refresh lock. A saved fetch
			// failure advances last_refresh_at just like a successful response.
			s.proxyRefreshMu.Lock()
			refreshErr := s.refreshProxySubscriptionLocked(s.ctx, id, true)
			s.proxyRefreshMu.Unlock()
			var saved validationError
			if refreshErr != nil && !errors.As(refreshErr, &saved) {
				err = errors.Join(err, refreshErr)
			}
		}
		if err != nil {
			return next, err
		}
		return time.Now(), nil
	})
}

func (s *store) proxyPoolChange(change func(context.Context, *sql.Tx) error) error {
	err := s.transaction(change)
	if err == nil {
		s.probes.invalidate(true)
		signalBackground(s.autoWake)
		s.wakePrices()
	}
	return err
}

func (s *store) commitProxyRefresh(subscriptionID int64, parsed []proxysub.Node) error {
	return s.proxyPoolChange(func(ctx context.Context, tx *sql.Tx) error {
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM proxy_subscriptions WHERE id = ? AND node_id = ?)`, subscriptionID, s.nodeID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return validationError("订阅不存在。")
		}
		ids := make([]string, 0, len(parsed))
		for _, node := range parsed {
			idDigest := sha256.Sum256([]byte(fmt.Sprintf("%d:%s", subscriptionID, node.ID)))
			id := hex.EncodeToString(idDigest[:])
			ids = append(ids, id)
			secret, err := json.Marshal(proxyCredentials{node.Username, node.Password, node.VLESS})
			if err != nil {
				return err
			}
			sealed, err := s.sealProxyValue("node", id, secret)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO proxy_nodes
				(id, node_id, subscription_id, source_type, name, type, server, port, tls, secret_ciphertext, available)
				VALUES (?, ?, ?, 'subscription', ?, ?, ?, ?, ?, ?, TRUE) ON DUPLICATE KEY UPDATE
				name = VALUES(name), type = VALUES(type), server = VALUES(server), port = VALUES(port),
				tls = VALUES(tls), secret_ciphertext = VALUES(secret_ciphertext), available = TRUE`,
				id, s.nodeID, subscriptionID, node.Name, node.Type, node.Server, node.Port, node.TLS, sealed); err != nil {
				return err
			}
		}
		rows, err := tx.QueryContext(ctx, `SELECT id FROM proxy_nodes WHERE subscription_id = ?`, subscriptionID)
		if err != nil {
			return err
		}
		var existing []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			existing = append(existing, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, id := range existing {
			if containsString(ids, id) {
				continue
			}
			var referenced bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM station_egress_settings WHERE current_proxy_node_id = ? AND node_id = ? UNION ALL SELECT 1 FROM station_proxy_bindings WHERE proxy_node_id = ? AND node_id = ? UNION ALL SELECT 1 FROM official_price_proxy_bindings WHERE proxy_node_id=? AND node_id=?)`, id, s.nodeID, id, s.nodeID, id, s.nodeID).Scan(&referenced); err != nil {
				return err
			}
			if referenced {
				if _, err := tx.ExecContext(ctx, `UPDATE proxy_nodes SET available = FALSE WHERE id = ?`, id); err != nil {
					return err
				}
			} else if _, err := tx.ExecContext(ctx, `DELETE FROM proxy_speed_results WHERE node_id=? AND proxy_node_id=?`, s.nodeID, id); err != nil {
				return err
			} else if _, err := tx.ExecContext(ctx, `DELETE FROM proxy_nodes WHERE id = ? AND subscription_id = ?`, id, subscriptionID); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE proxy_subscriptions SET status = 'ready', last_refresh_at = UTC_TIMESTAMP(3), last_error = NULL WHERE id = ? AND node_id = ?`, subscriptionID, s.nodeID)
		return err
	})
}

func (s *store) recordProxyRefreshFailure(subscriptionID int64) error {
	return s.recordProxyRefreshFailureWithMessage(subscriptionID, "无法获取订阅内容，请检查订阅地址和网络后重试。")
}

func (s *store) recordProxyRefreshFailureWithMessage(subscriptionID int64, message string) error {
	if err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE proxy_subscriptions SET status = 'error', last_refresh_at = UTC_TIMESTAMP(3), last_error = ? WHERE id = ? AND node_id = ?`, message, subscriptionID, s.nodeID)
		return err
	}); err != nil {
		return err
	}
	return validationError(message)
}

func (s *store) createProxyEndpoint(input proxyEndpointInput) (proxyManagementView, error) {
	input.Name = strings.TrimSpace(input.Name)
	if input.Name == "" || len(input.Name) > 256 {
		return proxyManagementView{}, validationError("代理端点名称无效。")
	}
	proxyURL, err := validateUpstreamProxyURL(input.URL)
	if err != nil || proxyURL == "" {
		if err == nil {
			err = validationError("外部代理地址不能为空。")
		}
		return proxyManagementView{}, err
	}
	endpoint, _ := url.Parse(proxyURL)
	idDigest := sha256.Sum256([]byte("external-http:" + s.nodeID + ":" + proxyURL))
	id := hex.EncodeToString(idDigest[:])
	err = s.proxyPoolChange(func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO proxy_nodes
			(id, node_id, subscription_id, source_type, name, type, server, port, tls, proxy_url, available)
			VALUES (?, ?, NULL, 'external', ?, 'http-external', ?, ?, FALSE, ?, TRUE)
			ON DUPLICATE KEY UPDATE name = VALUES(name), proxy_url = VALUES(proxy_url), available = TRUE`,
			id, s.nodeID, input.Name, endpoint.Hostname(), endpoint.Port(), proxyURL)
		return err
	})
	if err != nil {
		return proxyManagementView{}, err
	}
	return s.proxyManagement()
}

func (s *store) ensureLegacyProxyNode(parent context.Context) error {
	return s.withConnection(func(ctx context.Context, conn *sql.Conn) error {
		return inTransaction(ctx, conn, func(ctx context.Context, tx *sql.Tx) error {
			var raw string
			err := tx.QueryRowContext(ctx, `SELECT proxy_url FROM upstream_proxy_settings WHERE node_id = ?`, s.nodeID).Scan(&raw)
			if errors.Is(err, sql.ErrNoRows) {
				raw = ""
			} else if err != nil {
				return err
			}
			if strings.TrimSpace(raw) == "" {
				var enabled bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM station_upstream_proxy_settings WHERE node_id = ? AND enabled = TRUE)`, s.nodeID).Scan(&enabled); err != nil || !enabled {
					return err
				}
				idDigest := sha256.Sum256([]byte("legacy-external-http-missing:" + s.nodeID))
				id := hex.EncodeToString(idDigest[:])
				_, err := tx.ExecContext(ctx, `INSERT INTO proxy_nodes
					(id, node_id, subscription_id, source_type, name, type, server, port, tls, proxy_url, available)
					VALUES (?, ?, NULL, 'external', '旧外部 HTTP 代理（地址缺失）', 'http-external', '', 0, FALSE, NULL, FALSE)
					ON DUPLICATE KEY UPDATE available = FALSE`, id, s.nodeID)
				return err
			}
			parsed, parseErr := validateUpstreamProxyURL(raw)
			if parseErr != nil {
				return nil
			}
			endpoint, _ := url.Parse(parsed)
			idDigest := sha256.Sum256([]byte("legacy-external-http:" + s.nodeID + ":" + parsed))
			id := hex.EncodeToString(idDigest[:])
			_, err = tx.ExecContext(ctx, `INSERT INTO proxy_nodes
				(id, node_id, subscription_id, source_type, name, type, server, port, tls, proxy_url, available)
				VALUES (?, ?, NULL, 'external', '旧外部 HTTP 代理', 'http-external', ?, ?, FALSE, ?, TRUE)
				ON DUPLICATE KEY UPDATE proxy_url = VALUES(proxy_url), server = VALUES(server), port = VALUES(port), available = TRUE`,
				id, s.nodeID, endpoint.Hostname(), endpoint.Port(), parsed)
			return err
		})
	})
}

func (s *store) deleteProxySubscription(subscriptionID int64) error {
	s.proxyRefreshMu.Lock()
	defer s.proxyRefreshMu.Unlock()
	defer signalBackground(s.proxyWake)
	return s.proxyPoolChange(func(ctx context.Context, tx *sql.Tx) error {
		var referenced bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM (SELECT node_id,current_proxy_node_id AS proxy_node_id FROM station_egress_settings WHERE mode='fixed' UNION ALL SELECT node_id,proxy_node_id FROM official_price_proxy_bindings) bindings JOIN proxy_nodes nodes
			ON nodes.id = bindings.proxy_node_id JOIN proxy_subscriptions subscriptions ON subscriptions.id = nodes.subscription_id
			WHERE subscriptions.id = ? AND subscriptions.node_id = ? AND bindings.node_id = ?)`, subscriptionID, s.nodeID, s.nodeID).Scan(&referenced); err != nil {
			return err
		}
		if referenced {
			return validationError("此订阅仍有绑定节点，请先解除站点或官方价目表绑定。")
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM proxy_speed_results WHERE node_id=? AND proxy_node_id IN (SELECT id FROM proxy_nodes WHERE subscription_id=? AND node_id=?)`, s.nodeID, subscriptionID, s.nodeID); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM proxy_subscriptions WHERE id = ? AND node_id = ?`, subscriptionID, s.nodeID)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err == nil && count == 0 {
			return validationError("订阅不存在。")
		}
		return err
	})
}

func medianLatencyMS(sorted []int64) int64 {
	if len(sorted)%2 == 1 {
		return sorted[len(sorted)/2]
	}
	return sorted[len(sorted)/2-1] + (sorted[len(sorted)/2]-sorted[len(sorted)/2-1])/2
}

func (s *store) loadProxyNodeByID(ctx context.Context, tx *sql.Tx, id string) (*proxysub.Node, error) {
	var node proxysub.Node
	var sealed []byte
	var available bool
	var sourceType string
	var proxyURL sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT id, name, type, server, port, tls, secret_ciphertext,
		available, source_type, proxy_url FROM proxy_nodes WHERE id = ? AND node_id = ?`, id, s.nodeID).
		Scan(&node.ID, &node.Name, &node.Type, &node.Server, &node.Port, &node.TLS, &sealed, &available, &sourceType, &proxyURL)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, relaytransport.ErrProxyUnavailable
	}
	if err != nil {
		return nil, err
	}
	if !available {
		return nil, relaytransport.ErrProxyUnavailable
	}
	if sourceType == "external" {
		node.ProxyURL = proxyURL.String
		return &node, nil
	}
	credentials, err := s.proxyCredentials(node.ID, sealed)
	if err != nil {
		return nil, err
	}
	node.Username, node.Password, node.VLESS = credentials.Username, credentials.Password, credentials.VLESS
	return &node, nil
}

func (s *store) proxyCredentials(id string, sealed []byte) (proxyCredentials, error) {
	var credentials proxyCredentials
	secret, err := s.openProxyValue("node", id, sealed)
	if err != nil {
		return credentials, err
	}
	if json.Unmarshal(secret, &credentials) != nil {
		return credentials, errors.New("代理节点凭据格式无效。")
	}
	return credentials, nil
}

func newProxyProbeTransport(node *proxysub.Node) http.RoundTripper {
	if node.Type == "vless" {
		t, err := vlessTransport(node, false, true)
		if err != nil {
			return failingRoundTripper{err}
		}
		return t
	}
	if node.Type == "http-external" {
		endpoint, _ := relaytransport.ParseProxyURL(node.ProxyURL)
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.DisableKeepAlives = true
		transport.Proxy = http.ProxyURL(endpoint)
		return transport
	}
	proxyScheme := node.Type
	if node.TLS {
		proxyScheme = "https"
	}
	if proxyScheme == "socks5" {
		proxyScheme = "socks5h"
	}
	endpoint := &url.URL{Scheme: proxyScheme, Host: net.JoinHostPort(node.Server, strconv.Itoa(int(node.Port)))}
	if node.Username != "" || node.Password != "" {
		endpoint.User = url.UserPassword(node.Username, node.Password)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableKeepAlives = true
	transport.Proxy = http.ProxyURL(endpoint)
	return transport
}

func (s *store) sealProxyValue(kind, identity string, value []byte) ([]byte, error) {
	return s.sealRelayValue("proxy-"+kind, []byte(s.nodeID+":"+identity), value)
}

func (s *store) openProxyValue(kind, identity string, sealed []byte) ([]byte, error) {
	return s.openRelayValue("proxy-"+kind, []byte(s.nodeID+":"+identity), sealed)
}

func validateProxySubscriptionURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || !relaytransport.PublicURL(parsed) || parsed.Host == "" {
		return validationError("订阅地址必须是公开可访问的 HTTPS 地址。")
	}
	return nil
}

func maskSubscriptionURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "已保存的 HTTPS 订阅地址"
	}
	return parsed.Scheme + "://" + parsed.Host + "/•••"
}

func containsString(items []string, value string) bool {
	for _, item := range items {
		if item == value {
			return true
		}
	}
	return false
}

func validateSubscriptionFields(input proxySubscriptionInput) error {
	if input.Name == "" || len(input.Name) > 256 {
		return validationError("订阅名称无效。")
	}
	if input.AutoRefreshHours != 0 && input.AutoRefreshHours != 6 && input.AutoRefreshHours != 12 && input.AutoRefreshHours != 24 && input.AutoRefreshHours != 48 && input.AutoRefreshHours != 168 {
		return validationError("自动刷新周期无效。")
	}

	return nil
}

func (s *store) updateProxySubscription(parent context.Context, id int64, input proxySubscriptionInput) (proxyManagementView, error) {
	input.Name = strings.TrimSpace(input.Name)
	input.URL = strings.TrimSpace(input.URL)
	if err := validateSubscriptionFields(input); err != nil {
		return proxyManagementView{}, err
	}
	var sealed []byte
	if input.URL != "" {
		if err := validateProxySubscriptionURL(input.URL); err != nil {
			return proxyManagementView{}, err
		}
		var err error
		sealed, err = s.sealProxyValue("subscription", fmt.Sprint(id), []byte(input.URL))
		if err != nil {
			return proxyManagementView{}, err
		}
	}
	s.proxyRefreshMu.Lock()
	defer s.proxyRefreshMu.Unlock()
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var found int64
		if err := tx.QueryRowContext(ctx, "SELECT id FROM proxy_subscriptions WHERE id=? AND node_id=? FOR UPDATE", id, s.nodeID).Scan(&found); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return validationError("订阅不存在。")
			}
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE proxy_subscriptions SET name=?,auto_refresh_hours=?,url_ciphertext=COALESCE(?,url_ciphertext) WHERE id=? AND node_id=?`, input.Name, input.AutoRefreshHours, sealed, id, s.nodeID)
		return err
	})
	if err != nil {
		return proxyManagementView{}, err
	}
	defer signalBackground(s.proxyWake)
	if sealed != nil {
		if err := s.refreshProxySubscriptionLocked(parent, id, false); err != nil {
			if _, ok := err.(validationError); !ok {
				return proxyManagementView{}, err
			}
		}
	}
	return s.proxyManagement()
}
