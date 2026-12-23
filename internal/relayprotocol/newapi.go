package relayprotocol

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"modelcheck/internal/gptmodel"
)

const (
	newAPICurrentVersion = "v1.0.0-rc.52"
	newAPILegacyVersion  = "v0.9.9-patch.4"
	newAPIRefreshCookie  = "new_api_refresh"
	newAPILegacyCookie   = "session"
	newAPIKeyPath        = "/api/token/"

	newAPIKeyEnabled   = 1
	newAPIKeyExpired   = 3
	newAPIKeyExhausted = 4
)

type newAPIRelay struct{ *relayHTTP }

type newAPIResponse[T any] struct {
	Success *bool  `json:"success"`
	Message string `json:"message"`
	Data    T      `json:"data"`
}

func (response newAPIResponse[T]) result() error {
	if response.Success == nil {
		return ErrUnavailable
	}
	if !*response.Success {
		return ErrRejected
	}
	return nil
}

type newAPIAuthData struct {
	ID                  int64  `json:"id"`
	RequireTwoFA        bool   `json:"require_2fa"`
	RequireVerification bool   `json:"require_verification"`
	FlowToken           string `json:"flow_token"`
	FlowExpiresAt       int64  `json:"expires_at"`
	Methods             []struct {
		Method    string `json:"method"`
		Available bool   `json:"available"`
	} `json:"methods"`
	AccessToken     string `json:"access_token"`
	AccessExpiresAt int64  `json:"access_expires_at"`
	User            struct {
		ID int64 `json:"id"`
	} `json:"user"`
	Session struct {
		ID string `json:"sid"`
	} `json:"session"`
}

func (relay *newAPIRelay) Login(ctx context.Context, credentials Credentials) (LoginResult, error) {
	var status newAPIResponse[*struct {
		Version           string `json:"version"`
		PasswordLogin     *bool  `json:"password_login_enabled"`
		EncryptedPassword bool   `json:"password_login_encryption_enabled"`
		Turnstile         bool   `json:"turnstile_check"`
	}]
	if _, err := relay.request(ctx, http.MethodGet, "/api/status", nil, nil, nil, nil, &status); err != nil {
		return LoginResult{}, err
	}
	if status.result() != nil || status.Data == nil {
		return LoginResult{}, ErrUnsupported
	}
	version := newAPICurrentVersion
	switch {
	case status.Data.PasswordLogin != nil:
		if !*status.Data.PasswordLogin {
			return LoginResult{}, ErrPasswordDisabled
		}
	case strings.TrimPrefix(status.Data.Version, "v") == strings.TrimPrefix(newAPILegacyVersion, "v"):
		version = newAPILegacyVersion
	default:
		return LoginResult{}, ErrUnsupported
	}

	var query url.Values
	if status.Data.Turnstile {
		if credentials.CaptchaToken == "" {
			return LoginResult{}, ErrBrowserChallenge
		}
		query = url.Values{"turnstile": {credentials.CaptchaToken}}
	}
	input := map[string]string{"username": credentials.Username}
	if status.Data.EncryptedPassword {
		keyID, encrypted, err := relay.encryptPassword(ctx, credentials.Password)
		if err != nil {
			return LoginResult{}, err
		}
		input["encryption_key_id"] = keyID
		input["password_encrypted"] = encrypted
	} else {
		input["password"] = credentials.Password
	}

	var response newAPIResponse[newAPIAuthData]
	cookies, err := relay.request(ctx, http.MethodPost, "/api/user/login", query, nil, nil, input, &response)
	if err != nil {
		return LoginResult{}, newAPILoginError(err)
	}
	if err := response.result(); err != nil {
		if version == newAPILegacyVersion && response.Message == "管理员关闭了密码登录" {
			return LoginResult{}, ErrPasswordDisabled
		}
		return LoginResult{}, err
	}
	data := response.Data
	if version == newAPILegacyVersion && data.RequireTwoFA {
		cookie := newAPICookie(cookies, newAPILegacyCookie)
		if cookie == nil {
			return LoginResult{}, ErrUnavailable
		}
		return LoginResult{
			Session:              Session{ProtocolVersion: version, Cookies: []*http.Cookie{cookie}},
			VerificationRequired: true,
		}, nil
	}
	if version == newAPICurrentVersion && data.RequireVerification {
		twoFA, passkey := false, false
		for _, method := range data.Methods {
			twoFA = twoFA || (method.Method == "2fa" && method.Available)
			passkey = passkey || (method.Method == "passkey" && method.Available)
		}
		if !twoFA {
			if passkey {
				return LoginResult{}, ErrPasskeyRequired
			}
			return LoginResult{}, ErrUnsupported
		}
		if data.FlowToken == "" || data.FlowExpiresAt <= 0 {
			return LoginResult{}, ErrUnavailable
		}
		return LoginResult{
			Session: Session{
				ProtocolVersion:   version,
				VerificationToken: data.FlowToken,
				ExpiresAt:         time.Unix(data.FlowExpiresAt, 0),
			},
			VerificationRequired: true,
		}, nil
	}
	session, err := data.session(version, cookies)
	return LoginResult{Session: session}, err
}

func (relay *newAPIRelay) encryptPassword(ctx context.Context, password string) (string, string, error) {
	var response newAPIResponse[struct {
		Enabled   bool   `json:"enabled"`
		KeyID     string `json:"kid"`
		PublicKey string `json:"public_key"`
	}]
	if _, err := relay.request(ctx, http.MethodGet, "/api/user/login/encryption-key", nil, nil, nil, nil, &response); err != nil {
		return "", "", err
	}
	if err := response.result(); err != nil {
		return "", "", err
	}
	data := response.Data
	block, rest := pem.Decode([]byte(data.PublicKey))
	if !data.Enabled || data.KeyID == "" || block == nil || block.Type != "PUBLIC KEY" || len(strings.TrimSpace(string(rest))) != 0 {
		return "", "", ErrUnavailable
	}
	parsedKey, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return "", "", ErrUnavailable
	}
	key, ok := parsedKey.(*rsa.PublicKey)
	if !ok || key.N.BitLen() < 2048 || key.N.BitLen() > 8192 {
		return "", "", ErrUnsupported
	}
	encrypted, err := newAPIEncryptPassword(key, data.KeyID, password)
	return data.KeyID, encrypted, err
}

func newAPIEncryptPassword(key *rsa.PublicKey, keyID, password string) (string, error) {
	encode := base64.StdEncoding.EncodeToString
	if len(password) <= key.Size()-2*sha256.Size-2 {
		encrypted, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, key, []byte(password), nil)
		if err != nil {
			return "", ErrUnavailable
		}
		return encode(encrypted), nil
	}

	// New API v2 wraps an AES-GCM key for passwords too long for RSA-OAEP.
	aesKey := make([]byte, 32)
	if _, err := rand.Read(aesKey); err != nil {
		return "", ErrUnavailable
	}
	block, err := aes.NewCipher(aesKey)
	if err != nil {
		return "", ErrUnavailable
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", ErrUnavailable
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", ErrUnavailable
	}
	wrappedKey, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, key, aesKey, []byte("password-v2"))
	if err != nil {
		return "", ErrUnavailable
	}
	encrypted := gcm.Seal(nil, nonce, []byte(password), []byte("password-v2:"+keyID))
	return strings.Join([]string{"v2", encode(wrappedKey), encode(nonce), encode(encrypted)}, "."), nil
}

func newAPILoginError(err error) error {
	if errors.Is(err, ErrUnauthorized) {
		return ErrRejected
	}
	return err
}

func (data newAPIAuthData) session(version string, cookies []*http.Cookie) (Session, error) {
	session := Session{ProtocolVersion: version}
	id := data.ID
	cookieName := newAPILegacyCookie
	if version == newAPICurrentVersion {
		if data.AccessToken == "" || data.Session.ID == "" || data.AccessExpiresAt <= 0 {
			return Session{}, ErrUnavailable
		}
		session.AccessToken = data.AccessToken
		session.SessionID = data.Session.ID
		session.ExpiresAt = time.Unix(data.AccessExpiresAt, 0)
		id = data.User.ID
		cookieName = newAPIRefreshCookie
	}
	cookie := newAPICookie(cookies, cookieName)
	if id <= 0 || cookie == nil {
		return Session{}, ErrUnavailable
	}
	session.AccountID = strconv.FormatInt(id, 10)
	session.UserID = session.AccountID
	session.Cookies = []*http.Cookie{cookie}
	if version == newAPILegacyVersion {
		session.ExpiresAt = cookie.Expires
		if session.ExpiresAt.IsZero() && cookie.MaxAge > 0 {
			session.ExpiresAt = time.Now().Add(time.Duration(cookie.MaxAge) * time.Second)
		}
	}
	return session, nil
}

func newAPICookie(cookies []*http.Cookie, name string) *http.Cookie {
	// A later Set-Cookie for the same name takes precedence over an earlier one.
	for i := len(cookies) - 1; i >= 0; i-- {
		cookie := cookies[i]
		if cookie == nil || cookie.Name != name {
			continue
		}
		if cookie.Value == "" || cookie.MaxAge < 0 || (!cookie.Expires.IsZero() && !cookie.Expires.After(time.Now())) {
			return nil
		}
		return cookie
	}
	return nil
}

func (relay *newAPIRelay) Verify(ctx context.Context, session *Session, code string) error {
	if session == nil || session.AccountID != "" || code == "" {
		return ErrRejected
	}
	var path string
	input := map[string]string{"code": code}
	switch session.ProtocolVersion {
	case newAPICurrentVersion:
		if session.VerificationToken == "" || !session.ExpiresAt.After(time.Now()) {
			return ErrUnauthorized
		}
		path = "/api/user/login/verify"
		input["method"] = "2fa"
		input["flow_token"] = session.VerificationToken
	case newAPILegacyVersion:
		if newAPICookie(session.Cookies, newAPILegacyCookie) == nil {
			return ErrUnauthorized
		}
		path = "/api/user/login/2fa"
	default:
		return ErrUnsupported
	}
	var response newAPIResponse[newAPIAuthData]
	cookies, err := relay.request(ctx, http.MethodPost, path, nil, nil, session.Cookies, input, &response)
	if err != nil {
		return newAPILoginError(err)
	}
	if err := response.result(); err != nil {
		if session.ProtocolVersion == newAPILegacyVersion && response.Message == "会话已过期，请重新登录" {
			return ErrUnauthorized
		}
		return err
	}
	verified, err := response.Data.session(session.ProtocolVersion, cookies)
	if err != nil {
		return err
	}
	*session = verified
	return nil
}

func (relay *newAPIRelay) Refresh(ctx context.Context, session *Session) error {
	if session == nil || session.ProtocolVersion != newAPICurrentVersion {
		return ErrUnauthorized
	}
	cookie := newAPICookie(session.Cookies, newAPIRefreshCookie)
	if cookie == nil {
		return ErrUnauthorized
	}
	headers := http.Header{}
	headers.Set("Origin", relay.origin())
	if session.SessionID != "" {
		headers.Set("X-Auth-Session", session.SessionID)
	}
	var response newAPIResponse[newAPIAuthData]
	cookies, err := relay.request(ctx, http.MethodPost, "/api/user/auth/refresh", nil, headers, []*http.Cookie{cookie}, nil, &response)
	var status *HTTPError
	if errors.As(err, &status) && status.StatusCode == http.StatusConflict && status.Code != "AUTH_SESSION_MISMATCH" {
		return ErrUnavailable
	}
	if errors.Is(err, ErrRejected) || errors.Is(err, ErrUnsupported) {
		return ErrUnauthorized
	}
	if err != nil {
		return err
	}
	if err := response.result(); err != nil {
		if errors.Is(err, ErrRejected) {
			return ErrUnauthorized
		}
		return err
	}
	refreshed, err := response.Data.session(newAPICurrentVersion, cookies)
	if err != nil {
		return err
	}
	if refreshed.AccountID != session.AccountID || refreshed.SessionID != session.SessionID {
		return ErrUnauthorized
	}
	*session = refreshed
	return nil
}

func newAPISessionAuth(session *Session) (http.Header, []*http.Cookie, error) {
	if session == nil {
		return nil, nil, ErrUnauthorized
	}
	switch session.ProtocolVersion {
	case newAPICurrentVersion:
		if session.AccessToken != "" {
			return relayBearer(session.AccessToken), nil, nil
		}
	case newAPILegacyVersion:
		cookie := newAPICookie(session.Cookies, newAPILegacyCookie)
		if session.UserID != "" && cookie != nil {
			headers := http.Header{}
			headers.Set("New-Api-User", session.UserID)
			return headers, []*http.Cookie{cookie}, nil
		}
	}
	return nil, nil, ErrUnauthorized
}

func (relay *newAPIRelay) Groups(ctx context.Context, session *Session) ([]Group, error) {
	headers, cookies, err := newAPISessionAuth(session)
	if err != nil {
		return nil, err
	}
	var response newAPIResponse[map[string]struct {
		Ratio json.RawMessage `json:"ratio"`
		Desc  string          `json:"desc"`
	}]
	if _, err := relay.request(ctx, http.MethodGet, "/api/user/self/groups", nil, headers, cookies, nil, &response); err != nil {
		return nil, err
	}
	if err := response.result(); err != nil {
		return nil, err
	}
	if response.Data == nil {
		return nil, ErrUnavailable
	}
	groups := make([]Group, 0, len(response.Data))
	for id, data := range response.Data {
		if strings.EqualFold(id, "auto") || strings.HasPrefix(strings.ToLower(id), "auto:") {
			continue
		}
		var ratio *float64
		if strings.TrimSpace(id) == "" {
			return nil, ErrUnavailable
		}
		name := data.Desc
		if strings.TrimSpace(name) == "" {
			name = id
		}
		entry := Group{ID: id, Name: name}
		entry.MultiplierMissing = json.Unmarshal(data.Ratio, &ratio) != nil || ratio == nil || *ratio < 0
		if !entry.MultiplierMissing {
			entry.Multiplier = *ratio
		}
		groups = append(groups, entry)
	}
	sort.Slice(groups, func(i, j int) bool {
		return groups[i].ID < groups[j].ID
	})
	return groups, nil
}

type newAPIKeyMetadata struct {
	UserID             int64  `json:"user_id"`
	CrossGroupRetry    bool   `json:"cross_group_retry"`
	AllowGroupSwitch   bool   `json:"allow_group_switch"`
	ID                 int64  `json:"id"`
	Name               string `json:"name"`
	Group              string `json:"group"`
	Status             int    `json:"status"`
	ExpiredTime        int64  `json:"expired_time"`
	RemainQuota        int64  `json:"remain_quota"`
	UnlimitedQuota     bool   `json:"unlimited_quota"`
	ModelLimitsEnabled bool   `json:"model_limits_enabled"`
	ModelLimits        string `json:"model_limits"`
}

func (data newAPIKeyMetadata) key(now int64) Key {
	key := Key{ID: strconv.FormatInt(data.ID, 10), Name: data.Name, GroupID: data.Group}
	switch {
	case data.Status == newAPIKeyExpired:
		key.UnavailableReason = "Key 已过期"
	case data.Status == newAPIKeyExhausted:
		key.UnavailableReason = "Key 额度已用完"
	case data.Status != newAPIKeyEnabled:
		key.UnavailableReason = "Key 未启用"
	case data.ExpiredTime != -1 && data.ExpiredTime <= now:
		key.UnavailableReason = "Key 已过期"
	case !data.UnlimitedQuota && data.RemainQuota <= 0:
		key.UnavailableReason = "Key 额度已用完"
	case data.CrossGroupRetry || data.AllowGroupSwitch:
		key.UnavailableReason = "Key 允许跨组调用"
	case data.ModelLimitsEnabled && !slices.ContainsFunc(strings.Split(data.ModelLimits, ","), gptmodel.IsText):
		key.UnavailableReason = "Key 未允许任何模型"
	default:
		key.Usable = true
	}
	return key
}

func (relay *newAPIRelay) Keys(ctx context.Context, session *Session, groupID string) ([]Key, error) {
	headers, cookies, err := newAPISessionAuth(session)
	if err != nil {
		return nil, err
	}
	const pageSize = 100
	keys := make([]Key, 0)
	seen := make(map[int64]struct{})
	now := time.Now().Unix()
	reportedTotal := 0
	for page := 1; page <= 1000; page++ {
		query := url.Values{"p": {strconv.Itoa(page)}, "page_size": {strconv.Itoa(pageSize)}}
		var response newAPIResponse[struct {
			Page     int                 `json:"page"`
			PageSize int                 `json:"page_size"`
			Total    int                 `json:"total"`
			Items    []newAPIKeyMetadata `json:"items"`
		}]
		if _, err := relay.request(ctx, http.MethodGet, newAPIKeyPath, query, headers, cookies, nil, &response); err != nil {
			return nil, err
		}
		if err := response.result(); err != nil {
			return nil, err
		}
		data := response.Data
		if data.Page != page || data.PageSize != pageSize || data.Items == nil || len(data.Items) > pageSize || data.Total < 0 {
			return nil, ErrUnavailable
		}
		// Both releases can report zero when the separate count query fails.
		if data.Total > 0 {
			if reportedTotal > 0 && reportedTotal != data.Total {
				return nil, ErrUnavailable
			}
			reportedTotal = data.Total
		}
		for _, item := range data.Items {
			if item.ID <= 0 || item.UserID != 0 && session.UserID != "" && strconv.FormatInt(item.UserID, 10) != session.UserID {
				return nil, ErrUnavailable
			}
			if _, exists := seen[item.ID]; exists {
				return nil, ErrUnavailable
			}
			seen[item.ID] = struct{}{}
			if groupID == "" || item.Group == groupID {
				keys = append(keys, item.key(now))
			}
		}
		if len(data.Items) < pageSize {
			if reportedTotal > 0 && reportedTotal != len(seen) {
				return nil, ErrUnavailable
			}
			return keys, nil
		}
	}
	return nil, ErrUnavailable
}

func (relay *newAPIRelay) Reveal(ctx context.Context, session *Session, groupID, keyID string) (string, error) {
	id, err := strconv.ParseInt(keyID, 10, 64)
	if err != nil || id <= 0 || groupID == "" || groupID == "auto" {
		return "", ErrRejected
	}
	headers, cookies, err := newAPISessionAuth(session)
	if err != nil {
		return "", err
	}
	path := newAPIKeyPath + strconv.FormatInt(id, 10)
	var details newAPIResponse[struct {
		newAPIKeyMetadata
		Key string `json:"key"`
	}]
	if _, err := relay.request(ctx, http.MethodGet, path, nil, headers, cookies, nil, &details); err != nil {
		return "", err
	}
	if err := details.result(); err != nil {
		return "", err
	}
	metadata := details.Data.newAPIKeyMetadata
	if metadata.UserID != 0 && session.UserID != "" && strconv.FormatInt(metadata.UserID, 10) != session.UserID || metadata.ID != id || metadata.Group != groupID || !IsDedicatedKey(metadata.Name) ||
		!metadata.key(time.Now().Unix()).Usable {
		return "", ErrRejected
	}
	secret := details.Data.Key
	if session.ProtocolVersion == newAPICurrentVersion {
		var response newAPIResponse[struct {
			Key string `json:"key"`
		}]
		if _, err := relay.request(ctx, http.MethodPost, path+"/key", nil, headers, cookies, nil, &response); err != nil {
			return "", err
		}
		if err := response.result(); err != nil {
			return "", err
		}
		secret = response.Data.Key
	}
	if secret == "" || strings.ContainsAny(secret, "* \t\r\n") {
		return "", ErrUnavailable
	}
	if !strings.HasPrefix(secret, "sk-") {
		secret = "sk-" + secret
	}
	return secret, nil
}

func (relay *newAPIRelay) Create(ctx context.Context, session *Session, groupID, name, _ string) (Key, error) {
	if groupID == "" || groupID == "auto" || name == "" {
		return Key{}, ErrRejected
	}
	headers, cookies, err := newAPISessionAuth(session)
	if err != nil {
		return Key{}, err
	}
	input := map[string]any{
		"name":                   name,
		"group":                  groupID,
		"expired_time":           -1,
		"unlimited_quota":        true,
		"allow_user_quota_query": false,
	}
	var response newAPIResponse[json.RawMessage]
	if _, err := relay.request(ctx, http.MethodPost, newAPIKeyPath, nil, headers, cookies, input, &response); err != nil {
		if errors.Is(err, ErrAddress) {
			return Key{}, err
		}
		var status *HTTPError
		if errors.As(err, &status) && status.StatusCode >= 400 && status.StatusCode < 500 {
			switch status.StatusCode {
			case http.StatusTooManyRequests:
				return Key{}, errors.Join(ErrCreateUnknown, err)
			case http.StatusRequestTimeout, http.StatusConflict, http.StatusTooEarly:
				return Key{}, ErrCreateUnknown
			default:
				return Key{}, err
			}
		}
		return Key{}, ErrCreateUnknown
	}
	if err := response.result(); err != nil {
		if errors.Is(err, ErrRejected) {
			return Key{}, err
		}
		return Key{}, ErrCreateUnknown
	}
	return Key{Name: name, GroupID: groupID}, nil
}
