package relaytransport

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var (
	ErrAddress            = errors.New("中转站地址必须是公开可访问的 HTTPS 地址。")
	ErrUnavailable        = errors.New("无法读取中转站响应，请检查地址和站点状态后重试。")
	ErrNoRoute            = errors.New("暂无可用代理路线")
	ErrProxyAddress       = errors.New("上游代理地址必须是无认证的 HTTP host:port 地址。")
	ErrProxyNotConfigured = errors.New("当前节点尚未配置上游代理地址。")
	ErrProxyUnavailable   = errors.New("上游代理连接失败或拒绝请求，请检查代理配置和代理服务状态。")
)

// New returns the default transport for requests to public HTTPS relay hosts.
func New() http.RoundTripper {
	return relayTransport{upstream: newTransport(nil), direct: true}
}

// NewWithProxy returns a transport that uses an unauthenticated HTTP proxy.
func NewWithProxy(raw string) (http.RoundTripper, error) {
	proxyURL, err := ParseProxyURL(raw)
	if err != nil {
		return nil, err
	}
	if proxyURL == nil {
		return New(), nil
	}
	return relayTransport{upstream: newTransport(proxyURL)}, nil
}

// NewWithProxyURL returns a public-HTTPS-only transport through a supported
// HTTP or SOCKS proxy URL. Credentials are accepted for node-based proxies.
func NewWithProxyURL(raw string) (http.RoundTripper, error) {
	proxyURL, err := url.Parse(raw)
	if err != nil || proxyURL == nil || proxyURL.Hostname() == "" || proxyURL.Port() == "" ||
		(proxyURL.Scheme != "http" && proxyURL.Scheme != "https" && proxyURL.Scheme != "socks5" && proxyURL.Scheme != "socks5h") {
		return nil, ErrProxyAddress
	}
	port, err := strconv.ParseUint(proxyURL.Port(), 10, 16)
	if err != nil || port == 0 || proxyURL.Path != "" || proxyURL.RawQuery != "" || proxyURL.Fragment != "" {
		return nil, ErrProxyAddress
	}
	return relayTransport{upstream: newTransport(proxyURL)}, nil
}

func newTransport(proxyURL *url.URL) *http.Transport {
	transport := &http.Transport{
		DialContext:            relayDialContext,
		ForceAttemptHTTP2:      true,
		TLSHandshakeTimeout:    8 * time.Second,
		IdleConnTimeout:        30 * time.Second,
		MaxIdleConns:           32,
		MaxResponseHeaderBytes: 1 << 20,
	}
	if proxyURL != nil {
		transport.Proxy = http.ProxyURL(proxyURL)
		transport.DialContext = (&net.Dialer{}).DialContext
	}
	return transport
}

// ParseProxyURL accepts an empty setting or a plain HTTP proxy URL with a port.
func ParseProxyURL(raw string) (*url.URL, error) {
	if raw == "" {
		return nil, nil
	}
	endpoint, err := url.Parse(raw)
	if err != nil || endpoint.Scheme != "http" || endpoint.Host == "" || endpoint.User != nil || endpoint.Opaque != "" ||
		endpoint.Path != "" || endpoint.RawQuery != "" || endpoint.ForceQuery || endpoint.Fragment != "" ||
		strings.ContainsAny(raw, "?#") || strings.HasSuffix(endpoint.Host, ":") {
		return nil, ErrProxyAddress
	}
	port, err := strconv.ParseUint(endpoint.Port(), 10, 16)
	if err != nil || port == 0 || endpoint.Hostname() == "" {
		return nil, ErrProxyAddress
	}
	return endpoint, nil
}

// PublicURL reports whether endpoint uses HTTPS and names a syntactically valid public host.
func PublicURL(endpoint *url.URL) bool {
	if endpoint == nil || endpoint.Scheme != "https" || endpoint.User != nil || endpoint.Opaque != "" {
		return false
	}
	if strings.HasSuffix(endpoint.Host, ":") {
		return false
	}
	if port := endpoint.Port(); port != "" {
		number, err := strconv.ParseUint(port, 10, 16)
		if err != nil || number == 0 {
			return false
		}
	}
	host := strings.ToLower(strings.TrimSuffix(endpoint.Hostname(), "."))
	if ip, err := netip.ParseAddr(host); err == nil {
		return publicIP(ip)
	}
	if len(host) > 253 || !strings.Contains(host, ".") {
		return false
	}
	for _, suffix := range []string{".localhost", ".local", ".localdomain", ".internal", ".home.arpa", ".onion"} {
		if strings.HasSuffix(host, suffix) || host == suffix[1:] {
			return false
		}
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return false
		}
		for _, char := range label {
			if char != '-' && (char < 'a' || char > 'z') && (char < '0' || char > '9') {
				return false
			}
		}
	}
	return true
}

// Origin returns the canonical HTTPS origin of a validated public URL.
func Origin(endpoint *url.URL) string {
	host := strings.ToLower(strings.TrimSuffix(endpoint.Hostname(), "."))
	if addr, err := netip.ParseAddr(host); err == nil {
		host = addr.String()
	}
	port, _ := strconv.Atoi(endpoint.Port())
	if port > 0 && port != 443 {
		host = net.JoinHostPort(host, strconv.Itoa(port))
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return "https://" + host
}

type relayTransport struct {
	upstream http.RoundTripper
	direct   bool
}

func (transport relayTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if !PublicURL(request.URL) {
		return nil, ErrAddress
	}
	response, err := transport.upstream.RoundTrip(request)
	if err != nil && !transport.direct {
		return nil, ErrProxyUnavailable
	}
	if !transport.direct && response != nil && response.StatusCode == http.StatusProxyAuthRequired {
		response.Body.Close()
		return nil, ErrProxyUnavailable
	}
	return response, err
}

func (transport relayTransport) CloseIdleConnections() {
	if closer, ok := transport.upstream.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func relayDialContext(ctx context.Context, network, address string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	return dialPublicRelay(ctx, network, address, net.DefaultResolver.LookupNetIP, (&net.Dialer{}).DialContext)
}

func dialPublicRelay(ctx context.Context, network, address string, resolve func(context.Context, string, string) ([]netip.Addr, error), dial func(context.Context, string, string) (net.Conn, error)) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, ErrAddress
	}
	// The same addresses that pass the check are passed as literals to the dialer.
	addresses := []netip.Addr{}
	if ip, err := netip.ParseAddr(host); err == nil {
		addresses = append(addresses, ip)
	} else {
		addresses, err = resolve(ctx, "ip", strings.TrimSuffix(host, ".")+".")
		if err != nil || len(addresses) == 0 {
			return nil, ErrUnavailable
		}
	}
	for _, ip := range addresses {
		if !publicIP(ip) {
			return nil, ErrAddress
		}
	}
	for _, ip := range addresses {
		conn, err := dial(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
		if err == nil {
			return conn, nil
		}
	}
	return nil, ErrUnavailable
}

var ipv6Global = netip.MustParsePrefix("2000::/3")

var nonPublicNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("168.63.129.16/32"), // Azure platform virtual IP.
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}

func publicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if ip.Zone() != "" || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Is6() && !ipv6Global.Contains(ip) {
		return false
	}
	for _, prefix := range nonPublicNetworks {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}

// NewWithDialer keeps relay destination checks and target TLS on a proxy tunnel.
func NewWithDialer(dial func(context.Context, string, string) (net.Conn, error)) http.RoundTripper {
	t := newTransport(nil)
	t.DialContext = dial
	return relayTransport{upstream: t}
}
