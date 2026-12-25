package relaygauge

import (
	"net/http"
	"testing"
)

func TestPelicanCountSettingsMySQL(t *testing.T) {
	first, second, _ := testNodePair(t)
	defaults := autoSettingsAPI(t, first, "")
	if defaults["auto_pelican_request_threshold"] != 200.0 || defaults["auto_pelican_cooldown_minutes"] != 15.0 {
		t.Fatal("expected 200 requests and 15 minutes by default")
	}
	const combined = `,"auto_pelican_enabled":true,"auto_pelican_mode":"combined","auto_pelican_request_threshold":`
	autoSettingsAPI(t, first, combined+`1,"auto_pelican_cooldown_minutes":1`)
	saved := autoSettingsAPI(t, second, `,"auto_pelican_cooldown_minutes":120`)
	if saved["auto_pelican_request_threshold"] != 1.0 || saved["auto_pelican_cooldown_minutes"] != 120.0 || saved["auto_pelican_enabled"] != true {
		t.Fatal("cooldown-only save should preserve the schedule")
	}
	handler := newHandler(first, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	for _, fields := range []string{combined + "0", combined + "4294967296", `,"auto_pelican_cooldown_minutes":0`,
		`,"auto_pelican_cooldown_minutes":1.5`, `,"auto_pelican_cooldown_minutes":null`, `,"auto_pelican_cooldown_minutes":121`,
		`,"auto_pelican_validity_minutes":119`, `,"auto_pelican_validity_minutes":5,"auto_pelican_cooldown_minutes":6`} {
		request := newWebJSON("/api/workspace-settings", `{"proxy_url":"","total_timeout_ms":600000,"idle_timeout_ms":120000`+fields+`}`)
		if response := callWeb(handler, request, cookie); response.Code != http.StatusBadRequest {
			t.Fatalf("invalid settings %s: got %d", fields, response.Code)
		}
	}
	saved = autoSettingsAPI(t, first, combined+"4294967295")
	if saved["auto_pelican_request_threshold"] != 4294967295.0 || saved["auto_pelican_cooldown_minutes"] != 120.0 {
		t.Fatal("expected maximum threshold and unchanged cooldown")
	}
}
