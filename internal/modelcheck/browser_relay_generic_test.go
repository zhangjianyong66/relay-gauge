package modelcheck

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"modelcheck/internal/relayprotocol"
)

func TestSub2APIGroupKeyModelsMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	db, sqlDB := openRelayTestStore(t)
	service := newRelayService(db)
	const origin = "https://panel.example"
	const gateway = origin + "/v1"
	const session = "fixture-session"
	status, body := http.StatusOK, ""
	requests := 0
	service.factory = func(platform, baseURL string) (relayprotocol.Protocol, error) {
		return relayprotocol.New(platform, baseURL, relayTestTransport(func(r *http.Request) (*http.Response, error) {
			requests++
			if r.Method != http.MethodGet || r.URL.String() != gateway+"/models" || r.Header.Get("Authorization") != "Bearer fixture-group-key" {
				t.Fatal("expected a model lookup with the group's dedicated Key")
			}
			if status == 0 {
				return nil, context.DeadlineExceeded
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
		}))
	}
	proof, err := db.sealBrowserDiscovery(browserRelayDiscovery{
		SiteID: "sub2api", Origin: origin, Gateway: gateway, Name: "测试站",
	}, session)
	if err != nil {
		t.Fatal(err)
	}
	rate, active := 0.01, true
	group := browserRelayGroup{ID: "2", OfficialID: "2", Name: "gpt不降智", Multiplier: &rate}
	input := browserRelayRequest{
		SiteID: "sub2api", workspaceSession: session, DiscoveryProof: proof,
		OfficialAccountID: "42", AccountID: browserAccountID("sub2api", "42"),
		Groups: []browserRelayGroup{group}, GroupIDs: []string{group.ID}, Keys: []browserRelayKey{},
	}
	call := func(action string) browserRelayResponse {
		t.Helper()
		raw, err := service.browserRelay(t.Context(), action, input)
		if err != nil {
			t.Fatal(err)
		}
		return raw.(browserRelayResponse)
	}
	plan := call("prepare")
	if len(plan.Create) != 1 || requests != 0 {
		t.Fatal("expected one Key creation plan before model lookup")
	}
	input.ConnectionID = plan.ConnectionID
	key := browserRelayKey{ID: "17", Name: plan.Create[0].Name, GroupID: group.ID, Usable: &active}
	input.Keys = []browserRelayKey{key}
	prepared := &browserRelayPreparedKey{ID: key.ID, Name: key.Name, GroupID: group.ID, Secret: "fixture-group-key"}
	input.PreparedKey = prepared
	for _, tc := range []struct {
		status       int
		body, reason string
	}{
		{200, `{"data":[]}`, "GPT 文本模型"},
		{200, `{"data":[{"id":"gpt-image-1"},{"id":"claude-opus"}]}`, "GPT 文本模型"},
		{200, `{"data":null}`, "稍后重试"},
		{403, `{}`, "权限"},
		{403, `{"code":"INSUFFICIENT_BALANCE","message":"Insufficient account balance"}`, "余额不足"},
		{0, "", "稍后重试"},
	} {
		status, body = tc.status, tc.body
		failed := call("sync")
		result := failed.Results[0]
		if result.OK || failed.StationID != 0 || result.Stage != "查询模型" {
			t.Fatalf("unexpected save: %+v", result)
		}
		if tc.reason == "GPT 文本模型" {
			if result.Status != "skipped" || result.Error != "" || !strings.Contains(result.Message, tc.reason) {
				t.Fatalf("skip = %+v", result)
			}
		} else if !strings.Contains(result.Error, tc.reason) ||
			!strings.Contains(result.Error, "复用") || !strings.Contains(result.Error, "官网删除") {
			t.Fatalf("invalid verification outcome: %+v", failed)
		}
		input.PreparedKey = nil
		if retry := call("prepare"); len(retry.Create) != 0 || !retry.Results[0].OK {
			t.Fatalf("retry did not reuse the Key: %+v", retry)
		}
	}
	status, body = 200, `{"data":[{"id":"gpt-5"},{"id":"gpt-image-1"},{"id":"gpt-5"},{"id":"openai/GPT6.2Astra"}]}`
	saved := call("sync")
	if saved.StationID == 0 || !saved.Results[0].OK || !slices.Equal(saved.Results[0].Models, []string{"gpt-5", "openai/GPT6.2Astra"}) {
		t.Fatalf("unexpected verified models: %+v", saved)
	}

	// A failed batch lookup must not change the saved group or look like a removal.
	input.StationID, input.BatchJobID, input.BatchOwner = saved.StationID, "sub2api-sync", "page"
	service.syncJob = &relaySyncJob{ID: input.BatchJobID, Status: "running", browser: map[int64]*relaySyncBrowserWork{
		input.ConnectionID: {task: relaySyncBrowserTask{ConnectionID: input.ConnectionID}, owner: input.BatchOwner, deadline: time.Now().Add(time.Minute)},
	}}
	complete := true
	input.CatalogComplete = &complete
	input.PresentGroups = []browserRelayPresentGroup{
		{ID: group.ID, OfficialID: group.ID, Name: group.Name}, {ID: "11", OfficialID: "11", Name: "管理专属"},
	}
	input.BlockedGroups = []browserRelayBlockedGroup{{ID: "11", Name: "管理专属", Code: browserRelayNoGPTModels}}
	rate, body = 2, `{"data":[]}`
	if retry := call("prepare"); len(retry.Create) != 1 || retry.Create[0].KeyID != key.ID {
		t.Fatalf("batch did not select the existing Key: %+v", retry)
	}
	input.PreparedKey = prepared
	if result := call("sync").Results[0]; result.Status != "skipped" || !strings.Contains(result.Message, "保留原配置") || strings.Contains(result.Message, "删除") {
		t.Fatalf("batch failure: %+v", result)
	}
	input.PreparedKey, input.GroupIDs = nil, nil
	if results := call("reconcile").Results; len(results) != 1 || results[0].GroupID != "11" || results[0].Status != "skipped" {
		t.Fatalf("unexpected reconciliation: %+v", results)
	}
	var model string
	var savedRate float64
	var unavailable bool
	if err := sqlDB.QueryRow(`SELECT sg.model, sg.multiplier, b.unavailable FROM station_groups sg
		JOIN relay_group_bindings b ON b.group_id = sg.id WHERE sg.id = ?`, saved.Results[0].LocalGroupID).
		Scan(&model, &savedRate, &unavailable); err != nil || unavailable || model != "openai/GPT6.2Astra" || savedRate != 0.01 {
		t.Fatalf("unexpected saved group %q, %v, %v, %v", model, savedRate, unavailable, err)
	}
}

func TestPendingSub2APIKeyRetry(t *testing.T) {
	service := &relayService{}
	group := browserRelayGroup{ID: "153", OfficialID: "153"}
	operation := relayKeyOperation{ID: relayNamedOperationPrefix + "abcdef0123456789abcdef01", Status: "unknown"}
	name := operation.dedicatedName()
	active := relayprotocol.Key{ID: "17", GroupID: group.ID, Name: name, Usable: true}
	disabled := relayprotocol.Key{ID: "18", GroupID: group.ID, Name: name}
	for _, tc := range []struct {
		label        string
		provider     string
		keys         []relayprotocol.Key
		keyID        string
		recoveryOnly bool
		wantError    bool
	}{
		{label: "recreate missing", provider: browserSub2APIProvider},
		{label: "reuse existing", provider: browserSub2APIProvider, keys: []relayprotocol.Key{active}, keyID: active.ID},
		{label: "disabled is present", provider: browserSub2APIProvider, keys: []relayprotocol.Key{disabled}, recoveryOnly: true},
		{label: "ambiguous matches", provider: browserSub2APIProvider, keys: []relayprotocol.Key{active, disabled}, wantError: true},
		{label: "other protocol", provider: browserNewAPIProvider, recoveryOnly: true},
	} {
		for _, mode := range []string{"import", "batch"} {
			t.Run(tc.label+"/"+mode, func(t *testing.T) {
				_, _, plan, err := service.shuaiBrowserRelayKey(t.Context(), relayConnection{Provider: tc.provider}, relayBinding{},
					group, tc.keys, operation, nil, true, mode == "batch")
				if tc.wantError {
					if err == nil || plan != nil {
						t.Fatalf("ambiguous retry produced plan %+v, error %v", plan, err)
					}
					return
				}
				want := browserRelayCreate{GroupID: group.ID, Name: name, KeyID: tc.keyID, RecoveryOnly: tc.recoveryOnly}
				if err != nil || plan == nil || *plan != want {
					t.Fatalf("retry plan = %+v, error %v, want %+v", plan, err, want)
				}
			})
		}
	}
}

func TestGenericBrowserRelayGatewayMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	db, sqlDB := openRelayTestStore(t)
	service := newRelayService(db)
	const origin = "https://relay-panel.example.com"
	const oldGateway = origin + "/v1"
	const newGateway = "https://relay-gateway.example.com/v1"
	const groupID = "21"
	const session = "fixture-session"
	oldModel := &relayScenario{t: t, models: map[string][]string{
		"fixture-key": {"gpt-6.2-astra"},
	}}
	newModel := &relayScenario{t: t, models: map[string][]string{}}
	queried := 0
	service.factory = func(platform, baseURL string) (relayprotocol.Protocol, error) {
		if platform != "sub2api" {
			t.Fatalf("unexpected platform %q", platform)
		}
		queried++
		switch baseURL {
		case oldGateway:
			return oldModel, nil
		case newGateway:
			return newModel, nil
		default:
			t.Fatalf("unexpected gateway %q", baseURL)
			return nil, nil
		}
	}
	rate := 1.0
	usable := true
	input := browserRelayRequest{
		SiteID: "sub2api", workspaceSession: session, OfficialAccountID: "53",
		AccountID: browserAccountID("sub2api", "53"),
		Groups:    []browserRelayGroup{{ID: groupID, OfficialID: groupID, Name: "GPT", Multiplier: &rate}},
		Keys:      []browserRelayKey{}, GroupIDs: []string{groupID},
	}
	setProof := func(gateway string) {
		t.Helper()
		var err error
		input.DiscoveryProof, err = db.sealBrowserDiscovery(browserRelayDiscovery{
			SiteID: "sub2api", Origin: origin, Gateway: gateway, Version: "v0.2.28", Name: "Fixture relay", StationID: input.StationID,
		}, session)
		if err != nil {
			t.Fatal(err)
		}
	}
	run := func(action string) browserRelayResponse {
		t.Helper()
		raw, err := service.browserRelay(t.Context(), action, input)
		if err != nil {
			t.Fatal(err)
		}
		return raw.(browserRelayResponse)
	}
	setProof(oldGateway)
	input.workspaceSession = "different-session"
	if _, err := service.browserRelay(t.Context(), "prepare", input); !errors.Is(err, browserDiscoveryExpired) {
		t.Fatalf("a different workspace session reused the proof: %v", err)
	}
	input.workspaceSession = session
	prepared := run("prepare")
	if len(prepared.Create) != 1 || prepared.Create[0].APIKey != "" || prepared.Create[0].RecoveryOnly {
		t.Fatalf("unexpected creation plan: %+v", prepared)
	}
	input.ConnectionID = prepared.ConnectionID
	if retry := run("prepare"); len(retry.Create) != 1 || retry.Create[0].RecoveryOnly || retry.Create[0].Name != prepared.Create[0].Name {
		t.Fatalf("missing Key should be retried using its original name: %+v", retry)
	}
	name := prepared.Create[0].Name
	input.Keys = []browserRelayKey{{ID: "5", Name: name, GroupID: groupID, Usable: &usable}}
	input.PreparedKey = &browserRelayPreparedKey{ID: "5", Name: name, GroupID: groupID, Secret: "fixture-key"}
	synced := run("sync")
	if synced.StationID == 0 || !synced.Results[0].OK {
		t.Fatalf("initial sync failed: %+v", synced)
	}
	input.StationID = synced.StationID
	input.PreparedKey = nil
	sites, err := db.browserRelayShortcuts()
	if err != nil || len(sites) != 1 || sites[0].Version != "v0.2.28" || sites[0].Gateway != oldGateway {
		t.Fatalf("verified import shortcut: %+v, %v", sites, err)
	}

	setProof(newGateway)
	if _, err := service.browserRelay(t.Context(), "sync", input); err == nil || queried != 1 {
		t.Fatalf("unconfirmed cross-origin gateway was contacted: %v, %d", err, queried)
	}
	input.CrossConfirmed = true
	newModel.models["fixture-key"] = []string{"claude-sonnet-4"}
	if failed := run("sync"); failed.Results[0].OK || failed.Results[0].Status != "skipped" {
		t.Fatalf("unsupported models should leave original gateway: %+v", failed)
	}
	var savedGateway string
	if err := sqlDB.QueryRow(`SELECT base_url FROM stations WHERE id = ?`, input.StationID).Scan(&savedGateway); err != nil || savedGateway != oldGateway {
		t.Fatalf("gateway changed on failed verification: %q, %v", savedGateway, err)
	}
	newModel.models["fixture-key"] = []string{"gpt-6.2-astra"}
	if updated := run("sync"); !updated.Results[0].OK || updated.Results[0].LocalGroupID != synced.Results[0].LocalGroupID {
		t.Fatalf("confirmed gateway did not update original group: %+v", updated)
	}
	sites, err = db.browserRelayShortcuts()
	if err != nil || len(sites) != 1 || sites[0].Gateway != newGateway {
		t.Fatalf("verified gateway was not saved: %+v, %v", sites, err)
	}
	input.OfficialAccountID, input.AccountID, input.ConnectionID = "54", browserAccountID("sub2api", "54"), 0
	if _, err := service.browserRelay(t.Context(), "prepare", input); !errors.Is(err, browserRelayStationConflict) {
		t.Fatalf("another account could claim the saved station: %v", err)
	}
}
