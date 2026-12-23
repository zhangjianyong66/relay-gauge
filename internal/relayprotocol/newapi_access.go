package relayprotocol

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Personal access tokens never acquire a dashboard refresh cookie.
type NewAPIAccess interface {
	Protocol
	BillingQuerier
	Account(context.Context, *Session) (string, error)
	CheckUsage(context.Context, *Session) error
	RevealBatch(context.Context, *Session, []Key) (map[string]string, error)
}

func PersonalSession(token string) *Session {
	return &Session{ProtocolVersion: newAPICurrentVersion, AccessToken: token}
}

func (r *newAPIRelay) Account(ctx context.Context, session *Session) (string, error) {
	headers, _, err := newAPISessionAuth(session)
	if err != nil {
		return "", err
	}
	var res newAPIResponse[struct {
		ID int64 `json:"id"`
	}]
	if _, err = r.request(ctx, http.MethodGet, "/api/user/self", nil, headers, nil, nil, &res); err != nil {
		return "", err
	}
	if err = res.result(); err != nil {
		return "", err
	}
	if res.Data.ID <= 0 {
		return "", ErrUnavailable
	}
	session.UserID = strconv.FormatInt(res.Data.ID, 10)
	return session.UserID, nil
}

func (r *newAPIRelay) CheckUsage(ctx context.Context, session *Session) error {
	headers, _, err := newAPISessionAuth(session)
	if err != nil {
		return err
	}
	var res newAPIResponse[struct {
		Items []struct{} `json:"items"`
	}]
	query := url.Values{"type": {"2"}, "p": {"1"}, "page_size": {"1"}}
	if _, err = r.request(ctx, http.MethodGet, "/api/log/self", query, headers, nil, nil, &res); err != nil {
		return err
	}
	if err = res.result(); err != nil {
		return err
	}
	if res.Data.Items == nil {
		return ErrUnavailable
	}
	return nil
}

func (r *newAPIRelay) RevealBatch(ctx context.Context, session *Session, keys []Key) (map[string]string, error) {
	if len(keys) == 0 || len(keys) > 100 {
		return nil, ErrRejected
	}
	ids := make([]int64, 0, len(keys))
	for _, k := range keys {
		id, err := strconv.ParseInt(k.ID, 10, 64)
		if err != nil || id <= 0 || !k.Usable || !IsDedicatedKey(k.Name) || k.GroupID == "" {
			return nil, ErrRejected
		}
		ids = append(ids, id)
	}
	headers, _, err := newAPISessionAuth(session)
	if err != nil {
		return nil, err
	}
	var res newAPIResponse[struct {
		Keys map[string]string `json:"keys"`
	}]
	if _, err = r.request(ctx, http.MethodPost, newAPIKeyPath+"batch/keys", nil, headers, nil, map[string]any{"ids": ids}, &res); err != nil {
		return nil, err
	}
	if err = res.result(); err != nil {
		return nil, err
	}
	if len(res.Data.Keys) != len(keys) {
		return nil, ErrUnavailable
	}
	for _, k := range keys {
		raw := res.Data.Keys[k.ID]
		if raw == "" || strings.ContainsAny(raw, "* \t\r\n") {
			return nil, ErrUnavailable
		}
		res.Data.Keys[k.ID] = "sk-" + strings.TrimPrefix(raw, "sk-")
	}
	return res.Data.Keys, nil
}

// WithRequestPacing applies the caller's per-origin queue to every HTTP
// request, including pagination and the second step of a key reveal.
func WithRequestPacing(ctx context.Context, wait func(context.Context, string) error) context.Context {
	return context.WithValue(ctx, requestPacingKey{}, wait)
}

type requestPacingKey struct{}
