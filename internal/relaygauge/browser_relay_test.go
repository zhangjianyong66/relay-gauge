package relaygauge

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"relaygauge/internal/relayprotocol"
)

func TestBrowserRelaySnapshotValidation(t *testing.T) {
	multiplier := 0.0
	input := browserRelayRequest{
		AccountID: "browser:aff:" + strings.Repeat("a", 64), StationName: "测试站",
		Groups: []browserRelayGroup{{ID: "分组 甲", Name: "分组 甲", Multiplier: &multiplier}},
		Keys: []browserRelayKey{
			{ID: "11", Name: "model-check-example", GroupID: "分组 甲"},
			{ID: "12", Name: "常规 Key", GroupID: "分组 甲"},
			{ID: "13", Name: "model-check-detached", GroupID: "其他组"},
		},
	}
	keys, err := input.validate()
	if err != nil || len(keys["分组 甲"]) != 1 || keys["分组 甲"][0].ID != "11" {
		t.Fatalf("unexpected key metadata: %+v, %v", keys, err)
	}
	for _, invalid := range []struct {
		name   string
		change func(*browserRelayRequest)
	}{
		{"native account ID", func(request *browserRelayRequest) { request.AccountID = "27" }},
		{"missing key metadata", func(request *browserRelayRequest) { request.Keys = nil }},
		{"repeated key ID", func(request *browserRelayRequest) { request.Keys = append(slices.Clone(request.Keys), request.Keys[0]) }},
		{"repeated group name", func(request *browserRelayRequest) {
			request.Groups = append(slices.Clone(request.Groups), request.Groups[0])
		}},
		{"unknown selection", func(request *browserRelayRequest) { request.GroupIDs = []string{"无效分组"} }},
	} {
		t.Run(invalid.name, func(t *testing.T) {
			request := input
			invalid.change(&request)
			if _, err := request.validate(); err == nil {
				t.Fatal("accepted invalid snapshot")
			}
		})
	}
}

func TestNexoTokenBrowserAccountAndFixedSiteValidation(t *testing.T) {
	input := browserRelayRequest{
		SiteID: "nexotoken", AccountID: browserAccountID("nexotoken", "42"), OfficialAccountID: "42",
		StationName: "NexoToken", Groups: []browserRelayGroup{}, Keys: []browserRelayKey{},
	}
	if _, err := input.validate(); err != nil {
		t.Fatalf("valid NexoToken account snapshot rejected: %v", err)
	}

	for _, invalid := range []browserRelayRequest{
		{SiteID: "nexotoken", AccountID: browserAccountID("nexotoken", "43"), OfficialAccountID: "42", StationName: "NexoToken", Groups: []browserRelayGroup{}, Keys: []browserRelayKey{}},
		{SiteID: "nexotoken", AccountID: "browser:nexotoken:" + strings.Repeat("a", 64), OfficialAccountID: "0", StationName: "NexoToken", Groups: []browserRelayGroup{}, Keys: []browserRelayKey{}},
	} {
		if _, err := invalid.validate(); err == nil {
			t.Fatalf("invalid NexoToken account accepted: %+v", invalid)
		}
	}

	connection := relayConnection{Provider: nexoTokenBrowserSite.provider, PanelURL: nexoTokenBrowserSite.origin, BaseURL: nexoTokenBrowserSite.gateway}
	if site, ok := browserRelaySiteForConnection(connection); !ok || site.id != "nexotoken" || site.platform != "newapi" {
		t.Fatalf("NexoToken connection site = %+v, %t", site, ok)
	}
	connection.PanelURL = "https://attacker.example"
	if _, ok := browserRelaySiteForConnection(connection); ok {
		t.Fatal("accepted an unverified NexoToken panel origin")
	}
}

func TestShuaiSnapshotRequiresMatchingAccountAndPreparedKey(t *testing.T) {
	ratio := 1.2
	usable := true
	input := browserRelayRequest{
		SiteID: "shuai", AccountID: shuaiBrowserAccountID("27"), OfficialAccountID: "27", StationName: "SHUAI API",
		Groups:      []browserRelayGroup{{ID: "GPT-fixed", OfficialID: "GPT-fixed", Name: "官网显示名称", Multiplier: &ratio}},
		Keys:        []browserRelayKey{{ID: "12", Name: "model-check-fixture", GroupID: "GPT-fixed", Usable: &usable}},
		GroupIDs:    []string{"GPT-fixed"},
		PreparedKey: &browserRelayPreparedKey{ID: "12", Name: "model-check-fixture", GroupID: "GPT-fixed", Secret: "fixture-only"},
	}
	if _, err := input.validate(); err != nil {
		t.Fatal(err)
	}
	invalid := input
	invalid.OfficialAccountID = "28"
	if _, err := invalid.validate(); err == nil {
		t.Fatal("accepted a snapshot with a different account")
	}
	invalid = input
	prepared := *input.PreparedKey
	prepared.ID = "13"
	invalid.PreparedKey = &prepared
	if _, err := invalid.validate(); err == nil {
		t.Fatal("accepted a Key absent from the verified group snapshot")
	}
}

func TestShuaiBrowserRecoveryAndStableBindingMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	db, sqlDB := openRelayTestStore(t)
	_, err := db.saveStation(StationInput{Name: "旧站点", BaseURL: shuaiRelayOrigin, Groups: []GroupInput{
		{Name: "固定优选", Model: "gpt-5", APIKey: "fixture-previous", Multiplier: 1},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var stationID, groupID int64
	if err := sqlDB.QueryRow(`SELECT station_id, id FROM station_groups WHERE BINARY name = '固定优选'`).Scan(&stationID, &groupID); err != nil {
		t.Fatal(err)
	}
	scenario := &relayScenario{t: t, models: map[string][]string{}}
	service := newRelayService(db)
	service.factory = func(platform, gateway string) (relayprotocol.Protocol, error) {
		if platform != "newapi" || gateway != shuaiRelayGateway {
			t.Fatalf("unexpected gateway configuration: %q %q", platform, gateway)
		}
		return scenario, nil
	}
	ratio := 1.5
	usable := true
	const slug = "GPT-fixed"
	input := browserRelayRequest{
		SiteID: "shuai", AccountID: shuaiBrowserAccountID("27"), OfficialAccountID: "27", StationName: "SHUAI API",
		Groups:   []browserRelayGroup{{ID: slug, OfficialID: slug, Name: "固定优选", Multiplier: &ratio}},
		Keys:     []browserRelayKey{},
		GroupIDs: []string{slug},
	}
	call := func(action string) browserRelayResponse {
		t.Helper()
		result, err := service.browserRelay(t.Context(), action, input)
		if err != nil {
			t.Fatal(err)
		}
		return result.(browserRelayResponse)
	}
	initial := call("prepare")
	if initial.StationID != stationID || initial.Results[0].Code != "group_conflict" || initial.Results[0].LocalGroupID != groupID {
		t.Fatalf("old station/group match = %+v", initial)
	}
	if shortcuts, err := db.browserRelayShortcuts(); err != nil || len(shortcuts) != 0 {
		t.Fatalf("an unsaved import appeared as a shortcut: %+v, %v", shortcuts, err)
	}
	input.ConnectionID, input.ConfirmLocalGroupID = initial.ConnectionID, groupID
	first := call("prepare")
	if len(first.Create) != 1 || first.Create[0].RecoveryOnly || first.Create[0].APIKey != "" {
		t.Fatalf("unexpected creation request: %+v", first.Create)
	}
	plan := first.Create[0]
	pending := call("prepare").Create
	if len(pending) != 1 || pending[0].Name != plan.Name || !pending[0].RecoveryOnly || pending[0].KeyID != "" {
		t.Fatalf("unexpected recovery request: %+v", pending)
	}
	input.Keys = []browserRelayKey{
		{ID: "31", Name: plan.Name, GroupID: slug, Usable: &usable},
		{ID: "32", Name: plan.Name, GroupID: slug, Usable: &usable},
	}
	if got := call("prepare"); len(got.Create) != 0 || got.Results[0].Error == "" {
		t.Fatalf("ambiguous recovery was accepted: %+v", got)
	}
	input.Keys = input.Keys[:1]
	if got := call("prepare").Create; len(got) != 1 || got[0].KeyID != "31" {
		t.Fatalf("exact name was not recovered by official ID: %+v", got)
	}
	input.PreparedKey = &browserRelayPreparedKey{ID: "31", Name: plan.Name, GroupID: slug, Secret: "fixture-generated-key"}
	scenario.models[input.PreparedKey.Secret] = []string{"gpt-image-1", "claude-sonnet-4"}
	if got := call("sync").Results[0]; got.OK || got.Stage != "查询模型" {
		t.Fatalf("accepted a Key without GPT text models: %+v", got)
	}
	scenario.models[input.PreparedKey.Secret] = []string{"gpt-5", "gpt-6.2-astra", "claude-sonnet-4"}
	if got := call("sync").Results[0]; !got.OK || got.LocalGroupID != groupID || len(got.Models) != 2 {
		t.Fatalf("matching group was not synchronized: %+v", got)
	}
	input.PreparedKey, input.ConfirmLocalGroupID = nil, 0
	input.Groups[0].Name = "官网改名"
	if got := call("prepare"); len(got.Create) != 0 || !got.Results[0].OK {
		t.Fatalf("stored Key was not reused: %+v", got)
	}
	if got := call("sync").Results[0]; !got.OK || got.LocalGroupID != groupID {
		t.Fatalf("official display name change replaced the existing group: %+v", got)
	}
	var name, model string
	if err := sqlDB.QueryRow(`SELECT name, model FROM station_groups WHERE id = ?`, groupID).Scan(&name, &model); err != nil ||
		name != "官网改名" || model != "gpt-5" {
		t.Fatalf("did not keep the current model under the same record: %q %q, %v", name, model, err)
	}
	if sites, err := db.browserRelayShortcuts(); err != nil ||
		!slices.Equal(sites, []browserRelayShortcut{{SiteID: "shuai", StationID: stationID, ConnectionID: input.ConnectionID,
			Name: "SHUAI API", Origin: shuaiRelayOrigin, Gateway: shuaiRelayGateway}}) {
		t.Fatalf("saved shortcut = %+v, %v", sites, err)
	}
	input.AccountID, input.OfficialAccountID, input.ConnectionID = shuaiBrowserAccountID("28"), "28", 0
	if _, err := service.browserRelay(t.Context(), "prepare", input); !errors.Is(err, browserRelayStationConflict) {
		t.Fatalf("a different official account could claim the site: %v", err)
	}
}

func TestBrowserRelayPendingAndLocalBindingMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	db, sqlDB := openRelayTestStore(t)
	service := newRelayService(db)
	scenario := &relayScenario{t: t, models: make(map[string][]string)}
	service.factory = func(platform, url string) (relayprotocol.Protocol, error) {
		if platform != "sub2api" || url != browserRelayGateway {
			t.Fatal("browser model query did not use the fixed gateway")
		}
		return scenario, nil
	}
	multiplier := 1.25
	input := browserRelayRequest{
		AccountID: "browser:aff:" + strings.Repeat("a", 64),
		Groups: []browserRelayGroup{
			{ID: "分组甲", Name: "分组甲", Multiplier: &multiplier},
			{ID: "分组乙", Name: "分组乙", Multiplier: &multiplier},
			{ID: "gpt-原生绘画", Name: "gpt-原生绘画", Multiplier: &multiplier},
		},
		Keys: []browserRelayKey{{ID: "20", Name: "model-check-old", GroupID: "分组乙"}},
	}
	call := func(action string) browserRelayResponse {
		t.Helper()
		result, err := service.browserRelay(t.Context(), action, input)
		if err != nil {
			t.Fatal(err)
		}
		return result.(browserRelayResponse)
	}
	first := call("prepare")
	if first.ConnectionID == 0 || first.StationID != 0 || len(first.Create) != 2 ||
		first.Results[0].Code != "create_required" || first.Results[1].Code != "key_secret_missing" ||
		first.Results[2].Code != "create_required" {
		t.Fatal("unexpected initial preparation result")
	}
	plan := first.Create[0]
	if plan.GroupID != "分组甲" || !relayprotocol.IsDedicatedKey(plan.Name) || !strings.HasPrefix(plan.APIKey, "sk-") {
		t.Fatal("unexpected creation plan")
	}
	var sealed []byte
	if err := sqlDB.QueryRow(`SELECT key_ciphertext FROM relay_key_operations WHERE connection_id = ?`, first.ConnectionID).Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	if len(sealed) == 0 || bytes.Contains(sealed, []byte(plan.APIKey)) {
		t.Fatal("creation plan key was not persisted encrypted")
	}
	input.ConnectionID = first.ConnectionID
	pending := call("prepare")
	if len(pending.Create) != 0 || pending.Results[0].Code != "key_pending" {
		t.Fatal("ordinary retry returned creation parameters")
	}
	input.ResumePending = true
	retry := call("prepare")
	if len(retry.Create) != 0 || retry.Results[0].Code != "key_pending" || retry.Results[2].Code != "key_pending" {
		t.Fatal("explicit retry returned creation parameters for an unresolved operation")
	}
	input.Keys = append(input.Keys, browserRelayKey{ID: "10", Name: plan.Name, GroupID: plan.GroupID})
	scenario.models[plan.APIKey] = []string{"gpt-5", "openai/GPT6.2Astra", "claude-sonnet-4"}
	synced := call("sync")
	if synced.StationID == 0 || !synced.Results[0].OK || synced.Results[0].LocalGroupID == 0 ||
		!slices.Equal(synced.Results[0].Models, []string{"gpt-5", "openai/GPT6.2Astra"}) ||
		synced.Results[1].Code != "key_secret_missing" {
		t.Fatalf("unexpected synchronization status: %+v", synced.Results)
	}
	var model string
	if err := sqlDB.QueryRow(`SELECT model FROM station_groups WHERE id = ?`, synced.Results[0].LocalGroupID).Scan(&model); err != nil || model != "openai/GPT6.2Astra" {
		t.Fatalf("default model = %q, %v", model, err)
	}
	if body, err := json.Marshal(synced); err != nil || bytes.Contains(body, []byte(plan.APIKey)) {
		t.Fatal("synchronization response exposed the key")
	}
	if err := sqlDB.QueryRow(`SELECT key_ciphertext FROM relay_key_operations WHERE connection_id = ? AND remote_key_id = '10'`, first.ConnectionID).Scan(&sealed); err != nil || sealed != nil {
		t.Fatal("completed operation did not release its encrypted key copy")
	}
	scenario.models[plan.APIKey] = []string{"gpt-5"}
	syncedAgain := call("sync")
	if !syncedAgain.Results[0].OK || !syncedAgain.Results[0].CurrentModelMissing ||
		syncedAgain.Results[0].LocalGroupID != synced.Results[0].LocalGroupID ||
		!strings.Contains(syncedAgain.Results[0].Warning, "gpt-5") {
		t.Fatal("synchronization did not retain the bound group while falling back to a model the key can use")
	}
	if err := sqlDB.QueryRow(`SELECT model FROM station_groups WHERE id = ?`, synced.Results[0].LocalGroupID).Scan(&model); err != nil || model != "gpt-5" {
		t.Fatalf("fallback model = %q, %v", model, err)
	}
	input.Keys[1].ID = "30"
	if got := call("sync").Results[0]; got.OK || got.Code != "key_secret_missing" {
		t.Fatal("reused a local secret for a different remote key")
	}
}

func TestBrowserRelayMergesManualStationMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	db, sqlDB := openRelayTestStore(t)
	value, err := db.saveStation(StationInput{Name: "以前手工保存的站点", BaseURL: strings.TrimSuffix(browserRelayGateway, "/v1"), Groups: []GroupInput{
		{Name: "匹配组", Model: "gpt-5", APIKey: "manual-matched-key", Multiplier: 1},
		{Name: "旧组", Model: "gpt-5", APIKey: "manual-untouched-key", Multiplier: 2},
	}})
	if err != nil {
		t.Fatal(err)
	}
	station := value.(stationView)
	groupID := station.Groups[0].ID
	untouchedID := station.Groups[1].ID
	const historicHTML = "<!doctype html><html>保留的作品</html>"
	run, err := sqlDB.Exec(`INSERT INTO runs (station_id, station_name, base_url, model, created_at, status, html)
		VALUES (?, ?, ?, 'gpt-5', '2026-12-07T00:00:00Z', 'success', ?)`, station.ID, station.Name, station.BaseURL, historicHTML)
	if err != nil {
		t.Fatal(err)
	}
	runID, err := run.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sqlDB.Exec(`INSERT INTO run_groups (run_id, group_id, group_name, multiplier)
		VALUES (?, ?, '匹配组', 1)`, runID, groupID); err != nil {
		t.Fatal(err)
	}

	service := newRelayService(db)
	scenario := &relayScenario{t: t, models: make(map[string][]string)}
	service.factory = func(_, _ string) (relayprotocol.Protocol, error) { return scenario, nil }
	multiplier := 3.0
	input := browserRelayRequest{
		AccountID: "browser:aff:" + strings.Repeat("a", 64), OfficialAccountID: "90", StationName: "官网显示名称",
		Groups: []browserRelayGroup{
			{ID: "匹配组", OfficialID: "81", Name: "匹配组", Multiplier: &multiplier},
			{ID: "新组", OfficialID: "82", Name: "新组", Multiplier: &multiplier},
		},
		GroupIDs: []string{"匹配组"},
		Keys:     []browserRelayKey{},
	}
	call := func(action string) browserRelayResponse {
		t.Helper()
		result, err := service.browserRelay(t.Context(), action, input)
		if err != nil {
			t.Fatal(err)
		}
		return result.(browserRelayResponse)
	}
	conflict := call("prepare")
	if conflict.StationID != station.ID || len(conflict.Create) != 0 ||
		conflict.Results[0].Code != "group_conflict" || conflict.Results[0].LocalGroupID != groupID {
		t.Fatalf("manual group was not offered for confirmation: %+v", conflict)
	}
	input.ConfirmLocalGroupID = untouchedID
	if got := call("prepare"); got.Results[0].Code != "group_conflict" || len(got.Create) != 0 {
		t.Fatalf("wrong group confirmation was accepted: %+v", got)
	}
	input.ConfirmLocalGroupID = groupID
	plan := call("prepare").Create
	if len(plan) != 1 {
		t.Fatal("did not prepare a test Key for the confirmed group")
	}
	input.Keys = append(input.Keys, browserRelayKey{ID: "100", Name: plan[0].Name, GroupID: plan[0].GroupID})
	scenario.models[plan[0].APIKey] = []string{"gpt-5", "gpt-6.2-astra"}
	matched := call("sync")
	if !matched.Results[0].OK || matched.Results[0].LocalGroupID != groupID {
		t.Fatalf("did not merge with the confirmed group: %+v", matched)
	}
	var stationName string
	if err := sqlDB.QueryRow("SELECT name FROM stations WHERE id = ?", station.ID).Scan(&stationName); err != nil || stationName != input.StationName {
		t.Fatalf("official station name = %q, error %v", stationName, err)
	}
	if key, err := db.lookupGroupKey(station.ID, groupID, station.BaseURL); err != nil || key != plan[0].APIKey {
		t.Fatalf("confirmed group did not use the imported Key: %v", err)
	}
	if key, err := db.lookupGroupKey(station.ID, untouchedID, station.BaseURL); err != nil || key != "manual-untouched-key" {
		t.Fatalf("group absent from browser snapshot was changed: %v", err)
	}
	var savedID int64
	var html string
	if err := sqlDB.QueryRow(`SELECT group_id, html FROM run_groups JOIN runs ON runs.id = run_groups.run_id WHERE runs.id = ?`, runID).
		Scan(&savedID, &html); err != nil || savedID != groupID || html != historicHTML {
		t.Fatalf("historic work was not preserved: group=%d, %v", savedID, err)
	}

	input.ConfirmLocalGroupID = 0
	input.GroupIDs = []string{"新组"}
	plan = call("prepare").Create
	if len(plan) != 1 {
		t.Fatal("did not prepare a test Key for the new group")
	}
	input.Keys = append(input.Keys, browserRelayKey{ID: "101", Name: plan[0].Name, GroupID: plan[0].GroupID})
	scenario.models[plan[0].APIKey] = []string{"gpt-5"}
	created := call("sync")
	result := created.Results[0]
	if !result.OK || result.LocalGroupID == 0 || result.LocalGroupID == groupID || created.StationID != station.ID {
		t.Fatalf("did not create the missing group at the same station: %+v", created)
	}
	if retry := call("sync").Results[0]; !retry.OK || retry.LocalGroupID != result.LocalGroupID {
		t.Fatalf("retry did not reuse the same group: %+v", retry)
	}
	input.AccountID = "browser:aff:" + strings.Repeat("b", 64)
	input.OfficialAccountID = "91"
	if _, err := service.browserRelay(t.Context(), "prepare", input); !errors.Is(err, browserRelayStationConflict) {
		t.Fatalf("different browser account could claim the same station: %v", err)
	}
}

func TestBrowserRelayMergesLegacyConnectionMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	db, sqlDB := openRelayTestStore(t)
	legacy, err := db.saveRelayConnection(relayConnection{
		Name: "旧中转站", Provider: "sub2api", PanelURL: browserRelayOrigin, BaseURL: browserRelayLegacyGateway,
		AccountID: "42", Session: []byte(`{"account_id":"42"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	old := relayGroupInput{
		ConnectionID: legacy.ID, Revision: legacy.Revision, RemoteID: "21", RemoteKeyID: "314",
		Name: "原分组名", Model: "gpt-5", APIKey: "original-legacy-key", Multiplier: 1, StableID: true,
	}
	saved, err := db.saveRelayGroup(t.Context(), old)
	if err != nil {
		t.Fatal(err)
	}
	old.RemoteID, old.RemoteKeyID, old.Name, old.APIKey = "22", "315", "未导入的旧组", "untouched-legacy-key"
	untouched, err := db.saveRelayGroup(t.Context(), old)
	if err != nil {
		t.Fatal(err)
	}
	legacy, err = db.loadRelayConnection(legacy.ID)
	if err != nil {
		t.Fatal(err)
	}
	service := newRelayService(db)
	scenario := &relayScenario{t: t, models: make(map[string][]string)}
	service.factory = func(platform, baseURL string) (relayprotocol.Protocol, error) {
		if platform != "sub2api" || baseURL != browserRelayLegacyGateway {
			t.Fatal("did not validate the Key on the saved station gateway")
		}
		return scenario, nil
	}

	multiplier := 2.0
	input := browserRelayRequest{
		AccountID: "browser:aff:" + strings.Repeat("b", 64),
		Groups:    []browserRelayGroup{{ID: "官网改名", OfficialID: "21", Name: "官网改名", Multiplier: &multiplier}},
		Keys:      []browserRelayKey{},
	}
	if _, err := service.browserRelay(t.Context(), "prepare", input); !errors.Is(err, browserRelayStationConflict) {
		t.Fatalf("expected conflict without proof of the original account: %v", err)
	}
	input.OfficialAccountID = "42"
	prepared, err := service.browserRelay(t.Context(), "prepare", input)
	if err != nil {
		t.Fatal(err)
	}
	prepare := prepared.(browserRelayResponse)
	if prepare.ConnectionID != legacy.ID || prepare.StationID != legacy.StationID || len(prepare.Create) != 1 ||
		prepare.Results[0].LocalGroupID != saved.ID {
		t.Fatalf("did not recognize old station and remote group IDs: %+v", prepare)
	}
	key := prepare.Create[0]
	input.ConnectionID, input.StationID = prepare.ConnectionID, prepare.StationID
	input.Keys = []browserRelayKey{{ID: "316", Name: key.Name, GroupID: key.GroupID}}
	scenario.models[key.APIKey] = []string{"gpt-6.2-astra", "gpt-5"}
	synced, err := service.browserRelay(t.Context(), "sync", input)
	if err != nil {
		t.Fatal(err)
	}
	if got := synced.(browserRelayResponse).Results[0]; !got.OK || got.LocalGroupID != saved.ID {
		t.Fatalf("did not merge into the original group: %+v", got)
	}
	if secret, err := db.lookupGroupKey(legacy.StationID, saved.ID, legacy.BaseURL); err != nil || secret != key.APIKey {
		t.Fatalf("original group did not use the new dedicated Key: %v", err)
	}
	var unavailable bool
	if err := sqlDB.QueryRow(`SELECT unavailable FROM relay_group_bindings WHERE group_id = ?`, untouched.ID).
		Scan(&unavailable); err != nil || unavailable {
		t.Fatalf("group absent from the import was disabled: %v", err)
	}
	if secret, err := db.lookupGroupKey(legacy.StationID, untouched.ID, legacy.BaseURL); err != nil || secret != "untouched-legacy-key" {
		t.Fatalf("group absent from the import lost its Key: %v", err)
	}
	reloaded, err := db.loadRelayConnection(legacy.ID)
	if err != nil || !bytes.Equal(reloaded.Session, legacy.Session) {
		t.Fatalf("legacy session was changed: %v", err)
	}
}
