package modelcheck

import (
	"context"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"

	"modelcheck/internal/relayprotocol"
)

func TestBrowserRelayDiscoveryKnownAliases(t *testing.T) {
	client := &http.Client{Transport: relayTestTransport(func(request *http.Request) (*http.Response, error) {
		t.Fatalf("unexpected probe for a known or rejected URL: %s", request.URL)
		return nil, relayprotocol.ErrUnavailable
	})}
	for _, test := range []struct{ input, siteID, gateway string }{
		{"999555999.com/console?next=%2Flogin", "neko", browserRelayGateway},
		{"HTTPS://API.999555999.COM:443/v1/models", "neko", browserRelayGateway},
		{"https://www.999555999.com/login#next", "neko", browserRelayGateway},
		{"https://tibochatgpt.com/dashboard", "sub2api", "https://tibochatgpt.com/v1"},
		{"TIBOCHATGPT.COM/keys", "sub2api", "https://tibochatgpt.com/v1"},
		{"api.shuaiapi.com/v1", "shuai", shuaiRelayGateway},
		{"www.nexotoken.net/?view=models", "nexotoken", nexoTokenBrowserSite.gateway},
		{"https://nexotoken.net/?view=models", "nexotoken", nexoTokenBrowserSite.gateway},
	} {
		got := discoverBrowserRelay(context.Background(), test.input, client)
		if got.Status != browserRelaySupported || got.SiteID != test.siteID || got.Gateway != test.gateway {
			t.Errorf("discoverBrowserRelay(%q) = %+v", test.input, got)
		}
	}
	for _, input := range []string{
		"http://api.shuaiapi.com", "https://user:secret@api.shuaiapi.com", "https://[::1]/login",
		"https://127.0.0.1/login", "https://workbench.internal", "https://api.shuaiapi.com\\@relay.example",
	} {
		if got := discoverBrowserRelay(context.Background(), input, client); got.Status != browserRelayUnknown || got.Origin != "" {
			t.Errorf("discoverBrowserRelay(%q) = %+v", input, got)
		}
	}
}

func TestBrowserRelayDiscoveryPublicEvidence(t *testing.T) {
	const newAPIPath, sub2APIPath, modelsPath = "/api/status", "/api/v1/settings/public", "/v1/models"
	const newAPI = `{"success":true,"data":{"version":"v1.0.0-rc.52","setup":true,"system_name":"Panel","server_address":"https://elsewhere.example"}}`
	const sub2API = `{"code":0,"data":{"version":"0.2.28","backend_mode_enabled":false,"site_name":"Panel","api_base_url":"https://gateway.example"}}`
	type reply struct {
		status int
		body   string
		header http.Header
	}
	type testCase struct {
		name       string
		responses  map[string]reply
		wantStatus string
		wantSite   string
		wantGate   string
		wantReason string
	}
	for _, test := range []testCase{
		{"New API site URL does not declare a cross-origin gateway", map[string]reply{
			newAPIPath: {http.StatusOK, newAPI, nil},
		}, browserRelayVerifyLogin, "newapi", "https://relay.example/v1", ""},
		{"Sub2API explicitly declares the gateway", map[string]reply{
			sub2APIPath: {http.StatusOK, sub2API, nil},
		}, browserRelayVerifyLogin, "sub2api", "https://gateway.example/v1", ""},
		{"New API version is informational", map[string]reply{
			newAPIPath: {http.StatusOK, strings.Replace(newAPI, "v1.0.0-rc.52", "v8.0.0", 1), nil},
		}, browserRelayVerifyLogin, "newapi", "https://relay.example/v1", ""},
		{"New API without a version", map[string]reply{
			newAPIPath: {http.StatusOK, strings.Replace(newAPI, `"version":"v1.0.0-rc.52",`, "", 1), nil},
		}, browserRelayVerifyLogin, "newapi", "https://relay.example/v1", ""},
		{"Sub2API without a version", map[string]reply{
			sub2APIPath: {http.StatusOK, strings.Replace(sub2API, `"version":"0.2.28",`, "", 1), nil},
		}, browserRelayVerifyLogin, "sub2api", "https://gateway.example/v1", ""},
		{"Sub2API custom build can verify on any recognized origin", map[string]reply{
			sub2APIPath: {http.StatusOK, strings.Replace(sub2API, "0.2.28", "0.2.28-custom.17", 1), nil},
		}, browserRelayVerifyLogin, "sub2api", "https://gateway.example/v1", ""},
		{"backend-only Sub2API", map[string]reply{
			sub2APIPath: {http.StatusOK, strings.Replace(sub2API, "false", "true", 1), nil},
		}, browserRelayUnsupported, "sub2api", "https://relay.example/v1", "后台模式"},
		{"unsafe gateway declaration", map[string]reply{
			sub2APIPath: {http.StatusOK, strings.Replace(sub2API, "gateway.example", "127.0.0.1", 1), nil},
		}, browserRelayUnsupported, "sub2api", "", "模型网关"},
		{"conflicting public panels", map[string]reply{
			newAPIPath: {http.StatusOK, newAPI, nil}, sub2APIPath: {http.StatusOK, sub2API, nil},
		}, browserRelayUnknown, "", "", "同时返回"},
		{"public fingerprint blocked", map[string]reply{
			newAPIPath: {http.StatusOK, newAPI, http.Header{"Cf-Mitigated": {"challenge"}}},
			modelsPath: {http.StatusOK, `{"object":"list","data":[{"id":"gpt-5"}]}`, nil},
		}, browserRelayUnknown, "", "", "拦截"},
		{"timeout", map[string]reply{
			newAPIPath: {http.StatusGatewayTimeout, "", nil},
		}, browserRelayUnknown, "", "", "超时"},
		{"redirect is never followed", map[string]reply{
			newAPIPath: {http.StatusTemporaryRedirect, "", http.Header{"Location": {"https://other.example/api/status"}}},
		}, browserRelayUnknown, "", "", "跳转"},
		{"gateway supports anonymous model list", map[string]reply{
			newAPIPath: {http.StatusOK, "<html>Home</html>", nil},
			modelsPath: {http.StatusOK, `{"object":"list","data":[{"id":"gpt-5"}]}`, nil},
		}, browserRelayGatewayOnly, "", "https://relay.example/v1", "官网地址"},
		{"gateway uses a dedicated API key response", map[string]reply{
			modelsPath: {http.StatusUnauthorized, `{"code":"API_KEY_REQUIRED","message":"API key is required"}`, nil},
		}, browserRelayGatewayOnly, "", "https://relay.example/v1", "官网地址"},
		{"generic unauthorized response is insufficient", map[string]reply{
			modelsPath: {http.StatusUnauthorized, `{"message":"Unauthorized"}`, nil},
		}, browserRelayUnknown, "", "", "限制"},
		{"version without a panel signature is insufficient", map[string]reply{
			newAPIPath: {http.StatusOK, `{"success":true,"data":{"version":"v1.0.0-rc.52"}}`, nil},
		}, browserRelayUnknown, "", "", "未找到"},
	} {
		t.Run(test.name, func(t *testing.T) {
			jar, err := cookiejar.New(nil)
			if err != nil {
				t.Fatal(err)
			}
			origin, err := url.Parse("https://relay.example")
			if err != nil {
				t.Fatal(err)
			}
			jar.SetCookies(origin, []*http.Cookie{{Name: "session", Value: "private"}})
			client := &http.Client{Jar: jar, Transport: relayTestTransport(func(request *http.Request) (*http.Response, error) {
				if request.Method != http.MethodGet || request.URL.Scheme != "https" ||
					request.URL.Host != origin.Host || request.URL.RawQuery != "" ||
					request.Header.Get("Cookie") != "" || request.Header.Get("Authorization") != "" {
					t.Errorf("unexpected public probe %s %s", request.Method, request.URL)
				}
				response := test.responses[request.URL.Path]
				if response.status == 0 {
					response.status = http.StatusNotFound
				}
				return &http.Response{StatusCode: response.status, Header: response.header, Body: io.NopCloser(strings.NewReader(response.body))}, nil
			})}
			got := discoverBrowserRelay(context.Background(), " Relay.Example:443/console?secret=ignored#fragment ", client)
			if got.Status != test.wantStatus || got.Origin != origin.String() ||
				got.SiteID != test.wantSite || got.Gateway != test.wantGate ||
				!strings.Contains(got.Reason, test.wantReason) {
				t.Fatalf("discoverBrowserRelay() = %+v", got)
			}
			if test.wantStatus == browserRelayVerifyLogin && (got.Name != "Panel" || got.Reason != "") {
				t.Errorf("expected panel identity, got %+v", got)
			}
		})
	}
}
