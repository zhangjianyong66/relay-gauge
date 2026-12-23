package relayprotocol

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"modelcheck/internal/openai"
	"modelcheck/internal/relaytransport"
)

const relayMCPResourcePath = "/api/v1/mcp"

type relayMCPMetadata struct {
	Resource      string
	Authorization string
	Registration  string
	Token         string
}

func relayOAuthEndpoint(raw string) (*url.URL, bool) {
	endpoint, err := url.Parse(raw)
	return endpoint, err == nil && relayPublicURL(endpoint) && !endpoint.ForceQuery &&
		endpoint.RawQuery == "" && !strings.Contains(raw, "#")
}

func discoverRelayMCP(ctx context.Context, upstream *relayHTTP) (relayMCPMetadata, error) {
	var resource struct {
		URL                  string   `json:"resource"`
		AuthorizationServers []string `json:"authorization_servers"`
		Scopes               []string `json:"scopes_supported"`
		BearerMethods        []string `json:"bearer_methods_supported"`
	}
	if _, err := upstream.request(ctx, http.MethodGet, "/.well-known/oauth-protected-resource"+relayMCPResourcePath, nil, nil, nil, nil, &resource); err != nil {
		return relayMCPMetadata{}, err
	}
	resourceURL, ok := relayOAuthEndpoint(resource.URL)
	if !ok || resourceURL.EscapedPath() != relayMCPResourcePath || !slices.Contains(resource.Scopes, "mcp") ||
		!slices.Contains(resource.BearerMethods, "header") {
		return relayMCPMetadata{}, ErrUnsupported
	}
	issuer := resourceURL.Scheme + "://" + resourceURL.Host
	if len(resource.AuthorizationServers) != 1 || resource.AuthorizationServers[0] != issuer {
		return relayMCPMetadata{}, ErrUnsupported
	}
	var authorization struct {
		Issuer       string   `json:"issuer"`
		URL          string   `json:"authorization_endpoint"`
		Registration string   `json:"registration_endpoint"`
		Token        string   `json:"token_endpoint"`
		Responses    []string `json:"response_types_supported"`
		Grants       []string `json:"grant_types_supported"`
		Challenges   []string `json:"code_challenge_methods_supported"`
		AuthMethods  []string `json:"token_endpoint_auth_methods_supported"`
		Scopes       []string `json:"scopes_supported"`
	}
	base, _ := url.Parse(issuer)
	server := &relayHTTP{base: base, client: upstream.client}
	if _, err := server.request(ctx, http.MethodGet, "/.well-known/oauth-authorization-server", nil, nil, nil, nil, &authorization); err != nil {
		return relayMCPMetadata{}, err
	}
	authorizeURL, ok := relayOAuthEndpoint(authorization.URL)
	if !ok || !strings.HasSuffix(authorizeURL.EscapedPath(), "/oauth/mcp/authorize") ||
		authorization.Issuer != issuer || authorization.Registration != issuer+relayMCPResourcePath+"/oauth/register" ||
		authorization.Token != issuer+relayMCPResourcePath+"/oauth/token" ||
		!slices.Contains(authorization.Responses, "code") || !slices.Contains(authorization.Grants, "authorization_code") ||
		!slices.Contains(authorization.Grants, "refresh_token") || !slices.Contains(authorization.Challenges, "S256") ||
		!slices.Contains(authorization.AuthMethods, "none") || !slices.Contains(authorization.Scopes, "mcp") {
		return relayMCPMetadata{}, ErrUnsupported
	}
	return relayMCPMetadata{Resource: resource.URL, Authorization: authorization.URL, Registration: authorization.Registration, Token: authorization.Token}, nil
}

type MCPToken struct {
	Resource     string
	TokenURL     string
	ClientID     string
	AccessToken  string
	RefreshToken string
	ExpiresAt    time.Time
}

type MCPRegistration struct {
	authorization *url.URL
	Token         MCPToken
}

func RegisterMCP(ctx context.Context, client *http.Client, panelURL, redirect string) (MCPRegistration, error) {
	base, err := url.Parse(panelURL)
	if err != nil {
		return MCPRegistration{}, ErrAddress
	}
	metadata, err := discoverRelayMCP(ctx, &relayHTTP{base: base, client: client})
	if err != nil {
		return MCPRegistration{}, err
	}
	registration, _ := url.Parse(metadata.Registration)
	var registered struct {
		ClientID string `json:"client_id"`
	}
	_, err = (&relayHTTP{base: registration, client: client}).request(ctx, http.MethodPost, registration.Path, nil, nil, nil, map[string]any{
		"client_name": "Model Check", "token_endpoint_auth_method": "none", "redirect_uris": []string{redirect},
		"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
	}, &registered)
	if err != nil {
		return MCPRegistration{}, err
	}
	if registered.ClientID == "" {
		return MCPRegistration{}, ErrUnavailable
	}
	authorization, _ := url.Parse(metadata.Authorization)
	return MCPRegistration{
		authorization: authorization,
		Token:         MCPToken{Resource: metadata.Resource, TokenURL: metadata.Token, ClientID: registered.ClientID},
	}, nil
}

func (registration MCPRegistration) AuthorizationURL(redirect, state, verifier string) string {
	challenge := sha256.Sum256([]byte(verifier))
	authorization := *registration.authorization
	authorization.RawQuery = url.Values{
		"response_type": {"code"}, "client_id": {registration.Token.ClientID}, "redirect_uri": {redirect},
		"state": {state}, "scope": {"mcp"}, "resource": {registration.Token.Resource},
		"code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])},
	}.Encode()
	return authorization.String()
}

func CompleteMCP(ctx context.Context, client *http.Client, token MCPToken, code, redirect, verifier string) (Session, error) {
	err := token.exchange(ctx, client, url.Values{
		"grant_type": {"authorization_code"}, "code": {code},
		"redirect_uri": {redirect}, "code_verifier": {verifier},
	})
	if err != nil {
		return Session{}, err
	}
	session := Session{MCP: &token, ExpiresAt: token.ExpiresAt}
	accountID, err := (sub2APIMCPRelay{&relayHTTP{client: client}}).profile(ctx, &session)
	if err != nil {
		return Session{}, err
	}
	session.AccountID, session.UserID = accountID, accountID
	return session, nil
}

func (token *MCPToken) exchange(ctx context.Context, client *http.Client, form url.Values) error {
	resource, ok := relayOAuthEndpoint(token.Resource)
	if !ok || resource.EscapedPath() != relayMCPResourcePath ||
		token.TokenURL != resource.Scheme+"://"+resource.Host+relayMCPResourcePath+"/oauth/token" {
		return ErrAddress
	}
	form.Set("client_id", token.ClientID)
	form.Set("resource", token.Resource)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, token.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return ErrUnavailable
	}
	request.GetBody = nil
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := client.Do(request)
	if err != nil {
		for _, proxyError := range []error{ErrAddress, relaytransport.ErrProxyAddress, relaytransport.ErrProxyUnavailable, relaytransport.ErrProxyNotConfigured} {
			if errors.Is(err, proxyError) {
				return proxyError
			}
		}
		return ErrUnavailable
	}
	defer response.Body.Close()
	var result struct {
		Access    string `json:"access_token"`
		Refresh   string `json:"refresh_token"`
		TokenType string `json:"token_type"`
		Scope     string `json:"scope"`
		Expires   int64  `json:"expires_in"`
		Error     string `json:"error"`
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, openai.MaxResponseBytes+1))
	if err != nil || len(body) > openai.MaxResponseBytes || json.Unmarshal(body, &result) != nil {
		return ErrUnavailable
	}
	if response.StatusCode != http.StatusOK {
		switch result.Error {
		case "invalid_grant", "invalid_client", "access_denied":
			return ErrUnauthorized
		}
		return ErrUnavailable
	}
	if result.Access == "" || result.Refresh == "" || !strings.EqualFold(result.TokenType, "Bearer") ||
		!slices.Contains(strings.Fields(result.Scope), "mcp") || result.Expires <= 0 || result.Expires > 600 {
		return ErrUnavailable
	}
	token.AccessToken = result.Access
	token.RefreshToken = result.Refresh
	token.ExpiresAt = time.Now().Add(time.Duration(result.Expires) * time.Second)
	return nil
}

func (token *MCPToken) refresh(ctx context.Context, client *http.Client) error {
	if token.RefreshToken == "" {
		return ErrUnauthorized
	}
	return token.exchange(ctx, client, url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {token.RefreshToken},
	})
}
