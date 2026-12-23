package modelcheck

import "net/http"

type relayTestTransport func(*http.Request) (*http.Response, error)

func (fn relayTestTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}
