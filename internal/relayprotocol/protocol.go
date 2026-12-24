package relayprotocol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"relaygauge/internal/openai"
	"relaygauge/internal/relaytransport"
)

const (
	DedicatedKeyPrefix = "relaygauge-"
	// LegacyDedicatedKeyPrefix remains readable because these names are persisted by upstream sites.
	LegacyDedicatedKeyPrefix = "model-check-"
)

func IsDedicatedKey(name string) bool {
	suffix, ok := strings.CutPrefix(name, DedicatedKeyPrefix)
	if !ok || suffix == "" {
		suffix, ok = strings.CutPrefix(name, LegacyDedicatedKeyPrefix)
		if !ok || suffix == "" {
			return false
		}
	}
	for _, char := range suffix {
		if !(char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9') {
			return false
		}
	}
	return true
}

var (
	ErrAddress             = relaytransport.ErrAddress
	ErrUnauthorized        = errors.New("中转站会话已失效，请重新登录。")
	ErrRejected            = errors.New("中转站拒绝了请求，请检查账号、密码、验证码或站点权限。")
	ErrUnavailable         = relaytransport.ErrUnavailable
	ErrUnsupported         = errors.New("当前中转站配置不支持在工作台导入，请手动配置。")
	ErrBrowserChallenge    = fmt.Errorf("中转站要求在网页完成人机验证。%w", ErrUnsupported)
	ErrPasskeyRequired     = fmt.Errorf("中转站要求通过 Passkey 登录。%w", ErrUnsupported)
	ErrPasswordDisabled    = fmt.Errorf("中转站未开放密码登录。%w", ErrUnsupported)
	ErrInsufficientBalance = errors.New("站点账户余额不足，无法核验模型。请在官网补充余额后重试。")
	ErrCreateUnknown       = errors.New("测试 Key 创建结果待确认。")
	ErrModelKeyRejected    = errors.New("中转站拒绝用该测试 Key 查询模型，请检查权限。")
)

type Protocol interface {
	Login(context.Context, Credentials) (LoginResult, error)
	Verify(context.Context, *Session, string) error
	Refresh(context.Context, *Session) error
	Groups(context.Context, *Session) ([]Group, error)
	Keys(context.Context, *Session, string) ([]Key, error)
	Reveal(context.Context, *Session, string, string) (string, error)
	Create(context.Context, *Session, string, string, string) (Key, error)
	Models(context.Context, string) ([]string, error)
}

type Credentials struct {
	Username       string
	Password       string
	CaptchaToken   string
	CaptchaTicket  string
	CaptchaRandstr string
}

type LoginResult struct {
	Session              Session
	VerificationRequired bool
}

type Session struct {
	AccountID         string
	AccessToken       string
	RefreshToken      string
	SessionID         string
	UserID            string
	VerificationToken string
	ProtocolVersion   string
	ExpiresAt         time.Time
	Cookies           []*http.Cookie
	MCP               *MCPToken     `json:",omitempty"`
	Panel             *PanelSession `json:",omitempty"`
}

type PanelSession struct {
	AccessToken  string
	RefreshToken string
	ExpiresAt    time.Time
}

type Group struct {
	Ineligible        bool // Keep the ID for reconciliation, but never prepare a Key.
	MultiplierMissing bool
	ID                string
	Name              string
	Multiplier        float64
}

type Key struct {
	Secret            string `json:"-"`
	ID                string
	Name              string
	GroupID           string
	Usable            bool
	UnavailableReason string
}

type relayHTTP struct {
	base   *url.URL
	client *http.Client
}

func New(platform, baseURL string, transport http.RoundTripper) (Protocol, error) {
	origin, _, err := ImportURLs(baseURL)
	if err != nil {
		return nil, err
	}
	base, _ := url.Parse(origin)
	upstream := &relayHTTP{base: base, client: NewHTTPClient(transport)}
	switch platform {
	case "newapi", "new-api":
		return &newAPIRelay{relayHTTP: upstream}, nil
	case "sub2api":
		return &sub2APIRelay{relayHTTP: upstream}, nil
	default:
		return nil, ErrUnsupported
	}
}

func ForSession(protocol Protocol, session *Session) (Protocol, error) {
	if session.MCP == nil {
		return protocol, nil
	}
	panel, ok := protocol.(*sub2APIRelay)
	if !ok {
		return nil, ErrUnsupported
	}
	return &sub2APIMCPRelay{relayHTTP: panel.relayHTTP}, nil
}

var defaultTransport = relaytransport.New()

func NewHTTPClient(transport http.RoundTripper) *http.Client {
	if transport == nil {
		transport = defaultTransport
	}
	return &http.Client{
		Transport: transport,
		Timeout:   15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func ImportURLs(baseURL string) (panelOrigin, gatewayBaseURL string, err error) {
	base, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || !relayPublicURL(base) || base.ForceQuery || base.RawQuery != "" || base.Fragment != "" {
		return "", "", ErrAddress
	}
	path := strings.TrimSuffix(base.EscapedPath(), "/")
	if path != "" && path != "/v1" && path != "/v1/chat/completions" {
		return "", "", ErrAddress
	}
	origin := relaytransport.Origin(base)
	return origin, origin + "/v1", nil
}

func (r *relayHTTP) origin() string {
	return r.base.Scheme + "://" + r.base.Host
}

func relayBearer(token string) http.Header {
	return http.Header{"Authorization": {"Bearer " + token}}
}

type HTTPError struct {
	StatusCode    int
	Reason        string
	Code          string
	RetryAfter    time.Duration
	HasRetryAfter bool
}

func (e *HTTPError) Error() string {
	return e.category().Error()
}

func (e *HTTPError) Unwrap() error {
	return e.category()
}

func (e *HTTPError) category() error {
	switch e.StatusCode {
	case http.StatusUnauthorized:
		return ErrUnauthorized
	case http.StatusForbidden:
		if strings.EqualFold(e.Code, "INSUFFICIENT_BALANCE") {
			return ErrInsufficientBalance
		}
		return ErrUnauthorized
	case http.StatusNotFound, http.StatusMethodNotAllowed:
		return ErrUnsupported
	case http.StatusRequestTimeout, http.StatusTooManyRequests:
		return ErrUnavailable
	}
	if e.StatusCode >= 400 && e.StatusCode < 500 {
		return ErrRejected
	}
	return ErrUnavailable
}

func (r *relayHTTP) request(ctx context.Context, method, path string, query url.Values, headers http.Header, cookies []*http.Cookie, input, output any) ([]*http.Cookie, error) {
	if wait, ok := ctx.Value(requestPacingKey{}).(func(context.Context, string) error); ok {
		if err := wait(ctx, path); err != nil {
			return nil, err
		}
	}
	endpoint := *r.base
	endpoint.Path = path
	endpoint.RawQuery = query.Encode()
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return nil, ErrRejected
		}
		body = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, method, endpoint.String(), body)
	if err != nil {
		return nil, ErrUnavailable
	}
	request.Header = headers.Clone()
	if request.Header == nil {
		request.Header = make(http.Header)
	}
	if request.Header.Get("Accept") == "" {
		request.Header.Set("Accept", "application/json")
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
		// The caller reconciles an uncertain creation before another submission.
		request.GetBody = nil
	}
	for _, cookie := range cookies {
		if cookie != nil {
			request.AddCookie(cookie)
		}
	}
	response, err := r.client.Do(request)
	if err != nil {
		for _, proxyError := range []error{ErrAddress, relaytransport.ErrProxyAddress, relaytransport.ErrProxyUnavailable, relaytransport.ErrProxyNotConfigured} {
			if errors.Is(err, proxyError) {
				return nil, proxyError
			}
		}
		return nil, ErrUnavailable
	}
	defer response.Body.Close()
	if strings.EqualFold(response.Header.Get("Cf-Mitigated"), "challenge") {
		return nil, ErrBrowserChallenge
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		upstreamError := &HTTPError{StatusCode: response.StatusCode}
		if response.StatusCode >= 400 && response.StatusCode < 500 {
			var details struct {
				Reason string          `json:"reason"`
				Code   json.RawMessage `json:"code"`
			}
			data, _ := io.ReadAll(io.LimitReader(response.Body, 8192))
			if json.Unmarshal(data, &details) == nil {
				upstreamError.Reason = details.Reason
				_ = json.Unmarshal(details.Code, &upstreamError.Code)
			}
		}
		if retryAfter := strings.TrimSpace(response.Header.Get("Retry-After")); retryAfter != "" {
			if seconds, parseErr := strconv.ParseUint(retryAfter, 10, 64); parseErr == nil && seconds <= uint64((1<<63-1)/time.Second) {
				upstreamError.HasRetryAfter = true
				upstreamError.RetryAfter = time.Duration(seconds) * time.Second
			} else if when, parseErr := http.ParseTime(retryAfter); parseErr == nil {
				upstreamError.HasRetryAfter = true
				upstreamError.RetryAfter = time.Until(when)
				if upstreamError.RetryAfter < 0 {
					upstreamError.RetryAfter = 0
				}
			}
		}
		return nil, upstreamError
	}
	if output != nil {
		data, err := io.ReadAll(io.LimitReader(response.Body, openai.MaxResponseBytes+1))
		if err != nil || len(data) > openai.MaxResponseBytes || !utf8.Valid(data) || json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), output) != nil {
			return nil, ErrUnavailable
		}
	}
	return response.Cookies(), nil
}

func (r *relayHTTP) Models(ctx context.Context, apiKey string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, openai.ModelsTimeout)
	defer cancel()
	var data json.RawMessage
	if _, err := r.request(ctx, http.MethodGet, "/v1/models", nil, relayBearer(apiKey), nil, nil, &data); err != nil {
		if errors.Is(err, ErrInsufficientBalance) {
			return nil, ErrInsufficientBalance
		}
		if errors.Is(err, ErrUnauthorized) {
			return nil, ErrModelKeyRejected
		}
		return nil, err
	}
	return openai.ParseModels(data)
}

func relayPublicURL(endpoint *url.URL) bool {
	return relaytransport.PublicURL(endpoint)
}
