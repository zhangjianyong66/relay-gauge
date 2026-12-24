package relaygauge

import (
	"net/http"
	"net/url"

	"relaygauge/internal/relaytransport"
)

var (
	errRelayAddress                      = relaytransport.ErrAddress
	safeRelayTransport http.RoundTripper = relaytransport.New()
)

func relayPublicURL(endpoint *url.URL) bool {
	return relaytransport.PublicURL(endpoint)
}
