package relaygauge

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"relaygauge/internal/relayprotocol"
)

type relaySelection struct {
	GroupID       string `json:"group_id"`
	KeyID         string `json:"key_id"`
	Model         string `json:"model"`
	ExpectedModel string `json:"expected_model"`
	Name          string `json:"name"`
	LocalGroupID  int64  `json:"local_group_id"`
}

type relayRequest struct {
	State        string           `json:"state"`
	ConnectionID int64            `json:"connection_id"`
	StationID    int64            `json:"station_id"`
	StationName  string           `json:"station_name"`
	Platform     string           `json:"platform"`
	BaseURL      string           `json:"base_url"`
	Username     string           `json:"username"`
	Password     string           `json:"password"`
	ChallengeID  string           `json:"challenge_id"`
	Code         string           `json:"code"`
	Refresh      bool             `json:"refresh"`
	GroupID      string           `json:"group_id"`
	KeyID        string           `json:"key_id"`
	Groups       []relaySelection `json:"groups"`
}

type relayChallenge struct {
	connection relayConnection
	session    relayprotocol.Session
	owner      string
	expires    time.Time
}

type relayService struct {
	browserStationMu sync.Mutex
	browserStations  map[browserStationKey]*browserStationLease
	oauth            *relayOAuth
	db               *store
	factory          func(string, string) (relayprotocol.Protocol, error)
	locks            map[int64]*relayConnectionLock
	mu               sync.Mutex
	challenges       map[string]relayChallenge
	syncJob          *relaySyncJob
}

type relayConnectionLock struct {
	mu    sync.Mutex
	users int // includes waiters
}

func (s *relayService) lockConnection(id int64) func() {
	s.mu.Lock()
	if s.locks == nil {
		s.locks = make(map[int64]*relayConnectionLock)
	}
	lock := s.locks[id]
	if lock == nil {
		lock = &relayConnectionLock{}
		s.locks[id] = lock
	}
	lock.users++
	s.mu.Unlock()

	lock.mu.Lock()
	return func() {
		lock.mu.Unlock()
		s.mu.Lock()
		lock.users--
		if lock.users == 0 {
			delete(s.locks, id)
		}
		s.mu.Unlock()
	}
}

func newRelayService(db *store) *relayService {
	return &relayService{
		db: db, challenges: make(map[string]relayChallenge),
		oauth: newRelayOAuth(),
	}
}

func (s *relayService) protocolFor(platform, gateway string, stationID int64) (relayprotocol.Protocol, error) {
	if s.factory != nil {
		return s.factory(platform, gateway)
	}
	transport, err := s.relayTransport(stationID)
	if err != nil {
		return nil, err
	}
	return relayprotocol.New(platform, gateway, transport)
}

// Protocol and station synchronization have no selected-model context, so
// they deliberately use direct egress. Explicit model-list refreshes enter
// through /api/models and resolve the station route separately.
func (s *relayService) relayTransport(int64) (http.RoundTripper, error) {
	return safeRelayTransport, nil
}

func (s *relayService) protocol(conn relayConnection) (relayprotocol.Protocol, error) {
	return s.protocolFor(conn.Provider, conn.PanelURL, conn.StationID)
}

func relayConnectionView(conn relayConnection) map[string]any {
	status := "disconnected"
	if conn.Connected {
		status = "connected"
	}
	return map[string]any{"id": conn.ID, "station_id": conn.StationID, "station_name": conn.Name, "platform": conn.Provider, "base_url": conn.PanelURL, "username": conn.AccountID, "status": status}
}

func (s *relayService) list() (any, error) {
	conns, err := s.db.listRelayConnections()
	if err != nil {
		return nil, err
	}
	items := make([]map[string]any, 0, len(conns))
	for _, c := range conns {
		// Browser connections are resumed on the official site, not via panel login.
		if isBrowserRelayConnection(c) {
			continue
		}
		items = append(items, relayConnectionView(c))
	}
	return map[string]any{"connections": items}, nil
}

func (s *relayService) rememberChallenge(c relayChallenge) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for id, old := range s.challenges {
		if !now.Before(old.expires) || old.owner == c.owner {
			delete(s.challenges, id)
		}
	}
	if len(s.challenges) >= 128 {
		return nil, validationError("待验证登录过多，请稍后重试。")
	}
	var token [24]byte
	if _, err := rand.Read(token[:]); err != nil {
		return nil, err
	}
	id := hex.EncodeToString(token[:])
	c.expires = now.Add(5 * time.Minute)
	s.challenges[id] = c
	return map[string]string{"challenge_id": id}, nil
}

func (s *relayService) saveLogin(conn relayConnection, session relayprotocol.Session) (any, error) {
	if session.AccountID == "" {
		return nil, validationError("中转站未返回账号标识。")
	}
	if conn.ID != 0 && conn.AccountID != session.AccountID {
		return nil, validationError("请使用原连接的同一账号重新登录。")
	}
	conn.AccountID = session.AccountID
	var err error
	conn.Session, err = json.Marshal(session)
	if err != nil {
		return nil, err
	}
	conn.Connected = true
	saved, err := s.db.saveRelayConnection(conn)
	if err != nil {
		return nil, err
	}
	return map[string]any{"connection": relayConnectionView(saved)}, nil
}

func (s *relayService) loginConnection(in relayRequest) (relayConnection, error) {
	if in.ConnectionID != 0 {
		return s.db.loadRelayConnection(in.ConnectionID)
	}
	panel, gateway, err := relayprotocol.ImportURLs(strings.TrimSpace(in.BaseURL))
	if err != nil {
		return relayConnection{}, err
	}
	name := strings.TrimSpace(in.StationName)
	if name == "" {
		name = panel
	}
	return relayConnection{Provider: in.Platform, PanelURL: panel, BaseURL: gateway, Name: name, StationID: in.StationID}, nil
}

func (s *relayService) login(ctx context.Context, owner string, in relayRequest) (any, error) {
	conn, err := s.loginConnection(in)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Username) == "" || in.Password == "" {
		return nil, validationError("请输入账号和密码。")
	}
	p, err := s.protocol(conn)
	if err != nil {
		return nil, err
	}
	result, err := p.Login(ctx, relayprotocol.Credentials{Username: strings.TrimSpace(in.Username), Password: in.Password})
	if err != nil {
		return nil, err
	}
	if result.VerificationRequired {
		return s.rememberChallenge(relayChallenge{connection: conn, session: result.Session, owner: owner})
	}
	return s.saveLogin(conn, result.Session)
}

func (s *relayService) verify(ctx context.Context, owner string, in relayRequest) (any, error) {
	s.mu.Lock()
	c, ok := s.challenges[in.ChallengeID]
	if ok && c.owner == owner {
		delete(s.challenges, in.ChallengeID)
	}
	s.mu.Unlock()
	if !ok || c.owner != owner || !time.Now().Before(c.expires) {
		return nil, validationError("验证已失效，请重新登录中转站。")
	}
	if c.connection.ID > 0 {
		lock, err := s.lockRelayStation(ctx, c.connection.ID, true)
		if err != nil {
			return nil, err
		}
		defer lock.release()
		var cancel context.CancelFunc
		ctx, cancel = lock.stationContext(ctx)
		defer cancel()
	}
	p, err := s.protocol(c.connection)
	if err != nil {
		return nil, err
	}
	if err = p.Verify(ctx, &c.session, strings.TrimSpace(in.Code)); err != nil {
		return nil, err
	}
	return s.saveLogin(c.connection, c.session)
}

func (s *relayService) action(ctx context.Context, owner, action string, in relayRequest) (any, error) {
	if in.ConnectionID < 0 || in.StationID < 0 {
		return nil, validationError("连接或站点编号无效。")
	}
	switch action {
	case "discover":
		return s.discoverRelay(ctx, in)
	case "oauth/complete":
		return s.completeRelayOAuth(ctx, owner, in.State)
	case "list":
		return s.list()
	case "totp":
		return s.verify(ctx, owner, in)
	case "login", "disconnect", "preview", "models", "import":
	default:
		return nil, validationError("中转站操作无效。")
	}
	if in.ConnectionID > 0 {
		lock, err := s.lockRelayStation(ctx, in.ConnectionID, true)
		if err != nil {
			return nil, err
		}
		defer lock.release()
		var cancel context.CancelFunc
		ctx, cancel = lock.stationContext(ctx)
		defer cancel()
	} else {
		unlock := s.lockConnection(0)
		defer unlock()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if action == "login" {
		return s.login(ctx, owner, in)
	}
	if in.ConnectionID == 0 {
		return nil, validationError("请选择中转站连接。")
	}
	if action == "disconnect" {
		return map[string]bool{"ok": true}, s.db.disconnectRelayConnection(ctx, in.ConnectionID)
	}
	conn, err := s.db.loadRelayConnection(in.ConnectionID)
	if err != nil {
		return nil, err
	}
	if !conn.Connected {
		return nil, relayprotocol.ErrUnauthorized
	}
	var session relayprotocol.Session
	if err = json.Unmarshal(conn.Session, &session); err != nil {
		return nil, err
	}
	p, err := s.protocol(conn)
	if err != nil {
		return nil, err
	}
	p, err = relayprotocol.ForSession(p, &session)
	if err != nil {
		return nil, err
	}
	persist := func() error {
		b, err := json.Marshal(session)
		if err == nil && !bytes.Equal(b, conn.Session) {
			err = s.db.updateRelaySession(ctx, conn.ID, conn.Revision, b)
			if err == nil {
				conn.Session = b
			}
		}
		return err
	}
	refresh := func() error {
		if err := p.Refresh(ctx, &session); err != nil {
			return err
		}
		return persist()
	}
	if !session.ExpiresAt.IsZero() && time.Until(session.ExpiresAt) < 15*time.Second {
		if err := refresh(); err != nil {
			return nil, err
		}
	}
	result, err := s.groupAction(ctx, action, p, conn, &session, in)
	if errors.Is(err, relayprotocol.ErrUnauthorized) {
		if e := refresh(); e != nil {
			return nil, e
		}
		result, err = s.groupAction(ctx, action, p, conn, &session, in)
	}
	if e := persist(); e != nil {
		return nil, e
	}
	return result, err
}

func (h *benchmarkHandler) handleRelay(w http.ResponseWriter, r *http.Request, action string, data map[string]json.RawMessage) {
	if h.relay == nil {
		writeError(w, http.StatusServiceUnavailable, "中转站连接暂不可用。")
		return
	}
	var in relayRequest
	if data != nil {
		body, err := json.Marshal(data)
		if err != nil || json.Unmarshal(body, &in) != nil {
			writeError(w, http.StatusBadRequest, "导入参数格式有误。")
			return
		}
	}
	var result any
	var err error
	if action == "oauth/start" {
		if in.ConnectionID < 0 || in.StationID < 0 {
			writeError(w, http.StatusBadRequest, "连接或站点编号无效。")
			return
		}
		scheme := "http"
		if h.secureCookie || r.TLS != nil {
			scheme = "https"
		}
		result, err = h.relay.startRelayOAuth(r.Context(), sessionToken(r), scheme+"://"+r.Host+"/api/relay/oauth/callback", in)
	} else {
		result, err = h.relay.action(r.Context(), sessionToken(r), action, in)
	}
	if errors.Is(err, relayNeedsPanel) {
		writeJSON(w, http.StatusConflict, map[string]string{"code": "relay_panel_login", "error": err.Error()})
		return
	}
	if errors.Is(err, relayprotocol.ErrUnauthorized) && action != "login" && action != "totp" {
		writeJSON(w, http.StatusConflict, map[string]string{"code": "relay_reauth", "error": "中转站登录已过期，请重新登录。"})
		return
	}
	var validation validationError
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, result)
	case errors.As(err, &validation):
		writeError(w, http.StatusBadRequest, validation.Error())
	case errors.Is(err, errRelayAddress):
		writeError(w, http.StatusBadRequest, errRelayAddress.Error())
	case errors.Is(err, relayprotocol.ErrBrowserChallenge):
		writeError(w, http.StatusBadRequest, relayprotocol.ErrBrowserChallenge.Error())
	case errors.Is(err, relayprotocol.ErrPasskeyRequired):
		writeError(w, http.StatusBadRequest, relayprotocol.ErrPasskeyRequired.Error())
	case errors.Is(err, relayprotocol.ErrPasswordDisabled):
		writeError(w, http.StatusBadRequest, relayprotocol.ErrPasswordDisabled.Error())
	case errors.Is(err, relayprotocol.ErrModelKeyRejected):
		writeError(w, http.StatusBadRequest, relayprotocol.ErrModelKeyRejected.Error())
	case errors.Is(err, relayprotocol.ErrUnsupported):
		writeError(w, http.StatusBadRequest, "此站点的版本或验证方式暂不支持，请使用手动配置。")
	case errors.Is(err, relayprotocol.ErrUnauthorized), errors.Is(err, relayprotocol.ErrRejected):
		writeError(w, http.StatusBadRequest, "中转站拒绝了请求，请核对账号、验证码或账号权限。")
	case errors.Is(err, relayprotocol.ErrUnavailable), errors.Is(err, relayprotocol.ErrCreateUnknown):
		writeError(w, http.StatusBadGateway, "中转站响应异常，请重新查询后重试。")
	default:
		writeStoreResult(w, http.StatusOK, nil, err)
	}
}
