package relayprotocol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"relaygauge/internal/relaytransport"
)

func TestRelayImportURLs(t *testing.T) {
	for input, want := range map[string]string{
		"https://Relay.Example.COM/":                          "https://relay.example.com",
		"https://relay.example.com.:0443/v1/chat/completions": "https://relay.example.com",
		"https://relay.example.com:8443/v1":                   "https://relay.example.com:8443",
		"https://[2606:4700:4700::1111]":                      "https://[2606:4700:4700::1111]",
	} {
		origin, gateway, err := ImportURLs(input)
		if err != nil || origin != want || gateway != want+"/v1" {
			t.Errorf("ImportURLs(%q) = %q, %q, %v", input, origin, gateway, err)
		}
	}
	for _, input := range []string{
		"http://relay.example.com", "https://user:pass@relay.example.com", "https://relay.example.com/path", "https://relay.example.com?token=test",
		"https://127.0.0.1", "https://[::1]", "https://[::ffff:127.0.0.1]", "https://router.localhost", "https://router.internal", "https://169.254.169.254",
		"https://192.168.0.1", "https://[fd00:ec2::254]", "https://168.63.129.16", "https://100.100.100.200", "https://relay.example.com:0",
	} {
		if _, _, err := ImportURLs(input); !errors.Is(err, ErrAddress) {
			t.Errorf("ImportURLs(%q) = %v, want ErrAddress", input, err)
		}
	}
}

func TestDedicatedKeyNamesUseRelayGaugeAndRecognizePersistedLegacyKeys(t *testing.T) {
	for _, name := range []string{"relaygauge-a1b2", "model-check-a1b2"} {
		if !IsDedicatedKey(name) {
			t.Errorf("IsDedicatedKey(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"relaygauge-", "model-check-", "other-a1b2", "model-check-a1-b2"} {
		if IsDedicatedKey(name) {
			t.Errorf("IsDedicatedKey(%q) = true, want false", name)
		}
	}
	if DedicatedKeyPrefix != "relaygauge-" {
		t.Fatalf("new dedicated Key prefix = %q, want relaygauge-", DedicatedKeyPrefix)
	}
}

func TestRegisterMCPUsesRelayGaugeClientName(t *testing.T) {
	client := &http.Client{Transport: relayTestTransport(func(request *http.Request) (*http.Response, error) {
		var body string
		switch {
		case request.Method == http.MethodGet && request.URL.Path == "/.well-known/oauth-protected-resource/api/v1/mcp":
			body = `{"resource":"https://panel.example.com/api/v1/mcp","authorization_servers":["https://panel.example.com"],"scopes_supported":["mcp"],"bearer_methods_supported":["header"]}`
		case request.Method == http.MethodGet && request.URL.Path == "/.well-known/oauth-authorization-server":
			body = `{"issuer":"https://panel.example.com","authorization_endpoint":"https://panel.example.com/oauth/mcp/authorize","registration_endpoint":"https://panel.example.com/api/v1/mcp/oauth/register","token_endpoint":"https://panel.example.com/api/v1/mcp/oauth/token","response_types_supported":["code"],"grant_types_supported":["authorization_code","refresh_token"],"code_challenge_methods_supported":["S256"],"token_endpoint_auth_methods_supported":["none"],"scopes_supported":["mcp"]}`
		case request.Method == http.MethodPost && request.URL.Path == "/api/v1/mcp/oauth/register":
			var payload struct {
				ClientName string `json:"client_name"`
			}
			if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
				return nil, err
			}
			if payload.ClientName != "RelayGauge" {
				t.Errorf("registered client name = %q, want RelayGauge", payload.ClientName)
			}
			body = `{"client_id":"client-fixture"}`
		default:
			return nil, fmt.Errorf("unexpected OAuth request %s %s", request.Method, request.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	if _, err := RegisterMCP(context.Background(), client, "https://panel.example.com", "http://127.0.0.1/callback"); err != nil {
		t.Fatal(err)
	}
}

type relayTestTransport func(*http.Request) (*http.Response, error)

func (fn relayTestTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func TestRelayRedirectDoesNotResendCredentials(t *testing.T) {
	protocol, err := New("newapi", "https://relay.example.com", nil)
	if err != nil {
		t.Fatal(err)
	}
	upstream := protocol.(*newAPIRelay).relayHTTP
	calls := 0
	upstream.client.Transport = relayTestTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Host != "relay.example.com" || r.Header.Get("Authorization") != "Bearer key" || r.Header.Get("Cookie") != "refresh_token=cookie" {
			t.Error("unexpected outgoing request")
		}
		return &http.Response{
			StatusCode: http.StatusTemporaryRedirect,
			Header:     http.Header{"Location": {"https://other.example.com/key"}},
			Body:       io.NopCloser(strings.NewReader("secret upstream body")),
		}, nil
	})
	_, err = upstream.request(context.Background(), http.MethodPost, "/api/user/auth/refresh", url.Values{}, relayBearer("key"), []*http.Cookie{{Name: "refresh_token", Value: "cookie"}}, nil, nil)
	if calls != 1 || !errors.Is(err, ErrUnavailable) || strings.Contains(err.Error(), "secret") {
		t.Fatalf("request count %d, error %v", calls, err)
	}
}

func TestRelayRequestPreservesProxyFailureStage(t *testing.T) {
	protocol, err := New("newapi", "https://relay.example.com", relayTestTransport(func(*http.Request) (*http.Response, error) {
		return nil, relaytransport.ErrProxyUnavailable
	}))
	if err != nil {
		t.Fatal(err)
	}
	_, err = protocol.Models(t.Context(), "test-key")
	if !errors.Is(err, relaytransport.ErrProxyUnavailable) || strings.Contains(err.Error(), "relay.example.com") {
		t.Fatalf("proxy failure = %v", err)
	}
}

func TestRelayRetryAfterZeroAndDate(t *testing.T) {
	for header, valid := range map[string]bool{"0": true, time.Now().Add(time.Minute).UTC().Format(http.TimeFormat): true, "-1": false, "invalid": false, "": false} {
		protocol, err := New("newapi", "https://relay.example.com", relayTestTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {header}}, Body: io.NopCloser(strings.NewReader(""))}, nil
		}))
		if err != nil {
			t.Fatal(err)
		}
		_, err = protocol.Models(context.Background(), "key")
		var httpErr *HTTPError
		if !errors.As(err, &httpErr) || httpErr.HasRetryAfter != valid || (valid && header != "0" && httpErr.RetryAfter <= 0) {
			t.Fatalf("Retry-After %q = %+v", header, httpErr)
		}
	}
}

func TestRelayRequestParsesRetryAfter(t *testing.T) {
	protocol, err := New("newapi", "https://relay.example.com", relayTestTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"7"}}, Body: io.NopCloser(strings.NewReader(`{"reason":"busy"}`))}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	_, err = protocol.Models(context.Background(), "key")
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || httpErr.RetryAfter != 7*time.Second {
		t.Fatalf("Retry-After = %v, error = %v", httpErr, err)
	}
}

func TestRelayModelCredentialsAndBrowserChallenge(t *testing.T) {
	base, err := url.Parse("https://relay.example.com")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name   string
		status int
		header http.Header
		want   error
	}{
		{"invalid key", http.StatusUnauthorized, nil, ErrModelKeyRejected},
		{"browser challenge", http.StatusForbidden, http.Header{"Cf-Mitigated": {"challenge"}}, ErrBrowserChallenge},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &relayHTTP{base: base, client: &http.Client{Transport: relayTestTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer test-key" || r.Header.Get("Cookie") != "" {
					t.Error("unexpected outgoing model request")
				}
				return &http.Response{
					StatusCode: test.status,
					Header:     test.header,
					Body:       io.NopCloser(strings.NewReader(`{"message":"hidden upstream body"}`)),
				}, nil
			})}}
			models, err := upstream.Models(t.Context(), "test-key")
			if models != nil || !errors.Is(err, test.want) || errors.Is(err, ErrUnauthorized) || strings.Contains(err.Error(), "hidden") {
				t.Fatalf("Models() = %v, %v", models, err)
			}
		})
	}
}

func TestRelayModelsReportsInsufficientBalance(t *testing.T) {
	protocol, err := New("sub2api", "https://relay.example.com", relayTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer test-key" {
			t.Error("unexpected model request")
		}
		return &http.Response{StatusCode: http.StatusForbidden,
			Body: io.NopCloser(strings.NewReader(`{"code":"INSUFFICIENT_BALANCE","message":"Insufficient account balance"}`))}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	models, err := protocol.Models(t.Context(), "test-key")
	if models != nil || !errors.Is(err, ErrInsufficientBalance) || errors.Is(err, ErrModelKeyRejected) {
		t.Fatalf("Models() = %v, %v", models, err)
	}
}
