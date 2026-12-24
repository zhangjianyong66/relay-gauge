package relaygauge

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"relaygauge/internal/relayprotocol"
)

func TestRelayOAuthFlow(t *testing.T) {
	const site = "https://relay.example"
	const issuer = "https://api.relay.example"
	const resource = issuer + "/api/v1/mcp"
	const callback = "https://workbench.example/api/relay/oauth/callback"
	var challenge, refreshToken string
	oauth := newRelayOAuth()
	oauth.client.Transport = relayTestTransport(func(request *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, ""
		switch request.URL.String() {
		case site + "/.well-known/oauth-protected-resource/api/v1/mcp":
			body = `{"resource":"https://api.relay.example/api/v1/mcp","authorization_servers":["https://api.relay.example"],"scopes_supported":["mcp"],"bearer_methods_supported":["header"]}`
		case issuer + "/.well-known/oauth-authorization-server":
			body = `{"issuer":"https://api.relay.example","authorization_endpoint":"https://relay.example/oauth/mcp/authorize","registration_endpoint":"https://api.relay.example/api/v1/mcp/oauth/register","token_endpoint":"https://api.relay.example/api/v1/mcp/oauth/token","response_types_supported":["code"],"grant_types_supported":["authorization_code","refresh_token"],"code_challenge_methods_supported":["S256"],"token_endpoint_auth_methods_supported":["none"],"scopes_supported":["mcp"]}`
		case resource + "/oauth/register":
			status, body = http.StatusCreated, `{"client_id":"test-client"}`
			if request.Method != http.MethodPost {
				t.Fatalf("unexpected registration method %s", request.Method)
			}
		case resource + "/oauth/token":
			if err := request.ParseForm(); err != nil {
				t.Fatal(err)
			}
			if request.PostForm.Get("resource") != resource || request.PostForm.Get("client_id") != "test-client" {
				t.Fatalf("token request missing resource or client binding: %v", request.PostForm)
			}
			switch request.PostForm.Get("grant_type") {
			case "authorization_code":
				digest := sha256.Sum256([]byte(request.PostForm.Get("code_verifier")))
				if request.PostForm.Get("code") != "returned-code" || request.PostForm.Get("redirect_uri") != callback ||
					base64.RawURLEncoding.EncodeToString(digest[:]) != challenge {
					t.Fatal("authorization code exchange did not match the original flow")
				}
				refreshToken = "first-refresh"
			case "refresh_token":
				if request.PostForm.Get("refresh_token") != refreshToken {
					t.Fatal("refresh did not use the previous refresh token")
				}
				refreshToken = "rotated-refresh"
			default:
				t.Fatal("unknown grant")
			}
			body = `{"access_token":"access","refresh_token":"` + refreshToken + `","token_type":"Bearer","expires_in":600,"scope":"mcp"}`
		case resource:
			if request.Header.Get("Authorization") != "Bearer access" {
				t.Fatal("profile request did not use the exchanged token")
			}
			body = `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"{\"http_status\":200,\"result\":{\"code\":0,\"data\":{\"id\":123}}}"}]}}`
		default:
			t.Fatalf("unexpected OAuth request %s", request.URL)
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})

	ctx := context.Background()
	connection := relayConnection{PanelURL: site, AccountID: "123", Session: []byte("previous")}
	response, err := oauth.start(ctx, "original-owner", callback, connection)
	if err != nil {
		t.Fatal(err)
	}
	started := response.(map[string]string)
	target, err := url.Parse(started["authorization_url"])
	if err != nil || target.Host != "relay.example" || target.Path != "/oauth/mcp/authorize" {
		t.Fatalf("invalid authorization URL %v, %v", target, err)
	}
	state, challenge := started["state"], target.Query().Get("code_challenge")
	if len(state) != 43 || len(challenge) != 43 || target.Query().Get("code_challenge_method") != "S256" {
		t.Fatal("authorization did not include state and S256 challenge")
	}
	query := url.Values{"state": {state}, "code": {"returned-code"}}
	if _, ok := oauth.callback(url.Values{"state": {state, "duplicate"}, "code": {"returned-code"}}); ok {
		t.Fatal("callback accepted repeated state")
	}
	if got, ok := oauth.callback(query); !ok || got != state {
		t.Fatal("valid callback rejected")
	}
	if _, ok := oauth.callback(query); ok {
		t.Fatal("callback accepted replay")
	}
	if _, err = oauth.consume("other-owner", state); err == nil {
		t.Fatal("another session completed the flow")
	}
	flow, err := oauth.consume("original-owner", state)
	if err != nil || flow.connection.Session != nil || flow.connection.AccountID != "123" {
		t.Fatalf("flow did not preserve only the expected connection identity: %v", err)
	}
	if _, err = oauth.consume("original-owner", state); err == nil {
		t.Fatal("completed flow accepted replay")
	}
	session, err := relayprotocol.CompleteMCP(ctx, oauth.client, flow.token, flow.code, flow.redirect, flow.verifier)
	if err != nil || session.AccountID != "123" || session.UserID != "123" {
		t.Fatalf("authorization code exchange did not bind the account: %v", err)
	}
	panel, err := relayprotocol.New("sub2api", site, oauth.client.Transport)
	if err != nil {
		t.Fatal(err)
	}
	protocol, err := relayprotocol.ForSession(panel, &session)
	if err != nil {
		t.Fatal(err)
	}
	if err = protocol.Refresh(ctx, &session); err != nil || session.MCP.RefreshToken != "rotated-refresh" || session.ExpiresAt.IsZero() {
		t.Fatalf("refresh did not update the session: %v", err)
	}
}

func TestRelayOAuthCancellation(t *testing.T) {
	service := newRelayService(nil)
	service.oauth.flows["state"] = relayOAuthFlow{owner: "owner", expires: time.Now().Add(time.Minute)}
	if _, ok := service.oauth.callback(url.Values{"state": {"state"}, "error": {"access_denied"}}); !ok {
		t.Fatal("cancellation callback rejected")
	}
	result, err := service.completeRelayOAuth(context.Background(), "owner", "state")
	if err != nil || !result.(map[string]bool)["cancelled"] {
		t.Fatalf("expected a clean cancellation, got %v, %v", result, err)
	}
}

func TestRelayOAuthRejectsAnotherAccount(t *testing.T) {
	const site = "https://relay.example"
	const resource = site + "/api/v1/mcp"
	service := newRelayService(nil)
	service.oauth.client.Transport = relayTestTransport(func(request *http.Request) (*http.Response, error) {
		var body string
		switch request.URL.String() {
		case resource + "/oauth/token":
			body = `{"access_token":"access","refresh_token":"refresh","token_type":"Bearer","expires_in":600,"scope":"mcp"}`
		case resource:
			if request.Header.Get("Authorization") != "Bearer access" {
				t.Fatal("profile request did not use the exchanged token")
			}
			body = `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"{\"http_status\":200,\"result\":{\"code\":0,\"data\":{\"id\":2}}}"}]}}`
		default:
			t.Fatalf("unexpected OAuth request %s", request.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	service.oauth.flows["state"] = relayOAuthFlow{
		owner: "owner", expires: time.Now().Add(time.Minute), code: "returned-code",
		connection: relayConnection{ID: 77, AccountID: "1", PanelURL: site},
		token:      relayprotocol.MCPToken{Resource: resource, TokenURL: resource + "/oauth/token", ClientID: "test-client"},
	}
	_, err := service.completeRelayOAuth(context.Background(), "owner", "state")
	var validation validationError
	if !errors.As(err, &validation) || !strings.Contains(err.Error(), "同一账号") {
		t.Fatalf("expected another account to be rejected before saving, got %v", err)
	}
}
