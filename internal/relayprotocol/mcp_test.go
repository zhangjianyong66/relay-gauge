package relayprotocol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func newSub2APIMCPTestRelay(t *testing.T, handler http.HandlerFunc) (sub2APIMCPRelay, *Session) {
	t.Helper()
	resource := &url.URL{Scheme: "https", Host: "api.example.com", Path: relayMCPResourcePath}
	client := &http.Client{Transport: sub2APIMCPTestTransport(handler)}
	return sub2APIMCPRelay{&relayHTTP{
			base:   &url.URL{Scheme: "https", Host: "panel.example.com"},
			client: client,
		}}, &Session{MCP: &MCPToken{
			AccessToken: "access-token",
			Resource:    resource.String(),
			ExpiresAt:   time.Now().Add(time.Hour),
		}}
}

type sub2APIMCPTestTransport http.HandlerFunc

func (transport sub2APIMCPTestTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	recorder := httptest.NewRecorder()
	transport(recorder, request)
	return recorder.Result(), nil
}

func TestSub2APIMCPProfileUsesStatelessJSONAndExtractsID(t *testing.T) {
	relay, session := newSub2APIMCPTestRelay(t, func(w http.ResponseWriter, request *http.Request) {
		if request.URL.Host != "api.example.com" || request.URL.Path != relayMCPResourcePath || request.Method != http.MethodPost ||
			request.Header.Get("Authorization") != "Bearer access-token" ||
			request.Header.Get("Accept") != "application/json, text/event-stream" ||
			request.Header.Get("MCP-Protocol-Version") != sub2APIMCPVersion {
			t.Errorf("unexpected request: %#v", request)
		}
		var rpc struct {
			Version string `json:"jsonrpc"`
			ID      int    `json:"id"`
			Method  string `json:"method"`
			Params  struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		if err := json.NewDecoder(request.Body).Decode(&rpc); err != nil {
			t.Fatal(err)
		}
		if rpc.Version != "2.0" || rpc.ID != 1 || rpc.Method != "tools/call" || rpc.Params.Name != "user_get_profile" {
			t.Errorf("unexpected RPC: %+v", rpc)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"{\"http_status\":200,\"result\":{\"code\":0,\"data\":{\"id\":987}}}"}]}}`))
	})
	profile, err := relay.profile(context.Background(), session)
	if err != nil || profile != "987" {
		t.Fatalf("Profile() = %q, %v", profile, err)
	}
}

func TestSub2APIMCPRejectsWrongResourcePath(t *testing.T) {
	relay, session := newSub2APIMCPTestRelay(t, func(w http.ResponseWriter, _ *http.Request) {
		t.Fatal("must reject a resource with an altered path before sending")
	})
	session.MCP.Resource += "/extra"
	if _, err := relay.profile(context.Background(), session); !errors.Is(err, ErrAddress) {
		t.Fatalf("Profile() error = %v, want address error", err)
	}
}

func TestSub2APIMCPToolMapsOriginalHTTPStatus(t *testing.T) {
	relay, session := newSub2APIMCPTestRelay(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"isError":true,"content":[{"type":"text","text":"{\"http_status\":403,\"result\":{\"code\":403,\"reason\":\"forbidden\"}}"}]}}`))
	})
	var data map[string]any
	if err := sub2APIMCPTool(context.Background(), relay, session, "user_create_api_key", nil, &data); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("tool error = %v, want unauthorized status category", err)
	}
}

func TestSub2APIMCPCreateKeepsTheOneTimeSecret(t *testing.T) {
	relay, session := newSub2APIMCPTestRelay(t, func(w http.ResponseWriter, request *http.Request) {
		var rpc struct {
			Params struct {
				Arguments struct {
					Body struct {
						Name    string `json:"name"`
						GroupID int64  `json:"group_id"`
					} `json:"body"`
					IdempotencyKey string `json:"idempotency_key"`
				} `json:"arguments"`
			} `json:"params"`
		}
		if err := json.NewDecoder(request.Body).Decode(&rpc); err != nil {
			t.Fatal(err)
		}
		args := rpc.Params.Arguments
		if args.Body.Name != "model-check-test" || args.Body.GroupID != 21 || args.IdempotencyKey != "operation-1" {
			t.Errorf("unexpected create arguments: %+v", args)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"{\"http_status\":200,\"result\":{\"code\":0,\"data\":{\"id\":9,\"group_id\":21,\"name\":\"model-check-test\",\"status\":\"active\",\"key\":\"s2_live_new\"}}}"}]}}`))
	})
	key, err := relay.Create(context.Background(), session, "21", "model-check-test", "operation-1")
	if err != nil || key.ID != "9" || key.Secret != "s2_live_new" || !key.Usable {
		t.Fatalf("Create() = %+v, %v", key, err)
	}
}

func TestSub2APIMCPCreateTreatsInternalMCPErrorAsUnknown(t *testing.T) {
	relay, session := newSub2APIMCPTestRelay(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"internal error"}}`))
	})
	_, err := relay.Create(context.Background(), session, "21", "model-check-test", "operation-1")
	if !errors.Is(err, ErrCreateUnknown) || !strings.Contains(err.Error(), "确认") {
		t.Fatalf("Create() error = %v, want unknown creation result", err)
	}
}

func TestSub2APIMCPKeysListsAllPagesOfMetadata(t *testing.T) {
	calls := 0
	relay, session := newSub2APIMCPTestRelay(t, func(w http.ResponseWriter, request *http.Request) {
		calls++
		var rpc struct {
			Params struct {
				Name      string `json:"name"`
				Arguments struct {
					Query struct {
						Page     int `json:"page"`
						PageSize int `json:"page_size"`
						GroupID  int `json:"group_id"`
					} `json:"query"`
				} `json:"arguments"`
			} `json:"params"`
		}
		if err := json.NewDecoder(request.Body).Decode(&rpc); err != nil {
			t.Fatal(err)
		}
		query := rpc.Params.Arguments.Query
		if rpc.Params.Name != "user_list_api_keys" || query.Page != calls || query.PageSize != 100 || query.GroupID != 21 {
			t.Errorf("unexpected list tool arguments: %+v", rpc.Params)
		}
		text := fmt.Sprintf(`{"http_status":200,"result":{"code":0,"data":{"items":[
			{"id":%d,"group_id":21,"name":"model-check-test","status":"active","key":"unexpected-secret"}],
			"total":2,"page":%d,"page_size":100,"pages":2}}}`, calls, calls)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":%q}]}}`, text)
	})
	keys, err := relay.Keys(context.Background(), session, "21")
	if err != nil || calls != 2 || len(keys) != 2 || keys[0].ID != "1" || keys[1].ID != "2" {
		t.Fatalf("Keys() after %d calls = %+v, %v", calls, keys, err)
	}
	for _, key := range keys {
		if key.Secret != "" {
			t.Fatal("list returned a secret")
		}
	}
	if _, err := relay.Reveal(context.Background(), session, "21", "1"); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("Reveal() error = %v, want unsupported", err)
	}
}

func TestSub2APIMCPGroupsAndModelsUseSeparateCredentials(t *testing.T) {
	relay, session := newSub2APIMCPTestRelay(t, func(w http.ResponseWriter, request *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case relayMCPResourcePath:
			if request.Header.Get("Authorization") != "Bearer access-token" {
				t.Error("group query did not use management token")
			}
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"{\"http_status\":200,\"result\":{\"code\":0,\"data\":[{\"id\":21,\"name\":\"Group A\",\"platform\":\"openai\",\"rate_multiplier\":1.25},{\"id\":22,\"name\":\"GPT 混淆组\",\"platform\":\"gemini\",\"rate_multiplier\":2},{\"id\":23,\"name\":\"OpenAI 历史组\",\"rate_multiplier\":0.8},{\"id\":24,\"name\":\"通用组\",\"rate_multiplier\":3}]}}"}]}}`))
		case "/v1/models":
			if request.Method != http.MethodGet || request.URL.Host != "panel.example.com" ||
				request.Header.Get("Authorization") != "Bearer s2_test_key" || request.Header.Get("MCP-Protocol-Version") != "" {
				t.Error("model query did not use the gateway and test key")
			}
			_, _ = w.Write([]byte(`{"data":[{"id":"gpt-5"},{"id":"claude-sonnet-4"}]}`))
		default:
			t.Fatalf("unexpected path: %s", request.URL.Path)
		}
	})
	groups, err := relay.Groups(context.Background(), session)
	if err != nil || len(groups) != 4 || groups[0] != (Group{ID: "21", Name: "Group A", Multiplier: 1.25}) ||
		groups[1].ID != "22" || !groups[1].Ineligible || groups[2] != (Group{ID: "23", Name: "OpenAI 历史组", Multiplier: 0.8}) || groups[3] != (Group{ID: "24", Name: "通用组", Multiplier: 3}) {
		t.Fatalf("Groups() = %+v, %v", groups, err)
	}
	models, err := relay.Models(context.Background(), "s2_test_key")
	if err != nil || len(models) != 1 || models[0] != "gpt-5" {
		t.Fatalf("Models() = %v, %v", models, err)
	}
}

func TestSub2APIMCPRevealRefreshesPanelSession(t *testing.T) {
	var calls []string
	relay, session := newSub2APIMCPTestRelay(t, func(w http.ResponseWriter, request *http.Request) {
		calls = append(calls, request.URL.Path)
		if request.URL.Host != "panel.example.com" {
			t.Fatalf("panel credentials sent to %s", request.URL.Host)
		}
		switch request.URL.Path {
		case "/api/v1/auth/refresh":
			checkSub2APITestBody(t, request, map[string]any{"refresh_token": "panel-refresh"})
			_, _ = w.Write([]byte(`{"code":0,"data":{"access_token":"panel-rotated","refresh_token":"panel-rotated-refresh","expires_in":600}}`))
		case "/api/v1/keys/9":
			if request.Header.Get("Authorization") != "Bearer panel-rotated" {
				t.Error("key details did not use refreshed panel authorization")
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"id":9,"group_id":21,"name":"model-check-a1b2","status":"active","key":"panel-key"}}`))
		default:
			t.Fatalf("unexpected path: %s", request.URL.Path)
		}
	})
	session.Panel = &PanelSession{AccessToken: "panel-expired", RefreshToken: "panel-refresh", ExpiresAt: time.Now().Add(-time.Minute)}
	key, err := relay.Reveal(context.Background(), session, "21", "9")
	if err != nil || key != "panel-key" || len(calls) != 2 {
		t.Fatalf("Reveal() = %q, %v, requests %v", key, err, calls)
	}
	if session.Panel.RefreshToken != "panel-rotated-refresh" || session.MCP.AccessToken != "access-token" {
		t.Fatal("expected panel rotation to preserve the current MCP token")
	}
}

func TestSub2APIMCPRevealFallsBackWhenPanelAuthorizationEnds(t *testing.T) {
	calls := 0
	relay, session := newSub2APIMCPTestRelay(t, func(w http.ResponseWriter, request *http.Request) {
		calls++
		w.WriteHeader(http.StatusUnauthorized)
	})
	session.Panel = &PanelSession{AccessToken: "revoked-panel-token", RefreshToken: "revoked-refresh-token"}
	_, err := relay.Reveal(context.Background(), session, "21", "9")
	if !errors.Is(err, ErrUnsupported) || session.Panel != nil || calls != 2 {
		t.Fatalf("Reveal() error = %v, requests = %d, panel retained = %t", err, calls, session.Panel != nil)
	}
}
