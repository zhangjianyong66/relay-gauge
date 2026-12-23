package relayprotocol

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"
)

func newSub2APITestRelay(t *testing.T, handler http.HandlerFunc) sub2APIRelay {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	base, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	return sub2APIRelay{&relayHTTP{base: base, client: server.Client()}}
}

func checkSub2APITestBody(t *testing.T, request *http.Request, want map[string]any) {
	t.Helper()
	var body map[string]any
	decoder := json.NewDecoder(request.Body)
	decoder.UseNumber()
	if err := decoder.Decode(&body); err != nil {
		t.Error(err)
	}
	if !reflect.DeepEqual(body, want) {
		t.Errorf("unexpected %s body %v, want %v", request.URL.Path, body, want)
	}
}

func TestSub2APILoginVerifyAndRefresh(t *testing.T) {
	r := newSub2APITestRelay(t, func(w http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost {
			t.Errorf("unexpected auth method %s", request.Method)
		}
		switch request.URL.Path {
		case "/api/v1/auth/login":
			checkSub2APITestBody(t, request, map[string]any{
				"email": "user@example.test", "password": "example-password", "turnstile_token": "provider-proof",
				"tencent_captcha_ticket": "provider-ticket", "tencent_captcha_randstr": "provider-randstr",
			})
			fmt.Fprint(w, `{"code":0,"data":{"requires_2fa":true,"temp_token":"temporary"}}`)
		case "/api/v1/auth/login/2fa":
			checkSub2APITestBody(t, request, map[string]any{"temp_token": "temporary", "totp_code": "012345"})
			fmt.Fprint(w, `{"code":0,"data":{"access_token":"access","refresh_token":"refresh","expires_in":60,"token_type":"Bearer","user":{"id":9007199254740993}}}`)
		case "/api/v1/auth/refresh":
			checkSub2APITestBody(t, request, map[string]any{"refresh_token": "refresh"})
			fmt.Fprint(w, `{"code":0,"data":{"access_token":"new-access","refresh_token":"new-refresh","expires_in":180,"token_type":"Bearer"}}`)
		default:
			t.Errorf("unexpected auth path %s", request.URL.Path)
			http.NotFound(w, request)
		}
	})
	result, err := r.Login(t.Context(), Credentials{
		Username: "user@example.test", Password: "example-password", CaptchaToken: "provider-proof", CaptchaTicket: "provider-ticket", CaptchaRandstr: "provider-randstr",
	})
	if err != nil || !result.VerificationRequired || result.Session.VerificationToken != "temporary" || result.Session.AccessToken != "" {
		t.Fatalf("unexpected login result %+v, %v", result, err)
	}
	if err := r.Verify(t.Context(), &result.Session, "012345"); err != nil {
		t.Fatal(err)
	}
	if result.Session.AccountID != "9007199254740993" || result.Session.UserID != result.Session.AccountID || result.Session.VerificationToken != "" ||
		result.Session.AccessToken != "access" || result.Session.RefreshToken != "refresh" || !result.Session.ExpiresAt.After(time.Now()) {
		t.Fatalf("unexpected verified session %+v", result.Session)
	}
	previousExpiry := result.Session.ExpiresAt
	if err := r.Refresh(t.Context(), &result.Session); err != nil {
		t.Fatal(err)
	}
	if result.Session.AccountID != "9007199254740993" || result.Session.UserID != result.Session.AccountID ||
		result.Session.AccessToken != "new-access" || result.Session.RefreshToken != "new-refresh" || !result.Session.ExpiresAt.After(previousExpiry) {
		t.Fatalf("unexpected refreshed session %+v", result.Session)
	}
}

func TestSub2APIPasswordLoginAndChallenges(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"access token fallback", http.StatusOK, `{"code":0,"data":{"access_token":"access","user":{"id":42}}}`, nil},
		{"wrong password", http.StatusUnauthorized, `{"code":401,"reason":"INVALID_CREDENTIALS","message":"sensitive remote text"}`, ErrRejected},
		{"turnstile", http.StatusBadRequest, `{"code":400,"reason":"TURNSTILE_VERIFICATION_FAILED","message":"sensitive remote text"}`, ErrBrowserChallenge},
		{"tencent", http.StatusBadRequest, `{"code":400,"reason":"TENCENT_CAPTCHA_VERIFICATION_FAILED"}`, ErrBrowserChallenge},
		{"aliyun", http.StatusBadRequest, `{"code":400,"reason":"ALIYUN_CAPTCHA_VERIFICATION_FAILED"}`, ErrBrowserChallenge},
		{"missing status code", http.StatusOK, `{"data":{"access_token":"access","user":{"id":42}}}`, ErrUnavailable},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newSub2APITestRelay(t, func(w http.ResponseWriter, request *http.Request) {
				checkSub2APITestBody(t, request, map[string]any{"email": "user@example.test", "password": "example-password"})
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			})
			result, err := r.Login(t.Context(), Credentials{Username: "user@example.test", Password: "example-password"})
			if !errors.Is(err, tc.want) || (err != nil && strings.Contains(err.Error(), "sensitive remote text")) {
				t.Fatalf("Login() error = %v, want %v", err, tc.want)
			}
			if tc.want == nil {
				if result.VerificationRequired || result.Session.AccessToken != "access" || result.Session.AccountID != "42" || !result.Session.ExpiresAt.IsZero() {
					t.Fatalf("unexpected access-token-only session %+v", result)
				}
				if err := r.Refresh(t.Context(), &result.Session); !errors.Is(err, ErrUnauthorized) {
					t.Fatalf("Refresh() without token error = %v, want unauthorized", err)
				}
			}
		})
	}
}

func TestSub2APIRefreshFailureKeepsPreviousSession(t *testing.T) {
	tests := []struct {
		status int
		want   error
	}{
		{http.StatusUnauthorized, ErrUnauthorized},
		{http.StatusServiceUnavailable, ErrUnavailable},
	}
	for _, tc := range tests {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			r := newSub2APITestRelay(t, func(w http.ResponseWriter, request *http.Request) {
				w.WriteHeader(tc.status)
				fmt.Fprintf(w, `{"code":%d,"message":"sensitive remote text"}`, tc.status)
			})
			previous := Session{AccountID: "42", AccessToken: "access", RefreshToken: "refresh", ExpiresAt: time.Now()}
			session := previous
			err := r.Refresh(t.Context(), &session)
			if !errors.Is(err, tc.want) || strings.Contains(err.Error(), "sensitive remote text") || !reflect.DeepEqual(session, previous) {
				t.Fatalf("Refresh() error = %v, session changed = %t", err, !reflect.DeepEqual(session, previous))
			}
		})
	}
}

func TestSub2APIGroupsKeysAndReveal(t *testing.T) {
	r := newSub2APITestRelay(t, func(w http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet || request.Header.Get("Authorization") != "Bearer access" {
			t.Errorf("unexpected authenticated request %s %s", request.Method, request.URL)
		}
		switch request.URL.Path {
		case "/api/v1/groups/available":
			fmt.Fprint(w, `{"code":0,"data":[{"id":42,"name":"可用组","platform":"openai","rate_multiplier":1.5},{"id":99,"name":"GPT-5 历史组","rate_multiplier":1.25},{"id":100,"name":"GPT 混淆组","platform":"anthropic","rate_multiplier":2},{"id":101,"name":"通用","rate_multiplier":2}]}`)
		case "/api/v1/groups/rates":
			fmt.Fprint(w, `{"code":0,"data":{"42":0,"99":null,"100":5}}`)
		case "/api/v1/keys":
			query := request.URL.Query()
			if query.Get("group_id") != "42" || query.Get("page_size") != "100" {
				t.Errorf("unexpected key query %s", query.Encode())
			}
			switch query.Get("page") {
			case "1":
				fmt.Fprint(w, `{"code":0,"data":{"page":1,"pages":2,"total":5,"items":[
					{"id":11,"name":"model-check-k7p4x9","group_id":42,"status":"active","key":"test-key"},
					{"id":12,"name":"model-check-disabled","group_id":42,"status":"disabled","key":"test-disabled"},
					{"id":99,"name":"model-check-other-group","group_id":99,"status":"active","key":"test-other"}]}}`)
			case "2":
				fmt.Fprint(w, `{"code":0,"data":{"page":2,"pages":2,"total":5,"items":[
					{"id":13,"name":"model-check-expired","group_id":42,"status":"active","expires_at":"2000-01-01T00:00:00Z","key":"test-expired"},
					{"id":14,"name":"model-check-spent","group_id":42,"status":"active","quota":5,"quota_used":5,"key":"test-spent"}]}}`)
			default:
				t.Errorf("unexpected page %s", query.Get("page"))
				http.NotFound(w, request)
			}
		case "/api/v1/keys/11":
			fmt.Fprint(w, `{"code":0,"data":{"id":11,"name":"model-check-k7p4x9","group_id":42,"status":"active","key":"test-key"}}`)
		case "/api/v1/keys/12":
			fmt.Fprint(w, `{"code":0,"data":{"id":12,"name":"model-check-disabled","group_id":42,"status":"disabled","key":"test-disabled"}}`)
		case "/api/v1/keys/13":
			fmt.Fprint(w, `{"code":0,"data":{"id":13,"name":"renamed-key","group_id":42,"status":"active","key":"test-renamed"}}`)
		default:
			t.Errorf("unexpected data path %s", request.URL.Path)
			http.NotFound(w, request)
		}
	})
	session := &Session{AccessToken: "access"}
	groups, err := r.Groups(t.Context(), session)
	wantGroups := []Group{{ID: "42", Name: "可用组", Multiplier: 0}, {ID: "99", Name: "GPT-5 历史组", Multiplier: 1.25}, {ID: "100", Name: "GPT 混淆组", Ineligible: true, Multiplier: 5}, {ID: "101", Name: "通用", Multiplier: 2}}
	if err != nil || !reflect.DeepEqual(groups, wantGroups) {
		t.Fatalf("Groups() = %+v, %v", groups, err)
	}
	keys, err := r.Keys(t.Context(), session, "42")
	wantKeys := []Key{
		{ID: "11", Name: "model-check-k7p4x9", GroupID: "42", Usable: true},
		{ID: "12", Name: "model-check-disabled", GroupID: "42", UnavailableReason: "Key 已停用。"},
		{ID: "13", Name: "model-check-expired", GroupID: "42", UnavailableReason: "Key 已过期。"},
		{ID: "14", Name: "model-check-spent", GroupID: "42", UnavailableReason: "Key 配额已用尽。"},
	}
	if err != nil || !reflect.DeepEqual(keys, wantKeys) {
		t.Fatalf("Keys() = %+v, %v", keys, err)
	}
	if secret, err := r.Reveal(t.Context(), session, "42", "11"); err != nil || secret != "test-key" {
		t.Fatalf("Reveal() = %q, %v", secret, err)
	}
	for _, selection := range [][2]string{{"42", "12"}, {"99", "11"}, {"42", "13"}} {
		if secret, err := r.Reveal(t.Context(), session, selection[0], selection[1]); !errors.Is(err, ErrRejected) || secret != "" {
			t.Fatalf("Reveal() for changed selection %v = %q, %v", selection, secret, err)
		}
	}
}

func TestSub2APIKeysListsAllGroups(t *testing.T) {
	r := newSub2APITestRelay(t, func(w http.ResponseWriter, request *http.Request) {
		if request.URL.Query().Has("group_id") {
			t.Error("full account listing specified a group filter")
		}
		fmt.Fprint(w, `{"code":0,"data":{"page":1,"pages":1,"total":3,"items":[
			{"id":11,"name":"model-check","group_id":42,"status":"active"},
			{"id":12,"name":"model-check","group_id":99,"status":"active"},
			{"id":13,"name":"model-check","group_id":null,"status":"active"}]}}`)
	})
	keys, err := r.Keys(t.Context(), &Session{AccessToken: "access"}, "")
	if err != nil || len(keys) != 3 || keys[0].GroupID != "42" || keys[1].GroupID != "99" || keys[2].GroupID != "" {
		t.Fatalf("Keys() = %+v, %v", keys, err)
	}
}

func TestSub2APIKeysRejectsIncompletePage(t *testing.T) {
	r := newSub2APITestRelay(t, func(w http.ResponseWriter, request *http.Request) {
		if request.URL.Query().Get("page") == "1" {
			fmt.Fprint(w, `{"code":0,"data":{"page":1,"pages":2,"total":2,"items":[{"id":11,"name":"model-check","group_id":42,"status":"active"}]}}`)
			return
		}
		fmt.Fprint(w, `{"code":0,"data":{"page":2,"pages":2,"total":2,"items":[]}}`)
	})
	keys, err := r.Keys(t.Context(), &Session{AccessToken: "access"}, "42")
	if len(keys) != 0 || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Keys() = %+v, %v for incomplete pagination", keys, err)
	}
}

func TestSub2APICreate(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"success", http.StatusOK, `{"code":0,"data":{"id":21,"name":"model-check","group_id":42,"status":"active","key":"test-new-key"}}`, nil},
		{"in progress", http.StatusConflict, `{"code":409,"reason":"IDEMPOTENCY_IN_PROGRESS"}`, ErrCreateUnknown},
		{"storage failure", http.StatusServiceUnavailable, `{"code":503,"reason":"IDEMPOTENCY_STORE_UNAVAILABLE"}`, ErrCreateUnknown},
		{"request timeout", http.StatusRequestTimeout, `{"code":408}`, ErrCreateUnknown},
		{"malformed success", http.StatusOK, `{"code":0,"data":{"key":"test-new-key"}}`, ErrCreateUnknown},
		{"rate limited", http.StatusTooManyRequests, `{"code":429}`, ErrCreateUnknown},
		{"early request", http.StatusTooEarly, `{"code":425}`, ErrCreateUnknown},
		{"group denied", http.StatusForbidden, `{"code":403,"reason":"GROUP_NOT_ALLOWED"}`, ErrRejected},
		{"token expired", http.StatusUnauthorized, `{"code":401}`, ErrUnauthorized},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newSub2APITestRelay(t, func(w http.ResponseWriter, request *http.Request) {
				if request.Method != http.MethodPost || request.URL.Path != "/api/v1/keys" ||
					request.Header.Get("Idempotency-Key") != "unique-operation" || request.Header.Get("Authorization") != "Bearer access" {
					t.Errorf("unexpected create request %s %s", request.Method, request.URL)
				}
				checkSub2APITestBody(t, request, map[string]any{"name": "model-check", "group_id": json.Number("42")})
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			})
			key, err := r.Create(t.Context(), &Session{AccessToken: "access"}, "42", "model-check", "unique-operation")
			if !errors.Is(err, tc.want) {
				t.Fatalf("Create() error = %v, want %v", err, tc.want)
			}
			if tc.want == nil && key != (Key{ID: "21", Name: "model-check", GroupID: "42", Usable: true}) {
				t.Fatalf("unexpected created key %+v", key)
			}
		})
	}
}

func TestSub2APICreateRetainsUnknownOnLostResponse(t *testing.T) {
	r := newSub2APITestRelay(t, func(w http.ResponseWriter, request *http.Request) {
		checkSub2APITestBody(t, request, map[string]any{"name": "model-check", "group_id": json.Number("42")})
		panic(http.ErrAbortHandler)
	})
	key, err := r.Create(t.Context(), &Session{AccessToken: "access"}, "42", "model-check", "unique-operation")
	if !errors.Is(err, ErrCreateUnknown) || key != (Key{}) {
		t.Fatalf("Create() = %+v, %v for lost response", key, err)
	}
}
