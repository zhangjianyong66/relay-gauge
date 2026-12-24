package relayprotocol

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const NexoTokenOrigin = "https://www.nexotoken.net"

var nexoGroupID = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,127}$`)
var nexoPAT = regexp.MustCompile(`^nexo_pat_[a-zA-Z0-9_-]+$`)

func ValidNexoToken(token string) bool { return len(token) <= 4096 && nexoPAT.MatchString(token) }

// NexoTokenAccess is scoped to one sync or verification. Never accept a caller-supplied origin.
type NexoTokenAccess struct {
	http   *relayHTTP
	listed map[string]Key
	owner  string
}

func NewNexoTokenAccess(transport http.RoundTripper) *NexoTokenAccess {
	base, _ := url.Parse(NexoTokenOrigin)
	return &NexoTokenAccess{http: &relayHTTP{base: base, client: NewHTTPClient(transport)}}
}

type nexoResponse struct {
	Success  bool
	Complete *bool `json:"catalog_complete"`
	HasMore  bool  `json:"has_more"`
	Total    *int
}

func (v nexoResponse) complete(n, limit int) bool {
	return n <= limit && !v.HasMore && (v.Complete == nil || *v.Complete) && (v.Total == nil || *v.Total == n)
}

func (api *NexoTokenAccess) request(ctx context.Context, s *Session, method, path string, in, out any) error {
	if s == nil || !ValidNexoToken(s.AccessToken) {
		return ErrUnauthorized
	}
	h := relayBearer(s.AccessToken)
	h.Set("Cache-Control", "no-store")
	if method == http.MethodPost {
		h.Set("Content-Type", "application/json")
	}
	_, err := api.http.request(ctx, method, path, nil, h, nil, in, out)
	var status *HTTPError
	if errors.As(err, &status) {
		// Only retain transport metadata, never an upstream error message or echoed credential.
		status.Code, status.Reason = "", ""
		if status.StatusCode == http.StatusForbidden {
			return ErrRejected
		}
	}
	return err
}

func (api *NexoTokenAccess) Account(ctx context.Context, s *Session) (string, error) {
	var out struct {
		nexoResponse
		Data struct{ ID int64 }
	}
	if err := api.request(ctx, s, "GET", "/api/auth/verify", nil, &out); err != nil {
		return "", err
	}
	if !out.Success {
		return "", ErrUnauthorized
	}
	if out.Data.ID <= 0 {
		return "", ErrUnavailable
	}
	s.UserID = strconv.FormatInt(out.Data.ID, 10)
	return s.UserID, nil
}

func (api *NexoTokenAccess) Groups(ctx context.Context, s *Session) ([]Group, error) {
	var ch struct {
		nexoResponse
		Channels []struct {
			ID         string `json:"group_key"`
			Name       string `json:"display_name"`
			Selectable *bool
		}
	}
	if err := api.request(ctx, s, "GET", "/api/user/channel-groups", nil, &ch); err != nil {
		return nil, err
	}
	if !ch.Success || len(ch.Channels) == 0 || !ch.complete(len(ch.Channels), 500) {
		return nil, ErrUnavailable
	}
	groups := make([]Group, len(ch.Channels))
	byID := map[string]*Group{}
	for i, c := range ch.Channels {
		if !nexoGroupID.MatchString(c.ID) || byID[c.ID] != nil || strings.TrimSpace(c.Name) == "" {
			return nil, ErrUnavailable
		}
		groups[i] = Group{ID: c.ID, Name: strings.TrimSpace(c.Name), Ineligible: c.Selectable != nil && !*c.Selectable, MultiplierMissing: true}
		byID[c.ID] = &groups[i]
	}
	var catalog struct {
		nexoResponse
		Models []struct {
			Group string `json:"group_key"`
			Price any    `json:"platform_group_multiplier"`
		}
	}
	if err := api.request(ctx, s, "GET", "/api/models/config", nil, &catalog); err != nil {
		return nil, err
	}
	if !catalog.Success || catalog.Models == nil || !catalog.complete(len(catalog.Models), 20000) {
		return nil, ErrUnavailable
	}
	// Missing, invalid or conflicting quotes must never become a zero price.
	seen := map[string]bool{}
	for _, m := range catalog.Models {
		g := byID[m.Group]
		if g == nil {
			continue
		}
		price, ok := m.Price.(float64)
		_, fraction, _ := strings.Cut(strconv.FormatFloat(price, 'f', -1, 64), ".")
		valid := ok && price >= 0 && price < 1e10 && len(fraction) <= 8
		if !seen[m.Group] {
			g.Multiplier, g.MultiplierMissing = price, !valid
			seen[m.Group] = true
		} else if !valid || price != g.Multiplier {
			g.MultiplierMissing = true
		}
	}
	if g := byID["marketplace"]; g != nil && g.MultiplierMissing {
		g.Ineligible = true
	}
	return groups, nil
}

const nexoKeys = "/api/user/apikeys"

var nexoGenerated = regexp.MustCompile(`^(?:relaygauge|model-check)-[0-9a-f]{24}$`)
var nexoSecret = regexp.MustCompile(`^sk-[A-Za-z0-9_-]{1,256}$`)

func (api *NexoTokenAccess) Keys(ctx context.Context, s *Session, _ string) ([]Key, error) {
	api.listed = nil
	if s == nil || s.UserID == "" {
		return nil, ErrUnauthorized
	}
	var out struct {
		nexoResponse
		Data []struct {
			ID                      int64
			UserID                  json.Number
			Name, Channel, Protocol string
			IsActive                bool
			ExpiresAt               *int64
			AccessPolicy            *struct{ Mode string }
		}
	}
	if err := api.request(ctx, s, "GET", nexoKeys, nil, &out); err != nil {
		return nil, err
	}
	if !out.Success {
		return nil, ErrRejected
	}
	if out.Data == nil || !out.complete(len(out.Data), 5000) {
		return nil, ErrUnavailable
	}
	var keys []Key
	listed := map[string]Key{}
	seen := map[int64]bool{}
	for _, v := range out.Data {
		if v.ID <= 0 || seen[v.ID] || v.Name == "" || v.UserID != "" && string(v.UserID) != s.UserID {
			return nil, ErrUnavailable
		}
		seen[v.ID] = true
		if !IsDedicatedKey(v.Name) || len(v.Name) > 110 {
			continue
		}
		if v.Channel == "" {
			return nil, ErrUnavailable
		}
		k := Key{ID: strconv.FormatInt(v.ID, 10), Name: v.Name, GroupID: v.Channel, Usable: v.Protocol == "openai" && v.IsActive && (v.AccessPolicy == nil || v.AccessPolicy.Mode == "single") && (v.ExpiresAt == nil || *v.ExpiresAt > time.Now().Unix())}
		keys = append(keys, k)
		listed[k.ID] = k
	}
	api.listed, api.owner = listed, s.UserID
	return keys, nil
}

func (api *NexoTokenAccess) Reveal(ctx context.Context, s *Session, group, id string) (string, error) {
	k := api.listed[id]
	if !k.Usable || k.GroupID != group || s == nil || s.UserID != api.owner {
		return "", ErrRejected
	}
	var out struct {
		nexoResponse
		Data struct{ Key string }
	}
	if err := api.request(ctx, s, "POST", nexoKeys+"/"+id+"/reveal", nil, &out); err != nil {
		return "", err
	}
	if !out.Success {
		return "", ErrRejected
	}
	if !nexoSecret.MatchString(out.Data.Key) {
		return "", ErrUnavailable
	}
	return out.Data.Key, nil
}

func (api *NexoTokenAccess) Create(ctx context.Context, s *Session, group, name, _ string) (Key, error) {
	if !nexoGroupID.MatchString(group) || !nexoGenerated.MatchString(name) || api.listed == nil || s == nil || s.UserID != api.owner {
		return Key{}, ErrRejected
	}
	for _, k := range api.listed {
		if k.GroupID == group && (k.Name == name || k.Usable) {
			return Key{}, ErrRejected
		}
	}
	var out struct {
		nexoResponse
		Data struct{ ID int64 }
	}
	body := map[string]string{"name": name, "channel": group, "protocol": "openai"}
	if err := api.request(ctx, s, "POST", nexoKeys, body, &out); err != nil {
		var httpErr *HTTPError
		if errors.Is(err, ErrUnavailable) && (!errors.As(err, &httpErr) || httpErr.StatusCode != 429) {
			return Key{}, ErrCreateUnknown
		}
		return Key{}, err
	}
	if !out.Success {
		return Key{}, ErrRejected
	}
	if out.Data.ID <= 0 {
		return Key{}, ErrCreateUnknown
	}
	return Key{ID: strconv.FormatInt(out.Data.ID, 10), GroupID: group, Name: name}, nil
}
