package relaygauge

import (
	"net/http"

	"relaygauge/internal/responses"
)

type detectionRequestIDTransport struct {
	next           http.RoundTripper
	expectedHeader string
	groupKey       string
	id             string
}

func (t *detectionRequestIDTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := t.next.RoundTrip(request)
	if response != nil {
		t.id = responses.CaptureUpstreamRequest(response, t.expectedHeader, "", t.groupKey).ID
	}
	return response, err
}
