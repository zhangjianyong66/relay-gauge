package relaygauge

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"relaygauge/internal/relayprotocol"
)

type relayOAuthFlow struct {
	owner      string
	connection relayConnection
	token      relayprotocol.MCPToken
	verifier   string
	redirect   string
	expires    time.Time
	code       string
	failure    string
}

type relayOAuth struct {
	client *http.Client
	mu     sync.Mutex
	flows  map[string]relayOAuthFlow
}

func newRelayOAuth() *relayOAuth {
	return &relayOAuth{client: relayprotocol.NewHTTPClient(safeRelayTransport), flows: make(map[string]relayOAuthFlow)}
}

func relayOAuthSecret() (string, error) {
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(secret[:]), nil
}

func (oauth *relayOAuth) start(ctx context.Context, owner, redirect string, connection relayConnection) (any, error) {
	return oauth.startWithClient(ctx, owner, redirect, connection, oauth.client)
}

func (oauth *relayOAuth) startWithClient(ctx context.Context, owner, redirect string, connection relayConnection, client *http.Client) (any, error) {
	endpoint, err := url.Parse(redirect)
	if err != nil || endpoint.Hostname() == "" || endpoint.User != nil || endpoint.Opaque != "" ||
		endpoint.ForceQuery || endpoint.RawQuery != "" || endpoint.Fragment != "" || strings.ContainsAny(redirect, "*#") ||
		(endpoint.Scheme != "https" && (endpoint.Scheme != "http" ||
			!slices.Contains([]string{"localhost", "127.0.0.1", "::1"}, endpoint.Hostname()))) {
		return nil, validationError("工作台需要可访问的 HTTPS 地址才能接收授权回调。")
	}
	registration, err := relayprotocol.RegisterMCP(ctx, client, connection.PanelURL, redirect)
	if err != nil {
		return nil, err
	}
	state, err := relayOAuthSecret()
	if err != nil {
		return nil, err
	}
	verifier, err := relayOAuthSecret()
	if err != nil {
		return nil, err
	}
	// The pending flow needs connection identity and revision, never its previous credentials.
	connection.Session = nil
	oauth.mu.Lock()
	defer oauth.mu.Unlock()
	now := time.Now()
	for previousState, flow := range oauth.flows {
		if !now.Before(flow.expires) || flow.owner == owner {
			delete(oauth.flows, previousState)
		}
	}
	if len(oauth.flows) >= 128 {
		return nil, validationError("待完成授权过多，请稍后重试。")
	}
	oauth.flows[state] = relayOAuthFlow{
		owner: owner, connection: connection, verifier: verifier, redirect: redirect, expires: now.Add(15 * time.Minute),
		token: registration.Token,
	}
	return map[string]string{"authorization_url": registration.AuthorizationURL(redirect, state, verifier), "state": state}, nil
}

func (oauth *relayOAuth) callback(query url.Values) (string, bool) {
	state, code, failure := query.Get("state"), query.Get("code"), query.Get("error")
	if len(query["state"]) != 1 || len(query["code"]) > 1 || len(query["error"]) > 1 ||
		(code == "") == (failure == "") || len(code) > 2048 || len(failure) > 128 {
		return "", false
	}
	oauth.mu.Lock()
	defer oauth.mu.Unlock()
	flow, ok := oauth.flows[state]
	if !ok || !time.Now().Before(flow.expires) || flow.code != "" || flow.failure != "" {
		return "", false
	}
	flow.code, flow.failure = code, failure
	oauth.flows[state] = flow
	return state, true
}

func (oauth *relayOAuth) consume(owner, state string) (relayOAuthFlow, error) {
	oauth.mu.Lock()
	defer oauth.mu.Unlock()
	flow, ok := oauth.flows[state]
	if !ok || flow.owner != owner || !time.Now().Before(flow.expires) || (flow.code == "" && flow.failure == "") {
		return relayOAuthFlow{}, validationError("授权流程已失效，请重新选择登录方式。")
	}
	delete(oauth.flows, state)
	return flow, nil
}

func (s *relayService) startRelayOAuth(ctx context.Context, owner, redirect string, in relayRequest) (any, error) {
	connection, err := s.loginConnection(in)
	if err != nil {
		return nil, err
	}
	if connection.Provider != "sub2api" {
		return nil, relayprotocol.ErrUnsupported
	}
	return s.oauth.start(ctx, owner, redirect, connection)
}

func (s *relayService) completeRelayOAuth(ctx context.Context, owner, state string) (any, error) {
	flow, err := s.oauth.consume(owner, state)
	if err != nil {
		return nil, err
	}
	if flow.failure == "access_denied" {
		return map[string]bool{"cancelled": true}, nil
	}
	if flow.failure != "" {
		return nil, validationError("中转站未完成授权，请重新选择登录方式。")
	}
	client := s.oauth.client
	session, err := relayprotocol.CompleteMCP(ctx, client, flow.token, flow.code, flow.redirect, flow.verifier)
	if err != nil {
		return nil, err
	}
	unlock := s.lockConnection(flow.connection.ID)
	defer unlock()
	return s.saveLogin(flow.connection, session)
}
