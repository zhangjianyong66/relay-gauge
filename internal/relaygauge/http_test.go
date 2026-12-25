package relaygauge

import (
	"database/sql"
	"errors"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

func newTestHandler(t *testing.T, s *store, password string, secure bool) *benchmarkHandler {
	t.Helper()
	h := newHandler(s, secure)
	if s != nil {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "access-password"), []byte(password), 0600); err != nil {
			t.Fatal(err)
		}
		if err := s.bootstrapWorkspacePassword(dir); err != nil {
			t.Fatal(err)
		}
		return h
	}
	failures := map[string][]int64{}
	h.verifyLogin = func(client netip.Addr, attempt string) (int, error) {
		now := time.Now().UnixMicro()
		trimLoginFailures(failures, now)
		source := client.String()
		if len(failures[source]) >= loginLimit {
			return http.StatusTooManyRequests, nil
		}
		if attempt != password {
			failures[source] = append(failures[source], now)
			return http.StatusUnauthorized, nil
		}
		delete(failures, source)
		return http.StatusOK, nil
	}
	return h
}

type stubHTTPStore struct {
	stateErr        error
	defaultModel    string
	timeoutSettings detectionTimeoutSettings
	workspace       workspaceSettings
	stationProxyID  int64
	stationProxyOn  bool
	batch           []int64
	targets         []RunTarget

	cachedStationID int64
	cachedGroupID   int64
	cachedBaseURL   string
	cachedModels    []string
	modelCacheErr   error
}

func (s *stubHTTPStore) workspaceSettings() (workspaceSettings, error) {
	if s.workspace.Detection.TotalTimeoutMS == 0 {
		s.workspace.Detection = detectionTimeoutSettingsResponse(defaultDetectionTimeoutSettings)
	}
	return s.workspace, nil
}

func (s *stubHTTPStore) saveWorkspaceSettings(proxyURL string, timeouts detectionTimeoutSettings, auto *autoPelicanSettings) (workspaceSettings, error) {
	if _, err := validateUpstreamProxyURL(proxyURL); err != nil {
		return workspaceSettings{}, err
	}
	if err := validateDetectionTimeoutSettings(timeouts); err != nil {
		return workspaceSettings{}, err
	}
	s.workspace.ProxyURL = proxyURL
	if auto != nil {
		s.workspace.autoPelicanSettings = *auto
	}
	s.workspace.Detection = detectionTimeoutSettingsResponse(timeouts)
	return s.workspace, nil
}

func (s *stubHTTPStore) setStationUpstreamProxy(stationID int64, enabled bool) error {
	if stationID <= 0 || stationID != 7 {
		return validationError("指定站点不存在。")
	}
	s.stationProxyID, s.stationProxyOn = stationID, enabled
	return nil
}

func (s *stubHTTPStore) state() (any, error) {
	return map[string]string{"prompt": "鹈鹕骑自行车"}, s.stateErr
}

func (s *stubHTTPStore) loadDefaultGPTModel() (string, error) {
	if s.defaultModel == "" {
		return initialDefaultGPTModel, nil
	}
	return s.defaultModel, nil
}

func (s *stubHTTPStore) saveDefaultGPTModel(model string) (string, error) {
	s.defaultModel = model
	return model, nil
}

func (s *stubHTTPStore) loadDetectionTimeoutSettings() (detectionTimeoutSettings, error) {
	if s.timeoutSettings.Total == 0 {
		return defaultDetectionTimeoutSettings, nil
	}
	return s.timeoutSettings, nil
}

func (s *stubHTTPStore) saveDetectionTimeoutSettings(settings detectionTimeoutSettings) (detectionTimeoutSettings, error) {
	if err := validateDetectionTimeoutSettings(settings); err != nil {
		return detectionTimeoutSettings{}, err
	}
	s.timeoutSettings = settings
	return settings, nil
}

func (s *stubHTTPStore) saveStationGenerationURL(stationID int64, baseURL string) (string, error) {
	return baseURL, nil
}

func (s *stubHTTPStore) saveGroupGPTModel(stationID, groupID int64, model string) (groupView, error) {
	if stationID != 7 || groupID != 9 {
		return groupView{}, validationError("指定分组不存在。")
	}
	return groupView{ID: groupID, Model: model}, nil
}

func (s *stubHTTPStore) saveGroupModels(stationID, groupID int64, baseURL, queriedKey string, models []string) error {
	s.cachedStationID = stationID
	s.cachedGroupID = groupID
	s.cachedBaseURL = baseURL
	s.cachedModels = slices.Clone(models)
	return s.modelCacheErr
}

func (s *stubHTTPStore) startRuns(stations []int64) ([]int64, error) {
	s.batch = stations
	return []int64{22, 23}, nil
}

func (s *stubHTTPStore) startGroupRuns(targets []RunTarget) ([]int64, error) {
	s.targets = targets
	return []int64{24}, nil
}

func (s *stubHTTPStore) lookupGroupCredentials(stationID, groupID int64, baseURL string) (string, bool, error) {
	if stationID != 7 || groupID != 9 || baseURL == "" {
		return "", false, validationError("指定分组不存在。")
	}
	return "stored-key", false, nil
}

const stubPreview = `<!doctype html><html><body><svg></svg><script>requestAnimationFrame(() => {})</script></body></html>`

func (s *stubHTTPStore) preview(id int64) (string, error) {
	if id != 22 {
		return "", sql.ErrNoRows
	}
	return stubPreview, nil
}

func TestRetiredNewAPIChannelRoutes(t *testing.T) {
	handler := newHandler(nil, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	requests := []*http.Request{
		httptest.NewRequest(http.MethodGet, "/api/newapi/channel-settings", nil),
		httptest.NewRequest(http.MethodGet, "/api/newapi/channel-status", nil),
		newWebJSON("/api/newapi/channel-settings", `{}`),
		newWebJSON("/api/newapi/channel-settings/test", `{}`),
		newWebJSON("/api/newapi/channel-settings/clear", `{}`),
		newWebJSON("/api/newapi/channel-switch", `{}`),
	}
	for _, request := range requests {
		response := callWeb(handler, request, cookie)
		if response.Code != http.StatusNotFound {
			t.Errorf("%s %s = %d, want 404", request.Method, request.URL.Path, response.Code)
		}
	}
}

func TestCodexKeyRevealRequiresWorkspaceSession(t *testing.T) {
	const path = "/api/codex/key/reveal"
	handler := newHandler(nil, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	if response := callWeb(handler, newWebJSON(path, `{}`), nil); response.Code != http.StatusUnauthorized || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("expected a non-cacheable rejection without a workspace session")
	}
	crossOrigin := newWebJSON(path, `{}`)
	crossOrigin.Header.Set("Origin", "https://other.example")
	if response := callWeb(handler, crossOrigin, cookie); response.Code != http.StatusForbidden {
		t.Fatal("cross-origin reveal request was not rejected")
	}
	if response := callWeb(handler, httptest.NewRequest(http.MethodGet, path, nil), cookie); response.Code != http.StatusNotFound {
		t.Fatal("GET must not reveal the key")
	}
}

func TestWebSession(t *testing.T) {
	handler := newTestHandler(t, nil, "test password", false)
	handler.store = &stubHTTPStore{}
	unauthorized := callWeb(handler, httptest.NewRequest(http.MethodGet, "/api/state", nil), nil)
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("GET /api/state without a session = %d", unauthorized.Code)
	}
	redirect := callWeb(handler, httptest.NewRequest(http.MethodGet, "/", nil), nil)
	if redirect.Code != http.StatusSeeOther || redirect.Header().Get("Location") != "/login" {
		t.Fatalf("GET / without a session = %d %q", redirect.Code, redirect.Header().Get("Location"))
	}
	landing := callWeb(handler, httptest.NewRequest(http.MethodGet, "/login", nil), nil)
	if landing.Code != http.StatusOK || !strings.Contains(landing.Body.String(), `/login.js`) {
		t.Fatalf("GET /login = %d", landing.Code)
	}
	login := newWebJSON("/api/login", `{"password":"test password"}`)
	login.Header.Set("Origin", "http://example.com")
	cookie := webLoginCookie(t, callWeb(handler, login, nil))
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode || cookie.Secure || cookie.Path != "/" || cookie.MaxAge != 43200 {
		t.Fatalf("wrong login cookie attributes: %q", cookie.String())
	}
	index := callWeb(handler, httptest.NewRequest(http.MethodGet, "/", nil), cookie)
	if index.Code != http.StatusOK || !strings.Contains(index.Body.String(), `/app.js`) {
		t.Fatalf("GET / with a session = %d", index.Code)
	}
	logout := callWeb(handler, newWebJSON("/api/logout", `{}`), cookie)
	if expired := webLoginCookie(t, logout); expired.MaxAge != -1 || expired.Value != "" {
		t.Fatalf("wrong logout cookie attributes: %q", expired.String())
	}
	state := callWeb(handler, httptest.NewRequest(http.MethodGet, "/api/state", nil), cookie)
	if state.Code != http.StatusUnauthorized {
		t.Fatalf("GET /api/state with a revoked session = %d", state.Code)
	}
}

func TestWebWorkspaceAssets(t *testing.T) {
	handler := newTestHandler(t, nil, "test password", false)
	theme := callWeb(handler, httptest.NewRequest(http.MethodGet, "/workspace-theme.css", nil), nil)
	if theme.Code != http.StatusUnauthorized {
		t.Fatalf("GET /workspace-theme.css without a session = %d, want 401", theme.Code)
	}
	cookie := webLoginCookie(t, callWeb(handler, newWebJSON("/api/login", `{"password":"test password"}`), nil))
	request := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	index := callWeb(handler, request, cookie)
	if index.Code != http.StatusOK {
		t.Fatalf("GET / with a session = %d, want 200", index.Code)
	}
	page, err := html.Parse(index.Body)
	if err != nil {
		t.Fatal(err)
	}

	for node := range page.Descendants() {
		var attribute, wantType string
		switch node.DataAtom {
		case atom.Link:
			attribute, wantType = "href", "text/css"
		case atom.Script:
			attribute, wantType = "src", "text/javascript"
		default:
			continue
		}
		var reference, rel string
		for _, attr := range node.Attr {
			switch attr.Key {
			case attribute:
				reference = attr.Val
			case "rel":
				rel = attr.Val
			}
		}
		if reference == "" || (node.DataAtom == atom.Link && !slices.Contains(strings.Fields(strings.ToLower(rel)), "stylesheet")) {
			continue
		}
		asset, err := request.URL.Parse(reference)
		if err != nil {
			t.Errorf("invalid asset reference %q: %v", reference, err)
			continue
		}
		if asset.Scheme != request.URL.Scheme || asset.Host != request.URL.Host {
			continue
		}
		response := callWeb(handler, httptest.NewRequest(http.MethodGet, asset.RequestURI(), nil), cookie)
		if response.Code != http.StatusOK {
			t.Errorf("GET %s with a session = %d, want 200", asset, response.Code)
			continue
		}
		contentType := response.Header().Get("Content-Type")
		if mediaType, _, err := mime.ParseMediaType(contentType); err != nil || mediaType != wantType {
			t.Errorf("GET %s Content-Type = %q, want %q", asset, contentType, wantType)
		}
		if strings.TrimSpace(response.Body.String()) == "" {
			t.Errorf("GET %s returned an empty body", asset)
		}
	}
}

func TestProxyLoginRateLimit(t *testing.T) {
	handler := newTestHandler(t, nil, "test password", true)
	for i := 0; i < loginLimit; i++ {
		request := newWebJSON("/api/login", `{"password":"wrong password"}`)
		request.RemoteAddr = "127.0.0.1:5330"
		request.Header.Set("X-Real-IP", "192.0.2.10")
		if failure := callWeb(handler, request, nil); failure.Code != http.StatusUnauthorized {
			t.Fatalf("failed login %d = %d", i+1, failure.Code)
		}
	}
	loginFrom := func(ip string) *httptest.ResponseRecorder {
		request := newWebJSON("/api/login", `{"password":"test password"}`)
		request.RemoteAddr = "[::1]:5331"
		request.Header.Set("X-Real-IP", ip)
		request.Header.Set("Origin", "https://example.com")
		return callWeb(handler, request, nil)
	}
	blocked := loginFrom("192.0.2.10")
	if blocked.Code != http.StatusTooManyRequests || blocked.Header().Get("Retry-After") != "300" {
		t.Fatalf("rate-limited login = %d, Retry-After = %q", blocked.Code, blocked.Header().Get("Retry-After"))
	}
	direct := newWebJSON("/api/login", `{"password":"test password"}`)
	direct.RemoteAddr = "192.0.2.10:5332"
	direct.Header.Set("X-Real-IP", "192.0.2.101")
	if response := callWeb(handler, direct, nil); response.Code != http.StatusTooManyRequests {
		t.Fatalf("direct login with a forwarded address = %d", response.Code)
	}
	if cookie := webLoginCookie(t, loginFrom("2001:db8::42")); !cookie.Secure {
		t.Fatal("HTTPS cookie did not have the Secure attribute")
	}
}

func TestWebLoginBehindHTTPSReverseProxy(t *testing.T) {
	handler := newTestHandler(t, nil, "", true)
	login := newWebJSON("http://example.com/api/login", `{"password":""}`)
	login.Header.Set("Origin", "https://example.com")
	cookie := webLoginCookie(t, callWeb(handler, login, nil))
	if !cookie.Secure {
		t.Fatal("login behind an HTTPS reverse proxy must set a Secure cookie")
	}

	crossOrigin := newWebJSON("http://example.com/api/login", `{"password":""}`)
	crossOrigin.Header.Set("Origin", "https://other.example")
	if response := callWeb(handler, crossOrigin, nil); response.Code != http.StatusForbidden {
		t.Fatalf("cross-origin login = %d, want %d", response.Code, http.StatusForbidden)
	}
}

func TestWebLoginFromLocalAndPublicOrigins(t *testing.T) {
	handler := newTestHandler(t, nil, "test password", true)
	for _, tc := range []struct {
		name   string
		url    string
		origin string
		secure bool
	}{
		{"local HTTP", "http://127.0.0.1:8769/api/login", "http://127.0.0.1:8769", false},
		{"public HTTPS", "http://workbench.example/api/login", "https://workbench.example", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := newWebJSON(tc.url, `{"password":"test password"}`)
			request.Header.Set("Origin", tc.origin)
			cookie := webLoginCookie(t, callWeb(handler, request, nil))
			if cookie.Secure != tc.secure || !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode {
				t.Fatalf("login cookie = Secure:%t HttpOnly:%t SameSite:%d", cookie.Secure, cookie.HttpOnly, cookie.SameSite)
			}

			logoutURL := strings.TrimSuffix(tc.url, "/api/login") + "/api/logout"
			logout := newWebJSON(logoutURL, `{}`)
			logout.Header.Set("Origin", tc.origin)
			cleared := webLoginCookie(t, callWeb(handler, logout, cookie))
			if cleared.MaxAge >= 0 || cleared.Secure != tc.secure {
				t.Fatalf("logout cookie = MaxAge:%d Secure:%t", cleared.MaxAge, cleared.Secure)
			}
		})
	}
}

func TestLocalOriginAllowlistRejectsInvalidOrigins(t *testing.T) {
	handler := newTestHandler(t, nil, "test password", true)
	for _, origin := range []string{
		"https://foreign.example",
		"null",
		"http://foreign.example",
		"https://workbench.example/path",
		"https://workbench.example?next=foreign.example",
	} {
		request := newWebJSON("/api/login", `{"password":"test password"}`)
		request.Header.Set("Origin", origin)
		if response := callWeb(handler, request, nil); response.Code != http.StatusForbidden {
			t.Errorf("Origin %q = %d, want %d", origin, response.Code, http.StatusForbidden)
		}
	}

	localOriginOnDifferentHost := newWebJSON("http://workbench.example/api/login", `{"password":"test password"}`)
	localOriginOnDifferentHost.Header.Set("Origin", "http://127.0.0.1:8769")
	if response := callWeb(handler, localOriginOnDifferentHost, nil); response.Code != http.StatusForbidden {
		t.Fatalf("loopback Origin on a different Host = %d, want %d", response.Code, http.StatusForbidden)
	}

	multiple := newWebJSON("/api/login", `{"password":"test password"}`)
	multiple.Header.Add("Origin", "http://127.0.0.1:8769")
	multiple.Header.Add("Origin", "https://workbench.example")
	if response := callWeb(handler, multiple, nil); response.Code != http.StatusForbidden {
		t.Fatalf("multiple Origin headers = %d, want %d", response.Code, http.StatusForbidden)
	}
}

func TestWebRejectsInvalidRequests(t *testing.T) {
	handler := newTestHandler(t, nil, "test password", false)
	for _, tc := range []struct {
		name        string
		origin      string
		contentType string
		body        string
		want        int
	}{
		{"cross-origin", "http://external.test", "application/json", `{}`, http.StatusForbidden},
		{"different scheme", "https://example.com", "application/json", `{}`, http.StatusForbidden},
		{"opaque origin", "null", "application/json", `{}`, http.StatusForbidden},
		{"wrong media type", "", "text/plain", `{}`, http.StatusUnsupportedMediaType},
		{"empty", "", "application/json", "", http.StatusRequestEntityTooLarge},
		{"too large", "", "application/json", strings.Repeat(" ", maxJSONBytes+1), http.StatusRequestEntityTooLarge},
		{"non-object", "", "application/json", `[]`, http.StatusBadRequest},
		{"multiple objects", "", "application/json", `{} {}`, http.StatusBadRequest},
		{"invalid password", "", "application/json", `{"password":null}`, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := newWebJSON("/api/login", tc.body)
			request.Header.Set("Content-Type", tc.contentType)
			if tc.origin != "" {
				request.Header.Set("Origin", tc.origin)
			}
			response := callWeb(handler, request, nil)
			if response.Code != tc.want {
				t.Fatalf("got %d, want %d: %s", response.Code, tc.want, response.Body)
			}
		})
	}
}

func TestWebStationBatchAndPreview(t *testing.T) {
	handler := newTestHandler(t, nil, "test password", false)
	database := &stubHTTPStore{}
	handler.store = database
	cookie := webLoginCookie(t, callWeb(handler, newWebJSON("/api/login", `{"password":"test password"}`), nil))
	state := callWeb(handler, httptest.NewRequest(http.MethodGet, "/api/state", nil), cookie)
	if state.Code != http.StatusOK || !strings.Contains(state.Body.String(), `"prompt":"鹈鹕骑自行车"`) {
		t.Fatalf("GET /api/state = %d: %s", state.Code, state.Body)
	}
	for _, path := range []string{"/api/stations", "/api/relay/login", "/api/relay/import"} {
		if w := callWeb(handler, newWebJSON(path, "{}"), cookie); w.Code != http.StatusNotFound {
			t.Fatalf("removed endpoint %s returned %d", path, w.Code)
		}
	}
	if w := callWeb(handler, newWebJSON("/api/model-settings", `{"default_model":"gpt-5"}`), cookie); w.Code != http.StatusOK {
		t.Fatalf("saving default model returned %d: %s", w.Code, w.Body)
	}
	if w := callWeb(handler, httptest.NewRequest(http.MethodGet, "/api/model-settings", nil), cookie); w.Body.String() != `{"default_model":"gpt-5"}` {
		t.Fatalf("default model response: %s", w.Body)
	}
	if w := callWeb(handler, newWebJSON("/api/group-model", `{"station_id":7,"group_id":9,"model":"gpt-5-nano"}`), cookie); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"model":"gpt-5-nano"`) {
		t.Fatalf("saving group model returned %d: %s", w.Code, w.Body)
	}
	batch := callWeb(handler, newWebJSON("/api/runs", `{"station_ids":[7,8]}`), cookie)
	if batch.Code != http.StatusAccepted || batch.Body.String() != `{"ids":[22,23]}` || !slices.Equal(database.batch, []int64{7, 8}) {
		t.Fatalf("POST /api/runs = %d: %s", batch.Code, batch.Body)
	}
	groupBatch := callWeb(handler, newWebJSON("/api/runs", `{"targets":[{"station_id":7,"group_id":9}]}`), cookie)
	if groupBatch.Code != http.StatusAccepted || groupBatch.Body.String() != `{"ids":[24]}` || !slices.Equal(database.targets, []RunTarget{{StationID: 7, GroupID: 9}}) {
		t.Fatalf("POST /api/runs with targets = %d: %s", groupBatch.Code, groupBatch.Body)
	}
	rowRun := callWeb(handler, newWebJSON("/api/runs", `{"targets":[{"station_id":7,"group_id":9,"expected_model":"gpt-5-nano"}]}`), cookie)
	if rowRun.Code != http.StatusAccepted || len(database.targets) != 1 || database.targets[0].ExpectedModel == nil ||
		*database.targets[0].ExpectedModel != "gpt-5-nano" {
		t.Fatalf("POST /api/runs with expected model = %d: %s", rowRun.Code, rowRun.Body)
	}

	modelsUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet || request.URL.Path != "/v1/models" || request.Header.Get("Authorization") != "Bearer stored-key" {
			t.Errorf("model request = %s %s auth %q", request.Method, request.URL.Path, request.Header.Get("Authorization"))
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-5"},{"id":"gpt-5-mini"}]}`))
	}))
	defer modelsUpstream.Close()
	modelsRequest := newWebJSON("/api/models", `{"station_id":7,"group_id":9,"base_url":"`+modelsUpstream.URL+`"}`)
	modelsResponse := callWeb(handler, modelsRequest, cookie)
	if modelsResponse.Code != http.StatusOK || modelsResponse.Body.String() != `{"models":["gpt-5","gpt-5-mini"]}` {
		t.Fatalf("POST /api/models = %d: %s", modelsResponse.Code, modelsResponse.Body)
	}
	if database.cachedStationID != 7 || database.cachedGroupID != 9 || database.cachedBaseURL != modelsUpstream.URL ||
		!slices.Equal(database.cachedModels, []string{"gpt-5", "gpt-5-mini"}) {
		t.Fatalf("queried models were not persisted for their group: %#v", database)
	}
	database.modelCacheErr = errors.New("database unavailable")
	uncachedModels := callWeb(handler, newWebJSON("/api/models", `{"station_id":7,"group_id":9,"base_url":"`+modelsUpstream.URL+`"}`), cookie)
	if uncachedModels.Code != http.StatusServiceUnavailable || strings.Contains(uncachedModels.Body.String(), "database unavailable") {
		t.Fatalf("POST /api/models when cache persistence fails = %d: %s", uncachedModels.Code, uncachedModels.Body)
	}
	database.modelCacheErr = nil
	modelFailure := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`private upstream error`))
	}))
	defer modelFailure.Close()
	if w := callWeb(handler, newWebJSON("/api/models", `{"base_url":"`+modelFailure.URL+`","api_key":"temporary-key"}`), cookie); w.Code != http.StatusBadRequest {
		t.Fatalf("unbound model query returned %d", w.Code)
	}
	failedModels := callWeb(handler, newWebJSON("/api/models", `{"station_id":7,"group_id":9,"base_url":"`+modelFailure.URL+`"}`), cookie)
	if failedModels.Code != http.StatusBadGateway || strings.Contains(failedModels.Body.String(), "private upstream error") {
		t.Fatalf("POST /api/models on upstream error = %d: %s", failedModels.Code, failedModels.Body)
	}
	preview := callWeb(handler, httptest.NewRequest(http.MethodGet, "/api/runs/22/preview", nil), cookie)
	if preview.Code != http.StatusOK || preview.Body.String() != stubPreview || preview.Header().Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("GET /api/runs/22/preview = %d: %s", preview.Code, preview.Body)
	}
	policy := preview.Header().Get("Content-Security-Policy")
	if !strings.Contains(policy, "sandbox allow-scripts;") || !strings.Contains(policy, "default-src 'none'") || strings.Contains(policy, "allow-same-origin") {
		t.Fatalf("unexpected preview policy: %q", policy)
	}
	missing := callWeb(handler, httptest.NewRequest(http.MethodGet, "/api/runs/23/preview", nil), cookie)
	if missing.Code != http.StatusNotFound {
		t.Fatalf("GET /api/runs/23/preview = %d", missing.Code)
	}
	database.stateErr = errors.New("database credentials and server address")
	broken := callWeb(handler, httptest.NewRequest(http.MethodGet, "/api/state", nil), cookie)
	if broken.Code != http.StatusServiceUnavailable || strings.Contains(broken.Body.String(), database.stateErr.Error()) {
		t.Fatalf("GET /api/state with database unavailable = %d: %s", broken.Code, broken.Body)
	}
}

func newWebJSON(path, body string) *http.Request {
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	return request
}

func callWeb(handler http.Handler, request *http.Request, cookie *http.Cookie) *httptest.ResponseRecorder {
	if cookie != nil {
		request.AddCookie(cookie)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func webLoginCookie(t *testing.T, response *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	cookies := response.Result().Cookies()
	if response.Code != http.StatusOK || len(cookies) != 1 || cookies[0].Name != sessionCookie {
		t.Fatalf("session response = %d: %s", response.Code, response.Body)
	}
	return cookies[0]
}
