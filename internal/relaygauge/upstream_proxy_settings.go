package relaygauge

import (
	"container/list"
	"context"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"relaygauge/internal/proxyprotocol"
	"relaygauge/internal/proxysub"
	"relaygauge/internal/relaytransport"
)

type workspaceSettings struct {
	autoPelicanSettings
	NodeName    string                       `json:"node_name"`
	NodeIDShort string                       `json:"node_id_short"`
	ProxyURL    string                       `json:"proxy_url"`
	Detection   detectionTimeoutSettingsView `json:"detection_timeouts"`
}

var stationProxyTransports = newProxyTransportCache(16)

type proxyTransportCacheEntry struct {
	key       string
	transport http.RoundTripper
}

type proxyTransportCache struct {
	mu       sync.Mutex
	capacity int
	entries  map[string]*list.Element
	lru      *list.List
}

func newProxyTransportCache(capacity int) *proxyTransportCache {
	return &proxyTransportCache{capacity: capacity, entries: make(map[string]*list.Element), lru: list.New()}
}

func (cache *proxyTransportCache) getOrCreate(key string, create func() (http.RoundTripper, error)) (http.RoundTripper, error) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if element := cache.entries[key]; element != nil {
		cache.lru.MoveToFront(element)
		return element.Value.(proxyTransportCacheEntry).transport, nil
	}
	transport, err := create()
	if err != nil {
		return nil, err
	}
	if cache.capacity <= 0 {
		return transport, nil
	}
	element := cache.lru.PushFront(proxyTransportCacheEntry{key: key, transport: transport})
	cache.entries[key] = element
	var retired http.RoundTripper
	if cache.lru.Len() > cache.capacity {
		retiredElement := cache.lru.Back()
		retired = retiredElement.Value.(proxyTransportCacheEntry).transport
		delete(cache.entries, retiredElement.Value.(proxyTransportCacheEntry).key)
		cache.lru.Remove(retiredElement)
	}
	closeIdleConnections(retired)
	return transport, nil
}

func (cache *proxyTransportCache) retireExcept(proxyURL string) {
	cache.mu.Lock()
	var retired []http.RoundTripper
	for key, element := range cache.entries {
		if strings.HasSuffix(key, ":"+proxyURL) {
			continue
		}
		retired = append(retired, element.Value.(proxyTransportCacheEntry).transport)
		delete(cache.entries, key)
		cache.lru.Remove(element)
	}
	cache.mu.Unlock()
	for _, transport := range retired {
		closeIdleConnections(transport)
	}
}

func (cache *proxyTransportCache) len() int {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return len(cache.entries)
}

func closeIdleConnections(transport http.RoundTripper) {
	if closer, ok := transport.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func validateUpstreamProxyURL(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if _, err := relaytransport.ParseProxyURL(value); err != nil {
		return "", validationError("请输入无认证的 HTTP 代理地址，格式为 http://host:port。")
	}
	return value, nil
}

func (s *store) loadUpstreamProxyURL(ctx context.Context, tx *sql.Tx) (string, error) {
	var proxyURL string
	err := tx.QueryRowContext(ctx, `SELECT proxy_url FROM upstream_proxy_settings WHERE node_id = ?`, s.nodeID).Scan(&proxyURL)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return validateUpstreamProxyURL(proxyURL)
}

func (s *store) saveWorkspaceSettings(raw string, timeouts detectionTimeoutSettings, auto *autoPelicanSettings) (workspaceSettings, error) {
	proxyURL, err := validateUpstreamProxyURL(raw)
	if err != nil {
		return workspaceSettings{}, err
	}
	if err := validateDetectionTimeoutSettings(timeouts); err != nil {
		return workspaceSettings{}, err
	}
	err = s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		legacyURL, err := s.loadUpstreamProxyURL(ctx, tx)
		if err != nil {
			return err
		}
		if legacyURL != proxyURL {
			return validationError("旧版代理配置作为回滚快照保留，请在代理管理中添加或选择代理端点。")
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO detection_timeout_settings
			(node_id, total_timeout_ms, idle_timeout_ms) VALUES (?, ?, ?)
			ON DUPLICATE KEY UPDATE total_timeout_ms = VALUES(total_timeout_ms), idle_timeout_ms = VALUES(idle_timeout_ms)`,
			s.nodeID, timeouts.Total.Milliseconds(), timeouts.Idle.Milliseconds())
		if err == nil && auto != nil {
			err = saveAutoPelican(ctx, tx, *auto)
		}
		return err
	})
	if err != nil {
		return workspaceSettings{}, err
	}
	stationProxyTransports.retireExcept(proxyURL)
	return s.workspaceSettings()
}

func (s *store) setStationUpstreamProxy(stationID int64, enabled bool) error {
	if stationID <= 0 {
		return validationError("站点编号无效。")
	}
	return s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM stations WHERE id = ?)`, stationID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return validationError("指定站点不存在。")
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO station_upstream_proxy_settings (node_id, station_id, enabled) VALUES (?, ?, ?)
			ON DUPLICATE KEY UPDATE enabled = VALUES(enabled)`, s.nodeID, stationID, enabled)
		return err
	})
}

func (s *store) workspaceSettings() (workspaceSettings, error) {
	result := workspaceSettings{NodeName: s.node, NodeIDShort: shortNodeID(s.nodeID)}
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var err error
		result.ProxyURL, err = s.loadUpstreamProxyURL(ctx, tx)
		if err != nil {
			return err
		}
		var timeouts detectionTimeoutSettings
		timeouts, err = loadDetectionTimeoutSettings(ctx, tx, s.nodeID)
		if err != nil {
			return err
		}
		result.Detection = detectionTimeoutSettingsResponse(timeouts)
		return tx.QueryRowContext(ctx, `SELECT a.enabled, a.interval_minutes, a.next_check_ms,
			r.mode, r.request_threshold, r.retry_count, p.validity_minutes, p.cooldown_minutes, v.pass_slowdown, v.pending_limit, c.enabled
			FROM auto_pelican_settings a JOIN auto_pelican_request_settings r ON r.id = 1
			JOIN pelican_trigger_settings p ON p.id = 1
			JOIN pelican_review_settings v ON v.id = 1
			JOIN pelican_recovery_settings c ON c.id = 1
			WHERE a.id = 1`).Scan(&result.Enabled, &result.IntervalMinutes, &result.NextCheckMS,
			&result.Mode, &result.RequestThreshold, &result.RetryCount, &result.ValidityMinutes, &result.CooldownMinutes,
			&result.PassSlowdown, &result.PendingLimit, &result.RecoveryEnabled)
	})
	return result, err
}

func (s *store) stationTransport(stationID int64, relay bool) (http.RoundTripper, error) {
	var transport http.RoundTripper
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var err error
		transport, err = s.stationNodeTransport(ctx, tx, stationID, relay)
		return err
	})
	if err != nil {
		return nil, err
	}
	return transport, nil
}

func (s *store) stationNodeTransport(ctx context.Context, tx *sql.Tx, stationID int64, relay bool) (http.RoundTripper, error) {
	snap, err := s.siteEgressNode(ctx, tx, stationID)
	if err != nil {
		return nil, err
	}
	t, err := stationNodeTransportSnapshot(snap.node, relay)
	if err != nil || !snap.auto {
		return t, err
	}
	return &catalogTrip{routeTrip: routeTrip{rt: t}, station: stationID, snap: snap, s: s}, nil
}

func stationNodeTransportSnapshot(node *proxysub.Node, relay bool) (http.RoundTripper, error) {
	if node == nil {
		return stationTransportSnapshot(false, "", relay)
	}
	cacheKey := "node:" + node.ID
	if relay {
		cacheKey += ":relay"
	}
	return stationProxyTransports.getOrCreate(cacheKey, func() (http.RoundTripper, error) {
		if node.Type == "vless" {
			return vlessTransport(node, relay, false)
		}
		if node.Type == "http-external" {
			if relay {
				return relaytransport.NewWithProxy(node.ProxyURL)
			}
			endpoint, err := relaytransport.ParseProxyURL(node.ProxyURL)
			if err != nil {
				return nil, err
			}
			transport := http.DefaultTransport.(*http.Transport).Clone()
			transport.Proxy = http.ProxyURL(endpoint)
			return redactedProxyRoundTripper{next: transport}, nil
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
		if relay {
			return relaytransport.NewWithProxyURL(endpoint.String())
		}
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.Proxy = http.ProxyURL(endpoint)
		return redactedProxyRoundTripper{next: transport}, nil
	})
}

func stationTransportSnapshot(proxyEnabled bool, proxyURL string, relay bool) (http.RoundTripper, error) {
	if !proxyEnabled {
		if relay {
			return safeRelayTransport, nil
		}
		return http.DefaultTransport, nil
	}
	if proxyURL == "" {
		return failingRoundTripper{err: relaytransport.ErrProxyNotConfigured}, nil
	}
	cacheKey := "http:" + proxyURL
	if relay {
		cacheKey = "relay:" + proxyURL
	}
	return stationProxyTransports.getOrCreate(cacheKey, func() (http.RoundTripper, error) {
		return newStationProxyTransport(proxyURL, relay)
	})
}

func newStationProxyTransport(proxyURL string, relay bool) (http.RoundTripper, error) {
	if relay {
		return relaytransport.NewWithProxy(proxyURL)
	}
	endpoint, err := relaytransport.ParseProxyURL(proxyURL)
	if err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = http.ProxyURL(endpoint)
	return redactedProxyRoundTripper{next: transport}, nil
}

type failingRoundTripper struct{ err error }

func (transport failingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, transport.err
}

type redactedProxyRoundTripper struct{ next http.RoundTripper }

func (transport redactedProxyRoundTripper) CloseIdleConnections() {
	closeIdleConnections(transport.next)
}

func (transport redactedProxyRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := transport.next.RoundTrip(request)
	if err != nil {
		return nil, relaytransport.ErrProxyUnavailable
	}
	if response.StatusCode == http.StatusProxyAuthRequired {
		response.Body.Close()
		return nil, relaytransport.ErrProxyUnavailable
	}
	return response, nil
}

func shortNodeID(nodeID string) string {
	if len(nodeID) > 8 {
		return nodeID[:8]
	}
	return nodeID
}

func vlessTransport(node *proxysub.Node, relay, probe bool) (http.RoundTripper, error) {
	dial, err := proxyprotocol.NewVLESSDialContext(node)
	if err != nil {
		return nil, relaytransport.ErrProxyUnavailable
	}
	if relay {
		return relaytransport.NewWithDialer(dial), nil
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	t.DialContext = dial
	t.DisableKeepAlives = probe
	return redactedProxyRoundTripper{next: t}, nil
}
