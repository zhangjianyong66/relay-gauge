package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/relayprotocol"
)

func mockNexo(t *testing.T, respond func(*http.Request) (int, string)) {
	t.Helper()
	old := safeRelayTransport
	t.Cleanup(func() { safeRelayTransport = old })
	safeRelayTransport = relayTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "www.nexotoken.net" || r.URL.Scheme != "https" {
			t.Error("unexpected origin")
			return nil, fmt.Errorf("wrong origin")
		}
		if r.URL.Path == "/v1/models" {
			if r.Header.Get("Authorization") != "Bearer sk-fixture-group-key" {
				t.Error("wrong gateway credential")
			}
		} else if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer nexo_pat_fixture") {
			t.Error("wrong panel token")
		}
		status, body := respond(r)
		if status == 0 {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			status = 404
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
}

func waitNexo(t *testing.T, s *relayService) (accessView, []relaySyncResult) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		state, err := s.sharedRelaySyncStatus("")
		if err != nil {
			t.Fatal(err)
		}
		if state["status"] == "completed" {
			views, ok := state["nexotoken_access"].([]accessView)
			if !ok || len(views) != 1 || views[0].Verified == 0 || len(state["newapi_access"].([]accessView)) != 0 {
				t.Fatalf("invalid access state %+v", state)
			}
			return views[0], state["results"].([]relaySyncResult)
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout: %+v", state)
		}
		time.Sleep(70 * time.Millisecond)
	}
}

func TestNexoTokenImportMySQL(t *testing.T) {
	var creates, reveals, lists, models atomic.Int32
	var name string
	mockNexo(t, func(r *http.Request) (int, string) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/auth/verify":
			if strings.HasSuffix(r.Header.Get("Authorization"), "other") {
				return 200, `{"success":true,"data":{"id":43}}`
			}
			return 200, `{"success":true,"data":{"id":42}}`
		case "GET /api/user/channel-groups":
			return 200, `{"success":true,"channels":[{"group_key":"fast","display_name":"Fast"},{"group_key":"marketplace","display_name":"Merchant"}]}`
		case "GET /api/models/config":
			return 200, `{"success":true,"models":[{"group_key":"fast","platform_group_multiplier":0.25}]}`
		case "GET /api/user/apikeys":
			lists.Add(1)
			if name == "" {
				return 200, `{"success":true,"data":[]}`
			}
			return 200, fmt.Sprintf(`{"success":true,"data":[{"id":21,"name":%q,"protocol":"openai","channel":"fast","isActive":true}]}`, name)
		case "POST /api/user/apikeys":
			var in struct{ Name, Channel, Protocol string }
			if json.NewDecoder(r.Body).Decode(&in) != nil || in.Channel != "fast" || in.Protocol != "openai" || !strings.HasPrefix(in.Name, "model-check-") {
				t.Error("bad creation")
			}
			name = in.Name
			creates.Add(1)
			return 200, `{"success":true,"data":{"id":21}}`
		case "POST /api/user/apikeys/21/reveal":
			reveals.Add(1)
			return 200, `{"success":true,"data":{"key":"sk-fixture-group-key"}}`
		case "GET /v1/models":
			models.Add(1)
			return 200, `{"data":[{"id":"gpt-5.4"}]}`
		}
		return 0, ""
	})
	db, sqlDB := openRelayTestStore(t)
	s := newRelayService(db)
	ctx := t.Context()
	in := accessRequest{Provider: "nexotoken", Token: "nexo_pat_fixture"}
	if _, err := s.accessAction(ctx, "save", in); err != nil {
		t.Fatal(err)
	}
	view, results := waitNexo(t, s)
	if view.StationID == 0 || creates.Load() != 1 || reveals.Load() != 1 || models.Load() != 1 {
		t.Fatalf("first sync %+v %+v", view, results)
	}
	var saved string
	if err := sqlDB.QueryRow("SELECT CONCAT(ciphertext,state) FROM relay_nexotoken_access CROSS JOIN relay_sync_batch").Scan(&saved); err != nil || strings.Contains(saved, in.Token) {
		t.Fatal("missing encrypted credential", err)
	}
	if err := s.changeSharedRelaySync(func(_ context.Context, _ *sql.Tx, j *relaySyncJob) error {
		j.Status = "paused"
		j.RetryStationID = 999
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	in.ConnectionID = view.ID
	in.ReuseOnly = true
	result, err := s.accessAction(ctx, "save", in)
	if err != nil || result.(map[string]any)["sync_deferred"] != true {
		t.Fatal("save while paused", result, err)
	}
	state, err := s.sharedRelaySyncStatus("")
	if err != nil || state["status"] != "paused" || state["retry_station_id"] != int64(999) || !state["nexotoken_access"].([]accessView)[0].ReuseOnly {
		t.Fatal("paused batch changed", err)
	}
	if err := s.changeSharedRelaySync(func(_ context.Context, _ *sql.Tx, j *relaySyncJob) error {
		j.Status = "completed"
		j.RetryStationID = 0
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	in.ReuseOnly = false
	before := lists.Load()
	quote, err := s.startQuote(ctx, quoteRequest{ConnectionID: view.ID, StationID: view.StationID}, "workspace", true)
	if err != nil || quote.Verified != 1 || before != lists.Load() {
		t.Fatal("quote", quote, err)
	}
	in.ConnectionID = view.ID
	in.Token = "nexo_pat_fixture_other"
	if _, err = s.accessAction(ctx, "save", in); err == nil {
		t.Fatal("different account accepted")
	}
	in.Token = "nexo_pat_fixture_new"
	if _, err = s.accessAction(ctx, "save", in); err != nil {
		t.Fatal(err)
	}
	next, results := waitNexo(t, s)
	if next.StationID != view.StationID || creates.Load() != 1 || reveals.Load() != 1 || models.Load() != 2 {
		t.Fatalf("key not reused %+v %+v", next, results)
	}
	if _, err = s.accessAction(ctx, "remove", accessRequest{ConnectionID: view.ID}); err != nil {
		t.Fatal(err)
	}
	conns, err := db.listRelaySyncConnections()
	if err != nil || len(conns) != 1 || conns[0].Personal || conns[0].StationID != view.StationID {
		t.Fatal("extension not restored", err)
	}
}

func TestNexoTokenRestrictedSyncMySQL(t *testing.T) {
	var denied, expired atomic.Bool
	var models atomic.Int32
	mockNexo(t, func(r *http.Request) (int, string) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/auth/verify":
			if expired.Load() {
				return 401, `{}`
			}
			return 200, `{"success":true,"data":{"id":42}}`
		case "GET /api/user/channel-groups":
			return 200, `{"success":true,"channels":[{"group_key":"bound","display_name":"Bound"},{"group_key":"missing","display_name":"Missing"}]}`
		case "GET /api/models/config":
			return 200, `{"success":true,"models":[{"group_key":"bound","platform_group_multiplier":1},{"group_key":"missing","platform_group_multiplier":1}]}`
		case "GET /api/user/apikeys":
			if denied.Load() {
				return 403, `{}`
			}
			return 200, `{"success":true,"data":[{"id":11,"name":"model-check-test","protocol":"openai","channel":"bound","isActive":true}]}`
		case "POST /api/user/apikeys/11/reveal":
			if models.Load() != 0 {
				t.Error("unexpected second reveal")
			}
			return 200, `{"success":true,"data":{"key":"sk-fixture-group-key"}}`
		case "POST /api/user/apikeys":
			if denied.Load() || models.Load() > 1 {
				t.Error("unexpected create")
			}
			return 403, `{"error":{"code":"KEY_VERIFICATION_REQUIRED"}}`
		case "GET /v1/models":
			models.Add(1)
			return 200, `{"data":[{"id":"gpt-5.4"}]}`
		}
		return 0, ""
	})
	db, _ := openRelayTestStore(t)
	s := newRelayService(db)
	ctx := t.Context()
	in := accessRequest{Provider: "nexotoken", Token: "nexo_pat_fixture"}
	if _, err := s.accessAction(ctx, "save", in); err != nil {
		t.Fatal(err)
	}
	view, results := waitNexo(t, s)
	if view.StationID == 0 || view.Issue != "" || len(results) != 2 || models.Load() != 1 {
		t.Fatal(view, results)
	}
	denied.Store(true)
	if _, err := s.startSharedRelaySync(relaySyncStart{Owner: "workspace"}); err != nil {
		t.Fatal(err)
	}
	view, results = waitNexo(t, s)
	if view.Issue != "" || models.Load() != 2 || len(results) != 2 {
		t.Fatal("expected local reuse and missing group", view, results)
	}
	denied.Store(false)
	in.ConnectionID = view.ID
	in.ReuseOnly = true
	if _, err := s.accessAction(ctx, "save", in); err != nil {
		t.Fatal(err)
	}
	view, results = waitNexo(t, s)
	if !view.ReuseOnly || models.Load() != 3 || len(results) != 2 {
		t.Fatal(view, results)
	}
	expired.Store(true)
	q, err := s.startQuote(ctx, quoteRequest{ConnectionID: view.ID, StationID: view.StationID}, "workspace", true)
	if err != nil || q.Failure != "token" {
		t.Fatal(q, err)
	}
	if _, err := s.accessAction(ctx, "sync", in); err == nil {
		t.Fatal("expired token still queued")
	}
	expired.Store(false)
	if _, err := s.accessAction(ctx, "verify", accessRequest{ConnectionID: view.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.accessAction(ctx, "sync", accessRequest{ConnectionID: view.ID, Force: true}); err != nil {
		t.Fatal(err)
	}
	view, results = waitNexo(t, s)
	if view.Issue != "" || models.Load() != 4 {
		t.Fatal(view, results)
	}
}

func TestNexoTokenCreationRetryMySQL(t *testing.T) {
	status := 429
	mockNexo(t, func(r *http.Request) (int, string) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/user/apikeys":
			return 200, `{"success":true,"data":[]}`
		case "POST /api/user/apikeys":
			return status, `{}`
		}
		return 0, ""
	})
	db, _ := openRelayTestStore(t)
	svc := newRelayService(db)
	ctx := t.Context()
	for _, in := range []accessRequest{
		{Provider: "nexotoken", Address: "https://example.org", Token: "nexo_pat_fixture"},
		{Address: "https://example.org", Token: "nexo_pat_fixture"},
		{Provider: "nexotoken", Token: "sk-fixture"},
	} {
		if _, err := svc.accessAction(ctx, "verify", in); err == nil {
			t.Fatal("wrong target or token accepted")
		}
	}
	c, err := db.browserRelayConnection(browserRelayRequest{site: nexoTokenBrowserSite, AccountID: browserAccountID("nexotoken", "42"), OfficialAccountID: "42", StationName: "NexoToken"})
	if err != nil {
		t.Fatal(err)
	}
	g := browserRelayGroup{ID: "fast", OfficialID: "fast", Name: "Fast"}
	api, err := svc.accessProtocol(c)
	if err != nil {
		t.Fatal(err)
	}
	r := accessRun{relayService: svc, conn: c, api: api, session: relayprotocol.PersonalSession("nexo_pat_fixture"), groups: map[string]browserRelayGroup{"fast": g}}
	r.session.UserID = "42"
	if _, err := api.Keys(ctx, r.session, ""); err != nil {
		t.Fatal(err)
	}
	for _, status = range []int{429, 503} {
		p, err := svc.prepareBrowserRelayKey(ctx, c, g.bindingID(c), relayKeyOperation{})
		if err != nil || p == nil {
			t.Fatal(err)
		}
		p.GroupID = g.ID
		err = r.createKey(ctx, *p)
		limited, _ := relayRateLimit(err)
		op, e := db.loadRelayKeyOperation(c.ID, g.bindingID(c))
		if e != nil || err == nil || limited != (status == 429) || op.awaitingDiscovery() != (status == 503) || r.progress.CreateIssued[g.ID] != (status == 503) {
			t.Fatal(status, err, e, op.Status, r.progress.CreateIssued)
		}
	}
}
