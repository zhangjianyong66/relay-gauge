package proxysub

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestParseSupportedSubscriptionLayouts(t *testing.T) {
	uri := "http://alice:secret@proxy.example:8080#North"
	tests := []struct {
		name      string
		body      string
		wantCount int
	}{
		{name: "yaml", body: "proxies:\n  - name: North\n    type: http\n    server: proxy.example\n    port: 8080\n    username: alice\n    password: secret\n", wantCount: 1},
		{name: "uri lines", body: uri + "\n" + "socks5://bob:pw@proxy.example:1080", wantCount: 2},
		{name: "https proxy URI", body: "https://alice:secret@proxy.example:8443", wantCount: 1},
		{name: "base64 uri lines", body: base64.StdEncoding.EncodeToString([]byte(uri + "\n")), wantCount: 1},
		{name: "uri without credentials", body: "http://proxy.example:8080", wantCount: 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			nodes, err := Parse([]byte(test.body))
			if err != nil {
				t.Fatal(err)
			}
			if len(nodes) != test.wantCount {
				t.Fatalf("unexpected nodes: %#v", nodes)
			}
			if test.name == "uri without credentials" {
				if nodes[0].Type != "http" || nodes[0].Server != "proxy.example" || nodes[0].Username != "" {
					t.Fatalf("unexpected unauthenticated HTTP proxy node: %#v", nodes[0])
				}
				return
			}
			if test.name == "https proxy URI" {
				if nodes[0].Type != "http" || !nodes[0].TLS || nodes[0].Port != 8443 {
					t.Fatalf("unexpected TLS HTTP proxy node: %#v", nodes[0])
				}
				return
			}
			if nodes[0].Name != "North" || nodes[0].Type != "http" || nodes[0].Username != "alice" || nodes[0].Password != "secret" {
				t.Fatalf("unexpected nodes: %#v", nodes)
			}
		})
	}
}

func TestParseRejectsUnsupportedEntryAsWholeSubscription(t *testing.T) {
	for _, body := range []string{
		"proxies:\n  - name: valid\n    type: http\n    server: proxy.example\n    port: 8080\n  - name: unsupported\n    type: vmess\n    server: proxy.example\n    port: 443\n",
		"http://proxy.example:8080\nvless://abc@example.com:443",
	} {
		if nodes, err := Parse([]byte(body)); err == nil || nodes != nil {
			t.Fatalf("expected full parse failure, got nodes=%#v err=%v", nodes, err)
		}
	}
	if _, err := Parse([]byte("http://proxy.example:8080\nvless://abc@example.com:443")); err == nil || !strings.Contains(err.Error(), "URI line 2") {
		t.Fatalf("unsupported URI error should identify its line, got %v", err)
	}
}

func TestStableIdentityIgnoresDisplayNameAndDeduplicates(t *testing.T) {
	a, err := Parse([]byte("proxies:\n  - name: Before\n    type: socks5\n    server: PROXY.example.\n    port: 1080\n"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := Parse([]byte("proxies:\n  - name: After\n    type: socks5\n    server: proxy.example\n    port: 1080\n  - name: duplicate\n    type: socks5\n    server: proxy.example\n    port: 1080\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(a) != 1 || len(b) != 1 || a[0].ID != b[0].ID || b[0].Name != "After" {
		t.Fatalf("unstable or duplicate identity: a=%#v b=%#v", a, b)
	}
}

func TestParseBase64DoesNotAcceptMixedMalformedLines(t *testing.T) {
	body := base64.RawStdEncoding.EncodeToString([]byte("http://proxy.example:8080\n" + strings.Repeat("?", 8)))
	if nodes, err := Parse([]byte(body)); err == nil || nodes != nil {
		t.Fatalf("expected malformed base64 subscription to fail atomically, got %#v", nodes)
	}
}

func TestParseYAMLRejectsFieldsOutsideSupportedSubset(t *testing.T) {
	body := "proxies:\n  - name: proxy\n    type: http\n    server: proxy.example\n    port: 8080\n    dialer-proxy: another-proxy\n"
	if nodes, err := Parse([]byte(body)); err == nil || nodes != nil || !strings.Contains(err.Error(), "proxy 1") {
		t.Fatalf("expected unsupported YAML field to fail atomically, got nodes=%#v err=%v", nodes, err)
	}
}

func TestParseYAMLRejectsAdditionalDocuments(t *testing.T) {
	body := "proxies:\n  - name: proxy\n    type: http\n    server: proxy.example\n    port: 8080\n---\nproxies:\n  - name: second\n    type: http\n    server: other.example\n    port: 8080\n"
	if nodes, err := Parse([]byte(body)); err == nil || nodes != nil {
		t.Fatalf("expected multiple YAML documents to fail atomically, got nodes=%#v err=%v", nodes, err)
	}
}

func TestParseYAMLAfterCommentAndLeadingWhitespace(t *testing.T) {
	body := "# exported subscription\n  proxies:\n    - name: proxy\n      type: http\n      server: proxy.example\n      port: 8080\n"
	nodes, err := Parse([]byte(body))
	if err != nil || len(nodes) != 1 {
		t.Fatalf("expected YAML with a leading comment and indentation, got nodes=%#v err=%v", nodes, err)
	}
}

func TestStableIdentityCanonicalizesIPv6(t *testing.T) {
	a, err := Parse([]byte("socks5://[2001:0db8:0:0:0:0:0:1]:1080"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := Parse([]byte("socks5://[2001:db8::1]:1080"))
	if err != nil {
		t.Fatal(err)
	}
	if a[0].ID != b[0].ID || a[0].Server != b[0].Server {
		t.Fatalf("equivalent IPv6 addresses should have stable identity: a=%#v b=%#v", a[0], b[0])
	}
}

func TestParseURIRejectsEmptyQuery(t *testing.T) {
	if nodes, err := Parse([]byte("http://proxy.example:8080?")); err == nil || nodes != nil {
		t.Fatalf("expected URI with an empty query delimiter to fail, got nodes=%#v err=%v", nodes, err)
	}
}

func TestVLESSProfiles(t *testing.T) {
	const prefix = "vless://a21733fb-66df-4ecc-b722-004f8c76fe76@example.com:443?encryption=none&"
	plain := prefix + "type=tcp&security=none"
	ws := prefix + "type=ws&security=tls&sni=example.com&host=example.com&path=%2Fws"
	reality := prefix + "type=tcp&security=reality&flow=xtls-rprx-vision&fp=chrome&sni=example.com&sid=0123&pbk=" + base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat("a", 32)))
	body := strings.Join([]string{plain + "#A", plain + "&group=b#B", ws, ws + "2", reality}, "\n")
	for _, raw := range []string{body, base64.StdEncoding.EncodeToString([]byte(body))} {
		ns, err := Parse([]byte(raw))
		if err != nil || len(ns) != 4 || ns[0].Name != "A" || ns[1].VLESS.WSPath != "/ws" || ns[3].VLESS.Security != "reality" {
			t.Fatalf("profiles: %v count=%d", err, len(ns))
		}
	}
	for _, bad := range []string{plain + "&security=tls", ws + "&allowInsecure=1", reality + "!!", strings.Replace(reality, "0123", "0", 1), prefix + "type=ws&security=none", plain + "&fp=unsafe"} {
		if ns, err := Parse([]byte(plain + "\n" + bad)); err == nil || ns != nil || !strings.Contains(err.Error(), "URI line 2") || strings.Contains(err.Error(), "a21733fb") {
			t.Fatalf("unexpected error: %v", err)
		}
	}
}
