package relaygauge

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"relaygauge/internal/relayprotocol"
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
			t.Error("personal access must not request usage logs")
			return 403, ""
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
