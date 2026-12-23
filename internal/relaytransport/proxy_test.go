package relaytransport

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestParseProxyURL(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		ok   bool
	}{
		{"valid private proxy", "http://127.0.0.1:8080", true},
		{"valid loopback name", "http://localhost:3128", true},
		{"HTTPS proxy is unsupported", "https://proxy.example:8443", false},
		{"credentials are unsupported", "http://user:pass@proxy.example:8080", false},
		{"path is unsupported", "http://proxy.example:8080/path", false},
		{"query is unsupported", "http://proxy.example:8080?x=y", false},
		{"empty query is unsupported", "http://proxy.example:8080?", false},
		{"fragment is unsupported", "http://proxy.example:8080#fragment", false},
		{"empty fragment is unsupported", "http://proxy.example:8080#", false},
		{"missing port", "http://proxy.example", false},
		{"invalid port", "http://proxy.example:70000", false},
		{"empty", "", true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			parsed, err := ParseProxyURL(test.raw)
			if (err == nil) != test.ok {
				t.Fatalf("ParseProxyURL(%q) error = %v, want valid = %v", test.raw, err, test.ok)
			}
			if err == nil && parsed != nil && parsed.String() != test.raw {
				t.Fatalf("proxy URL = %q, want %q", parsed.String(), test.raw)
			}
		})
	}
}

func TestProxyTransportUsesHTTPConnectAndPreservesTargetDomain(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			t.Errorf("proxy request method = %s, want CONNECT", r.Method)
		}
		if r.Host != "target.example:443" {
			t.Errorf("CONNECT target = %q, want target.example:443", r.Host)
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer proxy.Close()

	transport, err := NewWithProxy(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer closeIdleConnections(transport)

	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://target.example/path", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = transport.RoundTrip(request)
	if err != ErrProxyUnavailable {
		t.Fatalf("RoundTrip error = %v, want a proxy CONNECT error", err)
	}
}

func TestProxyTransportKeepsStandardTLSVerification(t *testing.T) {
	transport, err := NewWithProxy("http://127.0.0.1:7890")
	if err != nil {
		t.Fatal(err)
	}
	defer closeIdleConnections(transport)
	configured, ok := transport.(relayTransport)
	if !ok {
		t.Fatalf("proxy transport type = %T", transport)
	}
	standard := configured.upstream.(*http.Transport)
	if standard.TLSClientConfig != nil {
		t.Fatal("proxy transport overrides standard TLS certificate verification")
	}
	if standard.Proxy == nil {
		t.Fatal("proxy transport has no explicit proxy selector")
	}
}

func TestProxyTransportWithoutProxyUsesProvidedTransport(t *testing.T) {
	called := false
	transport := relayTransport{upstream: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		called = true
		return &http.Response{StatusCode: http.StatusNoContent, Header: make(http.Header), Body: http.NoBody, Request: r}, nil
	}), direct: true}
	request, _ := http.NewRequest(http.MethodGet, "https://target.example/path", nil)
	response, err := transport.RoundTrip(request)
	if err != nil || response.StatusCode != http.StatusNoContent || !called {
		t.Fatalf("RoundTrip = (%v, %v), called = %v", response, err, called)
	}
}

func TestProxyTransportFailureDoesNotExposeProxyCredentials(t *testing.T) {
	transport, err := NewWithProxy("http://127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	defer closeIdleConnections(transport)
	request, _ := http.NewRequest(http.MethodGet, "https://target.example/path", nil)
	_, err = transport.RoundTrip(request)
	if err == nil || err != ErrProxyUnavailable {
		t.Fatalf("proxy failure = %v, want redacted error", err)
	}
}

func closeIdleConnections(transport http.RoundTripper) {
	if closer, ok := transport.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (roundTrip roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return roundTrip(request)
}
