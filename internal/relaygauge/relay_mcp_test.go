package relaygauge

import (
	"encoding/json"
	"testing"

	"relaygauge/internal/relayprotocol"
)

func TestSub2APIMCPSessionPreservesPanelInSameConnectionMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	db, _ := openRelayTestStore(t)
	const site = "https://panel.example.com"
	var connection relayConnection
	save := func(input relayConnection, session relayprotocol.Session) relayConnection {
		t.Helper()
		var err error
		input.Session, err = json.Marshal(session)
		if err != nil {
			t.Fatal(err)
		}
		result, err := db.saveRelayConnection(input)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	load := func(id int64) relayprotocol.Session {
		t.Helper()
		result, err := db.loadRelayConnection(id)
		if err != nil {
			t.Fatal(err)
		}
		var session relayprotocol.Session
		if err := json.Unmarshal(result.Session, &session); err != nil {
			t.Fatal(err)
		}
		return session
	}

	input := relayConnection{Name: "test station", Provider: "sub2api", PanelURL: site, BaseURL: site + "/v1", AccountID: "42"}
	panel := relayprotocol.Session{AccountID: "42", AccessToken: "legacy-access", RefreshToken: "legacy-refresh"}
	connection = save(input, panel)
	mcp := relayprotocol.Session{AccountID: "42", MCP: &relayprotocol.MCPToken{AccessToken: "oauth-access"}}
	connection = save(connection, mcp)
	installed := load(connection.ID)
	if installed.MCP.AccessToken != "oauth-access" || installed.Panel == nil ||
		installed.Panel.AccessToken != panel.AccessToken || installed.Panel.RefreshToken != panel.RefreshToken {
		t.Fatal("same-account OAuth authorization should preserve the active panel session")
	}
	mcp.MCP.AccessToken = "renewed-oauth-access"
	connection = save(connection, mcp)
	installed = load(connection.ID)
	if installed.MCP.AccessToken != "renewed-oauth-access" || installed.Panel == nil || installed.Panel.AccessToken != panel.AccessToken {
		t.Fatal("repeated OAuth authorization should preserve the active panel session")
	}

	other := input
	other.AccountID = "66"
	mcp.AccountID = "66"
	other = save(other, mcp)
	if other.ID == connection.ID || load(other.ID).Panel != nil {
		t.Fatal("an independent account received panel credentials")
	}
	mcp.AccountID = "42"
	if err := db.disconnectRelayConnection(t.Context(), connection.ID); err != nil {
		t.Fatal(err)
	}
	reconnected := save(input, mcp)
	if reconnected.ID != connection.ID || load(reconnected.ID).Panel != nil {
		t.Fatal("reconnecting reused panel credentials removed by disconnect")
	}
}
