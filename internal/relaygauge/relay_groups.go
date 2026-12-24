package relaygauge

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"relaygauge/internal/relayprotocol"
	"relaygauge/internal/relaytransport"
)

const relayNeedsPanel = validationError("无法读取此专用 Key 的原文，请登录中转站面板后继续，或跳过此分组。")

type relayKeyChoice struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type relayLocalChoice struct {
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	Model string `json:"model"`
}

type relayGroupPreview struct {
	ID                  string             `json:"id"`
	Name                string             `json:"name"`
	Multiplier          float64            `json:"multiplier"`
	KeyStatus           string             `json:"key_status"`
	Reason              string             `json:"reason,omitempty"`
	Keys                []relayKeyChoice   `json:"keys,omitempty"`
	SuggestedKeyID      string             `json:"suggested_key_id,omitempty"`
	LocalGroupID        int64              `json:"local_group_id,omitempty"`
	MatchGroupIDs       []int64            `json:"match_group_ids,omitempty"`
	LocalGroups         []relayLocalChoice `json:"local_groups,omitempty"`
	BoundModel          string             `json:"bound_model,omitempty"`
	NameRequired        bool               `json:"name_required,omitempty"`
	HasUnavailableMatch bool               `json:"has_unavailable_match,omitempty"`
	StableID            bool               `json:"stable_id"`
}

type relayGroupResult struct {
	GroupID             string          `json:"group_id"`
	OK                  bool            `json:"ok"`
	Error               string          `json:"error,omitempty"`
	Code                string          `json:"code,omitempty"`
	Status              string          `json:"status,omitempty"`
	Message             string          `json:"message,omitempty"`
	Warning             string          `json:"warning,omitempty"`
	Models              []string        `json:"models,omitempty"`
	Key                 *relayKeyChoice `json:"key,omitempty"`
	CurrentModelMissing bool            `json:"current_model_missing,omitempty"`
}

type relayGroupSnapshot struct {
	present  map[string]bool
	groups   map[string]relayprotocol.Group
	bindings map[string]relayBinding
	local    []groupView
}

func (s *relayService) groupAction(ctx context.Context, action string, protocol relayprotocol.Protocol, connection relayConnection, session *relayprotocol.Session, input relayRequest) (any, error) {
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	if action == "import" {
		if err := validateRelaySelections(input.Groups); err != nil {
			return nil, err
		}
	}

	snapshot, err := s.relayGroupSnapshot(ctx, protocol, connection, session)
	if err != nil {
		return nil, err
	}
	switch action {
	case "preview":
		return s.previewRelayGroups(ctx, protocol, connection, session, snapshot, input.Refresh)
	case "models":
		return s.queryRelayModels(ctx, protocol, connection, session, snapshot, input)
	case "import":
		return s.importRelayGroups(ctx, protocol, connection, session, snapshot, input)
	default:
		return nil, validationError("中转站操作无效。")
	}
}

func (s *relayService) relayGroupSnapshot(ctx context.Context, protocol relayprotocol.Protocol, connection relayConnection, session *relayprotocol.Session) (relayGroupSnapshot, error) {
	remote, err := protocol.Groups(ctx, session)
	if err != nil {
		return relayGroupSnapshot{}, err
	}
	return s.snapshotFromGroups(connection, remote)
}

func (s *relayService) snapshotFromGroups(connection relayConnection, remote []relayprotocol.Group) (relayGroupSnapshot, error) {
	snapshot := relayGroupSnapshot{
		present: make(map[string]bool, len(remote)),
		groups:  make(map[string]relayprotocol.Group, len(remote)), bindings: make(map[string]relayBinding),
	}
	for _, group := range remote {
		if group.ID == "" {
			return relayGroupSnapshot{}, relayprotocol.ErrUnavailable
		}
		if snapshot.present[group.ID] {
			return relayGroupSnapshot{}, relayprotocol.ErrUnavailable
		}
		snapshot.present[group.ID] = true
		if !group.Ineligible {
			snapshot.groups[group.ID] = group
		}
	}
	bindings, err := s.db.listRelayBindings(connection.ID)
	if err != nil {
		return relayGroupSnapshot{}, err
	}
	for _, binding := range bindings {
		snapshot.bindings[binding.RemoteID] = binding
	}
	snapshot.local, err = s.db.relayLocalGroups(connection.StationID)
	return snapshot, err
}

func (s *relayService) previewRelayGroups(ctx context.Context, protocol relayprotocol.Protocol, connection relayConnection, session *relayprotocol.Session, snapshot relayGroupSnapshot, refresh bool) (any, error) {
	keys, err := protocol.Keys(ctx, session, "")
	if err != nil {
		return nil, err
	}
	byGroup := make(map[string][]relayprotocol.Key)
	for _, key := range keys {
		if relayprotocol.IsDedicatedKey(key.Name) {
			byGroup[key.GroupID] = append(byGroup[key.GroupID], key)
		}
	}
	ids := slices.Sorted(maps.Keys(snapshot.groups))
	var revoked []relayLocalChoice
	if refresh {
		if err := s.db.syncRelayGroups(ctx, connection.ID, connection.Revision, slices.Sorted(maps.Keys(snapshot.present))); err != nil {
			return nil, err
		}
		for id, binding := range snapshot.bindings {
			if !snapshot.present[id] {
				binding.Unavailable = true
				snapshot.bindings[id] = binding
				revoked = append(revoked, relayLocalChoice{ID: binding.LocalGroupID, Name: binding.Name, Model: binding.Model})
			}
		}
	}
	slices.SortFunc(revoked, func(a, b relayLocalChoice) int { return strings.Compare(a.Name, b.Name) })
	stableID := connection.Provider == "sub2api"
	groups := make([]relayGroupPreview, 0, len(ids))
	for _, id := range ids {
		group := snapshot.groups[id]
		binding := snapshot.bindings[id]
		preview := relayGroupPreview{
			ID: id, Name: group.Name, Multiplier: group.Multiplier, StableID: stableID,
			LocalGroupID: binding.LocalGroupID, BoundModel: binding.Model,
		}
		for _, local := range snapshot.matchingGroups(group, stableID) {
			preview.MatchGroupIDs = append(preview.MatchGroupIDs, local.ID)
			preview.LocalGroups = append(preview.LocalGroups, relayLocalChoice{ID: local.ID, Name: local.Name, Model: local.Model})
			if slices.ContainsFunc(revoked, func(binding relayLocalChoice) bool { return binding.ID == local.ID }) {
				preview.HasUnavailableMatch = true
			}
		}
		preview.NameRequired = binding.LocalGroupID == 0 && len(preview.LocalGroups) == 0 && snapshot.nameConflict(group, 0)
		matching := byGroup[id]
		for _, key := range matching {
			if key.Usable {
				preview.Keys = append(preview.Keys, relayKeyChoice{ID: key.ID, Name: key.Name})
				if key.ID == binding.RemoteKeyID {
					preview.SuggestedKeyID = key.ID
				}
			} else if preview.Reason == "" {
				preview.Reason = key.UnavailableReason
			}
		}
		var operation relayKeyOperation
		if len(matching) == 0 || (len(preview.Keys) > 1 && preview.SuggestedKeyID == "") {
			operation, err = s.db.loadRelayKeyOperation(connection.ID, id)
			if err != nil {
				return nil, err
			}
			if operation.Status == "unknown" {
				if index := slices.IndexFunc(matching, func(key relayprotocol.Key) bool { return key.Usable && operation.matches(key) }); index >= 0 {
					preview.SuggestedKeyID = matching[index].ID
				}
			}
		}
		switch {
		case len(preview.Keys) == 1:
			preview.SuggestedKeyID = preview.Keys[0].ID
			preview.KeyStatus, preview.Reason = "reuse", ""
		case preview.SuggestedKeyID != "":
			preview.KeyStatus, preview.Reason = "reuse", ""
		case len(preview.Keys) > 1:
			preview.KeyStatus, preview.Reason = "choose", ""
		case len(matching) > 0:
			preview.KeyStatus = "disabled"
			if preview.Reason == "" {
				preview.Reason = "分组中的测试 Key 当前不可用，请到中转站检查。"
			}
		default:
			if operation.awaitingDiscovery() {
				preview.KeyStatus, preview.Reason = "disabled", "上次创建测试 Key 的结果待确认，请稍后刷新。"
			} else {
				preview.KeyStatus = "create"
			}
		}
		groups = append(groups, preview)
	}
	return map[string]any{"groups": groups, "revoked_groups": revoked}, nil
}

func (snapshot relayGroupSnapshot) matchingGroups(group relayprotocol.Group, stableID bool) []groupView {
	if binding, exists := snapshot.bindings[group.ID]; exists {
		if stableID {
			return nil
		}
		return []groupView{{ID: binding.LocalGroupID, Name: binding.Name, Model: binding.Model}}
	}
	bound := make(map[int64]relayBinding, len(snapshot.bindings))
	for _, binding := range snapshot.bindings {
		bound[binding.LocalGroupID] = binding
	}
	var matches []groupView
	for _, local := range snapshot.local {
		binding, exists := bound[local.ID]
		_, remoteStillExists := snapshot.groups[binding.RemoteID]
		if !exists && local.Name == strings.TrimSpace(group.Name) || exists && !stableID && binding.Unavailable && !remoteStillExists {
			matches = append(matches, local)
		}
	}
	return matches
}

func (snapshot relayGroupSnapshot) nameConflict(group relayprotocol.Group, localID int64) bool {
	for _, local := range snapshot.local {
		if local.ID != localID && local.Name == strings.TrimSpace(group.Name) {
			return true
		}
	}
	for id, remote := range snapshot.groups {
		if id != group.ID && strings.TrimSpace(remote.Name) == strings.TrimSpace(group.Name) {
			return true
		}
	}
	return false
}

func validateRelaySelections(selections []relaySelection) error {
	if len(selections) == 0 {
		return validationError("请选择要保存的分组。")
	}
	groups := make(map[string]bool, len(selections))
	locals := make(map[int64]bool, len(selections))
	for _, selection := range selections {
		if selection.GroupID == "" || groups[selection.GroupID] || selection.LocalGroupID < 0 ||
			selection.LocalGroupID > 0 && locals[selection.LocalGroupID] {
			return validationError("所选分组无效或重复，请重新选择。")
		}
		groups[selection.GroupID] = true
		locals[selection.LocalGroupID] = true
	}
	return nil
}

func (snapshot relayGroupSnapshot) resolveSelection(selection relaySelection, group relayprotocol.Group, stableID bool) (relayGroupInput, error) {
	binding := snapshot.bindings[group.ID]
	input := relayGroupInput{
		BrowserMultiplierMissing: group.MultiplierMissing, RemoteID: group.ID, LocalGroupID: selection.LocalGroupID, Multiplier: group.Multiplier,
		Model: strings.TrimSpace(selection.Model), ExpectedModel: strings.TrimSpace(selection.ExpectedModel),
		StableID: stableID, ConfirmMatch: selection.LocalGroupID != 0,
	}
	name := strings.TrimSpace(selection.Name)
	switch {
	case binding.LocalGroupID > 0 && stableID:
		if selection.LocalGroupID != 0 && selection.LocalGroupID != binding.LocalGroupID {
			return input, relayMatchRequired
		}
		input.LocalGroupID = binding.LocalGroupID
	case selection.LocalGroupID > 0:
		matches := snapshot.matchingGroups(group, stableID)
		if !slices.ContainsFunc(matches, func(local groupView) bool { return local.ID == selection.LocalGroupID }) {
			return input, relayMatchRequired
		}
	case name != "":
		input.CreateSeparate = binding.LocalGroupID != 0
	case binding.LocalGroupID != 0 || snapshot.nameConflict(group, 0):
		return input, relayMatchRequired
	}
	if input.LocalGroupID > 0 {
		index := slices.IndexFunc(snapshot.local, func(local groupView) bool { return local.ID == input.LocalGroupID })
		if index < 0 {
			return input, relayMatchRequired
		}
		local := snapshot.local[index]
		input.CurrentModel = local.Model
		if group.MultiplierMissing {
			input.Multiplier = local.Multiplier
		}
		if name == "" {
			name = local.Name
			if stableID && binding.LocalGroupID == local.ID && !snapshot.nameConflict(group, local.ID) {
				name = strings.TrimSpace(group.Name)
			}
		}
		if input.ExpectedModel != "" && input.ExpectedModel != local.Model {
			return input, validationError("分组模型已更改，请刷新后重新确认。")
		}
		if input.Model == "" || input.ExpectedModel == "" {
			input.Model = local.Model
		}
	} else if input.ExpectedModel != "" {
		return input, relayMatchRequired
	}
	if name == "" {
		name = strings.TrimSpace(group.Name)
	}
	if err := validateGroupText("分组名称", name); err != nil {
		return input, err
	}
	if slices.ContainsFunc(snapshot.local, func(local groupView) bool {
		return local.ID != input.LocalGroupID && local.Name == name
	}) {
		return input, relayMatchRequired
	}
	if err := validateMultiplier(input.Multiplier); err != nil {
		return input, err
	}
	if input.Model != "" {
		if err := validateGroupText("模型名称", input.Model); err != nil {
			return input, err
		}
	}
	input.Name = name
	return input, nil
}

func relayMatchingKeys(keys []relayprotocol.Key, groupID string) []relayprotocol.Key {
	return slices.DeleteFunc(keys, func(key relayprotocol.Key) bool {
		return key.GroupID != groupID || !relayprotocol.IsDedicatedKey(key.Name)
	})
}

func chooseRelayKey(keys []relayprotocol.Key, selectedID, previousID string) (relayprotocol.Key, error) {
	var usable []relayprotocol.Key
	reason := ""
	for _, key := range keys {
		if key.Usable {
			usable = append(usable, key)
		} else if reason == "" {
			reason = key.UnavailableReason
		}
	}
	if selectedID != "" {
		for _, key := range usable {
			if key.ID == selectedID {
				return key, nil
			}
		}
		return relayprotocol.Key{}, validationError("所选测试 Key 已不可用，请刷新后重新选择。")
	}
	for _, key := range usable {
		if key.ID == previousID {
			return key, nil
		}
	}
	switch len(usable) {
	case 0:
		if len(keys) > 0 {
			if reason == "" {
				reason = "分组中的测试 Key 当前不可用，请到中转站检查。"
			}
			return relayprotocol.Key{}, validationError(reason)
		}
		return relayprotocol.Key{}, nil
	case 1:
		return usable[0], nil
	default:
		return relayprotocol.Key{}, validationError("该分组有多把可用的测试 Key，请选择后重试。")
	}
}

func (s *relayService) queryRelayModels(ctx context.Context, protocol relayprotocol.Protocol, connection relayConnection, session *relayprotocol.Session, snapshot relayGroupSnapshot, input relayRequest) (any, error) {
	if _, exists := snapshot.groups[input.GroupID]; !exists {
		return nil, validationError("该分组当前不可用。")
	}
	keys, err := protocol.Keys(ctx, session, input.GroupID)
	if err != nil {
		return nil, err
	}
	binding := snapshot.bindings[input.GroupID]
	chosen, err := chooseRelayKey(relayMatchingKeys(keys, input.GroupID), input.KeyID, binding.RemoteKeyID)
	if err != nil {
		return nil, err
	}
	if chosen.ID == "" {
		return nil, validationError("该分组需要先创建测试 Key。")
	}
	operation, err := s.db.loadRelayKeyOperation(connection.ID, input.GroupID)
	if err != nil {
		return nil, err
	}
	key, err := s.relayKeySecret(ctx, protocol, session, connection.ID, chosen, operation)
	if err != nil {
		return nil, err
	}
	models, err := protocol.Models(ctx, key)
	if errors.Is(err, relayprotocol.ErrModelKeyRejected) {
		return nil, validationError("中转站拒绝用该测试 Key 查询模型，请检查权限。")
	}
	if err != nil {
		return nil, relayprotocol.ErrUnavailable
	}
	return map[string]any{"models": filterGPTModels(models)}, nil
}

func (s *relayService) importRelayGroups(ctx context.Context, protocol relayprotocol.Protocol, connection relayConnection, session *relayprotocol.Session, snapshot relayGroupSnapshot, request relayRequest) (any, error) {
	results := make([]relayGroupResult, 0, len(request.Groups))
	for _, selection := range request.Groups {
		result := relayGroupResult{GroupID: selection.GroupID}
		group, exists := snapshot.groups[selection.GroupID]
		if !exists {
			result.Error = "该分组当前不可用。"
			results = append(results, result)
			continue
		}
		input, err := snapshot.resolveSelection(selection, group, connection.Provider == "sub2api")
		if err == nil {
			input.ConnectionID, input.Revision = connection.ID, connection.Revision
			var saved groupView
			saved, result, err = s.importRelayGroup(ctx, protocol, session, input, selection.KeyID, snapshot.bindings[group.ID].RemoteKeyID)
			if result.OK {
				index := slices.IndexFunc(snapshot.local, func(local groupView) bool { return local.ID == saved.ID })
				if index < 0 {
					snapshot.local = append(snapshot.local, saved)
				} else {
					snapshot.local[index] = saved
				}
				snapshot.bindings[group.ID] = relayBinding{RemoteID: group.ID, RemoteKeyID: result.Key.ID, LocalGroupID: saved.ID, Name: saved.Name, Model: saved.Model}
			}
		}
		if err != nil {
			if len(request.Groups) == 1 && errors.Is(err, relayprotocol.ErrUnauthorized) {
				return nil, err
			}
			result.Error, result.Code = relayGroupError(err)
		}
		results = append(results, result)
	}
	if connection.StationID == 0 && slices.ContainsFunc(results, func(result relayGroupResult) bool { return result.OK }) {
		saved, err := s.db.loadRelayConnection(connection.ID)
		if err != nil {
			return nil, err
		}
		connection.StationID = saved.StationID
	}
	return map[string]any{"station_id": connection.StationID, "results": results}, nil
}

func relayGroupError(err error) (message, code string) {
	var validation validationError
	switch {
	case errors.Is(err, relayprotocol.ErrUnauthorized):
		return "中转站登录已过期，请重新登录后重试。", "relay_reauth"
	case errors.Is(err, relayNeedsPanel):
		return relayNeedsPanel.Error(), "relay_panel_login"
	case errors.Is(err, relayprotocol.ErrCreateUnknown):
		return "上次创建测试 Key 的结果待确认，请稍后刷新分组。", ""
	case errors.Is(err, relayprotocol.ErrRejected):
		return "中转站拒绝了请求，请检查分组和测试 Key 权限。", ""
	case errors.Is(err, relayprotocol.ErrModelKeyRejected):
		return "中转站拒绝用该测试 Key 查询模型，请检查权限。", ""
	case errors.Is(err, relayprotocol.ErrUnavailable), errors.Is(err, context.DeadlineExceeded):
		return "中转站响应异常，请重试该分组。", ""
	case errors.Is(err, relaytransport.ErrProxyUnavailable), errors.Is(err, relaytransport.ErrProxyAddress), errors.Is(err, relaytransport.ErrProxyNotConfigured):
		return "上游代理连接失败，请检查站点绑定的代理端点和代理服务状态。", ""
	case errors.As(err, &validation):
		return validation.Error(), ""
	default:
		return "暂时无法保存分组，请重试。", ""
	}
}

func (s *relayService) importRelayGroup(ctx context.Context, protocol relayprotocol.Protocol, session *relayprotocol.Session, input relayGroupInput, selectedKeyID, previousKeyID string) (groupView, relayGroupResult, error) {
	result := relayGroupResult{GroupID: input.RemoteID}
	keyChoice, key, err := s.ensureRelayKey(ctx, protocol, session, input, selectedKeyID, previousKeyID)
	if err != nil {
		return groupView{}, result, err
	}
	result.Key = &relayKeyChoice{ID: keyChoice.ID, Name: keyChoice.Name}
	input.RemoteKeyID, input.APIKey = keyChoice.ID, key
	explicitModel := input.Model != "" && (input.LocalGroupID == 0 || input.ExpectedModel != "")
	if explicitModel {
		if err := validateGPTModel(input.Model); err != nil {
			return groupView{}, result, err
		}
	}
	models, err := protocol.Models(ctx, key)
	if err != nil {
		if errors.Is(err, relayprotocol.ErrModelKeyRejected) || errors.Is(err, relayprotocol.ErrRejected) {
			return groupView{}, result, err
		}
		return groupView{}, result, validationError("无法查询模型，已保留分组原配置，请重试。")
	} else {
		models, err = normalizeGroupModels(models)
		if err != nil {
			return groupView{}, result, err
		}
		if len(models) == 0 {
			result.Status, result.Code = "skipped", "no_gpt_models"
			result.Message, result.Error = "专用 Key 未返回可用的 GPT 文本模型，已跳过并保留原配置。", ""
			return groupView{}, result, nil
		}
		if input.BrowserMultiplierMissing && input.LocalGroupID == 0 {
			return groupView{}, result, validationError("官网未提供倍率，已保留官网专用 Key，但无法新增本地分组。")
		}
		input.Models = models
		result.Models = models
		if !explicitModel {
			input.Model, err = preferredGPTModel(models, input.CurrentModel)
			if err != nil {
				return groupView{}, result, err
			}
			input.ExpectedModel = input.CurrentModel
		}
	}
	saved, err := s.db.saveRelayGroup(ctx, input)
	if err != nil {
		return groupView{}, result, err
	}
	result.OK = true
	result.CurrentModelMissing = input.LocalGroupID > 0 && models != nil && !slices.Contains(models, saved.Model)
	return saved, result, nil
}

func (s *relayService) ensureRelayKey(ctx context.Context, protocol relayprotocol.Protocol, session *relayprotocol.Session, input relayGroupInput, selectedID, previousID string) (relayprotocol.Key, string, error) {
	list := func() ([]relayprotocol.Key, error) {
		keys, err := protocol.Keys(ctx, session, input.RemoteID)
		return relayMatchingKeys(keys, input.RemoteID), err
	}
	matching, err := list()
	if err != nil {
		return relayprotocol.Key{}, "", err
	}
	operation, err := s.db.loadRelayKeyOperation(input.ConnectionID, input.RemoteID)
	if err != nil {
		return relayprotocol.Key{}, "", err
	}
	if selectedID == "" && previousID == "" && operation.Status == "unknown" {
		recovered, err := uniqueRelayOperationKey(matching, operation)
		if err != nil {
			return relayprotocol.Key{}, "", err
		}
		previousID = recovered.ID
	}
	key, err := chooseRelayKey(matching, selectedID, previousID)
	if err != nil {
		return relayprotocol.Key{}, "", err
	}
	if key.ID == "" {
		if operation.awaitingDiscovery() {
			return relayprotocol.Key{}, "", relayprotocol.ErrCreateUnknown
		}
		if operation.ID != "" {
			// A complete list confirms that no dedicated Key exists. Older
			// operations only attempted creation under the fixed name.
			if err := s.db.clearRelayKeyOperation(ctx, input.ConnectionID, operation.ID); err != nil {
				return relayprotocol.Key{}, "", err
			}
		}
		var entropy [12]byte
		if _, err := rand.Read(entropy[:]); err != nil {
			return relayprotocol.Key{}, "", err
		}
		var started bool
		operationID := relayNamedOperationPrefix + hex.EncodeToString(entropy[:])
		operation, started, err = s.db.beginRelayKeyOperation(ctx, input.ConnectionID, input.Revision, input.RemoteID, operationID)
		if err != nil {
			return relayprotocol.Key{}, "", err
		}
		if !started {
			return relayprotocol.Key{}, "", relayprotocol.ErrCreateUnknown
		}
		if err := ctx.Err(); err != nil {
			return relayprotocol.Key{}, "", err
		}
		key, err = protocol.Create(ctx, session, input.RemoteID, operation.dedicatedName(), operation.ID)
		if err != nil && !errors.Is(err, relayprotocol.ErrCreateUnknown) {
			if clearErr := s.db.clearRelayKeyOperation(ctx, input.ConnectionID, operation.ID); clearErr != nil {
				return relayprotocol.Key{}, "", clearErr
			}
			return relayprotocol.Key{}, "", err
		}
		if key.ID != "" {
			if key.GroupID != input.RemoteID || !operation.matches(key) {
				return relayprotocol.Key{}, "", relayprotocol.ErrCreateUnknown
			}
		} else {
			matching, err = list()
			if err != nil {
				if errors.Is(err, relayprotocol.ErrUnauthorized) {
					return relayprotocol.Key{}, "", err
				}
				return relayprotocol.Key{}, "", relayprotocol.ErrCreateUnknown
			}
			key, err = uniqueRelayOperationKey(matching, operation)
			if err != nil || key.ID == "" {
				return relayprotocol.Key{}, "", relayprotocol.ErrCreateUnknown
			}
		}
	}
	if operation.awaitingDiscovery() && operation.matches(key) {
		if err := s.db.completeRelayKeyOperation(ctx, input.ConnectionID, operation.ID, key.ID, key.Secret); err != nil {
			return relayprotocol.Key{}, "", err
		}
		operation.RemoteKeyID, operation.APIKey = key.ID, key.Secret
	}
	if !key.Usable {
		return relayprotocol.Key{}, "", validationError("中转站已创建测试 Key，但当前不可用。")
	}
	secret, err := s.relayKeySecret(ctx, protocol, session, input.ConnectionID, key, operation)
	if err != nil {
		return relayprotocol.Key{}, "", err
	}
	if secret == "" || !validAPIKey(secret) {
		return relayprotocol.Key{}, "", validationError("中转站未返回可用的测试 Key。")
	}
	if operation.Status == "unknown" && operation.matches(key) {
		if err := s.db.completeRelayKeyOperation(ctx, input.ConnectionID, operation.ID, key.ID, secret); err != nil {
			return relayprotocol.Key{}, "", err
		}
	}
	return key, secret, nil
}

func uniqueRelayOperationKey(keys []relayprotocol.Key, operation relayKeyOperation) (relayprotocol.Key, error) {
	var found relayprotocol.Key
	for _, key := range keys {
		if !operation.matches(key) {
			continue
		}
		if found.ID != "" {
			return relayprotocol.Key{}, relayprotocol.ErrCreateUnknown
		}
		found = key
	}
	return found, nil
}

func (s *relayService) relayKeySecret(ctx context.Context, protocol relayprotocol.Protocol, session *relayprotocol.Session, connectionID int64, key relayprotocol.Key, operation relayKeyOperation) (string, error) {
	secret, err := protocol.Reveal(ctx, session, key.GroupID, key.ID)
	if session.MCP == nil || !errors.Is(err, relayprotocol.ErrUnsupported) {
		return secret, err
	}
	if operation.matches(key) && operation.APIKey != "" {
		return operation.APIKey, nil
	}
	secret, err = s.db.lookupRelayKeySecret(connectionID, key.GroupID, key.ID)
	if err != nil {
		return "", err
	}
	if secret == "" {
		return "", relayNeedsPanel
	}
	return secret, nil
}
