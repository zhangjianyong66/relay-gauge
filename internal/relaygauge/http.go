package relaygauge

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"relaygauge/web"

	"relaygauge/internal/logging"
	"relaygauge/internal/openai"
	"relaygauge/internal/relaytransport"
	"relaygauge/internal/responses"
)

const (
	sessionCookie   = "pelican_session"
	sessionLifetime = 12 * time.Hour
	loginWindow     = 5 * time.Minute
	loginLimit      = 10
	maxJSONBytes    = 64 << 10
	maxStationBytes = 16 << 20
	sitePolicy      = "default-src 'none'; script-src 'self'; style-src 'self'; " +
		"img-src 'self' data:; connect-src 'self'; frame-src 'self'; " +
		"base-uri 'none'; form-action 'self'; frame-ancestors 'none'"
	previewPolicy = "sandbox allow-scripts; default-src 'none'; script-src 'unsafe-inline'; " +
		"style-src 'unsafe-inline'; img-src data: blob:; font-src data:; media-src data: blob:; " +
		"base-uri 'none'; form-action 'none'; frame-ancestors 'self'"
)

type httpStore interface {
	state() (any, error)
	loadDefaultGPTModel() (string, error)
	saveDefaultGPTModel(string) (string, error)
	loadDetectionTimeoutSettings() (detectionTimeoutSettings, error)
	saveDetectionTimeoutSettings(detectionTimeoutSettings) (detectionTimeoutSettings, error)
	saveStationGenerationURL(int64, string) (string, error)
	saveGroupGPTModel(int64, int64, string) (groupView, error)
	saveGroupModels(int64, int64, string, string, []string) error
	startRuns([]int64) ([]int64, error)
	startGroupRuns([]RunTarget) ([]int64, error)
	lookupGroupCredentials(int64, int64, string) (string, bool, error)
	preview(int64) (string, error)
}

type workspaceSettingsStore interface {
	workspaceSettings() (workspaceSettings, error)
	saveWorkspaceSettings(string, detectionTimeoutSettings, *autoPelicanSettings) (workspaceSettings, error)
	setStationUpstreamProxy(int64, bool) error
}

type modelsRequest struct {
	StationID int64  `json:"station_id"`
	GroupID   int64  `json:"group_id"`
	BaseURL   string `json:"base_url"`
}

type benchmarkHandler struct {
	readCache      workspaceReadCache
	store          httpStore
	relay          *relayService
	responses      *responses.Proxy
	relays         relayDrain
	workspace      *store
	activeRequests *codexActiveRequestHub
	feishu         *http.Client
	verifyLogin    func(netip.Addr, string) (int, error)
	secureCookie   bool

	mu          sync.Mutex
	sessions    map[string]time.Time
	nextCleanup time.Time
}

func newHandler(s *store, secureCookie bool) *benchmarkHandler {
	node := ""
	if s != nil {
		node = s.node
		for _, entry := range s.serviceNodes {
			if entry.ID == s.nodeID {
				node = entry.Name
			}
		}
	}
	h := &benchmarkHandler{
		store:          s,
		relay:          newRelayService(s),
		workspace:      s,
		feishu:         newFeishuClient(),
		activeRequests: newCodexActiveRequestHub(node),
		secureCookie:   secureCookie,
		sessions:       make(map[string]time.Time),
	}
	if s != nil {
		h.verifyLogin = s.verifyWorkspaceLogin
		h.responses = responses.NewProxy(s.authorizeCodexKey, s.responsesUpstream, safeRelayTransport)
		h.responses.SetRecorder(s.recordCodexRequest)
		h.responses.SetLiveObserver(h.activeRequests.update)
		if s.ctx != nil {
			s.group.Add(1)
			go h.dispatchFeishu()
		}
	}
	return h
}

func (h *benchmarkHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", sitePolicy)
	if workspaceMutation(r) {
		w = &workspaceMutationWriter{ResponseWriter: w, cache: &h.readCache}
	}

	switch r.URL.EscapedPath() {
	case "/v1/responses", "/v1/models", "/v1/chat/completions":
		if !h.relays.enter() {
			writeError(w, http.StatusServiceUnavailable, "服务正在停止。")
			return
		}
		defer h.relays.active.Done()
		h.responses.ServeHTTP(w, r)
		return
	case "/api/codex/routes":
		h.codexRoutes(w, r)
		return
	case "/api/codex/quality":
		h.codexQuality(w, r)
		return
	case "/api/codex/quality/override":
		h.codexQualityOverride(w, r)
		return
	}

	switch r.Method {
	case http.MethodGet, http.MethodHead:
		h.get(w, r)
	case http.MethodPost:
		h.post(w, r)
	default:
		w.Header().Set("Allow", "GET, HEAD, POST")
		writeError(w, http.StatusMethodNotAllowed, "请求方法不受支持。")
	}
}

func (h *benchmarkHandler) get(w http.ResponseWriter, r *http.Request) {
	path := r.URL.EscapedPath()
	if id, landing := strings.CutPrefix(path, "/service-node/"); landing {
		if h.workspace == nil || id == "" || id != h.workspace.nodeID {
			http.Error(w, "目标服务节点身份不符，请返回并检查节点配置。", http.StatusConflict)
			return
		}
		// Cross-site top-level requests omit SameSite=Strict cookies. Once
		// the destination is loaded, check only its own session, without
		// sending the workspace or relaxing the cookie policy.
		if r.Method == http.MethodHead {
			if h.active(sessionToken(r)) {
				w.WriteHeader(http.StatusNoContent)
			} else {
				w.WriteHeader(http.StatusUnauthorized)
			}
			return
		}
		if !h.active(sessionToken(r)) {
			writeAsset(w, "login.html", "text/html")
			return
		}
		path = "/"
	}
	switch path {
	case "/", "/login":
		active := h.active(sessionToken(r))
		switch {
		case path == "/" && active:
			h.writeWorkspace(w)
		case path == "/login" && !active:
			writeAsset(w, "login.html", "text/html")
		case active:
			redirectTo(w, "/")
		default:
			redirectTo(w, "/login")
		}
		return
	case "/login.css":
		writeAsset(w, "login.css", "text/css")
		return
	case "/login.js":
		writeAsset(w, "login.js", "text/javascript")
		return
	}

	if !h.active(sessionToken(r)) {
		writeError(w, http.StatusUnauthorized, "请先输入访问密码。")
		return
	}
	h.readCache.serve(w, r, h.getAuthenticated)
}

func (h *benchmarkHandler) getAuthenticated(w http.ResponseWriter, r *http.Request) {
	path := r.URL.EscapedPath()
	switch path {
	case "/feishu.js":
		writeAsset(w, path[1:], "text/javascript")
	case "/notifications.css", "/official-prices.css", "/app.css", "/relay-overview.css", "/workspace-theme.css":
		writeAsset(w, path[1:], "text/css")
	case "/notifications.js", "/official-prices.js", "/app.js", "/detection.js", "/proxy-management.js", "/workspace-settings.js", "/browser-relay.js", "/relay-quotes.js", "/relay-overview.js":
		writeAsset(w, path[1:], "text/javascript")
	case "/review-reminders.js":
		writeAsset(w, "review-reminders.js", "text/javascript")
	case "/browser-extension.zip":
		h.writeBrowserExtension(w, r)
	case "/desktop-notifications.js":
		writeAsset(w, "desktop-notifications.js", "text/javascript")
	case "/api/model-settings":
		model, err := h.store.loadDefaultGPTModel()
		writeStoreResult(w, http.StatusOK, map[string]string{"default_model": model}, err)
	case "/api/detection-timeout-settings":
		settings, err := h.store.loadDetectionTimeoutSettings()
		writeStoreResult(w, http.StatusOK, detectionTimeoutSettingsResponse(settings), err)
	case "/api/workspace-settings":
		settingsStore, ok := h.store.(workspaceSettingsStore)
		if !ok {
			writeError(w, http.StatusServiceUnavailable, "工作台设置暂不可用。")
			return
		}
		settings, err := settingsStore.workspaceSettings()
		writeStoreResult(w, http.StatusOK, settings, err)
	case "/api/site-egress":
		h.egress(w, nil)
	case "/api/proxy-management":
		if h.workspace == nil {
			writeError(w, http.StatusServiceUnavailable, "代理管理暂不可用。")
			return
		}
		view, err := h.workspace.proxyManagement()
		writeStoreResult(w, http.StatusOK, view, err)
	case "/api/codex/relay-settings":
		h.getCodexRelaySettings(w)
	case "/api/codex/active-requests":
		h.getCodexActiveRequests(w, r)
	case "/api/codex/active-requests/events":
		h.streamCodexActiveRequests(w, r)
	case "/api/codex/overview", "/api/codex/overview/minute":
		h.getCodexOverview(w, r, path == "/api/codex/overview/minute")
	case "/api/codex/overview/live", "/api/codex/overview/trend":
		h.getCodexLive(w, r, path == "/api/codex/overview/trend")
	case "/api/codex/overview/latency":
		h.getCodexLatency(w, r)
	case "/api/codex/overview/period":
		h.getCodexPeriod(w, r)
	case "/api/codex/overview/period/requests":
		h.getCodexPeriodRequests(w, r)
	case "/api/codex/overview/cache", "/api/codex/overview/cache/requests":
		h.getCodexCache(w, r, path == "/api/codex/overview/cache/requests")
	case "/api/codex/requests":
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || len(query["scope"]) > 1 || query.Has("scope") && query.Get("scope") != "all" && query.Get("scope") != "current" {
			writeError(w, http.StatusBadRequest, "请求范围必须是 all 或 current。")
			return
		}
		page, pageSize, offset, err := parseListPage(query)
		if err != nil {
			writeStoreResult(w, http.StatusOK, nil, err)
			return
		}
		status := r.URL.Query().Get("status")
		if status != "" && status != "error" {
			writeError(w, http.StatusBadRequest, "请求状态筛选无效。")
			return
		}
		if h.workspace == nil {
			writeError(w, http.StatusServiceUnavailable, "中转请求记录暂不可用。")
			return
		}
		if query.Has("id") || query.Get("summary") == "1" || query.Has("snapshot") {
			h.getHistory(w, r, query, page, pageSize, offset)
			return
		}
		result, err := h.workspace.listCodexRequestsPage(r.Context(), page, pageSize, offset, status == "error", query.Get("scope") == "current")
		writeStoreResult(w, http.StatusOK, result, err)
	case "/api/codex/channel-stats", "/api/codex/channel-requests", "/api/group-rankings/requests":
		h.getCodexChannels(w, r)
	case "/api/official-prices", "/api/official-prices/history":
		h.getPrices(w, r)
	case "/api/group-rankings":
		h.getGroupRankings(w, r)
	case "/api/notifications", "/api/notifications/summary":
		h.getNotifications(w, r)
	case "/api/notifications/reminder":
		h.reviewReminderSettings(w, nil)
	case "/api/notifications/subscriptions":
		h.notificationSettings(w, nil)
	case "/api/notifications/feishu":
		h.feishuSettings(w, r, nil)
	case "/api/notifications/browser":
		h.browserNotifications(w, r)
	case "/api/workbench/events":
		h.workbenchEvents(w, r)
	case "/api/workbench/changes", "/api/workbench/config", "/api/workbench/filter", "/api/workbench/summary", "/api/workbench/history", "/api/workbench/review":
		h.getWorkbench(w, r)
	case "/api/state":
		state, err := h.store.state()
		writeStoreResult(w, http.StatusOK, state, err)
	case "/api/model-fingerprint/runs":
		fingerprints, ok := h.store.(interface {
			fingerprintRunsForWork(int64) ([]fingerprintRunView, error)
		})
		if !ok {
			writeError(w, http.StatusServiceUnavailable, "模型指纹旁证暂不可用。")
			return
		}
		workID, err := strconv.ParseInt(r.URL.Query().Get("work_id"), 10, 64)
		if err != nil || workID <= 0 {
			writeError(w, http.StatusBadRequest, "作品编号无效。")
			return
		}
		runs, err := fingerprints.fingerprintRunsForWork(workID)
		writeStoreResult(w, http.StatusOK, runs, err)
	case "/api/model-fingerprint/status":
		fingerprints, ok := h.store.(interface {
			fingerprintAvailable() bool
			previewFingerprintRoute(int64) (*fingerprintRouteSnapshot, error)
		})
		if !ok {
			writeError(w, http.StatusServiceUnavailable, "模型指纹旁证暂不可用。")
			return
		}
		status := map[string]any{"enabled": fingerprints.fingerprintAvailable()}
		if r.URL.Query().Has("work_id") {
			workID, err := strconv.ParseInt(r.URL.Query().Get("work_id"), 10, 64)
			if err != nil || workID <= 0 {
				writeError(w, http.StatusBadRequest, "作品编号无效。")
				return
			}
			route, err := fingerprints.previewFingerprintRoute(workID)
			if err != nil {
				writeStoreResult(w, http.StatusOK, nil, err)
				return
			}
			status["current_route"] = route
		}
		writeJSON(w, http.StatusOK, status)
	case "/api/model-fingerprint/package":
		packages, ok := h.store.(interface {
			fingerprintPackageStatus() fingerprintPackageView
		})
		if !ok {
			writeError(w, http.StatusServiceUnavailable, "模型指纹发布包管理暂不可用。")
			return
		}
		writeJSON(w, http.StatusOK, packages.fingerprintPackageStatus())
	case "/api/relays/browser/sites":
		if h.relay == nil {
			writeError(w, http.StatusServiceUnavailable, "中转站连接暂不可用。")
			return
		}
		sites, err := h.relay.db.browserRelayShortcuts()
		writeStoreResult(w, http.StatusOK, map[string]any{"sites": sites}, err)
	case "/api/relay/quotes/status":
		if h.relay == nil || h.relay.db == nil {
			writeError(w, 503, "中转站连接暂不可用。")
			return
		}
		result, err := h.relay.db.quoteStatuses()
		writeStoreResult(w, 200, result, err)
	case "/api/relay/sync/status":
		if h.relay == nil {
			writeError(w, http.StatusServiceUnavailable, "中转站连接暂不可用。")
			return
		}
		result, err := h.relay.relaySyncStatus(r.URL.Query().Get("job_id"))
		writeStoreResult(w, http.StatusOK, result, err)
	default:
		previewPath, hasPrefix := strings.CutPrefix(path, "/api/runs/")
		id, hasSuffix := strings.CutSuffix(previewPath, "/preview")
		if hasPrefix && hasSuffix && strings.Trim(id, "0123456789") == "" {
			h.preview(w, r, id)
			return
		}
		detailID, detailPath := strings.CutSuffix(previewPath, "/details")
		if hasPrefix && detailPath && strings.Trim(detailID, "0123456789") == "" && detailID != "" {
			id, err := strconv.ParseInt(detailID, 10, 64)
			if err != nil || id <= 0 {
				writeError(w, http.StatusNotFound, "检测请求不存在。")
				return
			}
			if h.workspace == nil {
				writeError(w, http.StatusServiceUnavailable, "检测详情暂不可用。")
				return
			}
			current, err := h.workspace.workbenchRead(r, func(ctx context.Context, tx *sql.Tx) (any, error) {
				var state benchmarkState
				err := loadRunDetails(ctx, tx, &state, id)
				return state.Runs, err
			})
			if err != nil {
				writeStoreResult(w, http.StatusOK, nil, err)
				return
			}
			for _, run := range current.([]runView) {
				if run.ID == id {
					writeJSON(w, http.StatusOK, struct {
						runView
						Automatic         *bool  `json:"automatic"`
						NodeName          string `json:"node_name"`
						EgressMode        string `json:"egress_mode"`
						ProxyName         string `json:"proxy_name,omitempty"`
						UpstreamRequestID string `json:"upstream_request_id,omitempty"`
						EstimateAmount    string `json:"estimate_amount,omitempty"`
						InputAmount       string `json:"input_amount,omitempty"`
						CacheAmount       string `json:"cache_amount,omitempty"`
						OutputAmount      string `json:"output_amount,omitempty"`
						Currency          string `json:"currency,omitempty"`
						EstimateNote      string `json:"estimate_note,omitempty"`
					}{run, run.Automatic, run.NodeName, run.EgressMode, run.ProxyName, run.UpstreamRequestID, run.EstimateAmount, run.InputAmount, run.CacheAmount, run.OutputAmount, run.Currency, run.EstimateNote})
					return
				}
			}
			writeError(w, http.StatusNotFound, "检测请求不存在。")
			return
		}
		writeError(w, http.StatusNotFound, "页面不存在。")
	}
}

func (h *benchmarkHandler) post(w http.ResponseWriter, r *http.Request) {
	path := r.URL.EscapedPath()
	token := sessionToken(r)
	if path != "/api/login" && !h.active(token) {
		writeError(w, http.StatusUnauthorized, "请先输入访问密码。")
		return
	}
	requestSecure, validOrigin := h.requestSecurity(r)
	if !validOrigin {
		writeError(w, http.StatusForbidden, "请从本站页面提交。")
		return
	}
	requestLimit := int64(maxJSONBytes)
	if path == "/api/relay/browser/prepare" || path == "/api/relay/browser/sync" || path == "/api/relay/browser/reconcile" || path == "/api/relay/sync/browser/finish" || path == "/api/relay/quotes/browser/finish" {
		requestLimit = int64(maxStationBytes)
	}
	data, ok := readRequestJSON(w, r, requestLimit)
	if !ok {
		return
	}
	if path == "/api/notifications/feishu" || path == "/api/notifications/feishu/test" {
		h.feishuSettings(w, r, data)
		return
	}
	if path == "/api/notifications/subscriptions" {
		h.notificationSettings(w, data)
		return
	}
	if path == "/api/codex/quality/recovery/restart" {
		if h.workspace == nil {
			writeError(w, http.StatusServiceUnavailable, "恢复计划暂不可用。")
			return
		}
		var confirm bool
		if json.Unmarshal(data["confirm"], &confirm) != nil || !confirm {
			writeError(w, http.StatusBadRequest, "请确认重启恢复计划。")
			return
		}
		delete(data, "confirm")
		target, valid := readDetectionTarget(w, data)
		if valid {
			writeStoreResult(w, http.StatusOK, target, h.workspace.restartPelicanRecovery(target))
		}
		return
	}
	if path == "/api/notifications/reminder" {
		h.reviewReminderSettings(w, data)
		return
	}
	if action, ok := strings.CutPrefix(path, "/api/notifications/"); ok {
		h.readNotifications(w, action, data)
		return
	}
	if action, ok := strings.CutPrefix(path, "/api/relay/browser/"); ok {
		if action != "prepare" && action != "sync" && action != "discover" && action != "reconcile" && action != "station" {
			writeError(w, http.StatusNotFound, "接口不存在。")
			return
		}
		if h.relay == nil {
			writeError(w, http.StatusServiceUnavailable, "中转站连接暂不可用。")
			return
		}
		if action == "station" {
			body, err := json.Marshal(data)
			var input browserStationRequest
			decoder := json.NewDecoder(bytes.NewReader(body))
			decoder.DisallowUnknownFields()
			if err != nil || decoder.Decode(&input) != nil {
				writeError(w, http.StatusBadRequest, "浏览器同步参数格式有误。")
				return
			}
			result, err := h.relay.browserStation(input, token)
			writeStoreResult(w, http.StatusOK, result, err)
			return
		}
		if action == "discover" {
			var address string
			if len(data) != 1 || json.Unmarshal(data["address"], &address) != nil {
				writeError(w, http.StatusBadRequest, "请输入有效的 HTTPS 站点地址。")
				return
			}
			result, err := h.relay.browserRelayDiscover(r.Context(), address, token)
			if errors.Is(err, errRelayAddress) {
				err = validationError("请输入公开可访问的 HTTPS 站点地址。")
			}
			writeStoreResult(w, http.StatusOK, result, err)
			return
		}
		body, err := json.Marshal(data)
		var in browserRelayRequest
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.DisallowUnknownFields()
		if err != nil || decoder.Decode(&in) != nil {
			writeError(w, http.StatusBadRequest, "浏览器同步参数格式有误。")
			return
		}
		in.workspaceSession = token
		result, err := h.relay.browserRelay(r.Context(), action, in)
		if errors.Is(err, browserDiscoveryExpired) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error(), "code": "discovery_expired"})
			return
		}
		writeStoreResult(w, http.StatusOK, result, err)
		return
	}
	switch path {
	case "/api/relay/quotes/check", "/api/relay/quotes/browser/claim", "/api/relay/quotes/browser/finish":
		if h.relay == nil || h.relay.db == nil {
			writeError(w, 503, "中转站连接暂不可用。")
			return
		}
		body, _ := json.Marshal(data)
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.DisallowUnknownFields()
		var in quoteRequest
		var finish quoteResult
		var result any
		var err error
		if path == "/api/relay/quotes/browser/finish" {
			if decoder.Decode(&finish) != nil {
				writeError(w, 400, "核价结果格式有误。")
				return
			}
			result, err = h.relay.finishQuote(r.Context(), finish, token)
		} else {
			if decoder.Decode(&in) != nil {
				writeError(w, 400, "核价参数格式有误。")
				return
			}
			if path == "/api/relay/quotes/check" {
				var statuses []quoteStatus
				statuses, err = h.relay.db.quoteStatuses()
				result = statuses
				if err == nil && (in.ConnectionID != 0 || in.StationID != 0) {
					err = validationError("未找到支持核价的站点。")
					for _, q := range statuses {
						if (in.ConnectionID != 0 && q.ConnectionID != in.ConnectionID) ||
							(in.ConnectionID == 0 && (in.StationID == 0 || q.StationID != in.StationID)) {
							continue
						}
						in.ConnectionID = q.ConnectionID
						result, err = h.relay.startQuote(r.Context(), in, token, q.Personal)
						break
					}
				}
			} else {
				result, err = h.relay.startQuote(r.Context(), in, token, path == "/api/relay/quotes/check")
			}
		}
		writeStoreResult(w, 200, result, err)
	case "/api/relay/sync/browser/claim", "/api/relay/sync/browser/finish":
		if h.relay == nil {
			writeError(w, http.StatusServiceUnavailable, "中转站连接暂不可用。")
			return
		}
		body, err := json.Marshal(data)
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.DisallowUnknownFields()
		var result map[string]any
		if path == "/api/relay/sync/browser/claim" {
			var input relaySyncBrowserClaim
			if err != nil || decoder.Decode(&input) != nil {
				writeError(w, http.StatusBadRequest, "浏览器更新任务参数格式有误。")
				return
			}
			result, err = h.relay.claimBrowserSync(input)
		} else {
			var input relaySyncBrowserFinish
			if err != nil || decoder.Decode(&input) != nil {
				writeError(w, http.StatusBadRequest, "浏览器更新结果参数格式有误。")
				return
			}
			result, err = h.relay.finishBrowserSync(input)
		}
		writeStoreResult(w, http.StatusOK, result, err)
	case "/api/official-prices/proxy", "/api/official-prices/sync", "/api/official-prices/confirm", "/api/official-prices/reject":
		h.priceAction(w, path, data)
	case "/api/relay/access/verify", "/api/relay/access/save", "/api/relay/access/remove", "/api/relay/access/sync":
		if h.relay == nil || h.relay.db == nil {
			writeError(w, 503, "中转站连接暂不可用。")
			return
		}
		var input accessRequest
		body, _ := json.Marshal(data)
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&input) != nil {
			writeError(w, 400, "访问令牌配置格式有误。")
			return
		}
		result, err := h.relay.accessAction(r.Context(), strings.TrimPrefix(path, "/api/relay/access/"), input)
		writeStoreResult(w, http.StatusOK, result, err)
	case "/api/relay/sync/start":
		body, err := json.Marshal(data)
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.DisallowUnknownFields()
		var input relaySyncStart
		if err != nil || decoder.Decode(&input) != nil {
			writeError(w, http.StatusBadRequest, "更新参数格式有误。")
			return
		}
		if h.relay == nil {
			writeError(w, http.StatusServiceUnavailable, "中转站连接暂不可用。")
			return
		}
		result, err := h.relay.startRelaySync(input)
		writeStoreResult(w, http.StatusAccepted, result, err)
	case "/api/login":
		h.login(w, r, data["password"], requestSecure)
	case "/api/workspace/password":
		h.updateWorkspacePassword(w, data)
	case "/api/codex/relay-group", "/api/codex/key/issue", "/api/codex/key/reveal", "/api/codex/key/revoke":
		h.updateCodexRelaySettings(w, path, data)
	case "/api/logout":
		h.mu.Lock()
		delete(h.sessions, token)
		h.mu.Unlock()
		h.setCookie(w, "", -1, requestSecure)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	case "/api/model-settings":
		var model string
		if len(data) != 1 || json.Unmarshal(data["default_model"], &model) != nil {
			writeError(w, http.StatusBadRequest, "默认模型设置无效。")
			return
		}
		model, err := h.store.saveDefaultGPTModel(model)
		writeStoreResult(w, http.StatusOK, map[string]string{"default_model": model}, err)
	case "/api/detection-timeout-settings":
		var input detectionTimeoutSettingsView
		if len(data) != 2 || json.Unmarshal(data["total_timeout_ms"], &input.TotalTimeoutMS) != nil ||
			json.Unmarshal(data["idle_timeout_ms"], &input.IdleTimeoutMS) != nil {
			writeError(w, http.StatusBadRequest, "检测生成时限设置无效。")
			return
		}
		settings, err := detectionTimeoutSettingsFromMilliseconds(input)
		if err != nil {
			writeStoreResult(w, http.StatusOK, nil, err)
			return
		}
		saved, err := h.store.saveDetectionTimeoutSettings(settings)
		writeStoreResult(w, http.StatusOK, detectionTimeoutSettingsResponse(saved), err)
	case "/api/workspace-settings":
		var proxyURL string
		var view detectionTimeoutSettingsView
		auto := &autoPelicanSettings{}
		expectedFields := 3
		thresholdRaw, hasThreshold := data["auto_pelican_request_threshold"]
		retryRaw, hasRetry := data["auto_pelican_retry_count"]
		validityRaw, hasValidity := data["auto_pelican_validity_minutes"]
		cooldownRaw, hasCooldown := data["auto_pelican_cooldown_minutes"]
		for _, option := range []struct {
			name, message string
			value, set    *bool
		}{
			{"auto_pelican_recovery_enabled", "请指定自动恢复检测开关。", &auto.RecoveryEnabled, &auto.recoverySet},
			{"auto_pelican_pass_slowdown", "请指定连续过关降频开关。", &auto.PassSlowdown, &auto.passSlowdownSet},
			{"auto_pelican_pending_limit", "请指定待评审限制开关。", &auto.PendingLimit, &auto.pendingLimitSet},
			{"auto_pelican_enabled", "请指定自动鹈鹕测试开关。", &auto.Enabled, &auto.enabledSet},
		} {
			raw, present := data[option.name]
			if !present {
				continue
			}
			var value *bool
			if json.Unmarshal(raw, &value) != nil || value == nil {
				writeError(w, http.StatusBadRequest, option.message)
				return
			}
			*option.value, *option.set = *value, true
			expectedFields++
		}
		if hasValidity {
			expectedFields++
			if json.Unmarshal(validityRaw, &auto.ValidityMinutes) != nil || !validPelicanValidity(auto.ValidityMinutes) {
				writeError(w, http.StatusBadRequest, invalidValidity)
				return
			}
		}
		if hasCooldown {
			expectedFields++
			if json.Unmarshal(cooldownRaw, &auto.CooldownMinutes) != nil || !validPelicanCooldown(auto.CooldownMinutes, auto.ValidityMinutes) {
				writeError(w, http.StatusBadRequest, invalidCooldown)
				return
			}
		}
		if hasThreshold {
			expectedFields++
			if json.Unmarshal(thresholdRaw, &auto.RequestThreshold) != nil || auto.RequestThreshold == 0 {
				writeError(w, http.StatusBadRequest, "基础请求阈值必须为 1–4,294,967,295 次。")
				return
			}
		}
		if hasRetry {
			expectedFields++
			var retries *int
			if json.Unmarshal(retryRaw, &retries) != nil || retries == nil || *retries < 0 || *retries > maxAutoPelicanRetryCount {
				writeError(w, http.StatusBadRequest, "自动鹈鹕测试失败重试次数必须为 0–10 次。")
				return
			}
			auto.RetryCount, auto.retryCountSet = *retries, true
		}
		if len(data) != expectedFields || json.Unmarshal(data["proxy_url"], &proxyURL) != nil ||
			json.Unmarshal(data["total_timeout_ms"], &view.TotalTimeoutMS) != nil ||
			json.Unmarshal(data["idle_timeout_ms"], &view.IdleTimeoutMS) != nil {
			writeError(w, http.StatusBadRequest, "工作台设置格式有误。")
			return
		}
		timeouts, err := detectionTimeoutSettingsFromMilliseconds(view)
		if err != nil {
			writeStoreResult(w, http.StatusOK, nil, err)
			return
		}
		settingsStore, ok := h.store.(workspaceSettingsStore)
		if !ok {
			writeError(w, http.StatusServiceUnavailable, "工作台设置暂不可用。")
			return
		}
		if expectedFields == 3 {
			auto = nil
		}
		settings, err := settingsStore.saveWorkspaceSettings(proxyURL, timeouts, auto)
		writeStoreResult(w, http.StatusOK, settings, err)
	case "/api/proxy/probe/latency", "/api/proxy/probe/download":
		var id string
		if len(data) != 1 || json.Unmarshal(data["proxy_node_id"], &id) != nil || len(id) != 64 {
			writeError(w, http.StatusBadRequest, "节点编号无效。")
			return
		}
		kind := strings.TrimPrefix(path, "/api/proxy/probe/")
		result, err := h.workspace.measureSpeed(r.Context(), id, kind)
		writeStoreResult(w, http.StatusOK, result, err)
	case "/api/proxy/subscriptions/update":
		var input proxySubscriptionInput
		var id int64
		if len(data) != 4 || json.Unmarshal(data["id"], &id) != nil || id <= 0 || json.Unmarshal(data["name"], &input.Name) != nil || json.Unmarshal(data["url"], &input.URL) != nil || json.Unmarshal(data["auto_refresh_hours"], &input.AutoRefreshHours) != nil {
			writeError(w, http.StatusBadRequest, "订阅设置格式有误。")
			return
		}
		view, err := h.workspace.updateProxySubscription(r.Context(), id, input)
		writeStoreResult(w, http.StatusOK, view, err)
	case "/api/proxy/subscriptions":
		var input proxySubscriptionInput
		if len(data) != 3 || json.Unmarshal(data["name"], &input.Name) != nil || json.Unmarshal(data["url"], &input.URL) != nil ||
			json.Unmarshal(data["auto_refresh_hours"], &input.AutoRefreshHours) != nil {
			writeError(w, http.StatusBadRequest, "订阅设置格式有误。")
			return
		}
		view, err := h.workspace.createProxySubscription(r.Context(), input)
		writeStoreResult(w, http.StatusOK, view, err)
	case "/api/proxy/endpoints":
		var input proxyEndpointInput
		if len(data) != 2 || json.Unmarshal(data["name"], &input.Name) != nil || json.Unmarshal(data["url"], &input.URL) != nil {
			writeError(w, http.StatusBadRequest, "外部代理端点格式有误。")
			return
		}
		view, err := h.workspace.createProxyEndpoint(input)
		writeStoreResult(w, http.StatusOK, view, err)
	case "/api/proxy/subscriptions/refresh":
		var input struct {
			ID int64 `json:"id"`
		}
		if len(data) != 1 || json.Unmarshal(data["id"], &input.ID) != nil || input.ID <= 0 {
			writeError(w, http.StatusBadRequest, "订阅编号无效。")
			return
		}
		err := h.workspace.refreshProxySubscription(r.Context(), input.ID)
		view, viewErr := h.workspace.proxyManagement()
		if viewErr != nil {
			writeStoreResult(w, http.StatusOK, nil, viewErr)
			return
		}
		writeStoreResult(w, http.StatusOK, view, err)
	case "/api/proxy/subscriptions/delete":
		var input struct {
			ID int64 `json:"id"`
		}
		if len(data) != 1 || json.Unmarshal(data["id"], &input.ID) != nil || input.ID <= 0 {
			writeError(w, http.StatusBadRequest, "订阅编号无效。")
			return
		}
		err := h.workspace.deleteProxySubscription(input.ID)
		view, viewErr := h.workspace.proxyManagement()
		if viewErr != nil {
			writeStoreResult(w, http.StatusOK, nil, viewErr)
			return
		}
		writeStoreResult(w, http.StatusOK, view, err)
	case "/api/site-egress":
		h.egress(w, data)
	case "/api/proxy/bindings", "/api/station-upstream-proxy", "/api/proxy/probe-target", "/api/proxy/probe/channel", "/api/proxy/probe/node":
		writeError(w, 410, "旧绑定已停用，请在模型与接入设置站点出站。")
	case "/api/station-generation-url":
		var stationID int64
		var baseURL *string
		if len(data) != 2 || json.Unmarshal(data["station_id"], &stationID) != nil || stationID <= 0 ||
			json.Unmarshal(data["generation_base_url"], &baseURL) != nil || baseURL == nil {
			writeError(w, http.StatusBadRequest, "站点或生成 API 地址无效。")
			return
		}
		saved, err := h.store.saveStationGenerationURL(stationID, *baseURL)
		writeStoreResult(w, http.StatusOK, map[string]string{"generation_base_url": saved}, err)
	case "/api/group-model":
		var input struct {
			StationID int64  `json:"station_id"`
			GroupID   int64  `json:"group_id"`
			Model     string `json:"model"`
		}
		if body, err := json.Marshal(data); err != nil || len(data) != 3 || json.Unmarshal(body, &input) != nil {
			writeError(w, http.StatusBadRequest, "分组模型设置无效。")
			return
		}
		group, err := h.store.saveGroupGPTModel(input.StationID, input.GroupID, input.Model)
		writeStoreResult(w, http.StatusOK, group, err)
	case "/api/models":
		h.models(w, r, data)
	case "/api/detection/default-model":
		h.saveDetectionDefaultModel(w, data)
	case "/api/detection/runs":
		h.startDetection(w, data)
	case "/api/model-fingerprint/runs":
		var input struct {
			WorkID       int64  `json:"work_id"`
			SubmissionID string `json:"submission_id"`
		}
		body, decodeErr := json.Marshal(data)
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.DisallowUnknownFields()
		if decodeErr != nil || decoder.Decode(&input) != nil || input.WorkID <= 0 || !validFingerprintSubmissionID(input.SubmissionID) {
			writeError(w, http.StatusBadRequest, "作品或提交编号无效。")
			return
		}
		fingerprints, ok := h.store.(interface {
			startFingerprintRun(int64, string) (int64, error)
		})
		if !ok {
			writeError(w, http.StatusServiceUnavailable, "模型指纹旁证暂不可用。")
			return
		}
		id, err := fingerprints.startFingerprintRun(input.WorkID, input.SubmissionID)
		writeStoreResult(w, http.StatusAccepted, map[string]int64{"id": id}, err)
	case "/api/model-fingerprint/cancel":
		var input struct {
			WorkID int64 `json:"work_id"`
			RunID  int64 `json:"run_id"`
		}
		body, decodeErr := json.Marshal(data)
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.DisallowUnknownFields()
		if decodeErr != nil || decoder.Decode(&input) != nil || len(data) != 2 || input.WorkID <= 0 || input.RunID <= 0 {
			writeError(w, http.StatusBadRequest, "作品或运行编号无效。")
			return
		}
		fingerprints, ok := h.store.(interface {
			cancelFingerprintRun(int64, int64) error
		})
		if !ok {
			writeError(w, http.StatusServiceUnavailable, "模型指纹旁证暂不可用。")
			return
		}
		writeStoreResult(w, http.StatusOK, map[string]bool{"cancelled": true}, fingerprints.cancelFingerprintRun(input.WorkID, input.RunID))
	case "/api/model-fingerprint/package":
		var input struct {
			Action  string `json:"action"`
			Dir     string `json:"directory"`
			Digest  string `json:"digest"`
			Version string `json:"version"`
		}
		body, decodeErr := json.Marshal(data)
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.DisallowUnknownFields()
		if decodeErr != nil || decoder.Decode(&input) != nil || input.Action == "" {
			writeError(w, http.StatusBadRequest, "模型指纹发布包操作无效。")
			return
		}
		packages, ok := h.store.(interface {
			switchFingerprintPackage(fingerprintPackage) error
			rollbackFingerprintPackage() error
			disableFingerprintPackage() error
			revokeFingerprintPackage(string) error
			fingerprintPackageStatus() fingerprintPackageView
		})
		if !ok {
			writeError(w, http.StatusServiceUnavailable, "模型指纹发布包管理暂不可用。")
			return
		}
		var err error
		switch input.Action {
		case "activate":
			err = packages.switchFingerprintPackage(fingerprintPackage{Directory: input.Dir, Digest: input.Digest, Version: input.Version})
		case "rollback":
			err = packages.rollbackFingerprintPackage()
		case "revoke":
			err = packages.revokeFingerprintPackage(input.Version)
		case "disable":
			err = packages.disableFingerprintPackage()
		default:
			writeError(w, http.StatusBadRequest, "模型指纹发布包操作不受支持。")
			return
		}
		writeStoreResult(w, http.StatusOK, packages.fingerprintPackageStatus(), err)
	case "/api/runs":
		if len(data["targets"]) != 0 {
			var targets []RunTarget
			if err := json.Unmarshal(data["targets"], &targets); err != nil || len(targets) == 0 {
				writeError(w, http.StatusBadRequest, "请选择至少一个有效分组。")
				return
			}
			ids, err := h.store.startGroupRuns(targets)
			writeStoreResult(w, http.StatusAccepted, map[string][]int64{"ids": ids}, err)
			return
		}
		var stations []int64
		if err := json.Unmarshal(data["station_ids"], &stations); err != nil || len(stations) == 0 {
			writeError(w, http.StatusBadRequest, "请选择至少一个有效站点。")
			return
		}
		ids, err := h.store.startRuns(stations)
		writeStoreResult(w, http.StatusAccepted, map[string][]int64{"ids": ids}, err)
	default:
		fingerprintPath, hasFingerprintPrefix := strings.CutPrefix(path, "/api/model-fingerprint/runs/")
		runID, hasCancelSuffix := strings.CutSuffix(fingerprintPath, "/cancel")
		if hasFingerprintPrefix && hasCancelSuffix && runID != "" && strings.Trim(runID, "0123456789") == "" {
			var input struct {
				WorkID int64 `json:"work_id"`
			}
			if len(data) != 1 || json.Unmarshal(data["work_id"], &input.WorkID) != nil || input.WorkID <= 0 {
				writeError(w, http.StatusBadRequest, "作品编号无效。")
				return
			}
			id, err := strconv.ParseInt(runID, 10, 64)
			if err != nil || id <= 0 {
				writeError(w, http.StatusBadRequest, "运行编号无效。")
				return
			}
			fingerprints, ok := h.store.(interface {
				cancelFingerprintRun(int64, int64) error
			})
			if !ok {
				writeError(w, http.StatusServiceUnavailable, "模型指纹旁证暂不可用。")
				return
			}
			err = fingerprints.cancelFingerprintRun(input.WorkID, id)
			if errors.Is(err, sql.ErrNoRows) {
				writeError(w, http.StatusNotFound, "作品或模型指纹运行不存在。")
				return
			}
			writeStoreResult(w, http.StatusAccepted, map[string]int64{"id": id}, err)
			return
		}
		runPath, hasPrefix := strings.CutPrefix(path, "/api/runs/")
		id, hasSuffix := strings.CutSuffix(runPath, "/judgment")
		if hasPrefix && hasSuffix && strings.Trim(id, "0123456789") == "" {
			h.saveJudgment(w, id, data)
			return
		}
		writeError(w, http.StatusNotFound, "接口不存在。")
	}
}

func (h *benchmarkHandler) models(w http.ResponseWriter, r *http.Request, data map[string]json.RawMessage) {
	var input modelsRequest
	for _, field := range []struct {
		name        string
		destination any
	}{
		{"station_id", &input.StationID},
		{"group_id", &input.GroupID},
		{"base_url", &input.BaseURL},
	} {
		if raw, exists := data[field.name]; exists {
			if err := json.Unmarshal(raw, field.destination); err != nil {
				writeError(w, http.StatusBadRequest, "模型查询参数格式有误。")
				return
			}
		}
	}
	input.BaseURL = strings.TrimSpace(input.BaseURL)
	if _, err := openai.ModelsEndpoint(input.BaseURL); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	if input.StationID <= 0 || input.GroupID <= 0 || len(data) != 3 {
		writeError(w, http.StatusBadRequest, "请选择已保存的分组。")
		return
	}
	apiKey, useRelayTransport, err := h.store.lookupGroupCredentials(input.StationID, input.GroupID, input.BaseURL)
	if err != nil {
		writeStoreResult(w, http.StatusOK, nil, err)
		return
	}

	transport := http.DefaultTransport
	if useRelayTransport {
		transport = safeRelayTransport
	}
	if proxyStore, ok := h.store.(interface {
		stationTransport(int64, bool) (http.RoundTripper, error)
	}); ok {
		transport, err = proxyStore.stationTransport(input.StationID, useRelayTransport)
		if err != nil {
			writeStoreResult(w, http.StatusOK, nil, err)
			return
		}
	}
	models, err := fetchModelsWithTransport(r.Context(), input.BaseURL, apiKey, transport)
	if t, ok := transport.(*catalogTrip); ok && r.Context().Err() == nil {
		t.finish(err == nil)
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	if len(models) == 0 {
		writeJSON(w, http.StatusOK, map[string][]string{"models": models})
		return
	}
	if err := h.store.saveGroupModels(input.StationID, input.GroupID, input.BaseURL, apiKey, models); err != nil {
		writeStoreResult(w, http.StatusOK, nil, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string][]string{"models": models})
}

func (h *benchmarkHandler) preview(w http.ResponseWriter, r *http.Request, rawID string) {
	id, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusNotFound, "作品尚未生成或不存在。")
		return
	}
	var html string
	if h.workspace == nil {
		html, err = h.store.preview(id)
	} else {
		var result any
		result, err = h.workspace.workbenchRead(r, func(ctx context.Context, tx *sql.Tx) (any, error) {
			var body string
			err := tx.QueryRowContext(ctx, "SELECT html FROM runs WHERE id = ? AND status = 'success'", id).Scan(&body)
			return body, err
		})
		if err == nil {
			html = result.(string)
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "作品尚未生成或不存在。")
		return
	}
	if err != nil {
		writeStoreResult(w, http.StatusOK, nil, err)
		return
	}
	w.Header().Set("Content-Security-Policy", previewPolicy)
	writeBody(w, http.StatusOK, "text/html; charset=utf-8", []byte(html))
}

func (h *benchmarkHandler) requestSecurity(r *http.Request) (bool, bool) {
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return h.secureCookie || r.TLS != nil, true
	}
	if len(origins) != 1 {
		return false, false
	}
	origin, secure, ok := canonicalOrigin(origins[0])
	if !ok {
		return false, false
	}
	requestScheme := "http"
	if r.TLS != nil || h.secureCookie {
		requestScheme = "https"
	}
	requestOrigin, _, validHost := canonicalOrigin(requestScheme + "://" + r.Host)
	if !validHost {
		return false, false
	}
	if origin == requestOrigin {
		return secure, true
	}
	if secure {
		return false, false
	}
	parsed, err := url.Parse(origin)
	if err != nil {
		return false, false
	}
	host := strings.ToLower(parsed.Hostname())
	address, err := netip.ParseAddr(host)
	localOrigin, _, validLocalOrigin := canonicalOrigin("http://" + r.Host)
	return false, err == nil && address.IsLoopback() && validLocalOrigin && origin == localOrigin
}

func (h *benchmarkHandler) sameOrigin(r *http.Request) bool {
	_, valid := h.requestSecurity(r)
	return valid
}

func canonicalOrigin(raw string) (string, bool, bool) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Opaque != "" || parsed.User != nil || parsed.Host == "" ||
		parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", false, false
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false, false
	}
	host := strings.ToLower(parsed.Hostname())
	if host == "" {
		return "", false, false
	}
	port := parsed.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		host += ":" + port
	}
	return scheme + "://" + host, scheme == "https", true
}

func (h *benchmarkHandler) login(w http.ResponseWriter, r *http.Request, rawPassword json.RawMessage, secure bool) {
	var password *string
	if err := json.Unmarshal(rawPassword, &password); err != nil || password == nil {
		writeError(w, http.StatusBadRequest, "请输入访问密码。")
		return
	}
	address, _ := netip.ParseAddrPort(r.RemoteAddr)
	client := address.Addr().Unmap().WithZone("")
	if h.secureCookie && client.IsLoopback() {
		// The HTTPS reverse proxy replaces this header with its client's address.
		if forwarded, err := netip.ParseAddr(r.Header.Get("X-Real-IP")); err == nil {
			client = forwarded.Unmap().WithZone("")
		}
	}

	status, err := h.verifyLogin(client, *password)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "暂时无法验证访问密码，请稍后重试。")
		return
	}
	switch status {
	case http.StatusOK:
		h.setCookie(w, h.createSession(), int(sessionLifetime/time.Second), secure)
		writeJSON(w, status, map[string]bool{"ok": true})
	case http.StatusTooManyRequests:
		w.Header().Set("Retry-After", strconv.Itoa(int(loginWindow/time.Second)))
		writeError(w, status, "尝试次数过多，请在五分钟后重试。")
	default:
		writeError(w, status, "访问密码有误，请重新输入。")
	}
}

func (h *benchmarkHandler) createSession() string {
	h.mu.Lock()
	defer h.mu.Unlock()

	now := time.Now()
	if !now.Before(h.nextCleanup) {
		for token, expiry := range h.sessions {
			if !now.Before(expiry) {
				delete(h.sessions, token)
			}
		}
		h.nextCleanup = now.Add(loginWindow)
	}

	var tokenBytes [32]byte
	rand.Read(tokenBytes[:])
	token := base64.RawURLEncoding.EncodeToString(tokenBytes[:])
	h.sessions[token] = now.Add(sessionLifetime)
	return token
}

func (h *benchmarkHandler) active(token string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	expiry, ok := h.sessions[token]
	if ok && !time.Now().Before(expiry) {
		delete(h.sessions, token)
		return false
	}
	return ok
}

func (h *benchmarkHandler) setCookie(w http.ResponseWriter, token string, age int, secure bool) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    token,
		Path:     "/",
		MaxAge:   age,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   secure,
	})
}

func sessionToken(r *http.Request) string {
	cookie, err := r.Cookie(sessionCookie)
	if err != nil {
		return ""
	}
	return cookie.Value
}

func readRequestJSON(w http.ResponseWriter, r *http.Request, maxBytes int64) (map[string]json.RawMessage, bool) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "请求需要使用 JSON 格式。")
		return nil, false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	body, err := io.ReadAll(r.Body)
	var sizeError *http.MaxBytesError
	if errors.As(err, &sizeError) || (err == nil && len(body) == 0) {
		writeError(w, http.StatusRequestEntityTooLarge, "请求大小超出范围或为空。")
		return nil, false
	}
	if err != nil || !utf8.Valid(body) {
		writeError(w, http.StatusBadRequest, "无法读取 JSON 请求。")
		return nil, false
	}
	var data map[string]json.RawMessage
	err = json.Unmarshal(body, &data)
	var typeError *json.UnmarshalTypeError
	if errors.As(err, &typeError) || (data == nil && err == nil) {
		writeError(w, http.StatusBadRequest, "请求格式有误。")
		return nil, false
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "无法读取 JSON 请求。")
		return nil, false
	}
	return data, true
}

func writeStoreResult(w http.ResponseWriter, status int, data any, err error) {
	var validation validationError
	switch {
	case err == nil:
		writeJSON(w, status, data)
	case errors.Is(err, relaytransport.ErrNoRoute), errors.Is(err, relaytransport.ErrProxyUnavailable):
		writeError(w, 503, err.Error())
	case errors.Is(err, errHistoryChanged):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "history_changed"})
	case errors.Is(err, errGroupRunActive):
		writeJSON(w, http.StatusConflict, map[string]string{"error": errGroupRunActive.Error(), "code": "group_run_active"})
	case errors.As(err, &validation):
		writeError(w, http.StatusBadRequest, validation.Error())
	default:
		attrs := []any{"event", "store.operation_failed", "status", status}
		if requestID := logging.RequestIDFromWriter(w); requestID != "" {
			attrs = append(attrs, "http_request_id", requestID)
		}
		attrs = append(attrs, logging.ErrorAttrs(err)...)
		slog.Error("store.operation_failed", attrs...)
		writeError(w, http.StatusServiceUnavailable, "暂时无法连接数据库，请稍后重试。")
	}
}

func redirectTo(w http.ResponseWriter, location string) {
	w.Header().Set("Location", location)
	writeBody(w, http.StatusSeeOther, "text/plain; charset=utf-8", nil)
}

func (h *benchmarkHandler) writeWorkspace(w http.ResponseWriter) {
	if h.workspace == nil || len(h.workspace.serviceNodes) < 2 {
		writeAsset(w, "index.html", "text/html")
		return
	}
	body, err := web.ReadFile("index.html")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "页面暂时无法加载。")
		return
	}
	data, _ := json.Marshal(map[string]any{"current": h.workspace.nodeID, "nodes": h.workspace.serviceNodes})
	body = bytes.Replace(body, []byte(`name="service-nodes" content=""`), []byte(`name="service-nodes" content="`+html.EscapeString(string(data))+`"`), 1)
	writeBody(w, http.StatusOK, "text/html; charset=utf-8", body)
}

func writeAsset(w http.ResponseWriter, name, mimeType string) {
	body, err := web.ReadFile(name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "页面暂时无法加载。")
		return
	}
	writeBody(w, http.StatusOK, mimeType+"; charset=utf-8", body)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	body, err := json.Marshal(data)
	if err != nil {
		status = http.StatusInternalServerError
		body = []byte(`{"error":"响应暂时无法生成。"}`)
	}
	writeBody(w, status, "application/json; charset=utf-8", body)
}

func writeBody(w http.ResponseWriter, status int, mimeType string, body []byte) {
	w.Header().Set("Content-Type", mimeType)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	if len(body) != 0 {
		_, _ = w.Write(body)
	}
}

func (h *benchmarkHandler) egress(w http.ResponseWriter, data map[string]json.RawMessage) {
	if h.workspace == nil {
		writeError(w, 503, "站点出站暂不可用。")
		return
	}
	if data != nil {
		var in egressInput
		if len(data) != 4 || json.Unmarshal(data["station_id"], &in.StationID) != nil || json.Unmarshal(data["mode"], &in.Mode) != nil || json.Unmarshal(data["proxy_node_id"], &in.ProxyID) != nil || json.Unmarshal(data["config_version"], &in.Version) != nil {
			writeError(w, 400, "站点出站配置无效。")
			return
		}
		if err := h.workspace.configureEgress(in); err != nil {
			writeStoreResult(w, 200, nil, err)
			return
		}
	}
	v, err := h.workspace.egressView()
	writeStoreResult(w, 200, v, err)
}
