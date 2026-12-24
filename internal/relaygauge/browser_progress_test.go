package relaygauge

import (
	"crypto/rand"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"relaygauge/internal/relayprotocol"
)

func TestBrowserProgressMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	db, _ := openRelayTestStore(t)
	service := newRelayService(db)
	const origin = "https://www.yyapi.cloud"
	const session = "fixture-session"
	requests := 0
	fixtureKey := rand.Text()
	body := `{"data":[]}`
	status := 200
	service.factory = func(platform, baseURL string) (relayprotocol.Protocol, error) {
		return relayprotocol.New(platform, baseURL, relayTestTransport(func(r *http.Request) (*http.Response, error) {
			requests++
			if r.Header.Get("Authorization") != "Bearer "+fixtureKey {
				t.Fatal("wrong key")
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
		}))
	}
	proof, err := db.sealBrowserDiscovery(browserRelayDiscovery{SiteID: "sub2api", Origin: origin, Gateway: origin + "/v1", Name: "测试站"}, session)
	if err != nil {
		t.Fatal(err)
	}
	rate := 1.0
	g := browserRelayGroup{ID: "2", OfficialID: "2", Name: "文本", Multiplier: &rate}
	missing := browserRelayGroup{ID: "3", OfficialID: "3", Name: "新组", Multiplier: &rate}
	input := browserRelayRequest{SiteID: "sub2api", workspaceSession: session, DiscoveryProof: proof, AccountID: browserAccountID("sub2api", "42"), OfficialAccountID: "42", Groups: []browserRelayGroup{g}, Keys: []browserRelayKey{}}
	call := func(action, mode string, ids ...string) browserRelayResponse {
		t.Helper()
		input.Mode, input.GroupIDs = mode, ids
		raw, err := service.browserRelay(t.Context(), action, input)
		if err != nil {
			t.Fatal(err)
		}
		out := raw.(browserRelayResponse)
		if mode == "plan" {
			input.ConnectionID, input.Run = out.ConnectionID, out.Run
		}
		return out
	}
	if p := call("prepare", "plan"); p.Run == "" || !slices.Equal(p.Order, []string{"2"}) {
		t.Fatal(p)
	}
	draft := call("prepare", "work", "2")
	if len(draft.Create) != 1 {
		t.Fatal(draft.Results)
	}
	key := browserRelayKey{ID: "17", Name: draft.Create[0].Name, GroupID: g.ID}
	input.Keys = []browserRelayKey{key}
	input.PreparedKey = &browserRelayPreparedKey{key.ID, key.Name, g.ID, fixtureKey}
	if p := call("sync", "work", "2"); p.Results[0].Code != "no_gpt_models" {
		t.Fatal(p.Results)
	}
	input.PreparedKey = nil
	input.Groups = []browserRelayGroup{missing, g}
	if p := call("prepare", "plan"); !slices.Equal(p.Order, []string{"3"}) || len(p.Results) != 1 {
		t.Fatal(p)
	}
	if p := call("prepare", "work", "3"); p.WaitUntil <= time.Now().UnixMilli() || len(p.Create) > 0 {
		t.Fatal("expected proactive wait")
	}
	if op, err := db.loadRelayKeyOperation(input.ConnectionID, "3"); err != nil || op.ID != "" {
		t.Fatal("reserved a Key before quota")
	}
	call("prepare", "finish")
	if p := call("prepare", "plan"); len(p.Results) != 1 || !p.Results[0].Cached || requests != 1 {
		t.Fatal(p)
	}
	call("prepare", "finish")
	original, err := db.loadBrowserProgress(t.Context(), input.ConnectionID)
	if err != nil {
		t.Fatal(err)
	}
	for _, reason := range []string{"group", "key", "ttl", "force"} {
		saved := original
		saved.Done = map[string]browserCheckpoint{}
		for id, cp := range original.Done {
			if reason == "ttl" {
				cp.Checked -= browserCacheTTL
			}
			saved.Done[id] = cp
		}
		if err := db.saveBrowserProgress(t.Context(), input.ConnectionID, saved, 0); err != nil {
			t.Fatal(err)
		}
		if reason == "group" {
			input.Groups[1].Name = "已改名"
		}
		if reason == "key" {
			input.Keys[0].ID = "18"
		}
		input.Force = reason == "force"
		if p := call("prepare", "plan"); !slices.Equal(p.Order, []string{"2", "3"}) || len(p.Results) != 0 {
			t.Fatal(reason, p)
		}
		input.Keys[0], input.Groups[1], input.Force = key, g, false
	}
	body = `{"data":[{"id":"gpt-5"}]}`
	if p := call("prepare", "work", "2"); len(p.Results) != 1 || !p.Results[0].OK {
		t.Fatal("completed operation should supply Key", p)
	}
	saved := call("sync", "work", "2")
	if saved.StationID == 0 || !saved.Results[0].OK {
		t.Fatal(saved)
	}
	if p := call("prepare", "plan"); !slices.Equal(p.Order, []string{"3"}) {
		t.Fatal(p)
	}
	call("prepare", "finish")
	input.StationID, input.BatchJobID, input.BatchOwner = saved.StationID, "sync", "owner"
	service.syncJob = &relaySyncJob{ID: "sync", Status: "running", browser: map[int64]*relaySyncBrowserWork{input.ConnectionID: {task: relaySyncBrowserTask{ConnectionID: input.ConnectionID}, owner: "owner", deadline: time.Now().Add(time.Minute)}}}
	complete := true
	input.CatalogComplete = &complete
	input.PresentGroups = []browserRelayPresentGroup{{ID: "2", OfficialID: "2", Name: g.Name}, {ID: "3", OfficialID: "3", Name: missing.Name}}
	input.BlockedGroups = []browserRelayBlockedGroup{}
	if p := call("prepare", "plan"); !slices.Equal(p.Order, []string{"2", "3"}) {
		t.Fatal(p)
	}
	if p := call("prepare", "work", "2"); len(p.Results) != 1 || !p.Results[0].OK {
		t.Fatal("batch should reuse saved Key", p)
	}
	status = 401
	if p := call("sync", "work", "2"); p.Results[0].Code != "refresh_key" {
		t.Fatal(p.Results)
	}
	if p := call("prepare", "refresh", "2"); p.WaitUntil == 0 {
		t.Fatal("refresh must respect quota")
	}
}

func TestNewAPIRecoveryMySQL(t *testing.T) {
	testMissingKeyRecovery(t, "newapi")
}

func TestShuaiMissingKeyRecoveryMySQL(t *testing.T) {
	testMissingKeyRecovery(t, "shuai")
}

func testMissingKeyRecovery(t *testing.T, site string) {
	parallelDatabaseTest(t)
	db, sqlDB := openRelayTestStore(t)
	service := newRelayService(db)
	const session = "fixture-session"
	g := browserRelayGroup{ID: "text", OfficialID: "text", Name: "文本"}
	input := browserRelayRequest{SiteID: site, workspaceSession: session, AccountID: browserAccountID(site, "42"),
		OfficialAccountID: "42", Groups: []browserRelayGroup{g}, Keys: []browserRelayKey{}}
	if site == "shuai" {
		input.StationName = "SHUAI API"
	} else {
		const origin = "https://www.yyapi.cloud"
		proof, err := db.sealBrowserDiscovery(browserRelayDiscovery{SiteID: site, Origin: origin, Gateway: origin + "/v1", Name: "云影"}, session)
		if err != nil {
			t.Fatal(err)
		}
		input.DiscoveryProof = proof
	}
	call := func(mode string) browserRelayResponse {
		t.Helper()
		input.Mode = mode
		input.GroupIDs = nil
		if mode == "work" {
			input.GroupIDs = []string{g.ID}
		}
		raw, err := service.browserRelay(t.Context(), "prepare", input)
		if err != nil {
			t.Fatal(err)
		}
		out := raw.(browserRelayResponse)
		if mode == "plan" {
			input.ConnectionID, input.Run = out.ConnectionID, out.Run
		}
		return out
	}
	work := func() browserRelayCreate {
		t.Helper()
		if _, err := sqlDB.Exec("DELETE FROM relay_browser_quota"); err != nil {
			t.Fatal(err)
		}
		out := call("work")
		if len(out.Create) != 1 {
			t.Fatal(out.Results)
		}
		return out.Create[0]
	}
	call("plan")
	first := work()
	if first.RecoveryOnly || first.RetryMissing || first.Name == "" {
		t.Fatal(first)
	}
	if got := work(); got.RetryMissing || !got.RecoveryOnly {
		t.Fatal(got)
	}
	call("finish")
	input.Run = ""
	call("plan")
	if got := work(); !got.RetryMissing || !got.RecoveryOnly || got.Name != first.Name {
		t.Fatal(got)
	}
	service = newRelayService(db)
	call("plan")
	if got := work(); got.RetryMissing || !got.RecoveryOnly {
		t.Fatal(got)
	}
	call("finish")
	input.Run = ""
	disabled := false
	input.Keys = []browserRelayKey{{ID: "31", Name: first.Name, GroupID: g.ID, Usable: &disabled}}
	call("plan")
	if got := work(); got.RetryMissing || !got.RecoveryOnly {
		t.Fatal(got)
	}
	input.Keys[0].Usable = nil
	if got := work(); got.KeyID != "31" || got.RetryMissing {
		t.Fatal(got)
	}
}
