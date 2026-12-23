package relaytransport

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"testing"
)

func TestPublicURL(t *testing.T) {
	for _, test := range []struct {
		name string
		url  *url.URL
		want bool
	}{
		{name: "nil"},
		{name: "public host", url: mustParseURL(t, "https://relay.example.com"), want: true},
		{name: "public IPv4", url: mustParseURL(t, "https://1.1.1.1"), want: true},
		{name: "public IPv6", url: mustParseURL(t, "https://[2606:4700:4700::1111]"), want: true},
		{name: "wrong scheme", url: mustParseURL(t, "http://relay.example.com")},
		{name: "credentials", url: mustParseURL(t, "https://user:pass@relay.example.com")},
		{name: "opaque", url: &url.URL{Scheme: "https", Opaque: "relay.example.com"}},
		{name: "empty port", url: &url.URL{Scheme: "https", Host: "relay.example.com:"}},
		{name: "invalid port", url: &url.URL{Scheme: "https", Host: "relay.example.com:65536"}},
		{name: "zero port", url: mustParseURL(t, "https://relay.example.com:0")},
		{name: "private IPv4", url: mustParseURL(t, "https://192.168.0.1")},
		{name: "loopback IPv4", url: mustParseURL(t, "https://127.0.0.1")},
		{name: "mapped private IPv4", url: mustParseURL(t, "https://[::ffff:127.0.0.1]")},
		{name: "private IPv6", url: mustParseURL(t, "https://[fd00::1]")},
		{name: "loopback IPv6", url: mustParseURL(t, "https://[::1]")},
		{name: "localhost suffix", url: mustParseURL(t, "https://router.localhost")},
		{name: "local suffix", url: mustParseURL(t, "https://router.local")},
		{name: "localdomain suffix", url: mustParseURL(t, "https://router.localdomain")},
		{name: "internal suffix", url: mustParseURL(t, "https://router.internal")},
		{name: "home.arpa suffix", url: mustParseURL(t, "https://router.home.arpa")},
		{name: "onion suffix", url: mustParseURL(t, "https://relay.onion")},
		{name: "single label", url: mustParseURL(t, "https://router")},
		{name: "invalid label", url: mustParseURL(t, "https://-relay.example.com")},
		{name: "link-local IPv4", url: mustParseURL(t, "https://169.254.169.254")},
		{name: "link-local IPv6", url: mustParseURL(t, "https://[fe80::1]")},
		{name: "cloud metadata range", url: mustParseURL(t, "https://168.63.129.16")},
		{name: "carrier-grade NAT", url: mustParseURL(t, "https://100.100.100.200")},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := PublicURL(test.url); got != test.want {
				t.Fatalf("PublicURL(%v) = %t, want %t", test.url, got, test.want)
			}
		})
	}
}

func TestNewTransportRejectsInvalidURLWithSharedError(t *testing.T) {
	request, err := http.NewRequest(http.MethodGet, "http://127.0.0.1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New().RoundTrip(request); err != ErrAddress {
		t.Fatalf("RoundTrip error = %v, want ErrAddress", err)
	}
}

func TestDialUsesOnlyValidatedIPs(t *testing.T) {
	for _, test := range []struct {
		name      string
		addresses []netip.Addr
		want      string
		wantErr   error
	}{
		{name: "public", addresses: []netip.Addr{netip.MustParseAddr("1.1.1.1")}, want: "1.1.1.1:443"},
		{name: "mixed", addresses: []netip.Addr{netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("::ffff:10.0.0.1")}, wantErr: ErrAddress},
		{name: "IPv6 private", addresses: []netip.Addr{netip.MustParseAddr("fd00::1")}, wantErr: ErrAddress},
	} {
		t.Run(test.name, func(t *testing.T) {
			lookups := 0
			resolve := func(_ context.Context, network, host string) ([]netip.Addr, error) {
				lookups++
				if network != "ip" || host != "relay.example.com." {
					t.Errorf("DNS lookup %q, %q", network, host)
				}
				return test.addresses, nil
			}
			var target string
			dial := func(_ context.Context, _, address string) (net.Conn, error) {
				target = address
				conn, peer := net.Pipe()
				peer.Close()
				return conn, nil
			}
			conn, err := dialPublicRelay(context.Background(), "tcp", "relay.example.com:443", resolve, dial)
			if conn != nil {
				conn.Close()
			}
			if lookups != 1 || target != test.want || err != test.wantErr {
				t.Fatalf("lookups = %d, dial target = %q, error = %v", lookups, target, err)
			}
		})
	}
}

func TestDialMapsResolutionAndConnectionFailures(t *testing.T) {
	resolveErr := errors.New("lookup failed")
	resolve := func(context.Context, string, string) ([]netip.Addr, error) {
		return nil, resolveErr
	}
	if _, err := dialPublicRelay(context.Background(), "tcp", "relay.example.com:443", resolve, nil); err != ErrUnavailable {
		t.Fatalf("resolution error = %v, want ErrUnavailable", err)
	}
	resolve = func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("1.1.1.1")}, nil
	}
	dial := func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("connection failed")
	}
	if _, err := dialPublicRelay(context.Background(), "tcp", "relay.example.com:443", resolve, dial); err != ErrUnavailable {
		t.Fatalf("connection error = %v, want ErrUnavailable", err)
	}
}

func mustParseURL(t *testing.T, rawURL string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", rawURL, err)
	}
	return parsed
}
