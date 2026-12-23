package modelcheck

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"modelcheck/internal/responses"
	"modelcheck/internal/testupstream"
)

func TestModelCheckUsesStandaloneTestUpstreamMySQL(t *testing.T) {
	store, db := openRelayTestStore(t)
	const model = "gpt-6.3-astra"
	groupID := saveCodexFixtureGroup(t, store, "test-upstream-integration", model)
	saveCodexRoutePassingWork(t, store, db, groupID, model)
	if err := store.saveCodexModelRoute(model, groupID); err != nil {
		t.Fatal(err)
	}
	clientKey, _, err := store.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}

	upstreamHandler, err := testupstream.NewHandler(testupstream.Config{
		APIKeys:         []string{"test-upstream-integration-secret"},
		DefaultScenario: "text",
		Models:          []testupstream.ModelRoute{{ID: model, Scenario: "text"}},
		Scenarios: map[string]testupstream.Scenario{
			"text": {Chunks: []string{"synthetic ", "upstream response"}, Usage: testupstream.Usage{InputTokens: 3, OutputTokens: 2, TotalTokens: 5}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(upstreamHandler)
	t.Cleanup(upstream.Close)
	transport, err := testupstream.NewLoopbackTransport(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	if closer, ok := transport.(interface{ CloseIdleConnections() }); ok {
		t.Cleanup(closer.CloseIdleConnections)
	}

	handler := newHandler(store, false)
	handler.responses = responses.NewProxy(store.authorizeCodexKey, store.responsesUpstream, transport)
	handler.responses.SetTransportOverride(transport)
	proxy := httptest.NewServer(handler)
	t.Cleanup(proxy.Close)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, proxy.URL+"/v1/chat/completions", strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"synthetic prompt"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+clientKey)
	request.Header.Set("Content-Type", "application/json")
	response, err := proxy.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	body, readErr := io.ReadAll(response.Body)
	response.Body.Close()
	if readErr != nil || response.StatusCode != http.StatusOK || !strings.Contains(string(body), "synthetic upstream response") {
		t.Fatalf("ModelCheck response = HTTP %d %s, read error %v", response.StatusCode, body, readErr)
	}

	logResponse, err := upstream.Client().Get(upstream.URL + "/__test/requests")
	if err != nil {
		t.Fatal(err)
	}
	defer logResponse.Body.Close()
	var summaries struct {
		Requests []testupstream.RequestSummary `json:"requests"`
	}
	if err := json.NewDecoder(logResponse.Body).Decode(&summaries); err != nil {
		t.Fatal(err)
	}
	if len(summaries.Requests) != 1 || summaries.Requests[0].Model != model || !summaries.Requests[0].AuthorizationValid {
		t.Fatalf("standalone test upstream request summaries = %+v", summaries.Requests)
	}
}
