package relaygauge

import (
	"context"
	"database/sql"
	"slices"

	"relaygauge/internal/relayprotocol"
)

type browserRelayPresentGroup struct {
	ID         string `json:"id"`
	OfficialID string `json:"official_id"`
	Name       string `json:"name"`
}

type browserRelayBlockedGroup struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Code string `json:"code"`
}

const (
	browserRelayMarketplaceMissing = "marketplace_multiplier_unavailable"
	browserRelayNoGPTModels        = "no_gpt_models"
	browserRelayModelsUnverified   = "models_unverified"
)

// Updates only use the saved account, station and gateway. Discovery and
// initial station creation belong to the explicit import flow.
func (s *store) savedBrowserRelayConnection(input browserRelayRequest) (relayConnection, browserRelaySite, error) {
	var connection relayConnection
	var site browserRelaySite
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var err error
		var connected bool
		connection, err = scanRelayConnection(tx.QueryRowContext(ctx, `SELECT `+relayConnectionFields+`, session_ciphertext IS NOT NULL
			FROM relay_connections WHERE id = ? FOR UPDATE`, input.ConnectionID), &connected)
		if err != nil {
			return err
		}
		var ok bool
		site, ok = browserRelaySiteForConnection(connection)
		if !ok || connection.StationID == 0 || (input.StationID != 0 && connection.StationID != input.StationID) || input.SiteID != site.id {
			return browserRelayStationConflict
		}
		accountMatches := input.AccountID == connection.AccountID
		if isLegacyBrowserRelayConnection(connection) {
			accountMatches = input.OfficialAccountID == connection.AccountID
		}
		if !accountMatches {
			return validationError("请使用原连接的同一官网账号。")
		}
		_, err = relayStationURL(ctx, tx, connection)
		return err
	})
	return connection, site, err
}

func (input browserRelayRequest) validateBrowserCatalog(connection relayConnection) error {
	if input.CatalogComplete == nil || !*input.CatalogComplete || input.PresentGroups == nil || input.BlockedGroups == nil ||
		len(input.PresentGroups) > 5000 || len(input.BlockedGroups) > 5000 {
		return validationError("只有完整官网分组快照才能核对下架状态。")
	}
	presentGroups := make(map[string]browserRelayPresentGroup, len(input.PresentGroups))
	remoteIDs := make(map[string]bool, len(input.PresentGroups))
	for _, present := range input.PresentGroups {
		group := browserRelayGroup{ID: present.ID, OfficialID: present.OfficialID, Name: present.Name}
		validID := present.ID == present.Name && browserRelayKeyIDPattern.MatchString(present.OfficialID)
		if genericBrowserProvider(connection.Provider) || connection.Provider == shuaiRelayProvider || connection.Provider == nexoTokenBrowserSite.provider {
			validID = present.ID == present.OfficialID
		}
		if connection.Provider == browserSub2APIProvider {
			validID = validID && browserRelayKeyIDPattern.MatchString(present.ID)
		}
		remoteID := group.bindingID(connection)
		if !validBrowserRelayID(present.ID) || !validBrowserRelayID(present.Name) ||
			!validID || presentGroups[present.ID].ID != "" || remoteIDs[remoteID] {
			return validationError("完整官网分组目录的标识或名称无效。")
		}
		presentGroups[present.ID] = present
		remoteIDs[remoteID] = true
	}
	usable := make(map[string]bool, len(input.Groups))
	for _, group := range input.Groups {
		present, ok := presentGroups[group.ID]
		if !ok || present.OfficialID != group.OfficialID || present.Name != group.Name {
			return validationError("可同步分组与完整官网目录不一致。")
		}
		usable[group.ID] = true
	}
	for _, blocked := range input.BlockedGroups {
		present, ok := presentGroups[blocked.ID]
		validCode := blocked.Code == "group_prerequisite" || blocked.Code == "group_unavailable" ||
			(connection.Provider == nexoTokenBrowserSite.provider && blocked.ID == "marketplace" && blocked.Code == browserRelayMarketplaceMissing) ||
			(connection.Provider == browserSub2APIProvider && blocked.Code == browserRelayNoGPTModels) ||
			((connection.Provider == shuaiRelayProvider || connection.Provider == nexoTokenBrowserSite.provider) &&
				(blocked.Code == browserRelayNoGPTModels || blocked.Code == browserRelayModelsUnverified))
		if !ok || present.Name != blocked.Name || usable[blocked.ID] || !validCode {
			return validationError("待确认分组的标识或名称无效。")
		}
		usable[blocked.ID] = true
	}
	return nil
}

func (present browserRelayPresentGroup) bindingID(connection relayConnection) string {
	return (browserRelayGroup{ID: present.ID, OfficialID: present.OfficialID}).bindingID(connection)
}

func (s *relayService) batchRevealableBrowserRelayKey(ctx context.Context, connection relayConnection, binding relayBinding, group browserRelayGroup,
	keys []relayprotocol.Key, operation relayKeyOperation, prepared *browserRelayPreparedKey, preparing bool) (relayprotocol.Key, string, *browserRelayCreate, error) {
	index := slices.IndexFunc(keys, func(key relayprotocol.Key) bool { return key.Usable && key.ID == binding.RemoteKeyID })
	pending := operation.Status == "unknown"
	if index < 0 && pending {
		matches := slices.DeleteFunc(slices.Clone(keys), func(key relayprotocol.Key) bool { return !operation.matches(key) })
		if len(matches) > 1 {
			return relayprotocol.Key{}, "", nil, validationError("官网存在多条同名专用 Key，暂时无法确认创建结果。")
		}
		keys = matches
	}
	if index < 0 {
		for i, key := range keys {
			if !key.Usable {
				continue
			}
			if index >= 0 {
				return relayprotocol.Key{}, "", nil, validationError("官网有多把可用专用 Key，请先确认要使用哪一把。")
			}
			index = i
		}
	}
	if index >= 0 {
		key := keys[index]
		if prepared != nil && key.ID == prepared.ID && key.Name == prepared.Name {
			return key, prepared.Secret, nil, nil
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

func (s *relayService) reconcileBrowserRelayGroups(ctx context.Context, connection relayConnection, input browserRelayRequest) (browserRelayResponse, error) {
	remoteIDs := make(map[string]bool, len(input.PresentGroups))
	names := make(map[string]bool, len(input.PresentGroups))
	for _, present := range input.PresentGroups {
		remoteIDs[present.bindingID(connection)] = true
		names[present.Name] = true
	}
	isMissing := func(binding relayBinding) bool {
		return !remoteIDs[binding.RemoteID] && (connection.Provider == nexoTokenBrowserSite.provider || !names[binding.Name])
	}
	if input.BatchJobID != "" {
		if err := s.validateBrowserSyncTask(input.BatchJobID, input.BatchOwner, connection.ID); err != nil {
			return browserRelayResponse{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return browserRelayResponse{}, err
	}
	return s.db.reconcileBrowserRelayGroups(ctx, connection, input, isMissing)
}

func (s *store) reconcileBrowserRelayGroups(parent context.Context, connection relayConnection, input browserRelayRequest, isMissing func(relayBinding) bool) (browserRelayResponse, error) {
	response := browserRelayResponse{ConnectionID: connection.ID, StationID: connection.StationID,
		Results: []browserRelayGroupResult{}, Create: []browserRelayCreate{}}
	err := s.workbenchWrite(parent, configChanged, func(ctx context.Context, tx *sql.Tx) error {
		current, err := requireRelayConnectionMode(ctx, tx, connection.ID, connection.Revision, true)
		if err != nil {
			return err
		}
		if current.StationID != connection.StationID || current.BaseURL != connection.BaseURL {
			return relayConnectionChanged
		}
		if _, err := relayStationURL(ctx, tx, current); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT b.remote_id, b.group_id, sg.name
			FROM relay_group_bindings AS b JOIN station_groups AS sg ON sg.id = b.group_id
			WHERE b.connection_id = ? AND sg.station_id = ? AND b.remote_hash IS NOT NULL
			AND sg.active = 1 AND b.unavailable = 0 ORDER BY sg.position, sg.id FOR UPDATE`, connection.ID, connection.StationID)
		if err != nil {
			return err
		}
		defer rows.Close()
		var missing []relayBinding
		for rows.Next() {
			var binding relayBinding
			if err := rows.Scan(&binding.RemoteID, &binding.LocalGroupID, &binding.Name); err != nil {
				return err
			}
			if isMissing(binding) {
				missing = append(missing, binding)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, binding := range missing {
			if _, err := tx.ExecContext(ctx, `UPDATE relay_group_bindings SET unavailable = 1 WHERE group_id = ? AND connection_id = ?`, binding.LocalGroupID, connection.ID); err != nil {
				return err
			}
			response.Results = append(response.Results, browserRelayGroupResult{
				relayGroupResult: relayGroupResult{GroupID: binding.RemoteID, OK: true}, Name: binding.Name,
				LocalGroupID: binding.LocalGroupID, Kind: "group", Status: "unavailable", Message: "远端已下掉此分组。",
			})
		}
		if len(missing) > 0 {
			return invalidateProbeInputs(ctx, tx, current.StationID)
		}
		return nil
	})
	if err != nil {
		return browserRelayResponse{}, err
	}
	if len(response.Results) > 0 {
		s.probes.invalidate(false)
		signalBackground(s.autoWake)
	}
	for _, blocked := range input.BlockedGroups {
		response.Results = append(response.Results, blocked.result(connection.Provider))
	}
	return response, nil
}

func (blocked browserRelayBlockedGroup) result(provider string) browserRelayGroupResult {
	status, message := "failed", "官网未提供可核实的分组模型，已保留原配置。"
	switch blocked.Code {
	case browserRelayMarketplaceMissing:
		status, message = "skipped", "商家渠道暂未提供统一计费倍率，已跳过并保留原配置。"
	case "group_prerequisite":
		status, message = "skipped", "请在官网核对该分组的使用资格、协议或押金要求。"
	case browserRelayNoGPTModels:
		status, message = "skipped", "官网模型清单中没有工作台支持的 GPT 文本模型，已跳过。"
	case browserRelayModelsUnverified:
		status, message = "models_pending", "暂时无法核实官网分组的 GPT 文本模型清单，已保留原配置。"
	case "group_unavailable":
		if provider == shuaiRelayProvider {
			status, message = "models_pending", "旧版扩展无法区分分组缺少 GPT 文本模型和模型清单读取异常，已保留原配置。"
		}
	}
	return browserRelayGroupResult{
		relayGroupResult: relayGroupResult{GroupID: blocked.ID, Code: blocked.Code}, Name: blocked.Name,
		Kind: "group", Status: status, Message: message,
	}
}
