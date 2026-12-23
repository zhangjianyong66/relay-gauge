package modelcheck

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestValidateDetectionTimeoutSettings(t *testing.T) {
	tests := []struct {
		name     string
		settings detectionTimeoutSettings
		valid    bool
	}{
		{"defaults", defaultDetectionTimeoutSettings, true},
		{"minimums", detectionTimeoutSettings{Total: time.Minute, Idle: 10 * time.Second}, true},
		{"maximums", detectionTimeoutSettings{Total: time.Hour, Idle: 10 * time.Minute}, true},
		{"total too short", detectionTimeoutSettings{Total: time.Minute - time.Millisecond, Idle: 2 * time.Minute}, false},
		{"total too long", detectionTimeoutSettings{Total: time.Hour + time.Millisecond, Idle: 2 * time.Minute}, false},
		{"idle too short", detectionTimeoutSettings{Total: 10 * time.Minute, Idle: 10*time.Second - time.Millisecond}, false},
		{"idle too long", detectionTimeoutSettings{Total: 10 * time.Minute, Idle: 10*time.Minute + time.Millisecond}, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateDetectionTimeoutSettings(test.settings)
			if (err == nil) != test.valid {
				t.Fatalf("validateDetectionTimeoutSettings(%+v) error = %v, valid = %v", test.settings, err, test.valid)
			}
		})
	}
}

func TestDetectionTimeoutSettingsAPIAuthorizationAndValidation(t *testing.T) {
	store := &stubHTTPStore{}
	h := newHandler(nil, false)
	h.store = store
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	if response := callWeb(h, httptest.NewRequest(http.MethodGet, "/api/detection-timeout-settings", nil), nil); response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated read status = %d", response.Code)
	}
	if response := callWeb(h, newWebJSON("/api/detection-timeout-settings", `{"total_timeout_ms":60000,"idle_timeout_ms":10000}`), cookie); response.Code != http.StatusOK {
		t.Fatalf("save minimum settings status = %d: %s", response.Code, response.Body)
	}
	if response := callWeb(h, newWebJSON("/api/detection-timeout-settings", `{"total_timeout_ms":59999,"idle_timeout_ms":10000}`), cookie); response.Code != http.StatusBadRequest {
		t.Fatalf("save invalid settings status = %d: %s", response.Code, response.Body)
	}
	if response := callWeb(h, newWebJSON("/api/detection-timeout-settings", `{"total_timeout_ms":9223372036854775,"idle_timeout_ms":10000}`), cookie); response.Code != http.StatusBadRequest {
		t.Fatalf("save overflowing settings status = %d: %s", response.Code, response.Body)
	}
}

func TestWorkspaceSettingsAPIRequiresAdminAndSavesProxyAndTimeoutsTogether(t *testing.T) {
	store := &stubHTTPStore{workspace: workspaceSettings{NodeName: "node-a", NodeIDShort: "01234567"}}
	h := newHandler(nil, false)
	h.store = store
	if response := callWeb(h, httptest.NewRequest(http.MethodGet, "/api/workspace-settings", nil), nil); response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated read status = %d", response.Code)
	}
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	if response := callWeb(h, httptest.NewRequest(http.MethodGet, "/api/workspace-settings", nil), cookie); response.Code != http.StatusOK {
		t.Fatalf("read status = %d: %s", response.Code, response.Body.String())
	} else {
		var settings workspaceSettings
		if err := json.Unmarshal(response.Body.Bytes(), &settings); err != nil || settings.NodeName != "node-a" || settings.NodeIDShort != "01234567" {
			t.Fatalf("read workspace identity = %+v, %v", settings, err)
		}
	}
	if response := callWeb(h, newWebJSON("/api/workspace-settings", `{"proxy_url":"http://127.0.0.1:7890","total_timeout_ms":600000,"idle_timeout_ms":120000}`), cookie); response.Code != http.StatusOK {
		t.Fatalf("save status = %d: %s", response.Code, response.Body.String())
	}
	if store.workspace.ProxyURL != "http://127.0.0.1:7890" || store.workspace.Detection != detectionTimeoutSettingsResponse(defaultDetectionTimeoutSettings) {
		t.Fatalf("saved workspace settings = %+v", store.workspace)
	}
	if response := callWeb(h, newWebJSON("/api/workspace-settings", `{"proxy_url":"http://user:secret@127.0.0.1:7890","total_timeout_ms":600000,"idle_timeout_ms":120000}`), cookie); response.Code != http.StatusBadRequest {
		t.Fatalf("invalid proxy status = %d: %s", response.Code, response.Body.String())
	}
	if response := callWeb(h, newWebJSON("/api/station-upstream-proxy", `{"station_id":7,"enabled":true}`), cookie); response.Code != http.StatusGone {
		t.Fatalf("legacy station proxy API status = %d: %s", response.Code, response.Body.String())
	}
	if store.stationProxyID != 0 || store.stationProxyOn {
		t.Fatalf("legacy station proxy snapshot was modified = %d, %v", store.stationProxyID, store.stationProxyOn)
	}
}

func TestDetectionTimeoutSettingsPersistMySQL(t *testing.T) {
	s, other, _ := testNodePair(t)
	initial, err := s.loadDetectionTimeoutSettings()
	if err != nil || initial != defaultDetectionTimeoutSettings {
		t.Fatalf("initial detection timeouts = %+v, %v", initial, err)
	}
	configured := detectionTimeoutSettings{Total: time.Minute, Idle: 10 * time.Second}
	if saved, err := s.saveDetectionTimeoutSettings(configured); err != nil || saved != configured {
		t.Fatalf("saved detection timeouts = %+v, %v", saved, err)
	}
	reloaded, err := s.loadDetectionTimeoutSettings()
	if err != nil || reloaded != configured {
		t.Fatalf("reloaded detection timeouts = %+v, %v", reloaded, err)
	}
	otherNode, err := other.loadDetectionTimeoutSettings()
	if err != nil || otherNode != defaultDetectionTimeoutSettings {
		t.Fatalf("other node detection timeouts = %+v, %v", otherNode, err)
	}
	if restored, err := s.loadDetectionTimeoutSettings(); err != nil || restored != configured {
		t.Fatalf("node A detection timeouts after node B read = %+v, %v", restored, err)
	}
}
