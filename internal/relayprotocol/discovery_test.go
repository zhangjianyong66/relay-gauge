package relayprotocol

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestRelayPanelDiscovery(t *testing.T) {
	for _, test := range []struct {
		name, hint, newAPI, sub2API string
		want                        Discovery
	}{
		{
			name:   "New API legacy without password setting",
			newAPI: `{"success":true,"data":{"version":"v0.9.9-patch.4","linuxdo_oauth":true,"linuxdo_client_id":"linuxdo","github_oauth":false,"oidc_enabled":true,"oidc_client_id":"oidc","oidc_authorization_endpoint":"https://accounts.google.com/o/oauth2/v2/auth"}}`,
			want:   Discovery{Platform: "newapi", Password: relayUnknown, LinuxDO: relayEnabled, Google: relayEnabled, GitHub: relayDisabled, MCP: relayDisabled},
		},
		{
			name:   "New API custom provider label is insufficient",
			newAPI: `{"success":true,"data":{"version":"v1.0.0-rc.52","setup":true,"password_login_enabled":false,"github_oauth":true,"oidc_enabled":false,"custom_oauth_providers":[{"name":"Google","client_id":"fake","authorization_endpoint":"https://example.com/oidc"}]}}`,
			want:   Discovery{Platform: "newapi", Password: relayDisabled, LinuxDO: relayUnknown, Google: relayUnknown, GitHub: relayUnknown, MCP: relayDisabled},
		},
		{
			name:    "Sub2API with public individual login settings",
			sub2API: `{"code":0,"data":{"version":"0.2.27","backend_mode_enabled":false,"linuxdo_oauth_enabled":true,"google_oauth_enabled":false,"github_oauth_enabled":true,"mcp_enabled":false}}`,
			want:    Discovery{Platform: "sub2api", Password: relayEnabled, LinuxDO: relayEnabled, Google: relayDisabled, GitHub: relayEnabled, MCP: relayDisabled},
		},
		{
			name:    "responses for both platforms require manual selection",
			newAPI:  `{"success":true,"data":{"version":"v1.0.0-rc.52","setup":true}}`,
			sub2API: `{"code":0,"data":{"version":"0.2.27","backend_mode_enabled":false,"mcp_enabled":false}}`,
			want:    Discovery{Password: relayUnknown, LinuxDO: relayUnknown, Google: relayUnknown, GitHub: relayUnknown, MCP: relayUnknown},
		},
		{
			name: "manual selection retains an unknown setup",
			hint: "newapi",
			want: Discovery{Platform: "newapi", Password: relayUnknown, LinuxDO: relayUnknown, Google: relayUnknown, GitHub: relayUnknown, MCP: relayUnknown},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			base, _ := url.Parse("https://relay.example")
			upstream := &relayHTTP{base: base, client: &http.Client{Transport: relayTestTransport(func(request *http.Request) (*http.Response, error) {
				var body string
				switch request.URL.Path {
				case "/api/status":
					body = test.newAPI
				case "/api/v1/settings/public":
					body = test.sub2API
				default:
					t.Fatalf("unexpected discovery request %s", request.URL)
				}
				if request.Method != http.MethodGet || request.Header.Get("Authorization") != "" || request.Header.Get("Cookie") != "" {
					t.Fatal("discovery request was not public and read-only")
				}
				status := http.StatusOK
				if body == "" {
					status = http.StatusNotFound
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}}
			got, err := probeRelay(context.Background(), upstream, test.hint)
			test.want.PanelURL = "https://relay.example"
			test.want.LoginURL = "https://relay.example/login"
			if err != nil || got != test.want {
				t.Fatalf("got %+v, %v, want %+v", got, err, test.want)
			}
		})
	}
}

func TestRelayPanelOrigin(t *testing.T) {
	got, err := PanelOrigin(" https://Relay.Example:443/login?next=%2Fconsole#section ")
	if err != nil || got != "https://relay.example" {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err = PanelOrigin("https://127.0.0.1/login"); err != ErrAddress {
		t.Fatalf("expected local address to be rejected, got %v", err)
	}
}
