package modelcheck

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"modelcheck/internal/relayprotocol"
)

const (
	browserNewAPIProvider   = "newapi-generic-browser"
	browserSub2APIProvider  = "sub2api-generic-browser"
	browserDiscoveryExpired = validationError("站点识别结果已过期，请重新识别。")
)

func genericBrowserSiteID(id string) bool {
	return id == "sub2api" || id == "newapi"
}

func genericBrowserProvider(provider string) bool {
	return provider == browserNewAPIProvider || provider == browserSub2APIProvider
}

func browserRelaySiteForConnection(connection relayConnection) (browserRelaySite, bool) {
	switch {
	case nekoBrowserSite.matches(connection), isLegacyBrowserRelayConnection(connection):
		return nekoBrowserSite, true
	case shuaiBrowserSite.matches(connection):
		return shuaiBrowserSite, true
	case nexoTokenBrowserSite.matches(connection):
		return nexoTokenBrowserSite, true
	case genericBrowserProvider(connection.Provider):
		id := strings.TrimSuffix(connection.Provider, "-generic-browser")
		return genericSiteFromURLs(id, connection.PanelURL, connection.BaseURL)
	default:
		return browserRelaySite{}, false
	}
}

func genericSiteFromURLs(id, origin, gateway string) (browserRelaySite, bool) {
	panel, err := relayprotocol.PanelOrigin(origin)
	_, canonicalGateway, gatewayErr := relayprotocol.ImportURLs(gateway)
	if !genericBrowserSiteID(id) || err != nil || panel != origin ||
		gatewayErr != nil || gateway != canonicalGateway {
		return browserRelaySite{}, false
	}
	return browserRelaySite{id, id + "-generic-browser", id, origin, gateway, origin + "/v1", origin, ""}, true
}

type browserDiscoveryProof struct {
	SiteID, Origin, Gateway, Name, Version string
	StationID                              int64
	ExpiresAt                              time.Time
}

// Reopen a saved alias through its official panel so a changed gateway is
// discovered and confirmed before a dedicated Key is used there.
func (s *relayService) browserRelayDiscover(ctx context.Context, address, session string) (browserRelayDiscovery, error) {
	candidate, err := browserRelayInputURL(address)
	if err != nil {
		return browserRelayDiscovery{}, err
	}
	origin, _, err := relayprotocol.ImportURLs(candidate.Scheme + "://" + candidate.Host)
	if err != nil {
		return browserRelayDiscovery{}, err
	}
	var saved browserRelayShortcut
	sites, err := s.db.browserRelayShortcuts()
	if err != nil {
		return browserRelayDiscovery{}, err
	}
	for _, site := range sites {
		gatewayOrigin, _, _ := relayprotocol.ImportURLs(site.Gateway)
		if site.Origin != origin && gatewayOrigin != origin {
			continue
		}
		if saved.StationID != 0 && saved.StationID != site.StationID {
			return browserRelayDiscovery{Status: browserRelayUnknown, Reason: "此地址对应多个已保存站点，请核对原配置。"}, nil
		}
		saved = site
	}
	if saved.StationID != 0 {
		address = saved.Origin
	}
	result := discoverBrowserRelay(ctx, address, nil)
	if saved.StationID != 0 && result.Status == browserRelayUnknown && result.TemporarilyUnavailable {
		result = browserRelayDiscovery{Status: browserRelayVerifyLogin, SiteID: saved.SiteID,
			Origin: saved.Origin, Gateway: saved.Gateway, Name: saved.Name, Version: saved.Version}
	}
	if result.Status != browserRelayVerifyLogin && result.Status != browserRelaySupported {
		return result, nil
	}
	if saved.StationID != 0 {
		if saved.SiteID != result.SiteID {
			return browserRelayDiscovery{Status: browserRelayUnknown, Reason: "官网面板类型与以前保存的站点不一致，请核对。"}, nil
		}
		result.Status, result.StationID = browserRelaySupported, saved.StationID
		result.ConnectionID, result.AccountID = saved.ConnectionID, saved.AccountID
		result.GatewayConfirmed = result.Gateway == saved.Gateway
	}
	if !genericBrowserSiteID(result.SiteID) {
		return result, nil
	}
	result.Proof, err = s.db.sealBrowserDiscovery(result, session)
	return result, err
}

func (s *store) sealBrowserDiscovery(result browserRelayDiscovery, session string) (string, error) {
	proof, err := json.Marshal(browserDiscoveryProof{
		result.SiteID, result.Origin, result.Gateway, result.Name, result.Version, result.StationID, time.Now().Add(45 * time.Minute),
	})
	if err != nil {
		return "", err
	}
	identity := relayIdentity(session)
	sealed, err := s.sealRelayValue("browser-discovery", identity[:], proof)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(sealed), nil
}

func (s *relayService) genericBrowserSite(input browserRelayRequest) (browserRelaySite, error) {
	if input.workspaceSession == "" || len(input.DiscoveryProof) > 10000 {
		return browserRelaySite{}, browserDiscoveryExpired
	}
	sealed, err := base64.RawURLEncoding.DecodeString(input.DiscoveryProof)
	if err != nil {
		return browserRelaySite{}, browserDiscoveryExpired
	}
	identity := relayIdentity(input.workspaceSession)
	data, err := s.db.openRelayValue("browser-discovery", identity[:], sealed)
	var proof browserDiscoveryProof
	if err != nil || json.Unmarshal(data, &proof) != nil || time.Now().After(proof.ExpiresAt) || proof.SiteID != input.SiteID {
		return browserRelaySite{}, browserDiscoveryExpired
	}
	if proof.StationID != 0 && input.StationID != 0 && proof.StationID != input.StationID {
		return browserRelaySite{}, browserRelayStationConflict
	}
	site, ok := genericSiteFromURLs(proof.SiteID, proof.Origin, proof.Gateway)
	if !ok {
		return browserRelaySite{}, browserDiscoveryExpired
	}
	if proof.Name != "" {
		site.name = proof.Name
	}
	site.version = proof.Version
	gatewayOrigin, _, _ := relayprotocol.ImportURLs(site.gateway)
	if gatewayOrigin != site.origin && !input.CrossConfirmed {
		if proof.StationID == 0 {
			return browserRelaySite{}, validationError("请先确认官网和跨域模型网关。")
		}
		sites, err := s.db.browserRelayShortcuts()
		if err != nil {
			return browserRelaySite{}, err
		}
		if !slices.ContainsFunc(sites, func(saved browserRelayShortcut) bool {
			return saved.StationID == proof.StationID && saved.Origin == site.origin && saved.Gateway == site.gateway
		}) {
			return browserRelaySite{}, validationError("请先确认官网和跨域模型网关。")
		}
	}
	return site, nil
}

func checkGenericStationOwner(ctx context.Context, tx *sql.Tx, site browserRelaySite, connectionID int64) error {
	var conflict int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM relay_connections
		WHERE id <> ? AND station_id IS NOT NULL AND (BINARY panel_url = ? OR BINARY base_url = ?)
		LIMIT 1 FOR UPDATE`, connectionID, site.origin, site.gateway).Scan(&conflict)
	if err == nil {
		return browserRelayStationConflict
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

type browserGatewayCheck struct {
	model  string
	key    [32]byte
	models []string
}

func (s *relayService) verifyOtherGatewayGroups(ctx context.Context, protocol relayprotocol.Protocol, connection relayConnection, exceptID int64) (map[int64]browserGatewayCheck, error) {
	local, err := s.db.relayLocalGroups(connection.StationID)
	if err != nil {
		return nil, err
	}
	bindings, err := s.db.listRelayBindings(connection.ID)
	if err != nil {
		return nil, err
	}
	checks := make(map[int64]browserGatewayCheck)
	var currentURL string
	if err := s.db.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var err error
		currentURL, err = relayStationURL(ctx, tx, connection)
		return err
	}); err != nil {
		return nil, err
	}
	for _, group := range local {
		if group.ID == exceptID {
			continue
		}
		if !slices.ContainsFunc(bindings, func(binding relayBinding) bool {
			return group.ID == binding.LocalGroupID && binding.RemoteKeyID != "" && !binding.Unavailable
		}) {
			return nil, validationError("该站点还有分组未关联同一官网账号，请先同步这些分组再更换网关。")
		}
		secret, err := s.db.lookupGroupKey(connection.StationID, group.ID, currentURL)
		if err != nil {
			return nil, err
		}
		models, err := protocol.Models(ctx, secret)
		if err != nil || !slices.Contains(filterGPTModels(models), group.Model) {
			return nil, validationError("新网关无法验证已有分组「" + group.Name + "」的当前 GPT 模型，原网关已保留。")
		}
		checks[group.ID] = browserGatewayCheck{group.Model, sha256.Sum256([]byte(secret)), filterGPTModels(models)}
	}
	return checks, nil
}

func (s *store) updateBrowserGateway(ctx context.Context, tx *sql.Tx, connection relayConnection, input relayGroupInput, currentURL string) error {
	site, ok := genericSiteFromURLs(strings.TrimSuffix(connection.Provider, "-generic-browser"), connection.PanelURL, input.BrowserGateway)
	if !ok {
		return relayConnectionChanged
	}
	if err := checkGenericStationOwner(ctx, tx, site, connection.ID); err != nil {
		return err
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM station_groups WHERE station_id = ? AND active = 1 AND id <> ?`,
		connection.StationID, input.LocalGroupID).Scan(&count); err != nil {
		return err
	}
	if count != len(input.BrowserGatewayChecks) {
		return relayConnectionChanged
	}
	for id, check := range input.BrowserGatewayChecks {
		var model string
		if err := tx.QueryRowContext(ctx, `SELECT model FROM station_groups WHERE id = ? FOR UPDATE`, id).Scan(&model); err != nil {
			return err
		}
		key, _, err := s.readGroupCredentials(ctx, tx, connection.StationID, id, currentURL)
		if err != nil {
			return err
		}
		if model != check.model || sha256.Sum256([]byte(key)) != check.key {
			return validationError("已有分组配置变更，请重新验证网关。")
		}
		if err := saveGroupModelCache(ctx, tx, id, site.gateway, check.models); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE stations SET base_url = ? WHERE id = ?`, site.gateway, connection.StationID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE relay_connections SET base_url = ?, revision = revision + 1 WHERE id = ?`,
		site.gateway, connection.ID)
	return err
}
