package relaygauge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"
)

func TestAutoPelicanSettingsAPIValidation(t *testing.T) {
	h := newHandler(nil, false)
	h.store = &stubHTTPStore{}
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	for _, fields := range []string{
		`"auto_pelican_enabled":true,"auto_pelican_interval_minutes":4`,
		`"auto_pelican_enabled":null,"auto_pelican_interval_minutes":1441`,
		`"auto_pelican_enabled":true`,
		`"auto_pelican_enabled":"false","auto_pelican_interval_minutes":5`,
	} {
		resp := callWeb(h, newWebJSON("/api/workspace-settings", `{"proxy_url":"","total_timeout_ms":600000,"idle_timeout_ms":120000,`+fields+`}`), cookie)
		if resp.Code != 400 {
			t.Errorf("input %s returned %d", fields, resp.Code)
		}
	}
	for _, interval := range []int{5, 10, 15, 30, 60, 120, 1440} {
		body := fmt.Sprintf(`{"proxy_url":"","total_timeout_ms":600000,"idle_timeout_ms":120000,"auto_pelican_enabled":true,"auto_pelican_interval_minutes":%d}`, interval)
		resp := callWeb(h, newWebJSON("/api/workspace-settings", body), cookie)
		if resp.Code != 200 {
			t.Errorf("valid %d-minute settings returned %d: %s", interval, resp.Code, resp.Body)
		}
	}
}

func autoSettingsAPI(t *testing.T, store *store, fields string) map[string]any {
	t.Helper()
	handler := newHandler(store, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	request := newWebJSON("/api/workspace-settings", `{"proxy_url":"","total_timeout_ms":600000,"idle_timeout_ms":120000`+fields+`}`)
	response := callWeb(handler, request, cookie)
	if response.Code != 200 {
		t.Fatalf("settings response %d: %s", response.Code, response.Body)
	}
	var result map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestAutoPelicanSettingsSharedAndRescheduledMySQL(t *testing.T) {
	first, second, _ := testNodePair(t)
	initial, err := first.workspaceSettings()
	if err != nil {
		t.Fatal(err)
	}
	if initial.Enabled || initial.IntervalMinutes != 5 || initial.NextCheckMS != 0 {
		t.Fatalf("defaults: %+v", initial)
	}
	before := time.Now()
	enabled := autoSettingsAPI(t, first, `,"auto_pelican_enabled":true,"auto_pelican_interval_minutes":10`)
	due := int64(enabled["auto_pelican_next_check_ms"].(float64))
	if due < before.Add(10*time.Minute).UnixMilli()-1 || due > time.Now().Add(10*time.Minute).UnixMilli() {
		t.Fatalf("unexpected due %d", due)
	}
	unchanged := autoSettingsAPI(t, second, "")
	if unchanged["auto_pelican_enabled"] != true || unchanged["auto_pelican_interval_minutes"] != 10.0 || unchanged["auto_pelican_next_check_ms"] != float64(due) {
		t.Fatalf("legacy save changed global state: %v", unchanged)
	}
	before = time.Now()
	changed := autoSettingsAPI(t, second, `,"auto_pelican_enabled":true,"auto_pelican_interval_minutes":5`)
	due = int64(changed["auto_pelican_next_check_ms"].(float64))
	if due < before.Add(5*time.Minute).UnixMilli()-1 || due > time.Now().Add(5*time.Minute).UnixMilli() {
		t.Fatalf("changed due %d", due)
	}
	disabled := autoSettingsAPI(t, first, `,"auto_pelican_enabled":false,"auto_pelican_interval_minutes":5`)
	if disabled["auto_pelican_next_check_ms"] != 0.0 {
		t.Fatalf("disabled: %v", disabled)
	}
}

func TestAutoPelicanRestartWaitsFullIntervalMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := bytes.Repeat([]byte{73}, 32)
	target := enrollTestDatabase(t, db, key)
	first, err := startTestStoreOnNode(t, db, target, key, "restart-node")
	if err != nil {
		t.Fatal(err)
	}
	defer first.close()
	saved := autoSettingsAPI(t, first, `,"auto_pelican_enabled":true,"auto_pelican_interval_minutes":5`)
	previous := int64(saved["auto_pelican_next_check_ms"].(float64))
	first.close()
	time.Sleep(20 * time.Millisecond)
	before := time.Now()
	second, err := startTestStoreOnNode(t, db, target, key, "restart-node")
	if err != nil {
		t.Fatal(err)
	}
	defer second.close()
	current, err := second.workspaceSettings()
	if err != nil {
		t.Fatal(err)
	}
	if !current.Enabled || current.NextCheckMS <= previous || current.NextCheckMS < before.Add(5*time.Minute).UnixMilli()-1 {
		t.Fatalf("restart settings: %+v, old due %d", current, previous)
	}
}
