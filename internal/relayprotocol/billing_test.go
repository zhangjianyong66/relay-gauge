package relayprotocol

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestNewAPIBillingQueryUsesExactUserFilterAndConvertsQuota(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.Path == "/api/log/self" {
			if r.URL.Query().Get("type") != "2" || r.URL.Query().Get("request_id") != "case-Sensitive.Id" ||
				r.Header.Get("Authorization") != "Bearer session-token" {
				t.Errorf("unexpected authorized query: %s, %#v", r.URL, r.Header)
			}
			_, _ = io.WriteString(w, `{"success":true,"data":{"items":[{"id":12,"type":2,"request_id":"case-Sensitive.Id","token_id":4,"quota":125000}],"total":1}}`)
			return
		}
		if r.URL.Path == "/api/status" {
			_, _ = io.WriteString(w, `{"success":true,"data":{"quota_per_unit":500000}}`)
			return
		}
		t.Errorf("unexpected request path %s", r.URL.Path)
	}))
	defer server.Close()

	base, _ := url.Parse(server.URL)
	queryer := BillingQuerier(&newAPIRelay{relayHTTP: &relayHTTP{base: base, client: NewHTTPClient(server.Client().Transport)}})
	result, err := queryer.QueryBilling(context.Background(), &Session{ProtocolVersion: newAPICurrentVersion, AccessToken: "session-token"}, "", BillingQuery{RequestID: "case-Sensitive.Id", RemoteKeyID: "4"})
	if err != nil || result.Status != "matched" || result.RawAmount != "125000" || result.QuotaPerUnit != "500000" ||
		result.Amount != "0.250000000000000000000000000000" || result.Currency != "USD" || result.DetailID != "12" {
		t.Fatalf("QueryBilling() = %+v, %v", result, err)
	}
	if requests != 2 {
		t.Fatalf("requests = %d, want logs and status", requests)
	}
}

func TestNewAPIKeyBillingQueryAndNoCrossOriginRedirect(t *testing.T) {
	redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("credentials reached redirect target")
	}))
	defer redirectTarget.Close()
	redirectURL, _ := url.Parse(redirectTarget.URL)
	var called int
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called++
		if r.URL.Path != "/api/log/token" || r.Header.Get("Authorization") != "Bearer group-key" {
			t.Errorf("unexpected key query %#v", r)
		}
		w.Header().Set("Location", redirectURL.String()+"/collect")
		w.WriteHeader(http.StatusFound)
	}))
	defer origin.Close()

	base, _ := url.Parse(origin.URL)
	result, err := BillingQuerier(&newAPIRelay{relayHTTP: &relayHTTP{base: base, client: NewHTTPClient(origin.Client().Transport)}}).QueryBilling(context.Background(), nil, "group-key", BillingQuery{RequestID: "req-1", RemoteKeyID: "4"})
	if err == nil && result.Status != "unavailable" && result.Status != "retryable" {
		t.Fatalf("redirect result = %+v, %v", result, err)
	}
	if called != 1 {
		t.Fatalf("origin calls = %d, want 1", called)
	}
}

func TestNewAPILogRejectsWrongTypeAndReportsDuplicate(t *testing.T) {
	wrongType := []byte(`{"success":true,"data":{"items":[{"type":1,"request_id":"r","quota":1}]}}`)
	result, err := parseNewAPILog(wrongType, "r", "")
	if err != nil || result.Status != "unavailable" || result.Reason != "not_found" {
		t.Fatalf("wrong type result = %+v, %v", result, err)
	}
	duplicate := []byte(`{"success":true,"data":{"items":[{"id":1,"type":2,"request_id":"r","quota":1},{"id":2,"type":2,"request_id":"r","quota":2}]}}`)
	result, err = parseNewAPILog(duplicate, "r", "")
	if err != nil || result.Status != "conflict" {
		t.Fatalf("duplicate result = %+v, %v", result, err)
	}
	wrongKey := []byte(`{"success":true,"data":{"items":[{"id":3,"type":2,"request_id":"r","token_id":8,"quota":1}]}}`)
	result, err = parseNewAPILog(wrongKey, "r", "9")
	if err != nil || result.Status != "unavailable" || result.Reason != "not_found" {
		t.Fatalf("wrong key result = %+v, %v", result, err)
	}
}

func TestSub2APIUsageQueryMatchesKeyAndClientRequestID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/usage" || r.Header.Get("Authorization") != "Bearer user-session" {
			t.Errorf("unexpected usage query %#v", r)
		}
		_, _ = io.WriteString(w, `{"code":0,"data":{"items":[{"id":1,"api_key_id":9,"request_id":"client:trace-1","actual_cost":"0.125","billing_type":1},{"id":2,"api_key_id":10,"request_id":"client:trace-1","actual_cost":"90","billing_type":0}]}}`)
	}))
	defer server.Close()
	base, _ := url.Parse(server.URL)
	result, err := BillingQuerier(&sub2APIRelay{relayHTTP: &relayHTTP{base: base, client: NewHTTPClient(server.Client().Transport)}}).QueryBilling(context.Background(), &Session{AccessToken: "user-session"}, "ignored-gateway-key", BillingQuery{RequestID: "trace-1", RemoteKeyID: "9"})
	if err != nil || result.Status != "matched" || result.Amount != "0.125" || result.Currency != "USD" || result.BillingType != "subscription" {
		t.Fatalf("QueryBilling() = %+v, %v", result, err)
	}
}

func TestSub2APIUsageDoesNotGuessWhenOnlyAggregateIsReturned(t *testing.T) {
	data := json.RawMessage(`{"total_usage":12}`)
	result, err := parseSub2APIUsage(data, "client:r", "1")
	if err != nil || result.Status != "unavailable" || result.Reason != "not_found" {
		t.Fatalf("aggregate result = %+v, %v", result, err)
	}
	if strings.Contains(result.Amount, "12") {
		t.Fatalf("aggregate leaked as per request amount: %+v", result)
	}
}

func TestBillingQuerierIsOptionalProtocolCapability(t *testing.T) {
	protocol, err := New("newapi", "https://relay.example.com", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := protocol.(BillingQuerier); !ok {
		t.Fatal("New API should expose optional billing capability")
	}
	if _, err := json.Marshal(BillingRecord{RawAmount: "secret", Status: "matched"}); err != nil {
		t.Fatal(err)
	}
	_ = strings.TrimSpace
}

func TestBillingHTTPAuthorizationErrorsAreDistinguished(t *testing.T) {
	for _, test := range []struct {
		status int
		reason string
	}{
		{status: http.StatusUnauthorized, reason: "authorization_expired"},
		{status: http.StatusForbidden, reason: "authorization_insufficient"},
	} {
		result, ok := classifyBillingHTTPError(&HTTPError{StatusCode: test.status})
		if !ok || result.Status != "unavailable" || result.Reason != test.reason {
			t.Errorf("status %d maps to %+v, %v", test.status, result, ok)
		}
	}
}
