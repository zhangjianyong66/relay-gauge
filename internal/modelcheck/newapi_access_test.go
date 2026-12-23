package modelcheck

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"modelcheck/internal/relayprotocol"
)

func mockPersonal(t *testing.T, s *relayService, respond func(*http.Request) (int, string)) {
	t.Helper()
	s.factory = func(platform, base string) (relayprotocol.Protocol, error) {
		return relayprotocol.New(platform, base, relayTestTransport(func(r *http.Request) (*http.Response, error) {
			status, body := respond(r)
			if status == 0 {
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				status = 404
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
		}))
	}
}

func TestPersonalImportMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	db, sqlDB := openRelayTestStore(t)
	s := newRelayService(db)
	var mu sync.Mutex
	name := ""
	creates := 0
	uid := 42
	mockPersonal(t, s, func(r *http.Request) (int, string) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/v1/models" {
			if r.Header.Get("Authorization") != "Bearer sk-fixture-group-key" {
				t.Error("wrong gateway key")
			}
			return 200, `{"data":[{"id":"gpt-5.4"}]}`
		}
		if r.Header.Get("Authorization") != "Bearer nap_fixture" {
			t.Error("wrong personal token")
		}
		meta := fmt.Sprintf(`{"id":17,"name":%q,"group":"test","status":1,"expired_time":-1,"unlimited_quota":true}`, name)
		switch r.URL.Path {
		case "/api/user/self":
			return 200, fmt.Sprintf(`{"success":true,"data":{"id":%d}}`, uid)
		case "/api/user/self/groups":
			return 200, `{"success":true,"data":{"test":{"ratio":1}}}`
		case "/api/log/self":
			return 200, `{"success":true,"data":{"items":[]}}`
		case "/api/token/":
			if r.Method == "POST" {
				var input struct {
					Name  string
					Group string
				}
				if json.NewDecoder(r.Body).Decode(&input) != nil || input.Group != "test" || !relayprotocol.IsDedicatedKey(input.Name) {
					t.Error("invalid create")
				}
				creates++
				name = input.Name
				return 200, `{"success":true}`
			}
			items := `{"id":1,"name":"other","group":"test","status":1,"expired_time":-1,"unlimited_quota":true}`
			if name != "" {
				items += "," + meta
			}
			return 200, fmt.Sprintf(`{"success":true,"data":{"page":1,"page_size":100,"total":%d,"items":[%s]}}`, 1+creates, items)
		case "/api/token/17":
			return 200, `{"success":true,"data":` + meta + "}"
		case "/api/token/17/key":
			return 200, `{"success":true,"data":{"key":"fixture-group-key"}}`
		}
		return 0, ""
	})
	in := accessRequest{Address: "https://personal.example", Token: "nap_fixture"}
	for i := 0; i < 3; i++ {
		if i == 1 {
			in.ConnectionID = 0
		} // Reimport through the address form.
		if i == 2 {
			if _, err := s.startSharedRelaySync(relaySyncStart{Owner: "access-test"}); err != nil {
				t.Fatal(err)
			}
		} else {
			raw, err := s.accessAction(t.Context(), "save", in)
			if err != nil {
				t.Fatal(err)
			}
			in.ConnectionID = raw.(map[string]any)["connection_id"].(int64)
		}
		deadline := time.Now().Add(25 * time.Second)
		for {
			state, e := s.sharedRelaySyncStatus("")
			if e != nil {
				t.Fatal(e)
			}
			if state["status"] == "completed" {
				views := state["newapi_access"].([]accessView)
				mu.Lock()
				count := creates
				mu.Unlock()
				if len(views) != 1 || views[0].StationID == 0 || views[0].Verified == 0 || count != 1 {
					t.Fatalf("sync: %+v", state)
				}
				for _, v := range state["results"].([]relaySyncResult) {
					if v.Status == "failed" {
						t.Fatal(v)
					}
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("timeout: %+v", state)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	var data string
	if err := sqlDB.QueryRow("SELECT CONCAT(ciphertext,state) FROM relay_newapi_access CROSS JOIN relay_sync_batch").Scan(&data); err != nil || strings.Contains(data, in.Token) {
		t.Fatal("plaintext credential or missing job", err)
	}
	if _, err := s.accessAction(t.Context(), "verify", in); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	uid++
	mu.Unlock()
	if _, err := s.accessAction(t.Context(), "save", in); err == nil {
		t.Fatal("different account allowed")
	}
	if _, err := s.accessAction(t.Context(), "remove", in); err != nil {
		t.Fatal(err)
	}
	conns, err := db.listRelaySyncConnections()
	if err != nil || len(conns) != 1 || conns[0].Personal {
		t.Fatal("failed to restore extension", err)
	}
}

func TestPersonalBillingMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	db, sqlDB := openRelayTestStore(t)
	s := newRelayService(db)
	denied := false
	mockPersonal(t, s, func(r *http.Request) (int, string) {
		item := `{"id":7,"type":2,"request_id":"request-id-42","token_id":"remote-key-9","quota":50}`
		switch r.URL.Path {
		case "/api/log/self":
			if r.URL.Query().Get("request_id") != "request-id-42" || r.Header.Get("Authorization") != "Bearer nap_fixture" {
				t.Error("wrong billing identity")
			}
			if denied {
				return 403, "{}"
			}
			return 200, `{"success":true,"data":{"total":1,"items":[` + item + "]}}"
		case "/api/log/token":
			if !denied || r.Header.Get("Authorization") != "Bearer sk-browser-fixture-key" {
				t.Error("unexpected fallback")
			}
			return 200, `{"success":true,"data":[` + item + "]}"
		case "/api/status":
			return 200, `{"success":true,"data":{"quota_per_unit":500000}}`
		}
		return 0, ""
	})
	for _, tc := range []struct {
		id, status string
		age        time.Duration
		want       bool
	}{{"too-old", "expired", 8 * 24 * time.Hour, false}, {"paid", "matched", time.Hour, false}, {"missed", "expired", time.Hour, true}, {"denied", "expired", time.Hour, true}} {
		denied = tc.id == "denied"
		f := seedNewAPIBrowserBillingFixture(t, db, sqlDB, tc.id, tc.status, time.Now().UTC().Add(-tc.age))
		sealed, err := db.sealRelayValue("newapi-access", relaySessionIdentity(f.connection), []byte("nap_fixture"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = sqlDB.Exec("INSERT INTO relay_newapi_access(connection_id,ciphertext,verified_ms) VALUES(?,?,1)", f.connection.ID, sealed); err != nil {
			t.Fatal(err)
		}
		enqueue := func() {
			if err := db.transaction(func(ctx context.Context, tx *sql.Tx) error { return enqueueAccessRechecks(ctx, tx, f.connection.ID) }); err != nil {
				t.Fatal(err)
			}
		}
		enqueue()
		job, err := db.claimCodexBilling(time.Now(), db.instanceID)
		if err != nil || (job != nil) != tc.want {
			t.Fatalf("%s job %+v err %v", tc.id, job, err)
		}
		if !tc.want {
			continue
		}
		record, err := s.runCodexBillingJob(t.Context(), *job)
		if err != nil || record.Status != "matched" || record.Amount == "" {
			t.Fatalf("billing %+v err %v", record, err)
		}
		if denied {
			_, issue, err := db.personalSession(t.Context(), f.connection)
			if err != nil || issue != "用量 · 查看" {
				t.Fatal("missing permission warning", issue, err)
			}
			if _, err := s.accessAction(t.Context(), "sync", accessRequest{ConnectionID: f.connection.ID}); err == nil || !strings.Contains(err.Error(), "更新访问令牌") {
				t.Fatal("sync not paused", err)
			}
		}
		if err = db.applyCodexBillingResult(t.Context(), *job, record, nil); err != nil {
			t.Fatal(err)
		}
		if _, err = sqlDB.Exec("UPDATE codex_relay_billing SET status='expired',reason='not_found',amount=NULL,raw_amount=NULL WHERE request_id=?", tc.id); err != nil {
			t.Fatal(err)
		}
		enqueue()
		var status string
		if err = sqlDB.QueryRow("SELECT status FROM codex_relay_billing WHERE request_id=?", tc.id).Scan(&status); err != nil || status != "expired" {
			t.Fatal("duplicate recheck", err)
		}
	}
}
