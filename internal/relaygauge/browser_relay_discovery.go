package relaygauge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"relaygauge/internal/openai"
	"relaygauge/internal/relayprotocol"
)

const (
	browserRelaySupported   = "supported"
	browserRelayVerifyLogin = "verify_login"
	browserRelayUnsupported = "unsupported"
	browserRelayUnknown     = "unknown"
	browserRelayGatewayOnly = "gateway_only"

	browserRelayProbeTimeout = 4 * time.Second
	browserRelayProbeLimit   = 512 * 1024
)

type browserRelayDiscovery struct {
	ConnectionID           int64  `json:"connection_id,omitempty"`
	AccountID              string `json:"account_id,omitempty"`
	Status                 string `json:"status"`
	SiteID                 string `json:"site_id,omitempty"`
	Name                   string `json:"name,omitempty"`
	Origin                 string `json:"origin,omitempty"`
	Gateway                string `json:"gateway,omitempty"`
	Version                string `json:"version,omitempty"`
	Reason                 string `json:"reason,omitempty"`
	StationID              int64  `json:"station_id,omitempty"`
	GatewayConfirmed       bool   `json:"gateway_confirmed,omitempty"`
	Proof                  string `json:"proof,omitempty"`
	TemporarilyUnavailable bool   `json:"-"`
}

func browserRelayInputURL(rawLink string) (*url.URL, error) {
	link := strings.TrimSpace(rawLink)
	if link == "" || len(link) > 4096 || strings.ContainsFunc(link, unicode.IsSpace) || strings.Contains(link, "\\") {
		return nil, errRelayAddress
	}
	scheme, _, hasScheme := strings.Cut(link, "://")
	if !hasScheme || strings.ContainsAny(scheme, "/?#") {
		link = "https://" + link
	}
	endpoint, err := url.Parse(link)
	if err != nil || !relayPublicURL(endpoint) {
		return nil, errRelayAddress
	}
	return endpoint, nil
}

func discoverBrowserRelay(ctx context.Context, rawLink string, client *http.Client) browserRelayDiscovery {
	endpoint, err := browserRelayInputURL(rawLink)
	if err != nil {
		return browserRelayDiscovery{Status: browserRelayUnknown, Reason: err.Error()}
	}
	origin, gateway, err := relayprotocol.ImportURLs(endpoint.Scheme + "://" + endpoint.Host)
	if err != nil {
		return browserRelayDiscovery{Status: browserRelayUnknown, Reason: err.Error()}
	}
	switch origin {
	case "https://999555999.com", nekoBrowserSite.origin, "https://api.999555999.com":
		return browserRelayDiscovery{Status: browserRelaySupported, SiteID: nekoBrowserSite.id, Name: nekoBrowserSite.name, Origin: nekoBrowserSite.origin, Gateway: nekoBrowserSite.gateway}
	case "https://tibochatgpt.com":
		// TIBO blocks unauthenticated server-side reads of its public settings.
		// Its logged-in browser APIs identify the Sub2API panel and account.
		return browserRelayDiscovery{Status: browserRelaySupported, SiteID: "sub2api", Name: "TIBO", Origin: origin, Gateway: gateway}
	case shuaiBrowserSite.origin:
		return browserRelayDiscovery{Status: browserRelaySupported, SiteID: shuaiBrowserSite.id, Name: shuaiBrowserSite.name, Origin: shuaiBrowserSite.origin, Gateway: shuaiBrowserSite.gateway}
	case nexoTokenBrowserSite.origin, "https://nexotoken.net":
		return browserRelayDiscovery{Status: browserRelaySupported, SiteID: nexoTokenBrowserSite.id,
			Name: nexoTokenBrowserSite.name, Origin: nexoTokenBrowserSite.origin, Gateway: nexoTokenBrowserSite.gateway}
	}

	probeClient := http.Client{
		Transport: safeRelayTransport,
		Timeout:   browserRelayProbeTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	if client != nil && client.Transport != nil {
		probeClient.Transport = client.Transport
	}
	if client != nil && client.Timeout > 0 && client.Timeout < probeClient.Timeout {
		probeClient.Timeout = client.Timeout
	}
	// The two public settings endpoints are independent. A response from one
	// does not establish the panel family when both fingerprints match.
	var newAPI, sub2API browserRelayProbe
	var probes sync.WaitGroup
	probes.Go(func() { newAPI = readBrowserRelayProbe(ctx, &probeClient, origin+"/api/status") })
	probes.Go(func() { sub2API = readBrowserRelayProbe(ctx, &probeClient, origin+"/api/v1/settings/public") })
	probes.Wait()
	newSettings := browserRelayNewAPIFingerprint(newAPI)
	subSettings := browserRelaySub2APIFingerprint(sub2API)
	result := browserRelayDiscovery{Status: browserRelayUnknown, Origin: origin}
	switch {
	case newSettings != nil && subSettings != nil:
		result.Reason = "官网同时返回 New API 和 Sub2API 的公开配置，无法确认适配方式。"
	case newSettings != nil:
		result = browserRelayPanelResult(origin, gateway, "newapi", "New API", "system_name", newSettings)
		if setup := newSettings.Bool("setup"); setup != nil && !*setup {
			result.Status = browserRelayUnsupported
			result.Reason = "该 New API 官网尚未完成初始化。"
		}
	case subSettings != nil:
		result = browserRelayPanelResult(origin, gateway, "sub2api", "Sub2API", "site_name", subSettings)
		if backendMode := subSettings.Bool("backend_mode_enabled"); backendMode != nil && *backendMode {
			result.Status = browserRelayUnsupported
			result.Reason = "该 Sub2API 官网启用了限制普通账号的后台模式。"
			break
		}
		// api_base_url is the public setting for a consumer-facing API base.
		// New API's server_address also serves general site functions.
		if declared := subSettings.String("api_base_url"); strings.TrimSpace(declared) != "" {
			_, declaredGateway, err := relayprotocol.ImportURLs(declared)
			if err != nil {
				result.Status, result.Gateway = browserRelayUnsupported, ""
				result.Reason = "官网声明的模型网关超出了当前支持的公开 HTTPS 地址范围。"
				break
			}
			result.Gateway = declaredGateway
		}
	case newAPI.reason != "":
		result.Reason = newAPI.reason
		result.TemporarilyUnavailable = newAPI.temporary()
	case sub2API.reason != "":
		result.Reason = sub2API.reason
		result.TemporarilyUnavailable = sub2API.temporary()
	default:
		models := readBrowserRelayProbe(ctx, &probeClient, gateway+"/models")
		switch {
		case browserRelayModelsFingerprint(models):
			result.Status, result.Gateway = browserRelayGatewayOnly, gateway
			result.Reason = "只确认了模型网关，请填写可登录的官网地址。"
		case models.reason != "":
			result.Reason = models.reason
			result.TemporarilyUnavailable = models.temporary()
		default:
			result.Reason = "未找到可核对的官网公开配置，请检查地址后重试。"
		}
	}
	return result
}

type browserRelayProbe struct {
	status int
	body   []byte
	reason string
}

func (probe browserRelayProbe) temporary() bool {
	return probe.status == 0 || probe.status == http.StatusUnauthorized || probe.status == http.StatusForbidden ||
		probe.status == http.StatusTooManyRequests || probe.status == http.StatusRequestTimeout || probe.status >= 500
}

func readBrowserRelayProbe(ctx context.Context, client *http.Client, endpoint string) browserRelayProbe {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return browserRelayProbe{reason: errRelayAddress.Error()}
	}
	request.Header.Set("Accept", "application/json")
	response, err := client.Do(request)
	if err != nil {
		var networkError net.Error
		switch {
		case errors.Is(err, errRelayAddress):
			return browserRelayProbe{reason: errRelayAddress.Error()}
		case errors.Is(err, context.DeadlineExceeded), errors.As(err, &networkError) && networkError.Timeout():
			return browserRelayProbe{reason: "读取站点公开接口超时，请重试。"}
		default:
			return browserRelayProbe{reason: "暂时无法访问站点公开接口，请检查地址后重试。"}
		}
	}
	defer response.Body.Close()
	probe := browserRelayProbe{status: response.StatusCode}
	switch {
	case strings.EqualFold(response.Header.Get("Cf-Mitigated"), "challenge"):
		probe.reason = "站点验证拦截了公开识别请求，请稍后重试。"
	case response.StatusCode >= 300 && response.StatusCode < 400:
		probe.reason = "站点公开接口返回了跳转，请核对浏览器中打开的官网地址。"
	case response.StatusCode == http.StatusRequestTimeout, response.StatusCode == http.StatusGatewayTimeout:
		probe.reason = "读取站点公开接口超时，请重试。"
	case response.StatusCode == http.StatusUnauthorized, response.StatusCode == http.StatusForbidden, response.StatusCode == http.StatusTooManyRequests:
		probe.reason = "站点公开接口限制了访问，请稍后重试。"
	case response.StatusCode >= 500:
		probe.reason = "站点公开接口暂时不可用，请稍后重试。"
	}
	if probe.status == http.StatusOK || probe.status == http.StatusUnauthorized || probe.status == http.StatusForbidden {
		data, err := io.ReadAll(io.LimitReader(response.Body, browserRelayProbeLimit+1))
		if err != nil || len(data) > browserRelayProbeLimit || !utf8.Valid(data) {
			probe.reason = "未能读取站点公开接口的完整响应，请重试。"
			return probe
		}
		probe.body = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	}
	return probe
}

func browserRelayNewAPIFingerprint(probe browserRelayProbe) relayprotocol.PublicSettings {
	if probe.status != http.StatusOK || probe.reason != "" {
		return nil
	}
	return relayprotocol.NewAPIPublicSettings(probe.body)
}

func browserRelaySub2APIFingerprint(probe browserRelayProbe) relayprotocol.PublicSettings {
	if probe.status != http.StatusOK || probe.reason != "" {
		return nil
	}
	return relayprotocol.Sub2APIPublicSettings(probe.body)
}

func browserRelayPanelResult(origin, gateway, siteID, platform, nameField string, settings relayprotocol.PublicSettings) browserRelayDiscovery {
	version := strings.TrimSpace(settings.String("version"))
	if len(version) > 64 || strings.ContainsFunc(version, unicode.IsControl) {
		version = ""
	}
	name := strings.TrimSpace(settings.String(nameField))
	if name == "" || validateGroupText("站点名称", name) != nil {
		name = platform
	}
	return browserRelayDiscovery{
		Status: browserRelayVerifyLogin, SiteID: siteID, Name: name,
		Origin: origin, Gateway: gateway, Version: version,
	}
}

func browserRelayModelsFingerprint(probe browserRelayProbe) bool {
	if probe.status == http.StatusOK && probe.reason == "" {
		var envelope struct {
			Object string `json:"object"`
		}
		if json.Unmarshal(probe.body, &envelope) == nil && envelope.Object == "list" {
			_, err := openai.ParseModels(probe.body)
			return err == nil
		}
	}
	if probe.status != http.StatusUnauthorized && probe.status != http.StatusForbidden {
		return false
	}
	var envelope struct {
		Code  string `json:"code"`
		Error struct {
			Code    string `json:"code"`
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(probe.body, &envelope) != nil {
		return false
	}
	for _, code := range []string{envelope.Code, envelope.Error.Code} {
		switch strings.ToLower(code) {
		case "missing_api_key", "invalid_api_key", "api_key_required":
			return true
		}
	}
	message := strings.ToLower(envelope.Error.Message)
	return envelope.Error.Type == "invalid_request_error" &&
		(strings.Contains(message, "api key") || strings.Contains(message, "令牌"))
}
