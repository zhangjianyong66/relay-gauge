package relaygauge

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"relaygauge/internal/relayprotocol"
)

type nexoTokenSyncModels struct {
	*relayScenario
	unavailable bool
}

func (fixture *nexoTokenSyncModels) Models(ctx context.Context, key string) ([]string, error) {
	if fixture.unavailable {
		return nil, relayprotocol.ErrUnavailable
	}
	return fixture.relayScenario.Models(ctx, key)
}

func TestNexoTokenBrowserSyncMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	for _, entry := range []string{"shortcut", "batch"} {
		t.Run(entry, func(t *testing.T) {
			db, sqlDB := openRelayTestStore(t)
			service := newRelayService(db)
			fixture := &nexoTokenSyncModels{relayScenario: &relayScenario{t: t, models: map[string][]string{
				"fixture-base": {"gpt-5", "gpt-4.1", "gpt-6.2-astra"},
				"fixture-old":  {"gpt-5"},
				"fixture-new":  {"gpt-5"},
			}}}
			service.factory = func(platform, gateway string) (relayprotocol.Protocol, error) {
				if platform != nexoTokenBrowserSite.platform || gateway != nexoTokenBrowserSite.gateway {
					t.Fatalf("model query used %q at %q", platform, gateway)
				}
				return fixture, nil
			}
			originalRate, updatedRate := 1.0, 0.25
			usable, complete, incomplete := true, true, false
			groups := []browserRelayGroup{
				{ID: "marketplace", OfficialID: "marketplace", Name: "基础组", Multiplier: &originalRate, Models: []string{"gpt-5"}},
				{ID: "gpt-old", OfficialID: "gpt-old", Name: "同名组", Multiplier: &originalRate, Models: []string{"gpt-5"}},
			}
			keys := []browserRelayKey{
				{ID: "101", Name: "model-check-base", GroupID: "marketplace", Usable: &usable},
				{ID: "102", Name: "model-check-old", GroupID: "gpt-old", Usable: &usable},
			}
			input := browserRelayRequest{
				SiteID: "nexotoken", AccountID: browserAccountID("nexotoken", "42"), OfficialAccountID: "42",
				StationName: "工作台站名", Groups: groups, Keys: keys,
			}
			call := func(action string) browserRelayResponse {
				t.Helper()
				raw, err := service.browserRelay(t.Context(), action, input)
				if err != nil {
					t.Fatal(err)
				}
				return raw.(browserRelayResponse)
			}
			selectKey := func(key browserRelayKey, secret string) {
				input.GroupIDs = []string{key.GroupID}
				input.PreparedKey = &browserRelayPreparedKey{ID: key.ID, Name: key.Name, GroupID: key.GroupID, Secret: secret}
			}
			selectKey(keys[0], "fixture-base")
			initial := call("sync")
			if len(initial.Results) != 1 || !initial.Results[0].OK || initial.StationID == 0 {
				t.Fatalf("first import: %+v", initial)
			}
			baseID := initial.Results[0].LocalGroupID
			input.ConnectionID, input.StationID = initial.ConnectionID, initial.StationID
			selectKey(keys[1], "fixture-old")
			original := call("sync").Results[0]
			if !original.OK {
				t.Fatalf("second import: %+v", original)
			}
			const historicHTML = "<!doctype html><html>历史作品</html>"
			run, err := sqlDB.Exec(`INSERT INTO runs (station_id, station_name, base_url, model, created_at, status, html)
				VALUES (?, ?, ?, 'gpt-5', '2026-12-07T00:00:00Z', 'success', ?)`,
				input.StationID, input.StationName, nexoTokenBrowserSite.gateway, historicHTML)
			if err != nil {
				t.Fatal(err)
			}
			runID, err := run.LastInsertId()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := sqlDB.Exec(`INSERT INTO run_groups (run_id, group_id, group_name, multiplier)
				VALUES (?, ?, ?, ?)`, runID, original.LocalGroupID, groups[1].Name, originalRate); err != nil {
				t.Fatal(err)
			}
			shortcuts, err := db.browserRelayShortcuts()
			if err != nil || len(shortcuts) != 1 || shortcuts[0].ConnectionID != input.ConnectionID ||
				shortcuts[0].StationID != input.StationID || shortcuts[0].SiteID != input.SiteID || shortcuts[0].AccountID != input.AccountID {
				t.Fatalf("saved shortcut = %+v, %v", shortcuts, err)
			}
			if entry == "batch" {
				input.BatchJobID, input.BatchOwner = "nexo-sync", "page"
				service.syncJob = &relaySyncJob{ID: input.BatchJobID, Status: "running", browser: map[int64]*relaySyncBrowserWork{
					input.ConnectionID: {task: relaySyncBrowserTask{ConnectionID: input.ConnectionID}, owner: "page", deadline: time.Now().Add(time.Minute)},
				}}
			}
			setCatalog := func(groups []browserRelayGroup, blocked []browserRelayBlockedGroup) {
				input.CatalogComplete, input.Groups, input.BlockedGroups = &complete, groups, blocked
				input.PresentGroups = []browserRelayPresentGroup{}
				for _, group := range groups {
					input.PresentGroups = append(input.PresentGroups, browserRelayPresentGroup{ID: group.ID, OfficialID: group.OfficialID, Name: group.Name})
				}
				for _, group := range blocked {
					input.PresentGroups = append(input.PresentGroups, browserRelayPresentGroup{ID: group.ID, OfficialID: group.ID, Name: group.Name})
				}
				input.GroupIDs, input.PreparedKey = nil, nil
			}
			assertGroup := func(id int64, remoteID, name, model string, multiplier float64, unavailable bool) {
				t.Helper()
				var gotID, gotName, gotModel string
				var gotRate float64
				var gotUnavailable bool
				err := sqlDB.QueryRow(`SELECT b.remote_id, sg.name, sg.model, sg.multiplier, b.unavailable
					FROM station_groups AS sg JOIN relay_group_bindings AS b ON b.group_id = sg.id
					WHERE sg.id = ?`, id).Scan(&gotID, &gotName, &gotModel, &gotRate, &gotUnavailable)
				if err != nil || gotID != "nexotoken:"+remoteID || gotName != name || gotModel != model ||
					gotRate != multiplier || gotUnavailable != unavailable {
					t.Fatalf("group %d = %q %q %q %v %v, %v", id, gotID, gotName, gotModel, gotRate, gotUnavailable, err)
				}
			}
			setCatalog(groups[1:], []browserRelayBlockedGroup{{ID: "marketplace", Name: groups[0].Name, Code: browserRelayMarketplaceMissing}})
			if got := call("reconcile").Results; len(got) != 1 || got[0].Status != "skipped" ||
				got[0].Code != browserRelayMarketplaceMissing || !strings.Contains(got[0].Message, "统一计费倍率") {
				t.Fatalf("marketplace skip = %+v", got)
			}
			assertGroup(baseID, groups[0].ID, groups[0].Name, "gpt-6.2-astra", originalRate, false)
			updated := groups[0]
			updated.Name, updated.Multiplier, updated.Models = "基础组改名", &updatedRate, []string{"gpt-5", "gpt-4.1"}
			replacement := groups[1]
			replacement.ID, replacement.OfficialID = "gpt-new", "gpt-new"
			setCatalog([]browserRelayGroup{updated, replacement}, []browserRelayBlockedGroup{{ID: "gpt-old", Name: groups[1].Name, Code: browserRelayModelsUnverified}})
			for _, invalid := range []struct {
				name   string
				change func(*browserRelayRequest)
			}{
				{"other account", func(req *browserRelayRequest) {
					req.AccountID, req.OfficialAccountID = browserAccountID("nexotoken", "43"), "43"
				}},
				{"unknown account evidence", func(req *browserRelayRequest) { req.OfficialAccountID = "" }},
				{"other station", func(req *browserRelayRequest) { req.StationID++ }},
				{"incomplete directory", func(req *browserRelayRequest) { req.CatalogComplete = &incomplete }},
				{"missing directory", func(req *browserRelayRequest) { req.PresentGroups = nil }},
			} {
				t.Run(invalid.name, func(t *testing.T) {
					for _, action := range []string{"prepare", "sync", "reconcile"} {
						req := input
						invalid.change(&req)
						if _, err := service.browserRelay(t.Context(), action, req); err == nil {
							t.Errorf("%s accepted an invalid snapshot", action)
						}
					}
				})
			}
			assertGroup(baseID, groups[0].ID, groups[0].Name, "gpt-6.2-astra", originalRate, false)
			assertGroup(original.LocalGroupID, groups[1].ID, groups[1].Name, "gpt-5", originalRate, false)
			if blocked := call("reconcile").Results; len(blocked) != 1 || blocked[0].Status != "models_pending" {
				t.Fatalf("blocked group result = %+v", blocked)
			}

			selectKey(keys[0], "fixture-base")
			fixture.unavailable = true
			if failed := call("sync").Results[0]; failed.OK || failed.Stage != "查询模型" || failed.Error == "" {
				t.Fatalf("gateway failure result = %+v", failed)
			}
			assertGroup(baseID, groups[0].ID, groups[0].Name, "gpt-6.2-astra", originalRate, false)
			fixture.unavailable = false
			if kept := call("sync").Results[0]; !kept.OK || kept.LocalGroupID != baseID ||
				kept.CurrentModelMissing || !slices.Equal(kept.Models, []string{"gpt-5", "gpt-4.1", "gpt-6.2-astra"}) {
				t.Fatalf("model retained = %+v", kept)
			}
			assertGroup(baseID, groups[0].ID, updated.Name, "gpt-6.2-astra", updatedRate, false)
			fixture.models["fixture-base"] = []string{"gpt-4.1"}
			if changed := call("sync").Results[0]; !changed.OK || !changed.CurrentModelMissing ||
				!strings.Contains(changed.Warning, "gpt-4.1") {
				t.Fatalf("model replacement = %+v", changed)
			}
			assertGroup(baseID, groups[0].ID, updated.Name, "gpt-4.1", updatedRate, false)

			setCatalog([]browserRelayGroup{updated, replacement}, []browserRelayBlockedGroup{})
			input.GroupIDs = []string{replacement.ID}
			prepared := call("prepare")
			if len(prepared.Create) != 1 || prepared.Results[0].LocalGroupID != 0 ||
				prepared.Create[0].GroupID != replacement.ID || prepared.Create[0].KeyID != "" {
				t.Fatalf("same-name new group preparation = %+v", prepared)
			}
			newKey := browserRelayKey{ID: "103", Name: prepared.Create[0].Name, GroupID: replacement.ID, Usable: &usable}
			input.Keys = append(input.Keys, newKey)
			selectKey(newKey, "fixture-new")
			added := call("sync").Results[0]
			if !added.OK || added.LocalGroupID == original.LocalGroupID {
				t.Fatalf("same-name new group = %+v", added)
			}
			input.GroupIDs, input.PreparedKey = nil, nil
			if got := call("reconcile").Results; len(got) != 1 || got[0].LocalGroupID != original.LocalGroupID || got[0].Status != "unavailable" {
				t.Fatalf("missing group result = %+v", got)
			}
			assertGroup(original.LocalGroupID, groups[1].ID, groups[1].Name, "gpt-5", originalRate, true)
			assertGroup(added.LocalGroupID, replacement.ID, replacement.Name, "gpt-5", originalRate, false)
			reappeared := groups[1]
			reappeared.Name, reappeared.Multiplier = "分组恢复并改名", &updatedRate
			setCatalog([]browserRelayGroup{updated, replacement, reappeared}, []browserRelayBlockedGroup{})
			selectKey(keys[1], "fixture-old")
			if restored := call("sync").Results[0]; !restored.OK || restored.LocalGroupID != original.LocalGroupID {
				t.Fatalf("restored group = %+v", restored)
			}
			assertGroup(original.LocalGroupID, groups[1].ID, reappeared.Name, "gpt-5", updatedRate, false)
			var historyGroup int64
			var historyName, historyHTML string
			var historyRate float64
			err = sqlDB.QueryRow(`SELECT rg.group_id, rg.group_name, rg.multiplier, r.html
				FROM runs AS r JOIN run_groups AS rg ON rg.run_id = r.id WHERE r.id = ?`, runID).
				Scan(&historyGroup, &historyName, &historyRate, &historyHTML)
			if err != nil || historyGroup != original.LocalGroupID || historyName != groups[1].Name ||
				historyRate != originalRate || historyHTML != historicHTML {
				t.Fatalf("historical work = %d %q %v %q, %v", historyGroup, historyName, historyRate, historyHTML, err)
			}
			connection, err := db.loadRelayConnection(input.ConnectionID)
			if err != nil || connection.Name != "工作台站名" {
				t.Fatalf("saved station = %q, %v", connection.Name, err)
			}
		})
	}
}

func TestBrowserRelayBatchShuaiModelEvidence(t *testing.T) {
	complete := true
	for _, fixture := range []struct {
		code, status, message string
	}{
		{browserRelayNoGPTModels, "skipped", "没有工作台支持的 GPT 文本模型"},
		{browserRelayModelsUnverified, "models_pending", "暂时无法核实"},
		{"group_unavailable", "models_pending", "旧版扩展无法区分"},
		{"group_prerequisite", "skipped", "使用资格"},
	} {
		t.Run(fixture.code, func(t *testing.T) {
			connection := relayConnection{Provider: shuaiRelayProvider}
			blocked := browserRelayBlockedGroup{ID: "fixture", Name: "样本", Code: fixture.code}
			input := browserRelayRequest{
				CatalogComplete: &complete,
				PresentGroups:   []browserRelayPresentGroup{{ID: blocked.ID, OfficialID: blocked.ID, Name: blocked.Name}},
				BlockedGroups:   []browserRelayBlockedGroup{blocked},
			}
			if err := input.validateBrowserCatalog(connection); err != nil {
				t.Fatal(err)
			}
			result := blocked.result(connection.Provider)
			if result.GroupID != blocked.ID || result.Status != fixture.status ||
				!strings.Contains(result.Message, fixture.message) ||
				!validBrowserSyncResult(relaySyncResult{Kind: result.Kind, Status: result.Status, Message: result.Message}) {
				t.Fatalf("model evidence result = %+v", result)
			}
			input.PresentGroups = input.PresentGroups[:0]
			if err := input.validateBrowserCatalog(connection); err == nil {
				t.Fatal("accepted evidence for a group missing from the official catalogue")
			}
		})
	}
}

func TestBrowserRelayBatchNexoTokenUsesTheCompleteGroupDirectory(t *testing.T) {
	connection := relayConnection{Provider: nexoTokenBrowserSite.provider}
	complete := true
	multiplier := 0.25
	input := browserRelayRequest{
		CatalogComplete: &complete,
		PresentGroups: []browserRelayPresentGroup{
			{ID: "gpt-fast", OfficialID: "gpt-fast", Name: "GPT Fast Renamed"},
			{ID: "claude-only", OfficialID: "claude-only", Name: "Claude Only"},
		},
		Groups: []browserRelayGroup{{ID: "gpt-fast", OfficialID: "gpt-fast", Name: "GPT Fast Renamed",
			Multiplier: &multiplier, Models: []string{"gpt-6.2-astra"}}},
		BlockedGroups: []browserRelayBlockedGroup{},
	}
	if err := input.validateBrowserCatalog(connection); err != nil {
		t.Fatalf("valid NexoToken directory rejected: %v", err)
	}
	if got := (browserRelayPresentGroup{ID: "gpt-fast", OfficialID: "gpt-fast"}).bindingID(connection); got != "nexotoken:gpt-fast" {
		t.Fatalf("NexoToken group binding ID = %q", got)
	}

	input.Groups[0].OfficialID = "other-group"
	if err := input.validateBrowserCatalog(connection); err == nil {
		t.Fatal("accepted a GPT group that conflicts with the complete directory")
	}
}

func TestBrowserRelayBatchSnapshotMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	db, sqlDB := openRelayTestStore(t)
	const origin = "https://batch-panel.example.com"
	const gateway = "https://batch-gateway.example.com/v1"
	stationValue, err := db.saveStation(StationInput{Name: "原站名", BaseURL: gateway, Groups: []GroupInput{
		{Name: "手工配置", Model: "gpt-5", APIKey: "manual-fixture", Multiplier: 1},
	}})
	if err != nil {
		t.Fatal(err)
	}
	station := stationValue.(stationView)
	account := browserAccountID("newapi", "42")
	connection, err := db.saveRelayConnection(relayConnection{StationID: station.ID, Name: station.Name,
		Provider: browserNewAPIProvider, PanelURL: origin, BaseURL: gateway, AccountID: account, Session: []byte(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	save := func(remoteID, keyID, name, secret string) groupView {
		t.Helper()
		group, err := db.saveRelayGroup(t.Context(), relayGroupInput{ConnectionID: connection.ID, Revision: connection.Revision,
			RemoteID: remoteID, RemoteKeyID: keyID, Name: name, Model: "gpt-5", Models: []string{"gpt-5"},
			APIKey: secret, StableID: true, Multiplier: 1.5})
		if err != nil {
			t.Fatal(err)
		}
		return group
	}
	base := save("base-old", "101", "基础组", "base-fixture")
	removed := save("removed", "102", "已下架", "removed-fixture")
	blocked := save("blocked", "103", "待确认", "blocked-fixture")
	service := newRelayService(db)
	service.syncJob = &relaySyncJob{ID: "batch-fixture", Status: "running", browser: map[int64]*relaySyncBrowserWork{
		connection.ID: {task: relaySyncBrowserTask{ConnectionID: connection.ID}, owner: "page", deadline: time.Now().Add(time.Minute)},
	}}
	models := &relayScenario{t: t, models: map[string][]string{
		"base-rotated-fixture": {"gpt-4.1", "gpt-6.2-astra"},
		"removed-fixture":      {"gpt-5", "gpt-6.2-astra"},
		"new-fixture":          {"gpt-5", "gpt-6.2-astra"},
		"manual-site-fixture":  {"gpt-5"},
	}}
	service.factory = func(platform, address string) (relayprotocol.Protocol, error) {
		if platform != "newapi" || address != gateway {
			t.Fatalf("batch model query used %q %q", platform, address)
		}
		return models, nil
	}
	complete, incomplete := true, false
	input := browserRelayRequest{BatchJobID: "batch-fixture", BatchOwner: "page", ConnectionID: connection.ID,
		StationID: station.ID, SiteID: "newapi", AccountID: account, OfficialAccountID: "42", StationName: "官网改名",
		DiscoveryProof: "ignored-discovery-proof", CrossConfirmed: true, CatalogComplete: &complete,
		PresentGroups: []browserRelayPresentGroup{
			{ID: "base", OfficialID: "base", Name: "基础组"},
			{ID: "blocked", OfficialID: "blocked", Name: "待确认改名"},
		},
		BlockedGroups: []browserRelayBlockedGroup{{ID: "blocked", Name: "待确认改名", Code: "group_unavailable"}},
		Groups:        []browserRelayGroup{{ID: "base", OfficialID: "base", Name: "基础组"}},
		Keys:          []browserRelayKey{{ID: "101", Name: "model-check-base", GroupID: "base"}},
	}
	call := func(action string) browserRelayResponse {
		t.Helper()
		value, err := service.browserRelay(t.Context(), action, input)
		if err != nil {
			t.Fatal(err)
		}
		return value.(browserRelayResponse)
	}
	for _, bad := range []struct {
		name   string
		change func(*browserRelayRequest)
	}{
		{"unclaimed page", func(req *browserRelayRequest) { req.BatchOwner = "other-page" }},
		{"other connection", func(req *browserRelayRequest) { req.ConnectionID++ }},
		{"other station", func(req *browserRelayRequest) { req.StationID++ }},
		{"other account", func(req *browserRelayRequest) {
			req.AccountID, req.OfficialAccountID = browserAccountID("newapi", "43"), "43"
		}},
		{"other site", func(req *browserRelayRequest) { req.SiteID = "shuai" }},
		{"incomplete catalog", func(req *browserRelayRequest) { req.CatalogComplete = &incomplete }},
		{"missing catalog", func(req *browserRelayRequest) { req.PresentGroups = nil }},
		{"catalog missing listed group", func(req *browserRelayRequest) { req.PresentGroups = req.PresentGroups[1:] }},
		{"selected groups only", func(req *browserRelayRequest) { req.GroupIDs = []string{"base"} }},
	} {
		t.Run(bad.name, func(t *testing.T) {
			request := input
			bad.change(&request)
			if _, err := service.browserRelay(t.Context(), "reconcile", request); err == nil {
				t.Fatal("invalid snapshot could mark groups unavailable")
			}
		})
	}
	assertUnavailable := func(group groupView, want bool) {
		t.Helper()
		var unavailable bool
		if err := sqlDB.QueryRow(`SELECT unavailable FROM relay_group_bindings WHERE group_id = ?`, group.ID).Scan(&unavailable); err != nil || unavailable != want {
			t.Fatalf("group %q unavailable = %v, want %v, error %v", group.Name, unavailable, want, err)
		}
	}
	assertQuote := func(groupID int64, want *float64) {
		t.Helper()
		var actual float64
		err := sqlDB.QueryRow(`SELECT multiplier FROM relay_group_quotes WHERE group_id = ?`, groupID).Scan(&actual)
		if want == nil {
			if !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("expected no quote for group %d, got %v, error %v", groupID, actual, err)
			}
			return
		}
		if err != nil || actual != *want {
			t.Fatalf("group %d quote = %v, want %v, error %v", groupID, actual, *want, err)
		}
	}
	assertUnavailable(removed, false)
	input.GroupIDs = []string{"base"}
	input.PresentGroups = append(input.PresentGroups, browserRelayPresentGroup{ID: "base-old", OfficialID: "base-old", Name: "原标识仍存在"})
	if result := call("prepare"); len(result.Create) != 0 || result.Results[0].Code != "group_conflict" {
		t.Fatalf("batch reassigned a binding whose remote ID still exists: %+v", result)
	}
	input.PresentGroups = input.PresentGroups[:2]
	if result := call("prepare"); len(result.Create) != 1 || result.Create[0].KeyID != "101" || result.Results[0].LocalGroupID != base.ID {
		t.Fatalf("batch did not reuse the dedicated key of a unique group name: %+v", result)
	}
	if withoutReveal := call("sync").Results[0]; withoutReveal.OK || withoutReveal.Code != "key_required" {
		t.Fatalf("batch synchronized without rereading the dedicated Key: %+v", withoutReveal)
	}
	input.PreparedKey = &browserRelayPreparedKey{ID: "101", Name: "model-check-base", GroupID: "base", Secret: "base-rotated-fixture"}
	result := call("sync").Results[0]
	if !result.OK || result.LocalGroupID != base.ID || result.Status != "updated" || !result.CurrentModelMissing ||
		!strings.Contains(result.Warning, "原倍率") || !strings.Contains(result.Warning, "gpt-4.1") {
		t.Fatalf("updated group = %+v", result)
	}
	var remoteID, model string
	var multiplier float64
	if err := sqlDB.QueryRow(`SELECT b.remote_id, g.model, g.multiplier FROM station_groups AS g
		JOIN relay_group_bindings AS b ON b.group_id = g.id WHERE g.id = ?`, base.ID).Scan(&remoteID, &model, &multiplier); err != nil ||
		remoteID != "base" || model != "gpt-4.1" || multiplier != base.Multiplier {
		t.Fatalf("stored base = %q %q %v, %v", remoteID, model, multiplier, err)
	}
	assertQuote(base.ID, &base.Multiplier)
	rate := 2.0
	input.Groups[0].Multiplier = &rate
	if key, err := db.lookupGroupKey(station.ID, base.ID, gateway); err != nil || key != "base-rotated-fixture" {
		t.Fatalf("batch did not save the rotated dedicated Key: %v", err)
	}
	models.models["base-rotated-fixture"] = []string{"claude-sonnet-4", "gpt-image-1"}
	if retry := call("sync").Results[0]; retry.OK || retry.Status != "skipped" || retry.Error != "" {
		t.Fatalf("batch saved a group without verified GPT models: %+v", retry)
	}
	assertQuote(base.ID, &base.Multiplier)
	models.models["base-rotated-fixture"] = []string{"gpt-4.1", "gpt-6.2-astra"}
	if retry := call("sync").Results[0]; !retry.OK || retry.Status != "multiplier_changed" || retry.OldValue != "1.5×" || retry.NewValue != "2×" {
		t.Fatalf("batch did not report the multiplier change: %+v", retry)
	}
	assertQuote(base.ID, &rate)
	input.GroupIDs = nil
	input.PreparedKey = nil
	reconciled := call("reconcile")
	if len(reconciled.Results) != 2 || reconciled.Results[0].LocalGroupID != removed.ID || reconciled.Results[0].Status != "unavailable" ||
		reconciled.Results[1].GroupID != "blocked" || reconciled.Results[1].Status != "failed" {
		t.Fatalf("reconcile = %+v", reconciled)
	}
	assertUnavailable(base, false)
	assertUnavailable(removed, true)
	assertUnavailable(blocked, false)
	if again := call("reconcile"); len(again.Results) != 1 || again.Results[0].GroupID != "blocked" {
		t.Fatalf("reconcile reported another down transition: %+v", again)
	}
	input.PresentGroups = append(input.PresentGroups, browserRelayPresentGroup{ID: "removed", OfficialID: "removed", Name: "恢复并改名"})
	input.Groups = append(input.Groups, browserRelayGroup{ID: "removed", OfficialID: "removed", Name: "恢复并改名", Multiplier: &rate})
	input.Keys = append(input.Keys, browserRelayKey{ID: "102", Name: "model-check-removed", GroupID: "removed"})
	input.GroupIDs = []string{"removed"}
	input.PreparedKey = &browserRelayPreparedKey{ID: "102", Name: "model-check-removed", GroupID: "removed", Secret: "removed-fixture"}
	if recovered := call("sync").Results[0]; !recovered.OK || recovered.LocalGroupID != removed.ID || recovered.CurrentModelMissing {
		t.Fatalf("restored group did not reuse the original configuration: %+v", recovered)
	}
	assertUnavailable(removed, false)
	var name, savedGateway string
	if err := sqlDB.QueryRow(`SELECT name, base_url FROM stations WHERE id = ?`, station.ID).Scan(&name, &savedGateway); err != nil ||
		name != station.Name || savedGateway != gateway {
		t.Fatalf("batch changed station identity: %q %q, %v", name, savedGateway, err)
	}
	input.PresentGroups = append(input.PresentGroups, browserRelayPresentGroup{ID: "new", OfficialID: "new", Name: "新增分组"})
	input.Groups = append(input.Groups, browserRelayGroup{ID: "new", OfficialID: "new", Name: "新增分组"})
	input.GroupIDs, input.PreparedKey = []string{"new"}, nil
	input.Keys = append(input.Keys, browserRelayKey{ID: "104", Name: "model-check-one", GroupID: "new"},
		browserRelayKey{ID: "105", Name: "model-check-two", GroupID: "new"})
	if plan := call("prepare"); len(plan.Create) != 0 || !strings.Contains(plan.Results[0].Message, "多把") {
		t.Fatalf("unbound group accepted multiple possible dedicated Keys: %+v", plan)
	}
	input.Keys = input.Keys[:len(input.Keys)-2]
	plan := call("prepare").Create
	if len(plan) != 1 || plan[0].GroupID != "new" || plan[0].KeyID != "" {
		t.Fatalf("remote new group did not prepare a dedicated Key: %+v", plan)
	}
	input.Keys = append(input.Keys, browserRelayKey{ID: "106", Name: plan[0].Name, GroupID: "new"})
	input.PreparedKey = &browserRelayPreparedKey{ID: "106", Name: plan[0].Name, GroupID: "new", Secret: "new-fixture"}
	if missing := call("sync").Results[0]; missing.OK || missing.Status != "failed" || !strings.Contains(missing.Error, "倍率") {
		t.Fatalf("new group without a rate: %+v", missing)
	}
	if groups, err := db.relayLocalGroups(station.ID); err != nil || len(groups) != 4 {
		t.Fatalf("unexpected local groups before rate supplied: %d, %v", len(groups), err)
	}
	op, err := db.loadRelayKeyOperation(connection.ID, "new")
	if err != nil || op.Status != "completed" || op.RemoteKeyID != "106" {
		t.Fatalf("missing saved key operation: %s, %v", op.Status, err)
	}
	input.Groups[2].Multiplier = &rate
	prepared := input.PreparedKey
	input.PreparedKey = nil
	if retry := call("prepare"); len(retry.Create) != 1 || retry.Create[0].KeyID != "106" {
		t.Fatalf("expected reuse after rate supplied: %+v", retry)
	}
	input.PreparedKey = prepared
	seedLegacyNewAPIChannelSettings(t, db, "https://127.0.0.1", "fixture-admin-token")
	added := call("sync").Results
	if len(added) != 1 || !added[0].OK || added[0].Status != "added" {
		t.Fatalf("a legacy New API target produced an unexpected sync result: %+v", added)
	}
	groups, err := db.relayLocalGroups(station.ID)
	if err != nil || len(groups) != 5 || !slices.ContainsFunc(groups, func(group groupView) bool { return group.ID == station.Groups[0].ID }) {
		t.Fatalf("batch changed unrelated local groups: %+v, %v", groups, err)
	}
	manual := station.Groups[0]
	input.PresentGroups = append(input.PresentGroups, browserRelayPresentGroup{ID: "manual", OfficialID: "manual", Name: manual.Name})
	input.Groups = append(input.Groups, browserRelayGroup{ID: "manual", OfficialID: "manual", Name: manual.Name})
	input.Keys = append(input.Keys, browserRelayKey{ID: "107", Name: "model-check-manual", GroupID: "manual"})
	input.GroupIDs = []string{"manual"}
	input.PreparedKey = &browserRelayPreparedKey{ID: "107", Name: "model-check-manual", GroupID: "manual", Secret: "manual-site-fixture"}
	if matched := call("sync").Results[0]; !matched.OK || matched.LocalGroupID != manual.ID || matched.NewValue != "1×" {
		t.Fatalf("batch did not match the manual group: %+v", matched)
	}
	assertQuote(manual.ID, nil)
	if matched := call("sync").Results[0]; !matched.OK || matched.NewValue != "1×" {
		t.Fatalf("batch did not preserve the local multiplier: %+v", matched)
	}
	assertQuote(manual.ID, nil)
	zero := 0.0
	input.Groups[len(input.Groups)-1].Multiplier = &zero
	if updated := call("sync").Results[0]; !updated.OK || updated.NewValue != "0×" {
		t.Fatalf("batch did not record the reported zero: %+v", updated)
	}
	assertQuote(manual.ID, &zero)
	input.Groups[len(input.Groups)-1].Multiplier = nil
	if updated := call("sync").Results[0]; !updated.OK || updated.NewValue != "0×" {
		t.Fatalf("batch did not retain the reported zero: %+v", updated)
	}
	assertQuote(manual.ID, &zero)
	input.PresentGroups, input.BlockedGroups = []browserRelayPresentGroup{}, []browserRelayBlockedGroup{}
	input.Groups, input.Keys = []browserRelayGroup{}, []browserRelayKey{}
	input.GroupIDs, input.PreparedKey = nil, nil
	if empty := call("reconcile"); len(empty.Results) != 5 {
		t.Fatalf("a verified empty catalog did not report all bindings unavailable: %+v", empty)
	}
	for _, group := range append([]groupView{base, removed, blocked, manual}, groupView{ID: added[0].LocalGroupID, Name: "新增分组"}) {
		assertUnavailable(group, true)
	}
}

func TestBrowserRelayMarketplaceSkipScope(t *testing.T) {
	complete := true
	for _, tt := range []struct {
		provider, id string
		valid        bool
	}{
		{nexoTokenBrowserSite.provider, "marketplace", true},
		{nexoTokenBrowserSite.provider, "ordinary", false},
		{shuaiRelayProvider, "marketplace", false},
	} {
		input := browserRelayRequest{
			CatalogComplete: &complete,
			PresentGroups:   []browserRelayPresentGroup{{ID: tt.id, OfficialID: tt.id, Name: "商家渠道"}},
			BlockedGroups:   []browserRelayBlockedGroup{{ID: tt.id, Name: "商家渠道", Code: browserRelayMarketplaceMissing}},
		}
		if err := input.validateBrowserCatalog(relayConnection{Provider: tt.provider}); (err == nil) != tt.valid {
			t.Errorf("%s/%s: %v", tt.provider, tt.id, err)
		}
	}
}
