package relayprotocol

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

const (
	relayEnabled  = "enabled"
	relayDisabled = "disabled"
	relayUnknown  = "unknown"
)

type Discovery struct {
	PanelURL string `json:"panel_url"`
	Platform string `json:"platform"`
	LoginURL string `json:"login_url"`
	Password string `json:"password"`
	LinuxDO  string `json:"linuxdo"`
	Google   string `json:"google"`
	GitHub   string `json:"github"`
	MCP      string `json:"mcp"`
}

func PanelOrigin(link string) (string, error) {
	endpoint, err := url.Parse(strings.TrimSpace(link))
	if err != nil || !relayPublicURL(endpoint) {
		return "", ErrAddress
	}
	origin, _, err := ImportURLs(endpoint.Scheme + "://" + endpoint.Host)
	return origin, err
}

func Probe(ctx context.Context, client *http.Client, link, platform string) (Discovery, error) {
	origin, err := PanelOrigin(link)
	if err != nil {
		return Discovery{}, err
	}
	base, _ := url.Parse(origin)
	return probeRelay(ctx, &relayHTTP{base: base, client: client}, platform)
}

func probeRelay(ctx context.Context, upstream *relayHTTP, platform string) (Discovery, error) {
	discovery := Discovery{
		PanelURL: upstream.origin(), LoginURL: upstream.origin() + "/login",
		Password: relayUnknown, LinuxDO: relayUnknown, Google: relayUnknown,
		GitHub: relayUnknown, MCP: relayUnknown,
	}
	switch platform {
	case "", "newapi", "sub2api":
	default:
		return Discovery{}, ErrUnsupported
	}
	if platform != "" {
		discovery.Platform = platform
	}
	var newAPI, sub2API PublicSettings
	if platform != "newapi" {
		var response json.RawMessage
		_, err := upstream.request(ctx, http.MethodGet, "/api/v1/settings/public", nil, nil, nil, nil, &response)
		if errors.Is(err, ErrAddress) {
			return Discovery{}, err
		}
		if err == nil {
			settings := Sub2APIPublicSettings(response)
			if settings.String("version") != "" {
				sub2API = settings
			}
		}
	}
	if platform != "sub2api" {
		var response json.RawMessage
		_, err := upstream.request(ctx, http.MethodGet, "/api/status", nil, nil, nil, nil, &response)
		if errors.Is(err, ErrAddress) {
			return Discovery{}, err
		}
		if err == nil {
			settings := NewAPIPublicSettings(response)
			if settings.String("version") != "" {
				newAPI = settings
			}
		}
	}
	if newAPI != nil && sub2API == nil {
		discovery.Platform = "newapi"
		discovery.Password = relayFlag(newAPI, "password_login_enabled")
		discovery.LinuxDO = relayNewAPIMethod(newAPI, "linuxdo")
		discovery.GitHub = relayNewAPIMethod(newAPI, "github")
		discovery.Google = relayNewAPIGoogle(newAPI)
		discovery.MCP = relayDisabled
	}
	if sub2API != nil && newAPI == nil {
		discovery.Platform = "sub2api"
		backendMode := relayFlag(sub2API, "backend_mode_enabled")
		discovery.LinuxDO = relaySub2APIMethod(sub2API, backendMode, "linuxdo_oauth_enabled")
		discovery.Google = relaySub2APIMethod(sub2API, backendMode, "google_oauth_enabled")
		discovery.GitHub = relaySub2APIMethod(sub2API, backendMode, "github_oauth_enabled")
		discovery.MCP = relaySub2APIMethod(sub2API, backendMode, "mcp_enabled")
		switch backendMode {
		case relayEnabled:
			discovery.Password = relayDisabled
		case relayDisabled:
			version := strings.TrimPrefix(sub2API.String("version"), "v")
			if version == "0.2.27" {
				discovery.Password = relayEnabled
			}
		}
	}
	if discovery.Platform == "sub2api" && discovery.MCP != relayDisabled {
		_, err := discoverRelayMCP(ctx, upstream)
		switch {
		case err == nil:
			discovery.MCP = relayEnabled
		case errors.Is(err, ErrAddress):
			return Discovery{}, err
		default:
			discovery.MCP = relayUnknown
		}
	}
	return discovery, nil
}

type PublicSettings map[string]json.RawMessage

func NewAPIPublicSettings(body []byte) PublicSettings {
	var response newAPIResponse[PublicSettings]
	if json.Unmarshal(body, &response) != nil || response.Success == nil || !*response.Success {
		return nil
	}
	data := response.Data
	if data.Bool("setup") == nil && data.Bool("github_oauth") == nil &&
		data.Bool("linuxdo_oauth") == nil && data.Bool("oidc_enabled") == nil {
		return nil
	}
	return data
}

func Sub2APIPublicSettings(body []byte) PublicSettings {
	var response struct {
		Code *int           `json:"code"`
		Data PublicSettings `json:"data"`
	}
	if json.Unmarshal(body, &response) != nil || response.Code == nil || *response.Code != 0 {
		return nil
	}
	data := response.Data
	if data.Bool("backend_mode_enabled") == nil && data.Bool("linuxdo_oauth_enabled") == nil &&
		data.Bool("github_oauth_enabled") == nil && data.Bool("google_oauth_enabled") == nil &&
		data.Bool("mcp_enabled") == nil {
		return nil
	}
	return data
}

func (data PublicSettings) String(key string) string { return relayField[string](data, key) }

func (data PublicSettings) Bool(key string) *bool { return relayField[*bool](data, key) }

func relayField[T any](data PublicSettings, key string) T {
	var field T
	if err := json.Unmarshal(data[key], &field); err != nil {
		var zero T
		return zero
	}
	return field
}

func relayFlag(data PublicSettings, key string) string {
	value := data.Bool(key)
	if value == nil {
		return relayUnknown
	}
	if *value {
		return relayEnabled
	}
	return relayDisabled
}

func relayNewAPIMethod(data PublicSettings, method string) string {
	status := relayFlag(data, method+"_oauth")
	if status == relayEnabled && strings.TrimSpace(data.String(method+"_client_id")) == "" {
		return relayUnknown
	}
	return status
}

func relayNewAPIGoogle(data PublicSettings) string {
	type provider struct {
		ClientID string `json:"client_id"`
		Endpoint string `json:"authorization_endpoint"`
	}
	var providers []provider
	status := relayFlag(data, "oidc_enabled")
	if status == relayEnabled {
		providers = append(providers, provider{
			ClientID: data.String("oidc_client_id"),
			Endpoint: data.String("oidc_authorization_endpoint"),
		})
		status = relayDisabled
	}
	if raw := data["custom_oauth_providers"]; len(raw) != 0 {
		var custom []provider
		if err := json.Unmarshal(raw, &custom); err != nil {
			status = relayUnknown
		}
		providers = append(providers, custom...)
	}
	for _, candidate := range providers {
		endpoint, err := url.Parse(candidate.Endpoint)
		if err != nil || !relayPublicURL(endpoint) || strings.TrimSpace(candidate.ClientID) == "" {
			status = relayUnknown
			continue
		}
		if strings.EqualFold(endpoint.Hostname(), "accounts.google.com") &&
			slices.Contains([]string{"", "443"}, endpoint.Port()) &&
			endpoint.EscapedPath() == "/o/oauth2/v2/auth" {
			return relayEnabled
		}
		status = relayUnknown
	}
	return status
}

func relaySub2APIMethod(data PublicSettings, backendMode, field string) string {
	if backendMode == relayEnabled {
		return relayDisabled
	}
	status := relayFlag(data, field)
	if status == relayEnabled && backendMode != relayDisabled {
		return relayUnknown
	}
	return status
}
