package relayprotocol

import (
	"context"
	"errors"
	"html"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type sub2APIRelay struct{ *relayHTTP }

func sub2APIRequestData[T any](ctx context.Context, r sub2APIRelay, method, path string, query url.Values, headers http.Header, input any, output *T) error {
	response := struct {
		Code   *int   `json:"code"`
		Reason string `json:"reason"`
		Data   *T     `json:"data"`
	}{}
	if _, err := r.request(ctx, method, path, query, headers, nil, input, &response); err != nil {
		return err
	}
	if response.Code == nil {
		return ErrUnavailable
	}
	if *response.Code != 0 {
		if *response.Code >= 400 && *response.Code <= 599 {
			return &HTTPError{StatusCode: *response.Code, Reason: response.Reason}
		}
		return ErrRejected
	}
	if response.Data == nil {
		return ErrUnavailable
	}
	*output = *response.Data
	return nil
}

type sub2APIAuth struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	Requires2FA  bool   `json:"requires_2fa"`
	TempToken    string `json:"temp_token"`
	User         struct {
		ID int64 `json:"id"`
	} `json:"user"`
}

func (auth sub2APIAuth) setTokens(session *Session) error {
	const maxExpiresIn = (1<<63 - 1) / int64(time.Second)
	if auth.AccessToken == "" || auth.ExpiresIn < 0 || auth.ExpiresIn > maxExpiresIn {
		return ErrUnavailable
	}
	session.AccessToken = auth.AccessToken
	session.RefreshToken = auth.RefreshToken
	session.VerificationToken = ""
	session.ExpiresAt = time.Time{}
	if auth.ExpiresIn > 0 {
		session.ExpiresAt = time.Now().Add(time.Duration(auth.ExpiresIn) * time.Second)
	}
	return nil
}

func (auth sub2APIAuth) session() (Session, error) {
	if auth.User.ID <= 0 {
		return Session{}, ErrUnavailable
	}
	userID := strconv.FormatInt(auth.User.ID, 10)
	session := Session{AccountID: userID, UserID: userID}
	if err := auth.setTokens(&session); err != nil {
		return Session{}, err
	}
	return session, nil
}

func sub2APILoginError(err error) error {
	var status *HTTPError
	if errors.As(err, &status) {
		switch status.Reason {
		case "TURNSTILE_VERIFICATION_FAILED", "ALIYUN_CAPTCHA_VERIFICATION_FAILED", "TENCENT_CAPTCHA_VERIFICATION_FAILED":
			return ErrBrowserChallenge
		}
	}
	if errors.Is(err, ErrUnauthorized) {
		return ErrRejected
	}
	return err
}

func (r sub2APIRelay) Login(ctx context.Context, credentials Credentials) (LoginResult, error) {
	input := struct {
		Email          string `json:"email"`
		Password       string `json:"password"`
		TurnstileToken string `json:"turnstile_token,omitempty"`
		TencentTicket  string `json:"tencent_captcha_ticket,omitempty"`
		TencentRandstr string `json:"tencent_captcha_randstr,omitempty"`
	}{
		Email:          credentials.Username,
		Password:       credentials.Password,
		TurnstileToken: credentials.CaptchaToken,
		TencentTicket:  credentials.CaptchaTicket,
		TencentRandstr: credentials.CaptchaRandstr,
	}
	var auth sub2APIAuth
	if err := sub2APIRequestData(ctx, r, http.MethodPost, "/api/v1/auth/login", nil, nil, input, &auth); err != nil {
		return LoginResult{}, sub2APILoginError(err)
	}
	if auth.Requires2FA {
		if auth.TempToken == "" {
			return LoginResult{}, ErrUnavailable
		}
		return LoginResult{
			Session:              Session{VerificationToken: auth.TempToken},
			VerificationRequired: true,
		}, nil
	}
	session, err := auth.session()
	return LoginResult{Session: session}, err
}

func (r sub2APIRelay) Verify(ctx context.Context, session *Session, code string) error {
	if session == nil || session.VerificationToken == "" || len(code) != 6 || strings.Trim(code, "0123456789") != "" {
		return ErrRejected
	}
	input := struct {
		TempToken string `json:"temp_token"`
		TOTPCode  string `json:"totp_code"`
	}{TempToken: session.VerificationToken, TOTPCode: code}
	var auth sub2APIAuth
	if err := sub2APIRequestData(ctx, r, http.MethodPost, "/api/v1/auth/login/2fa", nil, nil, input, &auth); err != nil {
		return sub2APILoginError(err)
	}
	verified, err := auth.session()
	if err != nil {
		return err
	}
	*session = verified
	return nil
}

func (r sub2APIRelay) Refresh(ctx context.Context, session *Session) error {
	if session == nil || session.RefreshToken == "" {
		return ErrUnauthorized
	}
	input := struct {
		RefreshToken string `json:"refresh_token"`
	}{RefreshToken: session.RefreshToken}
	var auth sub2APIAuth
	if err := sub2APIRequestData(ctx, r, http.MethodPost, "/api/v1/auth/refresh", nil, nil, input, &auth); err != nil {
		var status *HTTPError
		if errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrUnsupported) ||
			(errors.As(err, &status) && status.StatusCode == http.StatusBadRequest) {
			return ErrUnauthorized
		}
		return err
	}
	if auth.RefreshToken == "" {
		return ErrUnauthorized
	}
	return auth.setTokens(session)
}

type sub2APIGroup struct {
	ID             int64    `json:"id"`
	Name           string   `json:"name"`
	Platform       string   `json:"platform"`
	RateMultiplier *float64 `json:"rate_multiplier"`
}

func (group sub2APIGroup) catalogEntry() Group {
	entry := Group{ID: strconv.FormatInt(group.ID, 10), Name: strings.TrimSpace(group.Name), Ineligible: !group.supportsGPT()}
	entry.MultiplierMissing = group.RateMultiplier == nil || *group.RateMultiplier < 0
	if !entry.MultiplierMissing {
		entry.Multiplier = *group.RateMultiplier
	}
	return entry
}

func (group sub2APIGroup) supportsGPT() bool {
	if platform := strings.TrimSpace(group.Platform); platform != "" {
		return strings.EqualFold(platform, "openai")
	}
	return true
}

func (r sub2APIRelay) Groups(ctx context.Context, session *Session) ([]Group, error) {
	if session == nil || session.AccessToken == "" {
		return nil, ErrUnauthorized
	}
	headers := relayBearer(session.AccessToken)
	var data []sub2APIGroup
	if err := sub2APIRequestData(ctx, r, http.MethodGet, "/api/v1/groups/available", nil, headers, nil, &data); err != nil {
		return nil, err
	}
	groups := make([]Group, 0, len(data))
	if len(data) == 0 {
		return groups, nil
	}
	var userRates map[int64]*float64
	if err := sub2APIRequestData(ctx, r, http.MethodGet, "/api/v1/groups/rates", nil, headers, nil, &userRates); err != nil {
		return nil, err
	}
	for _, group := range data {
		if group.ID <= 0 || strings.TrimSpace(group.Name) == "" {
			return nil, ErrUnavailable
		}
		if rate := userRates[group.ID]; rate != nil {
			group.RateMultiplier = rate
		}
		groups = append(groups, group.catalogEntry())
	}
	return groups, nil
}

type sub2APIKey struct {
	ID        int64      `json:"id"`
	Name      string     `json:"name"`
	GroupID   int64      `json:"group_id"`
	Status    string     `json:"status"`
	Quota     float64    `json:"quota"`
	QuotaUsed float64    `json:"quota_used"`
	ExpiresAt *time.Time `json:"expires_at"`
}

func (key sub2APIKey) metadata() Key {
	reason := key.unavailableReason()
	metadata := Key{
		ID:                strconv.FormatInt(key.ID, 10),
		Name:              key.Name,
		Usable:            reason == "",
		UnavailableReason: reason,
	}
	if key.GroupID > 0 {
		metadata.GroupID = strconv.FormatInt(key.GroupID, 10)
	}
	return metadata
}

func (key sub2APIKey) unavailableReason() string {
	switch {
	case key.Status == "disabled":
		return "Key 已停用。"
	case key.Status == "expired" || (key.ExpiresAt != nil && !time.Now().Before(*key.ExpiresAt)):
		return "Key 已过期。"
	case key.Status == "quota_exhausted" || (key.Quota > 0 && key.QuotaUsed >= key.Quota):
		return "Key 配额已用尽。"
	case key.Status != "active":
		return "Key 状态不可用。"
	default:
		return ""
	}
}

func (r sub2APIRelay) Keys(ctx context.Context, session *Session, groupID string) ([]Key, error) {
	if session == nil || session.AccessToken == "" {
		return nil, ErrUnauthorized
	}
	var id int64
	query := url.Values{"page_size": {"100"}}
	if groupID != "" {
		var err error
		id, err = strconv.ParseInt(groupID, 10, 64)
		if err != nil || id <= 0 {
			return nil, ErrRejected
		}
		query.Set("group_id", strconv.FormatInt(id, 10))
	}
	headers := relayBearer(session.AccessToken)
	keys := []Key{}
	seen := make(map[int64]bool)
	var expectedTotal, read int64
	const maxPages = 1000
	for page := 1; ; page++ {
		query.Set("page", strconv.Itoa(page))
		var data struct {
			Items []sub2APIKey `json:"items"`
			Total *int64       `json:"total"`
			Page  int          `json:"page"`
			Pages int          `json:"pages"`
		}
		if err := sub2APIRequestData(ctx, r, http.MethodGet, "/api/v1/keys", query, headers, nil, &data); err != nil {
			return nil, err
		}
		if data.Page != page || data.Pages < page || data.Pages > maxPages || data.Items == nil || data.Total == nil ||
			(data.Pages > page && len(data.Items) == 0) {
			return nil, ErrUnavailable
		}
		if page == 1 {
			expectedTotal = *data.Total
		}
		read += int64(len(data.Items))
		if *data.Total != expectedTotal || read > expectedTotal {
			return nil, ErrUnavailable
		}
		for _, key := range data.Items {
			if key.ID <= 0 || seen[key.ID] {
				return nil, ErrUnavailable
			}
			seen[key.ID] = true
			if id == 0 || key.GroupID == id {
				keys = append(keys, key.metadata())
			}
		}
		if data.Pages == page {
			if read != expectedTotal {
				return nil, ErrUnavailable
			}
			return keys, nil
		}
	}
}

func (r sub2APIRelay) Reveal(ctx context.Context, session *Session, groupID, keyID string) (string, error) {
	if session == nil || session.AccessToken == "" {
		return "", ErrUnauthorized
	}
	wantGroupID, err := strconv.ParseInt(groupID, 10, 64)
	if err != nil || wantGroupID <= 0 {
		return "", ErrRejected
	}
	id, err := strconv.ParseInt(keyID, 10, 64)
	if err != nil || id <= 0 {
		return "", ErrRejected
	}
	var key struct {
		sub2APIKey
		Secret string `json:"key"`
	}
	path := "/api/v1/keys/" + strconv.FormatInt(id, 10)
	if err := sub2APIRequestData(ctx, r, http.MethodGet, path, nil, relayBearer(session.AccessToken), nil, &key); err != nil {
		return "", err
	}
	if key.ID != id || key.GroupID != wantGroupID || !IsDedicatedKey(key.Name) ||
		key.Secret == "" || key.unavailableReason() != "" {
		return "", ErrRejected
	}
	return key.Secret, nil
}

func (r sub2APIRelay) Create(ctx context.Context, session *Session, groupID, name, idempotencyKey string) (Key, error) {
	if session == nil || session.AccessToken == "" {
		return Key{}, ErrUnauthorized
	}
	id, err := strconv.ParseInt(groupID, 10, 64)
	if err != nil || id <= 0 || name == "" || strings.TrimSpace(idempotencyKey) == "" {
		return Key{}, ErrRejected
	}
	input := struct {
		Name    string `json:"name"`
		GroupID int64  `json:"group_id"`
	}{Name: name, GroupID: id}
	headers := relayBearer(session.AccessToken)
	headers.Set("Idempotency-Key", idempotencyKey)
	var key sub2APIKey
	if err := sub2APIRequestData(ctx, r, http.MethodPost, "/api/v1/keys", nil, headers, input, &key); err != nil {
		if errors.Is(err, ErrAddress) {
			return Key{}, err
		}
		var status *HTTPError
		if errors.As(err, &status) && status.StatusCode >= 400 && status.StatusCode < 500 {
			switch status.StatusCode {
			case http.StatusRequestTimeout, http.StatusConflict, http.StatusTooEarly, http.StatusTooManyRequests, 499:
				return Key{}, ErrCreateUnknown
			case http.StatusForbidden:
				return Key{}, ErrRejected
			default:
				return Key{}, err
			}
		}
		return Key{}, ErrCreateUnknown
	}
	if key.ID <= 0 || key.GroupID != id || key.Name != html.EscapeString(name) {
		return Key{}, ErrCreateUnknown
	}
	return key.metadata(), nil
}
