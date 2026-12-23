package modelcheck

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDiscoverSavedStationUsesDirect(t *testing.T) {
	proxyRequests := make(chan string, 2)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyRequests <- r.Method + " " + r.Host
		w.WriteHeader(http.StatusForbidden)
	}))
	defer proxy.Close()

	db, _ := openRelayTestStore(t)
	created, err := db.saveStationGroups(StationInput{
		Name: "discovery proxy fixture", BaseURL: "https://relay.example/v1",
		Groups: []GroupInput{{Name: "default", Model: "gpt-5", APIKey: "sample-secret", Multiplier: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	stationID := created.(stationView).ID
	view, err := db.createProxyEndpoint(proxyEndpointInput{Name: "discovery proxy fixture", URL: proxy.URL})
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Nodes) != 1 {
		t.Fatalf("external proxy nodes = %d, want 1", len(view.Nodes))
	}
	if err := db.configureEgress(egressInput{StationID: stationID, Mode: "fixed", ProxyID: view.Nodes[0].ID}); err != nil {
		t.Fatal(err)
	}
	connection, err := db.saveRelayConnection(relayConnection{
		StationID: stationID, Provider: "newapi", PanelURL: "https://relay.example",
		BaseURL: "https://relay.example/v1", Name: "discovery proxy fixture", AccountID: "42", Session: []byte(`{}`),
	})
	if err != nil {
		t.Fatal(err)
	}

	service := newRelayService(db)
	var directRequests int
	service.oauth.client = &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		directRequests++
		return &http.Response{StatusCode: http.StatusForbidden, Body: http.NoBody}, nil
	})}
	if _, err := service.discoverRelay(context.Background(), relayRequest{ConnectionID: connection.ID}); err != nil {
		t.Fatal(err)
	}
	if directRequests == 0 || len(proxyRequests) != 0 {
		t.Fatal("station discovery must use direct")
	}
	directRequests = 0
	if _, err := service.discoverRelay(context.Background(), relayRequest{BaseURL: "https://direct.example", Platform: "newapi"}); err != nil {
		t.Fatal(err)
	}
	if directRequests == 0 {
		t.Fatal("unbound discovery did not use the direct OAuth client")
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (roundTripper roundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return roundTripper(request)
}
