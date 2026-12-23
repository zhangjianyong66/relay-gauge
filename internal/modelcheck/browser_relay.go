package modelcheck

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"modelcheck/internal/openai"
	"modelcheck/internal/relayprotocol"
)

const (
	browserRelayOrigin          = "https://www.999555999.com"
	browserRelayGateway         = "https://api.999555999.com/v1"
	browserRelayLegacyGateway   = browserRelayOrigin + "/v1"
	browserRelayName            = "猫肥Neko API"
	browserRelayProvider        = "sub2api-browser"
	shuaiRelayOrigin            = "https://api.shuaiapi.com"
	shuaiRelayGateway           = shuaiRelayOrigin + "/v1"
	shuaiRelayProvider          = "shuai-browser"
	browserRelayStationConflict = validationError("存在多个可能对应的工作台站点，或已有站点关联其他账号。请核对原站点和官网登录账号。")
	browserRelayGroupConflict   = validationError("此组与工作台已有分组的对应关系无法确认，原配置已保留。")
)

var (
	browserRelayAccountPattern = regexp.MustCompile(`^browser:aff:[0-9a-f]{64}$`)
	browserRelayKeyIDPattern   = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)
	shuaiRelayAutoGroup        = regexp.MustCompile(`(?i)^auto(?::|$)`)
)

type browserRelaySite struct {
	id, provider, platform, origin, gateway, alternateGateway, name, version string
}

var (
	nekoBrowserSite = browserRelaySite{
		"neko", browserRelayProvider, "sub2api", browserRelayOrigin, browserRelayGateway, browserRelayLegacyGateway, browserRelayName, "",
	}
	shuaiBrowserSite = browserRelaySite{
		"shuai", shuaiRelayProvider, "newapi", shuaiRelayOrigin, shuaiRelayGateway, shuaiRelayGateway, "帅API", "",
	}
	nexoTokenBrowserSite = browserRelaySite{
		"nexotoken", "nexotoken-browser", "newapi", relayprotocol.NexoTokenOrigin, "https://www.nexotoken.net/v1",
		"https://www.nexotoken.net/v1", "NexoToken", "",
	}
)

func browserRelaySiteByID(id string) (browserRelaySite, bool) {
	switch id {
	case "", nekoBrowserSite.id:
		return nekoBrowserSite, true
	case shuaiBrowserSite.id:
		return shuaiBrowserSite, true
	case nexoTokenBrowserSite.id:
		return nexoTokenBrowserSite, true
	default:
		return browserRelaySite{}, false
	}
}

type browserRelayRequest struct {
	Mode                string                     `json:"sync_mode"`
	Run                 string                     `json:"sync_run"`
	ResumeRun           string                     `json:"resume_run"`
	Force               bool                       `json:"force_full"`
	Until               int64                      `json:"retry_until"`
	LimitedStage        string                     `json:"limited_stage"`
	BatchJobID          string                     `json:"batch_job_id"`
	StationOwner        string                     `json:"station_owner"`
	BatchOwner          string                     `json:"batch_owner"`
	CatalogComplete     *bool                      `json:"catalog_complete"`
	PresentGroups       []browserRelayPresentGroup `json:"present_groups"`
	BlockedGroups       []browserRelayBlockedGroup `json:"blocked_groups"`
	SiteID              string                     `json:"site_id"`
	DiscoveryProof      string                     `json:"discovery_proof"`
	CrossConfirmed      bool                       `json:"cross_gateway_confirmed"`
	AccountID           string                     `json:"account_id"`
	OfficialAccountID   string                     `json:"official_account_id"`
	ConnectionID        int64                      `json:"connection_id"`
	StationID           int64                      `json:"station_id"`
	StationName         string                     `json:"station_name"`
	Groups              []browserRelayGroup        `json:"groups"`
	Keys                []browserRelayKey          `json:"keys"`
	GroupIDs            []string                   `json:"group_ids"`
	ConfirmLocalGroupID int64                      `json:"confirm_local_group_id"`
	ResumePending       bool                       `json:"resume_pending"`
	PreparedKey         *browserRelayPreparedKey   `json:"prepared_key"`
	workspaceSession    string
	personal            bool
	reuseOnly           bool
	keyListDenied       bool
	site                browserRelaySite
}

type browserRelayGroup struct {
	ID         string   `json:"id"`
	OfficialID string   `json:"official_id"`
	Name       string   `json:"name"`
	Multiplier *float64 `json:"multiplier"`
	Models     []string `json:"models,omitempty"`
}

type browserRelayKey struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	GroupID string `json:"group_id"`
	Usable  *bool  `json:"usable"`
}

type browserRelayCreate struct {
	GroupID      string `json:"group_id"`
	Name         string `json:"name"`
	APIKey       string `json:"api_key,omitempty"`
	KeyID        string `json:"key_id,omitempty"`
	RetryMissing bool   `json:"retry_missing,omitempty"`
	RecoveryOnly bool   `json:"recovery_only,omitempty"`
}

type browserRelayPreparedKey struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	GroupID string `json:"group_id"`
	Secret  string `json:"secret"`
}

type browserRelayGroupResult struct {
	Cached bool `json:"cached,omitempty"`
	relayGroupResult
	Name         string `json:"name"`
	LocalGroupID int64  `json:"local_group_id,omitempty"`
	Stage        string `json:"stage,omitempty"`
	Kind         string `json:"kind,omitempty"`
	Status       string `json:"status,omitempty"`
	Message      string `json:"message,omitempty"`
	Detail       string `json:"detail,omitempty"`
	OldValue     string `json:"old_value,omitempty"`
	NewValue     string `json:"new_value,omitempty"`
	RetryUntil   int64  `json:"retry_until,omitempty"`
}

type browserRelayResponse struct {
	Run          string                    `json:"sync_run,omitempty"`
	Order        []string                  `json:"order,omitempty"`
	WaitUntil    int64                     `json:"wait_until,omitempty"`
	Limited      bool                      `json:"limited,omitempty"`
	ConnectionID int64                     `json:"connection_id"`
	StationID    int64                     `json:"station_id"`
	Results      []browserRelayGroupResult `json:"results"`
	Create       []browserRelayCreate      `json:"create"`
}

func isBrowserRelayConnection(connection relayConnection) bool {
	if genericBrowserProvider(connection.Provider) {
		_, ok := browserRelaySiteForConnection(connection)
		return ok
	}
	return nekoBrowserSite.matches(connection) || shuaiBrowserSite.matches(connection) || nexoTokenBrowserSite.matches(connection)
}

func (site browserRelaySite) matches(connection relayConnection) bool {
	return connection.Provider == site.provider && connection.PanelURL == site.origin &&
		(connection.BaseURL == site.gateway || connection.BaseURL == site.alternateGateway)
}

func isLegacyBrowserRelayConnection(connection relayConnection) bool {
	return connection.Provider == "sub2api" && connection.PanelURL == browserRelayOrigin &&
		(connection.BaseURL == browserRelayLegacyGateway || connection.BaseURL == browserRelayGateway)
}

func (group browserRelayGroup) remoteID() string {
	if group.OfficialID != "" {
		return group.OfficialID
	}
	return group.ID
}

func (group browserRelayGroup) bindingID(connection relayConnection) string {
	if connection.Provider == shuaiRelayProvider {
		return "shuai:" + group.OfficialID
	}
	if genericBrowserProvider(connection.Provider) {
		return group.OfficialID
	}
	if connection.Provider == nexoTokenBrowserSite.provider {
		return "nexotoken:" + group.OfficialID
	}
	if group.OfficialID != "" && !isLegacyBrowserRelayConnection(connection) {
		return "sub2api:" + group.OfficialID
	}
	return group.remoteID()
}

func (input browserRelayRequest) validate() (map[string][]relayprotocol.Key, error) {
	site, known := browserRelaySiteByID(input.SiteID)
	if input.site.origin != "" {
		site, known = input.site, true
	}
	accountValid := browserRelayAccountPattern.MatchString(input.AccountID)
	if site == shuaiBrowserSite {
		accountValid = browserRelayKeyIDPattern.MatchString(input.OfficialAccountID) &&
			input.AccountID == shuaiBrowserAccountID(input.OfficialAccountID)
	}
	if site == nexoTokenBrowserSite {
		accountValid = browserRelayKeyIDPattern.MatchString(input.OfficialAccountID) &&
			input.AccountID == browserAccountID("nexotoken", input.OfficialAccountID)
	}
	if genericBrowserProvider(site.provider) {
		accountValid = browserRelayKeyIDPattern.MatchString(input.OfficialAccountID) &&
			input.AccountID == browserAccountID(site.id, input.OfficialAccountID)
	}
	if !known || input.ConnectionID < 0 || input.StationID < 0 || !accountValid ||
		(input.OfficialAccountID != "" && !browserRelayKeyIDPattern.MatchString(input.OfficialAccountID)) ||
		input.ConfirmLocalGroupID < 0 || (input.ConfirmLocalGroupID > 0 && len(input.GroupIDs) != 1) ||
		input.Groups == nil || input.Keys == nil || len(input.Groups) > 250 || len(input.Keys) > 5000 {
		return nil, validationError("浏览器连接账号或完整分组、Key 列表无效。")
	}
	if err := validateGroupText("站点名称", input.StationName); err != nil {
		return nil, err
	}
	groups := make(map[string]bool, len(input.Groups))
	remoteIDs := make(map[string]bool, len(input.Groups))
	for _, group := range input.Groups {
		validGroup := group.ID == group.Name && (group.OfficialID == "" || browserRelayKeyIDPattern.MatchString(group.OfficialID))
		if site == shuaiBrowserSite || site == nexoTokenBrowserSite || genericBrowserProvider(site.provider) {
			validGroup = group.ID == group.OfficialID && validBrowserRelayID(group.Name) && !shuaiRelayAutoGroup.MatchString(group.ID)
		}
		if site == nexoTokenBrowserSite {
			validGroup = validGroup && len(group.Models) <= 1000
			models := make(map[string]bool, len(group.Models))
			for _, model := range group.Models {
				if validateGPTModel(model) != nil || models[model] {
					validGroup = false
				}
				models[model] = true
			}
		} else if group.Models != nil {
			return nil, validationError("官网 GPT 模型目录无效。")
		}
		if !validGroup || !validBrowserRelayID(group.ID) || groups[group.ID] || remoteIDs[group.remoteID()] {
			return nil, validationError("官网分组标识或倍率无效。")
		}
		if err := validateGroupText("分组名称", strings.TrimSpace(group.Name)); err != nil {
			return nil, err
		}
		if group.Multiplier != nil {
			if err := validateMultiplier(*group.Multiplier); err != nil {
				return nil, err
			}
		}
		groups[group.ID] = true
		remoteIDs[group.remoteID()] = true
	}
	selected := make(map[string]bool, len(input.GroupIDs))
	for _, id := range input.GroupIDs {
		if !groups[id] || selected[id] {
			return nil, validationError("所选官网分组无效或重复。")
		}
		selected[id] = true
	}
	seen := make(map[string]bool, len(input.Keys))
	keys := make(map[string][]relayprotocol.Key, len(groups))
	for _, key := range input.Keys {
		if !browserRelayKeyIDPattern.MatchString(key.ID) || seen[key.ID] {
			return nil, validationError("官网 Key 标识无效或重复。")
		}
		if err := validateGroupText("官网 Key 名称", key.Name); err != nil {
			return nil, err
		}
		seen[key.ID] = true
		if groups[key.GroupID] && relayprotocol.IsDedicatedKey(key.Name) {
			keys[key.GroupID] = append(keys[key.GroupID], relayprotocol.Key{
				ID: key.ID, Name: key.Name, GroupID: key.GroupID, Usable: key.Usable == nil || *key.Usable,
			})
		}
	}
	if key := input.PreparedKey; key != nil {
		if (site != shuaiBrowserSite && site != nexoTokenBrowserSite && !genericBrowserProvider(site.provider)) || len(input.GroupIDs) != 1 || input.GroupIDs[0] != key.GroupID ||
			len(key.Secret) == 0 || len(key.Secret) > 4096 || !validAPIKey(key.Secret) ||
			!slices.ContainsFunc(keys[key.GroupID], func(candidate relayprotocol.Key) bool {
				return candidate.ID == key.ID && candidate.Name == key.Name && candidate.Usable
			}) {
			return nil, validationError("官网取回的专用 Key 与当前分组清单不一致。")
		}
	}
	return keys, nil
}

func validBrowserRelayID(id string) bool {
	return id != "" && len(id) <= 1024 && strings.TrimSpace(id) == id && !strings.ContainsFunc(id, unicode.IsControl)
}

func shuaiBrowserAccountID(officialID string) string {
	return browserAccountID("shuai", officialID)
}

func browserAccountID(site, officialID string) string {
	digest := sha256.Sum256([]byte(officialID))
	return "browser:" + site + ":" + hex.EncodeToString(digest[:])
}

func (s *store) browserRelayConnection(input browserRelayRequest) (relayConnection, error) {
	site, _ := browserRelaySiteByID(input.SiteID)
	if input.site.origin != "" {
		site = input.site
	}
	connection := relayConnection{
		Name: input.StationName, Provider: site.provider,
		PanelURL: site.origin, BaseURL: site.gateway, AccountID: input.AccountID,
	}
	identity := relayIdentity(connection.Provider, connection.PanelURL, connection.AccountID)
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var connected bool
		previous, err := scanRelayConnection(tx.QueryRowContext(ctx, `SELECT `+relayConnectionFields+`,
			session_ciphertext IS NOT NULL FROM relay_connections WHERE identity_hash = ? FOR UPDATE`, identity[:]), &connected)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if site == nekoBrowserSite && input.OfficialAccountID != "" && previous.StationID == 0 {
			legacyIdentity := relayIdentity("sub2api", browserRelayOrigin, input.OfficialAccountID)
			var legacyConnected bool
			legacy, err := scanRelayConnection(tx.QueryRowContext(ctx, `SELECT `+relayConnectionFields+`,
				session_ciphertext IS NOT NULL FROM relay_connections WHERE identity_hash = ? FOR UPDATE`, legacyIdentity[:]), &legacyConnected)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if legacy.StationID != 0 && isLegacyBrowserRelayConnection(legacy) &&
				(input.ConnectionID == 0 || input.ConnectionID == legacy.ID) {
				legacy.Connected = legacyConnected
				connection = legacy
				if input.StationID != 0 && legacy.StationID != input.StationID {
					return browserRelayStationConflict
				}
				_, err := relayStationURL(ctx, tx, connection)
				return err
			}
		}
		if input.ConnectionID != 0 && previous.ID != input.ConnectionID {
			return validationError("请使用原连接的同一官网账号。")
		}
		if previous.ID == 0 {
			if _, err := tx.ExecContext(ctx, `INSERT INTO relay_connections
				(identity_hash, name, provider, panel_url, base_url, account_id)
				VALUES (?, ?, ?, ?, ?, ?) ON DUPLICATE KEY UPDATE id = id`,
				identity[:], connection.Name, connection.Provider, connection.PanelURL, connection.BaseURL, connection.AccountID); err != nil {
				return err
			}
			previous, err = scanRelayConnection(tx.QueryRowContext(ctx, `SELECT `+relayConnectionFields+`,
				session_ciphertext IS NOT NULL FROM relay_connections WHERE identity_hash = ? FOR UPDATE`, identity[:]), &connected)
			if err != nil {
				return err
			}
		}
		// Early browser connections prepared keys before the separate API
		// gateway was confirmed. Keep their operation IDs and encrypted keys.
		if site == nekoBrowserSite && previous.Provider == browserRelayProvider && previous.PanelURL == browserRelayOrigin &&
			previous.BaseURL == browserRelayLegacyGateway && previous.StationID == 0 {
			if _, err := tx.ExecContext(ctx, "UPDATE relay_connections SET base_url = ? WHERE id = ?", browserRelayGateway, previous.ID); err != nil {
				return err
			}
			previous.BaseURL = browserRelayGateway
		}
		generic := genericBrowserProvider(site.provider)
		if (!generic && !site.matches(previous)) || (generic && (previous.Provider != site.provider || previous.PanelURL != site.origin)) {
			return relayConnectionChanged
		}
		connection = previous
		connection.Connected = connected
		if generic {
			if err := checkGenericStationOwner(ctx, tx, site, connection.ID); err != nil {
				return err
			}
		}
		if connection.StationID != 0 {
			if input.StationID != 0 && connection.StationID != input.StationID {
				return validationError("该账号已关联其他工作台站点。")
			}
			return nil
		}
		stationID, gateway, err := findBrowserRelayStation(ctx, tx, site, input.StationID)
		if err != nil || stationID == 0 {
			return err
		}
		connection.StationID = stationID
		connection.BaseURL = gateway
		var owner int64
		err = tx.QueryRowContext(ctx, `SELECT id FROM relay_connections WHERE station_id = ? FOR UPDATE`, stationID).Scan(&owner)
		if err == nil {
			return browserRelayStationConflict
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if generic {
			// Attach the existing station in the transaction that saves the first
			// verified group. Until then, the candidate is only used for matching.
			return nil
		}
		connection.Revision++
		_, err = tx.ExecContext(ctx, `UPDATE relay_connections SET station_id = ?, base_url = ?, revision = ? WHERE id = ?`,
			connection.StationID, connection.BaseURL, connection.Revision, connection.ID)
		return err
	})
	return connection, err
}

func findBrowserRelayStation(ctx context.Context, tx *sql.Tx, site browserRelaySite, requestedID int64) (int64, string, error) {
	// Lock the candidate while claiming it so two accounts cannot claim it.
	gatewayEndpoint, _ := openai.ChatEndpoint(site.gateway)
	legacyEndpoint, _ := openai.ChatEndpoint(site.alternateGateway)
	rows, err := tx.QueryContext(ctx, `SELECT id, base_url FROM stations
		WHERE (? <> 0 AND id = ?) OR (? = 0 AND (base_url LIKE ? OR base_url LIKE ?))
		ORDER BY id FOR UPDATE`, requestedID, requestedID, requestedID,
		strings.TrimSuffix(site.gateway, "/v1")+"%", site.origin+"%")
	if err != nil {
		return 0, "", err
	}
	defer rows.Close()
	var stationID int64
	var gateway string
	for rows.Next() {
		var id int64
		var baseURL string
		if err := rows.Scan(&id, &baseURL); err != nil {
			return 0, "", err
		}
		endpoint, err := openai.ChatEndpoint(baseURL)
		if err != nil || (endpoint != gatewayEndpoint && endpoint != legacyEndpoint) {
			continue
		}
		if stationID != 0 {
			return 0, "", browserRelayStationConflict
		}
		stationID = id
		gateway = site.gateway
		if endpoint == legacyEndpoint {
			gateway = site.alternateGateway
		}
	}
	if err := rows.Err(); err != nil {
		return 0, "", err
	}
	if requestedID != 0 && stationID == 0 {
		return 0, "", validationError("工作台站点的 Base URL 与中转站不一致。")
	}
	return stationID, gateway, nil
}

func (s *relayService) browserRelay(ctx context.Context, action string, input browserRelayRequest) (any, error) {
	if (action != "prepare" && action != "sync" && action != "reconcile") || (action != "sync" && input.PreparedKey != nil) {
		return nil, validationError("浏览器连接操作无效。")
	}
	batch := input.BatchJobID != ""
	reconcile := action == "reconcile"
	shortcut := !batch && input.SiteID == nexoTokenBrowserSite.id &&
		(reconcile || input.CatalogComplete != nil || input.PresentGroups != nil || input.BlockedGroups != nil)
	if (input.StationOwner != "" && (batch || !validRelaySyncOwner(input.StationOwner))) ||
		batch != (input.BatchOwner != "") || (reconcile && !batch && !shortcut) {
		return nil, validationError("浏览器批次参数无效。")
	}
	if shortcut && (input.ConnectionID <= 0 || input.StationID <= 0) {
		return nil, validationError("请从保存的 NexoToken 站点发起同步。")
	}
	site, known := browserRelaySiteByID(input.SiteID)
	var connection relayConnection
	var err error
	if batch {
		if err := s.validateBrowserSyncTask(input.BatchJobID, input.BatchOwner, input.ConnectionID); err != nil {
			return nil, err
		}
	}
	if batch || shortcut {
		connection, site, err = s.db.savedBrowserRelayConnection(input)
		if err != nil {
			return nil, err
		}
		input.StationName = ""
		known = true
	} else if genericBrowserSiteID(input.SiteID) {
		var err error
		site, err = s.genericBrowserSite(input)
		if err != nil {
			return nil, err
		}
		known = true
	}
	if !known {
		return nil, validationError("此站点暂未适配。")
	}
	input.site = site
	input.StationName = strings.TrimSpace(input.StationName)
	if input.StationName == "" || (site == nekoBrowserSite && input.StationName == "999555999") {
		input.StationName = site.name
	}
	keys, err := input.validate()
	if err != nil {
		return nil, err
	}
	if !batch && !shortcut {
		connection, err = s.db.browserRelayConnection(input)
		if err != nil {
			return nil, err
		}
	} else {
		if err := input.validateBrowserCatalog(connection); err != nil {
			return nil, err
		}
		if reconcile && len(input.GroupIDs) != 0 {
			return nil, validationError("下架核对需要完整分组快照。")
		}
	}
	var release func()
	switch {
	case batch && s.useSharedRelaySync():
		ctx, release, err = s.useBrowserStation(ctx, batchBrowserStationKey(input.BatchJobID, input.BatchOwner, connection.ID), "")
	case input.StationOwner != "":
		key := browserStationKey{owner: input.StationOwner, connectionID: connection.ID}
		ctx, release, err = s.useBrowserStation(ctx, key, input.workspaceSession)
	default:
		var lock *storeNamedLock
		lock, err = s.lockRelayStation(ctx, connection.ID, true)
		if err == nil {
			var cancel context.CancelFunc
			ctx, cancel = lock.stationContext(ctx)
			release = func() { cancel(); lock.release() }
		}
	}
	if err != nil {
		return nil, err
	}
	defer release()
	if supportsAccess(connection.Provider) {
		session, _, err := s.db.personalSession(ctx, connection)
		if err != nil {
			return nil, err
		}
		if session != nil {
			return nil, validationError("此站点已配置访问令牌，请使用站点同步。")
		}
	}
	if batch {
		if err := s.validateBrowserSyncTask(input.BatchJobID, input.BatchOwner, connection.ID); err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	if reconcile {
		return s.reconcileBrowserRelayGroups(ctx, connection, input)
	}

	var protocol relayprotocol.Protocol
	var defaultModel string
	if action == "sync" {
		gateway := connection.BaseURL
		if genericBrowserProvider(connection.Provider) {
			gateway = site.gateway
		}
		protocol, err = s.protocolFor(site.platform, gateway, connection.StationID)
		if err != nil {
			return nil, err
		}
		defaultModel, err = s.db.loadDefaultGPTModel()
		if err != nil {
			return nil, err
		}
	}
	response := browserRelayResponse{
		ConnectionID: connection.ID, StationID: connection.StationID,
		Results: []browserRelayGroupResult{}, Create: []browserRelayCreate{},
	}
	var progress browserProgress
	if input.Mode != "" {
		if action != "prepare" && input.Mode != "work" {
			return nil, validationError("无效的同步操作。")
		}
		progress, err = s.db.loadBrowserProgress(ctx, connection.ID)
		if err != nil {
			return nil, err
		}
		if err = s.db.browserControl(ctx, connection, input, keys, &progress, &response); err != nil {
			return nil, err
		}
		if response.WaitUntil > 0 || input.Mode != "work" && input.Mode != "refresh" {
			return response, nil
		}
	}
	for _, group := range input.Groups {
		if len(input.GroupIDs) != 0 && !slices.Contains(input.GroupIDs, group.ID) {
			continue
		}
		if batch {
			if err := s.validateBrowserSyncTask(input.BatchJobID, input.BatchOwner, connection.ID, group.Name); err != nil {
				return nil, err
			}
		}
		if input.Mode != "" {
			progress.GroupName, progress.Stage = group.Name, "核验专用 Key"
			if action == "sync" {
				progress.Stage = "同步模型"
			}
			if err := s.db.saveBrowserProgress(ctx, connection.ID, progress, 0); err != nil {
				return nil, err
			}
		}
		result, plan, err := s.browserRelayGroup(ctx, connection, protocol, group, keys[group.ID], defaultModel, input)
		if err != nil {
			result.Error, result.Code = relayGroupError(err)
			if limited, retryUntil := relayRateLimit(err); limited {
				result.Status = "rate_limited"
				result.Code = "site_rate_limited"
				result.RetryUntil = retryUntil
				result.Message = "官网请求频率受限，请稍后继续同步。"
			}
			if errors.Is(err, browserRelayGroupConflict) {
				result.Code = "group_conflict"
			}
		}
		if input.Mode != "" && result.RetryUntil > 0 && result.Code == "site_paced" {
			response.WaitUntil = result.RetryUntil
			if err := s.db.saveBrowserProgress(ctx, connection.ID, progress, result.RetryUntil); err != nil {
				return nil, err
			}
			return response, nil
		}
		if input.Mode != "" && plan == nil && (action == "sync" || !result.OK) && result.Code != "site_rate_limited" && result.Code != "refresh_key" {
			summary := result
			summary.Models = nil
			summary.Key = nil
			progress.Done[group.bindingID(connection)] = browserCheckpoint{browserFingerprint(connection, input, group, keys[group.ID]), time.Now().UnixMilli(), summary}
			if err := s.db.saveBrowserProgress(ctx, connection.ID, progress, 0); err != nil {
				return nil, err
			}
		}
		if plan != nil {
			// Record permission before dispatch. A lost browser response or a
			// resumed run must never grant a second POST for the same group.
			if supportsMissingKeyRetry(connection.Provider) && input.Mode == "work" && plan.KeyID == "" {
				id := group.bindingID(connection)
				if progress.CreateIssued[id] {
					plan.RecoveryOnly, plan.RetryMissing = true, false
				} else if !plan.RecoveryOnly || plan.RetryMissing {
					if progress.CreateIssued == nil {
						progress.CreateIssued = make(map[string]bool)
					}
					progress.CreateIssued[id] = true
					if err := s.db.saveBrowserProgress(ctx, connection.ID, progress, 0); err != nil {
						return nil, err
					}
				}
			}
			response.Create = append(response.Create, *plan)
		}
		if batch && result.Status == "" && plan == nil {
			result.Kind, result.Status, result.Message = "group", "failed", result.Error
			if result.OK {
				result.Status, result.Message = "updated", "专用 Key 已准备。"
			}
		}
		response.Results = append(response.Results, result)
	}
	if action == "sync" && response.StationID == 0 && slices.ContainsFunc(response.Results, func(group browserRelayGroupResult) bool { return group.OK }) {
		connection, err := s.db.loadRelayConnection(connection.ID)
		if err != nil {
			return nil, err
		}
		response.StationID = connection.StationID
	}
	return response, nil
}

func (s *relayService) browserRelayGroup(ctx context.Context, connection relayConnection, protocol relayprotocol.Protocol,
	group browserRelayGroup, keys []relayprotocol.Key, defaultModel string, request browserRelayRequest) (browserRelayGroupResult, *browserRelayCreate, error) {
	result := browserRelayGroupResult{relayGroupResult: relayGroupResult{GroupID: group.ID}, Name: group.Name, Stage: "准备专用 Key"}
	if err := ctx.Err(); err != nil {
		return result, nil, err
	}
	remoteID := group.bindingID(connection)
	if isLegacyBrowserRelayConnection(connection) && group.OfficialID == "" {
		return result, nil, browserRelayGroupConflict
	}
	batch, site := request.BatchJobID != "", request.site
	input := relayGroupInput{
		ConnectionID: connection.ID, Revision: connection.Revision,
		RemoteID: remoteID, Name: group.Name, StableID: true, Browser: true, BrowserBatch: batch,
		BrowserConfirmLocalGroupID: request.ConfirmLocalGroupID,
		BrowserStationName:         request.StationName,
	}
	if batch {
		input.BrowserStationID, input.BrowserGateway = connection.StationID, connection.BaseURL
		input.BrowserStationName = ""
		input.BrowserCatalog = request.PresentGroups
	} else if site == nexoTokenBrowserSite && request.CatalogComplete != nil {
		input.BrowserStationName = ""
	}
	for _, key := range keys {
		input.BrowserSnapshotKeys = append(input.BrowserSnapshotKeys, key.ID)
	}
	binding, err := s.db.matchBrowserRelayGroup(connection, input)
	result.LocalGroupID = binding.LocalGroupID
	if err != nil {
		return result, nil, err
	}
	input.LocalGroupID, input.ExpectedModel = binding.LocalGroupID, binding.Model
	oldMultiplier := binding.Multiplier
	input.Multiplier = oldMultiplier
	if group.Multiplier == nil {
		input.BrowserMultiplierMissing = true
		result.Warning = "官网未提供倍率，已保留原倍率。"
	} else {
		input.Multiplier = *group.Multiplier
	}
	input.BrowserExpectedMultiplier = oldMultiplier
	operationGroupID := remoteID
	operation, err := s.db.loadRelayKeyOperation(connection.ID, operationGroupID)
	if err != nil {
		return result, nil, err
	}
	// Keep a prepared operation from an earlier extension version recoverable.
	if operation.ID == "" && connection.Provider == browserRelayProvider && remoteID != group.ID {
		previous, err := s.db.loadRelayKeyOperation(connection.ID, group.ID)
		if err != nil {
			return result, nil, err
		}
		if previous.ID != "" {
			operation, operationGroupID = previous, group.ID
		}
	}
	var key relayprotocol.Key
	var secret string
	revealable := connection.Provider == shuaiRelayProvider || connection.Provider == nexoTokenBrowserSite.provider || genericBrowserProvider(connection.Provider)
	if request.Mode != "" && request.PreparedKey == nil {
		// Only reuse secrets for stable identities at the originally verified gateway.
		if request.Mode != "refresh" && revealable && binding.RemoteID == remoteID && connection.BaseURL == site.gateway && operation.Status != "unknown" {
			key, secret, err = s.savedBrowserRelayKey(connection, binding, keys)
			if err != nil {
				return result, nil, err
			}
		}
		if request.keyListDenied && binding.RemoteID == remoteID && binding.RemoteKeyID != "" && connection.BaseURL == site.gateway && operation.Status != "unknown" {
			// Only a previously bound group at the same gateway may use its local secret without a directory.
			key = relayprotocol.Key{ID: binding.RemoteKeyID, GroupID: group.ID}
			secret, err = s.db.lookupRelayKeySecret(connection.ID, remoteID, key.ID)
			if err != nil {
				return result, nil, err
			}
		}
		if request.reuseOnly && secret == "" {
			if request.keyListDenied {
				return result, nil, validationError("官网拒绝查看 Key 列表，且本地没有可复用的专用 Key。请检查令牌权限。")
			}
			return result, nil, validationError("仅复用本地专用 Key，此组没有可用绑定。请在连接设置中调整。")
		}
		if request.Mode != "refresh" && secret == "" && operation.Status == "completed" && operation.APIKey != "" && connection.BaseURL == site.gateway && binding.RemoteKeyID == "" {
			for _, candidate := range keys {
				if candidate.Usable && operation.matches(candidate) {
					secret, key = operation.APIKey, candidate
					break
				}
			}
		}
		if protocol == nil && secret == "" && !request.personal {
			action := "create"
			for _, candidate := range keys {
				if candidate.Usable {
					action = "reveal"
					break
				}
			}
			if revealable || action == "create" {
				until, err := s.db.browserQuota(ctx, site.origin, action, 0)
				if err != nil {
					return result, nil, err
				}
				if until > 0 {
					result.RetryUntil = until
					result.Code = "site_paced"
					return result, nil, nil
				}
			}
		}
	}
	if revealable && secret == "" {
		var plan *browserRelayCreate
		key, secret, plan, err = s.shuaiBrowserRelayKey(ctx, connection, binding, group, keys, operation, request.PreparedKey, protocol == nil, batch || request.Mode != "")
		if err != nil {
			return result, nil, err
		}
		if plan != nil {
			if supportsMissingKeyRetry(connection.Provider) && plan.KeyID == "" && operation.awaitingDiscovery() && request.Mode == "work" {
				plan.RetryMissing = !slices.ContainsFunc(keys, func(k relayprotocol.Key) bool {
					return k.Usable || operation.matches(k)
				})
			}
			if plan.KeyID == "" && operation.awaitingDiscovery() && (batch || request.StationOwner != "") {
				plan.RecoveryOnly = true
			}
			result.Code = "create_required"
			return result, plan, nil
		}
		if secret == "" {
			result.Code, result.Error = "key_required", "请重新读取分组并准备专用 Key。"
			return result, nil, nil
		}
	} else if !revealable {
		key, secret, err = s.savedBrowserRelayKey(connection, binding, keys)
		if err != nil {
			return result, nil, err
		}
	}
	if !revealable && secret == "" {
		var plan *browserRelayCreate
		key, secret, plan, err = s.nekoBrowserRelayKey(ctx, connection, group, keys, operation, operationGroupID, protocol == nil, batch, &result)
		if secret == "" || err != nil {
			return result, plan, err
		}
	}
	result.Key = &relayKeyChoice{ID: key.ID, Name: key.Name}
	if protocol == nil {
		result.OK, result.Stage = true, ""
		return result, nil, nil
	}
	if !validAPIKey(secret) {
		return result, nil, validationError("工作台保存的测试 Key 无效。")
	}
	if operation.Status == "unknown" && operation.matches(key) && (revealable || operation.APIKey != "") {
		if err := s.db.completeRelayKeyOperation(ctx, connection.ID, operation.ID, key.ID, secret); err != nil {
			return result, nil, err
		}
	}
	result.Stage = "查询模型"
	modelError := func(err error) error {
		if limited, _ := relayRateLimit(err); limited {
			return err
		}
		if connection.Provider != browserSub2APIProvider {
			return err
		}
		message := "无法获取分组模型清单，请稍后重试。"
		switch {
		case errors.Is(err, relayprotocol.ErrInsufficientBalance):
			message = err.Error()
		case errors.Is(err, errNoGPTModels):
			message = "该组专用 Key 未返回可用的 GPT 文本模型，请核对分组权限。"
		case errors.Is(err, relayprotocol.ErrModelKeyRejected), errors.Is(err, relayprotocol.ErrRejected):
			message = "网关拒绝查询模型，请检查该组专用 Key 的权限。"
		}
		if binding.LocalGroupID != 0 {
			message += "已保留原配置。"
		}
		if operation.matches(key) && key.ID != binding.RemoteKeyID {
			message += "官网已保留专用 Key，重试时可复用。如不再使用，可在官网删除。"
		}
		return validationError(message)
	}
	models, err := protocol.Models(ctx, secret)
	if err != nil {
		if request.Mode == "work" && revealable && request.PreparedKey == nil && errors.Is(err, relayprotocol.ErrModelKeyRejected) {
			result.Code = "refresh_key"
			result.Error = "原专用 Key 被拒绝，请重新核对。"
			return result, nil, nil
		}
		return result, nil, modelError(err)
	}
	models, err = normalizeGroupModels(models)
	if err != nil {
		return result, nil, modelError(err)
	}
	if len(models) == 0 {
		result.Kind, result.Status, result.Code = "group", "skipped", "no_gpt_models"
		result.Message = "专用 Key 未返回可用的 GPT 文本模型，已跳过并保留原配置。"
		result.Error, result.Warning = "", ""
		return result, nil, nil
	}
	if group.Multiplier == nil && binding.LocalGroupID == 0 {
		return result, nil, validationError("官网未提供倍率，已保留官网专用 Key，但无法新增本地分组。")
	}
	result.Models = models
	model, defaultMissing, err := selectGPTModel(models, binding.Model, defaultModel)
	if batch && binding.Model != "" && len(models) > 0 && !slices.Contains(models, binding.Model) {
		model, defaultMissing, err = models[0], false, nil
	}
	if err != nil {
		return result, nil, modelError(err)
	}
	input.RemoteKeyID, input.Model, input.Models, input.APIKey = key.ID, model, models, secret
	input.BrowserOperationGroupID = operationGroupID
	if genericBrowserProvider(connection.Provider) {
		input.BrowserStationID = connection.StationID
		input.BrowserGateway = site.gateway
		input.BrowserVersion = site.version
		if connection.StationID != 0 && connection.BaseURL != site.gateway {
			input.BrowserGatewayChecks, err = s.verifyOtherGatewayGroups(ctx, protocol, connection, binding.LocalGroupID)
			if err != nil {
				return result, nil, err
			}
		}
	}
	result.Stage = "保存配置"
	if batch {
		if err := s.validateBrowserSyncTask(request.BatchJobID, request.BatchOwner, connection.ID); err != nil {
			return result, nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return result, nil, err
	}
	saved, err := s.db.saveRelayGroup(ctx, input)
	if err != nil {
		if errors.Is(err, browserRelayGroupConflict) {
			result.LocalGroupID = 0
		}
		return result, nil, err
	}
	result.OK, result.LocalGroupID, result.Stage = true, saved.ID, ""
	if batch || request.StationOwner != "" {
		result.Kind, result.Status, result.Message = "group", "updated", "分组配置已更新。"
		result.OldValue, result.NewValue = formatMultiplier(oldMultiplier), formatMultiplier(saved.Multiplier)
		if binding.LocalGroupID == 0 {
			result.Status, result.OldValue, result.Message = "added", "", "分组已新增。"
		} else if oldMultiplier != saved.Multiplier {
			result.Status, result.Message = "multiplier_changed", "分组倍率已更新。"
		}
	}
	result.CurrentModelMissing = binding.Model != "" && !slices.Contains(models, binding.Model)
	if defaultMissing {
		result.Warning += "此分组没有全局默认模型 " + defaultModel + "，已选用 " + saved.Model + "。"
	} else if result.CurrentModelMissing {
		result.Warning += "原模型 " + binding.Model + " 已不可用，已选用 " + saved.Model + "。"
	}
	if batch {
		result.Detail = result.Warning
	}
	return result, nil, nil
}

func (s *relayService) savedBrowserRelayKey(connection relayConnection, binding relayBinding, keys []relayprotocol.Key) (relayprotocol.Key, string, error) {
	for _, candidate := range keys {
		if candidate.Usable && candidate.ID == binding.RemoteKeyID {
			secret, err := s.db.lookupRelayKeySecret(connection.ID, binding.RemoteID, candidate.ID)
			return candidate, secret, err
		}
	}
	return relayprotocol.Key{}, "", nil
}

func (s *relayService) shuaiBrowserRelayKey(ctx context.Context, connection relayConnection, binding relayBinding, group browserRelayGroup,
	keys []relayprotocol.Key, operation relayKeyOperation, prepared *browserRelayPreparedKey, preparing, batch bool) (relayprotocol.Key, string, *browserRelayCreate, error) {
	if batch {
		return s.batchRevealableBrowserRelayKey(ctx, connection, binding, group, keys, operation, prepared, preparing)
	}
	pending := operation.Status == "unknown"
	if pending {
		matches := slices.DeleteFunc(slices.Clone(keys), func(key relayprotocol.Key) bool {
			return key.Name != operation.dedicatedName()
		})
		if len(matches) > 1 {
			return relayprotocol.Key{}, "", nil, validationError("官网存在多条同名专用 Key，暂时无法确认创建结果。")
		}
		keys = matches
	}
	key, secret, err := s.savedBrowserRelayKey(connection, binding, keys)
	if err != nil || secret != "" {
		return key, secret, nil, err
	}
	if prepared != nil {
		index := slices.IndexFunc(keys, func(key relayprotocol.Key) bool {
			return key.Usable && key.ID == prepared.ID && key.Name == prepared.Name && (!pending || operation.matches(key))
		})
		if index >= 0 {
			return keys[index], prepared.Secret, nil, nil
		}
	}
	// Consider the bound Key first, then another usable dedicated Key.
	index := slices.IndexFunc(keys, func(key relayprotocol.Key) bool { return key.Usable && key.ID == binding.RemoteKeyID })
	if index < 0 {
		index = slices.IndexFunc(keys, func(key relayprotocol.Key) bool { return key.Usable })
	}
	if index >= 0 {
		key = keys[index]
		if operation.APIKey != "" && operation.matches(key) {
			return key, operation.APIKey, nil, nil
		}
		if preparing {
			return key, "", &browserRelayCreate{GroupID: group.ID, Name: key.Name, KeyID: key.ID}, nil
		}
	}
	if !preparing {
		return relayprotocol.Key{}, "", nil, nil
	}
	if pending {
		return relayprotocol.Key{}, "", pendingBrowserRelayKeyPlan(connection, group, operation, keys), nil
	}
	plan, err := s.prepareBrowserRelayKey(ctx, connection, group.bindingID(connection), operation)
	if plan != nil {
		plan.GroupID = group.ID
	}
	return relayprotocol.Key{}, "", plan, err
}

func supportsMissingKeyRetry(provider string) bool {
	return provider == browserNewAPIProvider || provider == shuaiRelayProvider
}

// Sub2API rechecks the complete group list before POST and uses the operation
// name as its idempotency key, including when retrying a missing key.
func pendingBrowserRelayKeyPlan(connection relayConnection, group browserRelayGroup, operation relayKeyOperation, matches []relayprotocol.Key) *browserRelayCreate {
	retryMissing := connection.Provider == browserSub2APIProvider && operation.awaitingDiscovery() && len(matches) == 0
	return &browserRelayCreate{GroupID: group.ID, Name: operation.dedicatedName(), RecoveryOnly: !retryMissing}
}

func (s *relayService) nekoBrowserRelayKey(ctx context.Context, connection relayConnection, group browserRelayGroup, keys []relayprotocol.Key,
	operation relayKeyOperation, operationGroupID string, preparing, batch bool, result *browserRelayGroupResult) (relayprotocol.Key, string, *browserRelayCreate, error) {
	var key relayprotocol.Key
	var secret string
	if secret == "" && operation.dedicatedName() != "" {
		matches := slices.DeleteFunc(slices.Clone(keys), func(candidate relayprotocol.Key) bool { return !operation.matches(candidate) })
		switch {
		case len(matches) > 1:
			result.Code, result.Error = "key_pending", "官网存在多条同名测试 Key，暂时无法确认创建结果。"
			return key, "", nil, nil
		case len(matches) == 1:
			if matches[0].Usable && operation.APIKey != "" {
				key, secret = matches[0], operation.APIKey
			}
		case operation.Status == "unknown" || operation.APIKey != "":
			result.Code, result.Error = "key_pending", "上次创建测试 Key 的结果待确认，请刷新官网 Key 列表。"
			return key, "", nil, nil
		}
	}
	if secret == "" && len(keys) > 0 {
		usable := 0
		for _, key := range keys {
			if key.Usable {
				usable++
			}
		}
		result.Code, result.Error = "key_unusable", "官网分组中的测试 Key 当前不可用。"
		if usable > 0 {
			result.Code, result.Error = "key_secret_missing", "工作台没有此分组现有测试 Key 的原文，已跳过。"
		}
		if batch && usable > 1 {
			result.Code, result.Error = "key_selection_required", "官网有多把可用专用 Key，请先确认要使用哪一把。"
		}
		return key, "", nil, nil
	}
	if secret == "" {
		if !preparing {
			result.Code, result.Error = "key_required", "官网分组还没有测试 Key。"
			return key, "", nil, nil
		}
		plan, err := s.prepareBrowserRelayKey(ctx, connection, operationGroupID, operation)
		if plan == nil {
			result.Code, result.Error = "key_pending", "上次创建测试 Key 的结果待确认，请刷新官网 Key 列表。"
		} else {
			result.Code = "create_required"
			plan.GroupID = group.ID
		}
		return key, "", plan, err
	}
	return key, secret, nil, nil
}

func (s *relayService) prepareBrowserRelayKey(ctx context.Context, connection relayConnection, groupID string, operation relayKeyOperation) (*browserRelayCreate, error) {
	if operation.ID != "" {
		if operation.Status == "unknown" {
			return nil, nil
		}
		if err := s.db.clearRelayKeyOperation(ctx, connection.ID, operation.ID); err != nil {
			return nil, err
		}
	}
	var entropy [44]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return nil, err
	}
	nameEntropy := entropy[:12]
	if connection.Provider == browserNewAPIProvider {
		nameEntropy = entropy[:9]
	}
	id := relayNamedOperationPrefix + hex.EncodeToString(nameEntropy)
	secret := "sk-" + hex.EncodeToString(entropy[12:])
	if connection.Provider == shuaiRelayProvider || connection.Provider == nexoTokenBrowserSite.provider || genericBrowserProvider(connection.Provider) {
		secret = ""
	}
	operation, started, err := s.db.beginRelayKeyOperationWithConnectionMode(ctx, connection.ID, connection.Revision, groupID, id, secret, true)
	if err != nil || !started {
		return nil, err
	}
	return &browserRelayCreate{GroupID: groupID, Name: operation.dedicatedName(), APIKey: operation.APIKey}, nil
}

type browserRelayShortcut struct {
	AccountID    string `json:"account_id,omitempty"`
	SiteID       string `json:"site_id"`
	StationID    int64  `json:"station_id"`
	ConnectionID int64  `json:"connection_id,omitempty"`
	Name         string `json:"name"`
	Origin       string `json:"origin,omitempty"`
	Gateway      string `json:"gateway,omitempty"`
	Version      string `json:"version,omitempty"`
}

func (s *store) browserRelayShortcuts() ([]browserRelayShortcut, error) {
	sites := []browserRelayShortcut{}
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT c.id, c.account_id, c.station_id, s.name, c.provider, c.panel_url, c.base_url, COALESCE(p.version, '')
			FROM relay_connections AS c JOIN stations AS s ON s.id = c.station_id
			LEFT JOIN browser_relay_panels AS p ON p.connection_id = c.id
			WHERE EXISTS (SELECT 1 FROM relay_group_bindings AS b WHERE b.connection_id = c.id)
			ORDER BY c.station_id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var site browserRelayShortcut
			var connection relayConnection
			if err := rows.Scan(&connection.ID, &connection.AccountID, &site.StationID, &site.Name, &connection.Provider, &connection.PanelURL, &connection.BaseURL, &site.Version); err != nil {
				return err
			}
			site.ConnectionID = connection.ID
			switch {
			case nekoBrowserSite.matches(connection), isLegacyBrowserRelayConnection(connection):
				site.SiteID, site.Origin, site.Gateway = nekoBrowserSite.id, nekoBrowserSite.origin, connection.BaseURL
			case shuaiBrowserSite.matches(connection):
				site.SiteID, site.Origin, site.Gateway = shuaiBrowserSite.id, shuaiBrowserSite.origin, connection.BaseURL
			case nexoTokenBrowserSite.matches(connection):
				site.SiteID, site.ConnectionID, site.AccountID = nexoTokenBrowserSite.id, connection.ID, connection.AccountID
				site.Origin, site.Gateway = nexoTokenBrowserSite.origin, nexoTokenBrowserSite.gateway
			default:
				genericSite, ok := browserRelaySiteForConnection(connection)
				if !ok {
					continue
				}
				site.SiteID, site.Origin, site.Gateway = genericSite.id, genericSite.origin, genericSite.gateway
			}
			sites = append(sites, site)
		}
		return rows.Err()
	})
	return sites, err
}
