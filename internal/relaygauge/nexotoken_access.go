package relaygauge

import (
	"context"

	"relaygauge/internal/relayprotocol"
)

// Management capabilities shared by personal tokens. Billing and batch reveal are New API only.
type tokenAccess interface {
	Account(context.Context, *relayprotocol.Session) (string, error)
	Groups(context.Context, *relayprotocol.Session) ([]relayprotocol.Group, error)
	Keys(context.Context, *relayprotocol.Session, string) ([]relayprotocol.Key, error)
	Reveal(context.Context, *relayprotocol.Session, string, string) (string, error)
	Create(context.Context, *relayprotocol.Session, string, string, string) (relayprotocol.Key, error)
}

func supportsAccess(provider string) bool {
	return provider == browserNewAPIProvider || provider == nexoTokenBrowserSite.provider
}

func accessSiteID(provider string) string {
	if provider == nexoTokenBrowserSite.provider {
		return nexoTokenBrowserSite.id
	}
	return "newapi"
}

// SQL identifiers come exclusively from this allowlist.
func accessTable(provider string) string {
	if provider == nexoTokenBrowserSite.provider {
		return "relay_nexotoken_access"
	}
	return "relay_newapi_access"
}

func accessKind(provider string) string {
	return accessSiteID(provider) + "-access"
}
