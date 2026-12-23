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
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func mockNewAPIRelay(t *testing.T, handler http.HandlerFunc) (*newAPIRelay, string) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	base, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	return &newAPIRelay{relayHTTP: &relayHTTP{base: base, client: server.Client()}}, server.URL
}

func TestNewAPICurrentProtocol(t *testing.T) {
	ctx := context.Background()
	future := time.Now().Add(time.Hour).Unix()
	relay, origin := mockNewAPIRelay(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/status":
			fmt.Fprint(w, `{"success":true,"data":{"version":"v1.0.0-rc.52","password_login_enabled":true}}`)
		case "POST /api/user/login":
			var body map[string]string
			if json.NewDecoder(r.Body).Decode(&body) != nil || body["username"] != "demo" || body["password"] != "password" {
				t.Error("unexpected primary credentials")
			}
			fmt.Fprintf(w, `{"success":true,"data":{"require_verification":true,"flow_token":"pending","expires_at":%d,"methods":[{"method":"2fa","available":true},{"method":"passkey","available":true}]}}`, future)
		case "POST /api/user/login/verify":
			var body map[string]string
			if json.NewDecoder(r.Body).Decode(&body) != nil || body["flow_token"] != "pending" || body["method"] != "2fa" || body["code"] != "012345" {
				t.Error("unexpected verification request")
			}
			http.SetCookie(w, &http.Cookie{Name: "new_api_refresh", Value: "refresh-one", Path: "/api/user/auth", HttpOnly: true})
			http.SetCookie(w, &http.Cookie{Name: "new_api_has_session", Value: "1", Path: "/"})
			fmt.Fprintf(w, `{"success":true,"data":{"access_token":"access-one","access_expires_at":%d,"session":{"sid":"sid"},"user":{"id":17}}}`, future)
		case "POST /api/user/auth/refresh":
			cookie, err := r.Cookie("new_api_refresh")
			if err != nil || cookie.Value != "refresh-one" || r.Header.Get("Origin") != "http://"+r.Host || r.Header.Get("X-Auth-Session") != "sid" || len(r.Cookies()) != 1 {
				t.Error("unexpected refresh headers")
			}
			http.SetCookie(w, &http.Cookie{Name: "new_api_refresh", Value: "refresh-two", Path: "/api/user/auth", HttpOnly: true})
			fmt.Fprintf(w, `{"success":true,"data":{"access_token":"access-two","access_expires_at":%d,"session":{"sid":"sid"},"user":{"id":17}}}`, future+30)
		case "GET /api/user/self/groups":
			if r.Header.Get("Authorization") != "Bearer access-two" || r.Header.Get("New-Api-User") != "" || len(r.Cookies()) != 0 {
				t.Error("unexpected group authentication")
			}
			fmt.Fprint(w, `{"success":true,"data":{"low":{"ratio":0.5,"desc":"低倍率"},"daily":{"ratio":1.12345678,"desc":""},"claude":{"ratio":1,"desc":"Claude"},"mixed":{"ratio":1,"desc":"其他通用模型"},"auto":{"ratio":"auto","desc":"自动选择"}}}`)
		case "GET /api/user/models":
			if r.Header.Get("Authorization") != "Bearer access-two" {
				t.Error("unexpected model-list authentication")
			}
			switch group := r.URL.Query().Get("group"); group {
			case "low", "daily":
				fmt.Fprint(w, `{"success":true,"data":["gpt-5"]}`)
			case "mixed":
				fmt.Fprint(w, `{"success":true,"data":["gemini-3"]}`)
			default:
				t.Errorf("unexpected model-list group %q", group)
				w.WriteHeader(http.StatusNotFound)
			}
		case "GET /api/token/":
			if r.Header.Get("Authorization") != "Bearer access-two" || r.URL.Query().Get("page_size") != "100" {
				t.Error("unexpected list request")
			}
			items := make([]map[string]any, 0)
			switch r.URL.Query().Get("p") {
			case "1":
				for id := 105; id > 5; id-- {
					items = append(items, map[string]any{"id": id, "group": "daily", "name": "ignored"})
				}
			case "2":
				items = append(items,
					map[string]any{"id": 5, "group": "low", "name": "model-check-1", "status": 1, "expired_time": -1, "unlimited_quota": true, "key": "ignored"},
					map[string]any{"id": 4, "group": "low", "name": "model-check-2", "status": 1, "expired_time": 1, "unlimited_quota": true},
					map[string]any{"id": 3, "group": "low", "name": "model-check-3", "status": 1, "expired_time": -1, "remain_quota": 0},
					map[string]any{"id": 2, "group": "low", "name": "model-check-4", "status": 2, "expired_time": -1, "unlimited_quota": true},
					map[string]any{"id": 1, "group": "low", "name": "model-check-5", "status": 1, "expired_time": -1, "unlimited_quota": true, "model_limits_enabled": true},
				)
			default:
				t.Error("unexpected list page")
			}
			json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{
				"items": items, "page": json.Number(r.URL.Query().Get("p")), "page_size": 100, "total": 105,
			}})
		case "GET /api/token/5":
			if r.Header.Get("Authorization") != "Bearer access-two" {
				t.Error("unexpected detail authentication")
			}
			fmt.Fprint(w, `{"success":true,"data":{"id":5,"name":"model-check-1","group":"low","status":1,"expired_time":-1,"unlimited_quota":true,"key":"full*****key"}}`)
		case "POST /api/token/5/key":
			body, err := io.ReadAll(r.Body)
			if err != nil || len(body) != 0 || r.Header.Get("Authorization") != "Bearer access-two" {
				t.Error("unexpected reveal request")
			}
			fmt.Fprint(w, `{"success":true,"data":{"key":"full-key"}}`)
		case "POST /api/token/":
			var body struct {
				Name           string `json:"name"`
				Group          string `json:"group"`
				ExpiredTime    int64  `json:"expired_time"`
				Unlimited      bool   `json:"unlimited_quota"`
				AllowUserQuota *bool  `json:"allow_user_quota_query"`
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.Name != "model-check" || body.Group != "daily" ||
				body.ExpiredTime != -1 || !body.Unlimited || body.AllowUserQuota == nil || *body.AllowUserQuota ||
				r.Header.Get("Idempotency-Key") != "" || r.Header.Get("Authorization") != "Bearer access-two" {
				t.Error("unexpected creation request")
			}
			fmt.Fprint(w, `{"success":true,"message":""}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	login, err := relay.Login(ctx, Credentials{Username: "demo", Password: "password"})
	if err != nil || !login.VerificationRequired || login.Session.AccountID != "" {
		t.Fatalf("expected a verification flow, error = %v", err)
	}
	session := &login.Session
	if err := relay.Verify(ctx, session, "012345"); err != nil || session.ProtocolVersion != newAPICurrentVersion ||
		session.AccountID != "17" || session.AccessToken != "access-one" || len(session.Cookies) != 1 ||
		session.VerificationToken != "" || relay.origin() != origin {
		t.Fatalf("verification did not establish the expected session, error = %v", err)
	}
	if err := relay.Refresh(ctx, session); err != nil || session.AccessToken != "access-two" ||
		session.Cookies[0].Value != "refresh-two" || session.ExpiresAt.Unix() != future+30 {
		t.Fatalf("refresh did not rotate the session, error = %v", err)
	}
	groups, err := relay.Groups(ctx, session)
	if err != nil || len(groups) != 4 || groups[0] != (Group{ID: "claude", Name: "Claude", Multiplier: 1}) ||
		groups[1] != (Group{ID: "daily", Name: "daily", Multiplier: 1.12345678}) ||
		groups[2] != (Group{ID: "low", Name: "低倍率", Multiplier: 0.5}) || groups[3] != (Group{ID: "mixed", Name: "其他通用模型", Multiplier: 1}) {
		t.Fatalf("unexpected groups %#v, error = %v", groups, err)
	}
	keys, err := relay.Keys(ctx, session, "low")
	if err != nil || len(keys) != 5 || !keys[0].Usable || keys[0].ID != "5" || keys[0].GroupID != "low" {
		t.Fatalf("unexpected paginated results %#v, error = %v", keys, err)
	}
	for i, reason := range []string{"Key 已过期", "Key 额度已用完", "Key 未启用", "Key 未允许任何模型"} {
		if keys[i+1].Usable || keys[i+1].UnavailableReason != reason {
			t.Errorf("wrong availability for key %s", keys[i+1].ID)
		}
	}
	if key, err := relay.Reveal(ctx, session, "low", "5"); err != nil || key != "sk-full-key" {
		t.Fatalf("reveal did not return the inference credential, error = %v", err)
	}
	if key, err := relay.Reveal(ctx, session, "daily", "5"); !errors.Is(err, ErrRejected) || key != "" {
		t.Fatalf("reveal accepted a key from a different group, error = %v", err)
	}
	if created, err := relay.Create(ctx, session, "daily", "model-check", "unused"); err != nil ||
		created != (Key{Name: "model-check", GroupID: "daily"}) {
		t.Fatalf("unexpected creation result %#v, error = %v", created, err)
	}
}

func TestNewAPILegacyProtocol(t *testing.T) {
	ctx := context.Background()
	relay, _ := mockNewAPIRelay(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/status":
			fmt.Fprint(w, `{"success":true,"data":{"version":"v0.9.9-patch.4"}}`)
		case "POST /api/user/login":
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "pending", MaxAge: 600})
			fmt.Fprint(w, `{"success":true,"data":{"require_2fa":true}}`)
		case "POST /api/user/login/2fa":
			cookie, err := r.Cookie("session")
			var body map[string]string
			if err != nil || cookie.Value != "pending" || json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 1 || body["code"] != "012345" {
				t.Error("unexpected legacy verification request")
			}
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "previous"})
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "authenticated", MaxAge: 600})
			fmt.Fprint(w, `{"success":true,"data":{"id":11}}`)
		default:
			cookie, err := r.Cookie("session")
			if err != nil || cookie.Value != "authenticated" || r.Header.Get("New-Api-User") != "11" || r.Header.Get("Authorization") != "" {
				t.Error("unexpected legacy authentication")
			}
			switch r.Method + " " + r.URL.Path {
			case "GET /api/user/self/groups":
				fmt.Fprint(w, `{"success":true,"data":{"default":{"ratio":1,"desc":"OpenAI 默认"},"unknown":{"ratio":2,"desc":"通用"},"auto":{"ratio":"自动"}}}`)
			case "GET /api/token/":
				fmt.Fprint(w, `{"success":true,"data":{"page":1,"page_size":100,"total":1,"items":[{"id":19,"name":"model-check-k7p4x9","group":"default","status":1,"expired_time":-1,"unlimited_quota":true,"key":"legacy-secret"}]}}`)
			case "GET /api/token/19":
				fmt.Fprint(w, `{"success":true,"data":{"id":19,"name":"model-check-k7p4x9","group":"default","status":1,"expired_time":-1,"unlimited_quota":true,"key":"legacy-secret"}}`)
			case "POST /api/token/":
				fmt.Fprint(w, `{"success":true,"message":""}`)
			default:
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
		}
	})
	login, err := relay.Login(ctx, Credentials{Username: "demo", Password: "password"})
	if err != nil || !login.VerificationRequired {
		t.Fatalf("expected legacy verification, error = %v", err)
	}
	session := &login.Session
	if err := relay.Verify(ctx, session, "012345"); err != nil || session.ProtocolVersion != newAPILegacyVersion ||
		session.AccountID != "11" || session.ExpiresAt.IsZero() {
		t.Fatalf("verification did not establish the expected legacy session, error = %v", err)
	}
	if err := relay.Refresh(ctx, session); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("legacy refresh error = %v", err)
	}
	if groups, err := relay.Groups(ctx, session); err != nil || len(groups) != 2 || groups[0].ID != "default" || groups[1].ID != "unknown" {
		t.Fatalf("legacy groups = %#v, error = %v", groups, err)
	}
	if keys, err := relay.Keys(ctx, session, "default"); err != nil || len(keys) != 1 ||
		keys[0] != (Key{ID: "19", Name: "model-check-k7p4x9", GroupID: "default", Usable: true}) {
		t.Fatalf("legacy key metadata = %#v, error = %v", keys, err)
	}
	if keys, err := relay.Keys(ctx, session, ""); err != nil || len(keys) != 1 || keys[0].GroupID != "default" {
		t.Fatalf("account-wide legacy key metadata = %#v, error = %v", keys, err)
	}
	if key, err := relay.Reveal(ctx, session, "default", "19"); err != nil || key != "sk-legacy-secret" {
		t.Fatalf("legacy reveal failed, error = %v", err)
	}
	if _, err := relay.Create(ctx, session, "default", "model-check", ""); err != nil {
		t.Fatalf("legacy creation failed, error = %v", err)
	}
}

func TestNewAPIEncryptedPassword(t *testing.T) {
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&privateKey.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	publicKey := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	for _, example := range []struct{ name, password string }{
		{"RSA", "short"},
		{"hybrid", strings.Repeat("密", 90)},
	} {
		t.Run(example.name, func(t *testing.T) {
			relay, _ := mockNewAPIRelay(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /api/status":
					fmt.Fprint(w, `{"success":true,"data":{"version":"v1.0.0-rc.52","password_login_enabled":true,"password_login_encryption_enabled":true}}`)
				case "GET /api/user/login/encryption-key":
					json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{
						"enabled": true, "kid": "test-key", "public_key": publicKey,
					}})
				case "POST /api/user/login":
					var body map[string]string
					if json.NewDecoder(r.Body).Decode(&body) != nil || body["username"] != "demo" || body["encryption_key_id"] != "test-key" {
						t.Error("unexpected encrypted login payload")
					}
					if _, hasPassword := body["password"]; hasPassword {
						t.Error("login sent a plaintext password")
					}
					if plain, err := decryptNewAPITestPassword(privateKey, body["password_encrypted"]); err != nil || string(plain) != example.password {
						t.Error("password encryption did not match the upstream format")
					}
					http.SetCookie(w, &http.Cookie{Name: "new_api_refresh", Value: "refresh"})
					fmt.Fprintf(w, `{"success":true,"data":{"access_token":"access","access_expires_at":%d,"session":{"sid":"s"},"user":{"id":2}}}`, time.Now().Add(time.Hour).Unix())
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			})
			login, err := relay.Login(context.Background(), Credentials{Username: "demo", Password: example.password})
			if err != nil || login.VerificationRequired || login.Session.AccountID != "2" {
				t.Fatalf("encrypted login failed, error = %v", err)
			}
		})
	}
}

func decryptNewAPITestPassword(privateKey *rsa.PrivateKey, payload string) ([]byte, error) {
	decode := base64.StdEncoding.Strict().DecodeString
	if !strings.HasPrefix(payload, "v2.") {
		encrypted, err := decode(payload)
		if err != nil {
			return nil, err
		}
		return rsa.DecryptOAEP(sha256.New(), rand.Reader, privateKey, encrypted, nil)
	}
	pieces := strings.Split(payload, ".")
	if len(pieces) != 4 {
		return nil, errors.New("invalid hybrid envelope")
	}
	wrappedKey, err := decode(pieces[1])
	if err != nil {
		return nil, err
	}
	key, err := rsa.DecryptOAEP(sha256.New(), rand.Reader, privateKey, wrappedKey, []byte("password-v2"))
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce, err := decode(pieces[2])
	if err != nil || len(nonce) != gcm.NonceSize() {
		return nil, errors.New("invalid hybrid nonce")
	}
	encrypted, err := decode(pieces[3])
	if err != nil {
		return nil, err
	}
	return gcm.Open(nil, nonce, encrypted, []byte("password-v2:test-key"))
}

func TestNewAPILoginRestrictions(t *testing.T) {
	for _, example := range []struct {
		name, status, login string
		want                error
	}{
		{"passkey", `"password_login_enabled":true`, `{"success":true,"data":{"require_verification":true,"methods":[{"method":"2fa","available":false},{"method":"passkey","available":true}]}}`, ErrPasskeyRequired},
		{"browser", `"password_login_enabled":true,"turnstile_check":true`, "", ErrBrowserChallenge},
		{"password disabled", `"password_login_enabled":false`, "", ErrPasswordDisabled},
		{"credential rejection", `"password_login_enabled":true`, `{"success":false,"message":"hidden upstream detail"}`, ErrRejected},
	} {
		t.Run(example.name, func(t *testing.T) {
			relay, _ := mockNewAPIRelay(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /api/status":
					fmt.Fprintf(w, `{"success":true,"data":{"version":"v1.0.0-rc.52",%s}}`, example.status)
				case "POST /api/user/login":
					if example.login == "" {
						t.Error("credentials sent despite a site authentication restriction")
					}
					fmt.Fprint(w, example.login)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			})
			_, err := relay.Login(context.Background(), Credentials{Username: "demo", Password: "password"})
			if !errors.Is(err, example.want) || strings.Contains(err.Error(), "hidden upstream detail") {
				t.Fatalf("login error = %v, want %v", err, example.want)
			}
		})
	}
}

func TestNewAPICreateUncertainty(t *testing.T) {
	for _, example := range []struct {
		name, body string
		status     int
		want       error
	}{
		{"business rejection", `{"success":false,"message":"hidden upstream detail"}`, http.StatusOK, ErrRejected},
		{"malformed reply", "not-json", http.StatusOK, ErrCreateUnknown},
		{"missing result", `{"message":"hidden upstream detail"}`, http.StatusOK, ErrCreateUnknown},
		{"gateway timeout", "", http.StatusGatewayTimeout, ErrCreateUnknown},
		{"conflict", "", http.StatusConflict, ErrCreateUnknown},
		{"authorization rejection", "", http.StatusUnauthorized, ErrUnauthorized},
	} {
		t.Run(example.name, func(t *testing.T) {
			relay, _ := mockNewAPIRelay(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/api/token/" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(example.status)
				fmt.Fprint(w, example.body)
			})
			session := &Session{ProtocolVersion: newAPICurrentVersion, AccessToken: "access"}
			_, err := relay.Create(context.Background(), session, "default", "model-check", "")
			if !errors.Is(err, example.want) || strings.Contains(err.Error(), "hidden upstream detail") {
				t.Fatalf("creation error = %v, want %v", err, example.want)
			}
		})
	}
}

func TestNewAPIRefreshErrors(t *testing.T) {
	for _, example := range []struct {
		name, code string
		status     int
		want       error
	}{
		{"expired", "AUTH_UNAUTHORIZED", http.StatusUnauthorized, ErrUnauthorized},
		{"mismatch", "AUTH_SESSION_MISMATCH", http.StatusConflict, ErrUnauthorized},
		{"race", "AUTH_REFRESH_RACE", http.StatusConflict, ErrUnavailable},
		{"upstream failure", "AUTH_INTERNAL_ERROR", http.StatusInternalServerError, ErrUnavailable},
	} {
		t.Run(example.name, func(t *testing.T) {
			relay, _ := mockNewAPIRelay(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(example.status)
				fmt.Fprintf(w, `{"success":false,"code":%q,"message":"hidden upstream detail"}`, example.code)
			})
			session := &Session{
				ProtocolVersion: newAPICurrentVersion, AccessToken: "access", SessionID: "sid",
				Cookies: []*http.Cookie{{Name: "new_api_refresh", Value: "refresh"}},
			}
			if err := relay.Refresh(context.Background(), session); !errors.Is(err, example.want) || strings.Contains(err.Error(), "hidden upstream detail") {
				t.Fatalf("refresh error = %v, want %v", err, example.want)
			}
			if session.AccessToken != "access" || session.Cookies[0].Value != "refresh" {
				t.Fatal("failed refresh modified the session")
			}
		})
	}
}

func TestNewAPIRejectsIncompleteKeyPagination(t *testing.T) {
	for _, example := range []struct {
		name  string
		total int
		want  error
	}{
		{"empty list", 0, nil},
		{"missing rows", 1, ErrUnavailable},
	} {
		t.Run(example.name, func(t *testing.T) {
			relay, _ := mockNewAPIRelay(t, func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `{"success":true,"data":{"items":[],"page":1,"page_size":100,"total":%d}}`, example.total)
			})
			session := &Session{ProtocolVersion: newAPICurrentVersion, AccessToken: "access"}
			keys, err := relay.Keys(context.Background(), session, "default")
			if len(keys) != 0 || !errors.Is(err, example.want) {
				t.Fatalf("pagination yielded keys = %#v, error = %v, want %v", keys, err, example.want)
			}
		})
	}
}
