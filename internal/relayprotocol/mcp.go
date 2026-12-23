package relayprotocol

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	sub2APIMCPVersion = "2025-06-18"
	sub2APIMCPMaxID   = 1<<53 - 1
)

type sub2APIMCPRelay struct{ *relayHTTP }

var _ Protocol = sub2APIMCPRelay{}

func (r sub2APIMCPRelay) Login(context.Context, Credentials) (LoginResult, error) {
	return LoginResult{}, ErrUnsupported
}

func (r sub2APIMCPRelay) Verify(context.Context, *Session, string) error {
	return ErrUnsupported
}

func (r sub2APIMCPRelay) Refresh(ctx context.Context, session *Session) error {
	if session == nil || session.MCP == nil {
		return ErrUnauthorized
	}
	if err := session.MCP.refresh(ctx, r.client); err != nil {
		return err
	}
	session.ExpiresAt = session.MCP.ExpiresAt
	return nil
}

func (r sub2APIMCPRelay) Reveal(ctx context.Context, session *Session, groupID, keyID string) (string, error) {
	if session == nil || session.Panel == nil {
		return "", ErrUnsupported
	}
	panel := session.Panel
	legacy := sub2APIRelay{r.relayHTTP}
	panelSession := Session{AccessToken: panel.AccessToken, RefreshToken: panel.RefreshToken, ExpiresAt: panel.ExpiresAt}
	refresh := func() error {
		if err := legacy.Refresh(ctx, &panelSession); err != nil {
			if errors.Is(err, ErrUnauthorized) {
				session.Panel = nil
			}
			return err
		}
		panel.AccessToken, panel.RefreshToken, panel.ExpiresAt = panelSession.AccessToken, panelSession.RefreshToken, panelSession.ExpiresAt
		return nil
	}
	var key string
	var err error
	if !panel.ExpiresAt.IsZero() && !time.Now().Before(panel.ExpiresAt) {
		err = refresh()
		if err == nil {
			key, err = legacy.Reveal(ctx, &panelSession, groupID, keyID)
		}
	} else {
		key, err = legacy.Reveal(ctx, &panelSession, groupID, keyID)
		if errors.Is(err, ErrUnauthorized) && refresh() == nil {
			key, err = legacy.Reveal(ctx, &panelSession, groupID, keyID)
		}
	}
	if err == nil {
		return key, nil
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return "", ErrUnsupported
}

// Sub2API serves MCP in stateless JSON mode with default initialization per
// request. The SDK requires both media types in Accept even in JSON mode.
func (r sub2APIMCPRelay) rpc(ctx context.Context, session *Session, method string, params, output any) error {
	if session == nil || session.MCP == nil || session.MCP.AccessToken == "" {
		return ErrUnauthorized
	}
	resource, ok := relayOAuthEndpoint(session.MCP.Resource)
	if !ok || resource.EscapedPath() != relayMCPResourcePath {
		return ErrAddress
	}
	endpoint := relayHTTP{base: resource, client: r.client}
	headers := relayBearer(session.MCP.AccessToken)
	headers.Set("Accept", "application/json, text/event-stream")
	headers.Set("MCP-Protocol-Version", sub2APIMCPVersion)
	input := struct {
		Version string `json:"jsonrpc"`
		ID      int    `json:"id"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
	}{"2.0", 1, method, params}

	var response struct {
		Version string          `json:"jsonrpc"`
		ID      int             `json:"id"`
		Result  json.RawMessage `json:"result"`
		Error   *struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	_, err := endpoint.request(ctx, http.MethodPost, relayMCPResourcePath, nil, headers, nil, input, &response)
	if err != nil {
		return err
	}
	if response.Version != "2.0" || response.ID != input.ID {
		return ErrUnavailable
	}
	if response.Error != nil {
		if len(response.Result) != 0 {
			return ErrUnavailable
		}
		switch response.Error.Code {
		case -32601: // Method not found.
			return ErrUnsupported
		case -32602: // Invalid parameters, including unavailable tool names.
			return ErrRejected
		default:
			return ErrUnavailable
		}
	}
	if len(response.Result) == 0 || string(response.Result) == "null" || json.Unmarshal(response.Result, output) != nil {
		return ErrUnavailable
	}
	return nil
}

func sub2APIMCPTool[T any](ctx context.Context, r sub2APIMCPRelay, session *Session, name string, args any, output *T) error {
	params := struct {
		Name      string `json:"name"`
		Arguments any    `json:"arguments,omitempty"`
	}{name, args}
	var response struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := r.rpc(ctx, session, "tools/call", params, &response); err != nil {
		return err
	}
	if len(response.Content) != 1 || response.Content[0].Type != "text" {
		return ErrUnavailable
	}
	var tool struct {
		Status int `json:"http_status"`
		Result struct {
			Code   *int   `json:"code"`
			Reason string `json:"reason"`
			Data   *T     `json:"data"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(response.Content[0].Text), &tool); err != nil {
		return ErrUnavailable
	}
	if tool.Status >= 400 && tool.Status <= 599 && response.IsError {
		return &HTTPError{StatusCode: tool.Status, Reason: tool.Result.Reason}
	}
	if tool.Status < 200 || tool.Status >= 300 || response.IsError || tool.Result.Code == nil {
		return ErrUnavailable
	}
	if *tool.Result.Code != 0 {
		if *tool.Result.Code >= 400 && *tool.Result.Code <= 599 {
			return &HTTPError{StatusCode: *tool.Result.Code, Reason: tool.Result.Reason}
		}
		return ErrRejected
	}
	if tool.Result.Data == nil {
		return ErrUnavailable
	}
	*output = *tool.Result.Data
	return nil
}

func (r sub2APIMCPRelay) profile(ctx context.Context, session *Session) (string, error) {
	var data struct {
		ID int64 `json:"id"`
	}
	if err := sub2APIMCPTool(ctx, r, session, "user_get_profile", nil, &data); err != nil {
		return "", err
	}
	if data.ID <= 0 {
		return "", ErrUnavailable
	}
	return strconv.FormatInt(data.ID, 10), nil
}

func (r sub2APIMCPRelay) Groups(ctx context.Context, session *Session) ([]Group, error) {
	var data []sub2APIGroup
	if err := sub2APIMCPTool(ctx, r, session, "user_list_groups", nil, &data); err != nil {
		return nil, err
	}
	groups := make([]Group, 0, len(data))
	for _, group := range data {
		if group.ID <= 0 || group.ID > sub2APIMCPMaxID || strings.TrimSpace(group.Name) == "" {
			return nil, ErrUnavailable
		}
		groups = append(groups, group.catalogEntry())
	}
	return groups, nil
}

func (r sub2APIMCPRelay) Keys(ctx context.Context, session *Session, groupID string) ([]Key, error) {
	const maxPages = 1000
	query := struct {
		Page     int   `json:"page"`
		PageSize int   `json:"page_size"`
		GroupID  int64 `json:"group_id,omitempty"`
	}{PageSize: 100}
	if groupID != "" {
		id, err := strconv.ParseInt(groupID, 10, 64)
		if err != nil || id <= 0 || id > sub2APIMCPMaxID {
			return nil, ErrRejected
		}
		query.GroupID = id
	}

	keys := []Key{}
	seen := make(map[int64]bool)
	var expectedTotal, read int64
	var expectedPages int
	for page := 1; page <= maxPages; page++ {
		query.Page = page
		var data struct {
			Items []sub2APIKey `json:"items"`
			Total *int64       `json:"total"`
			Page  int          `json:"page"`
			Pages int          `json:"pages"`
		}
		if err := sub2APIMCPTool(ctx, r, session, "user_list_api_keys", map[string]any{"query": query}, &data); err != nil {
			return nil, err
		}
		if data.Page != page || data.Pages < page || data.Pages > maxPages || data.Items == nil || data.Total == nil ||
			(data.Pages > page && len(data.Items) == 0) {
			return nil, ErrUnavailable
		}
		if page == 1 {
			expectedTotal, expectedPages = *data.Total, data.Pages
		}
		read += int64(len(data.Items))
		if *data.Total != expectedTotal || data.Pages != expectedPages || read > expectedTotal {
			return nil, ErrUnavailable
		}
		for _, key := range data.Items {
			if key.ID <= 0 || seen[key.ID] {
				return nil, ErrUnavailable
			}
			seen[key.ID] = true
			if query.GroupID == 0 || key.GroupID == query.GroupID {
				keys = append(keys, key.metadata())
			}
		}
		if page == data.Pages {
			if read != expectedTotal {
				return nil, ErrUnavailable
			}
			return keys, nil
		}
	}
	return nil, ErrUnavailable
}

func (r sub2APIMCPRelay) Create(ctx context.Context, session *Session, groupID, name, idempotencyKey string) (Key, error) {
	id, err := strconv.ParseInt(groupID, 10, 64)
	if err != nil || id <= 0 || id > sub2APIMCPMaxID || name == "" || utf8.RuneCountInString(name) > 100 ||
		len(idempotencyKey) == 0 || len(idempotencyKey) > 128 ||
		strings.ContainsFunc(idempotencyKey, func(c rune) bool { return c < '!' || c > '~' }) {
		return Key{}, ErrRejected
	}
	input := struct {
		Body struct {
			Name    string `json:"name"`
			GroupID int64  `json:"group_id"`
		} `json:"body"`
		IdempotencyKey string `json:"idempotency_key"`
	}{IdempotencyKey: idempotencyKey}
	input.Body.Name, input.Body.GroupID = name, id
	var key struct {
		sub2APIKey
		Secret string `json:"key"`
	}
	if err := sub2APIMCPTool(ctx, r, session, "user_create_api_key", input, &key); err != nil {
		var status *HTTPError
		switch {
		case errors.As(err, &status) && status.StatusCode == http.StatusForbidden:
			return Key{}, ErrRejected
		case errors.As(err, &status) && status.StatusCode >= 400 && status.StatusCode < 500:
			switch status.StatusCode {
			case http.StatusRequestTimeout, http.StatusConflict, http.StatusTooEarly, http.StatusTooManyRequests, 499:
				return Key{}, ErrCreateUnknown
			default:
				return Key{}, err
			}
		case errors.Is(err, ErrUnauthorized), errors.Is(err, ErrRejected), errors.Is(err, ErrUnsupported), errors.Is(err, ErrAddress):
			return Key{}, err
		default:
			return Key{}, ErrCreateUnknown
		}
	}
	if key.ID <= 0 || key.GroupID != id || key.Name != html.EscapeString(name) || strings.TrimSpace(key.Secret) == "" {
		return Key{}, ErrCreateUnknown
	}
	metadata := key.metadata()
	metadata.Secret = key.Secret
	return metadata, nil
}
