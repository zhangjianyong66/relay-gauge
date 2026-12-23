package responses

import (
	"net/http"
	"strings"
)

const (
	NewAPIRequestIDHeader  = "X-Oneapi-Request-Id"
	Sub2APIRequestIDHeader = "X-Client-Request-Id"
	commonRequestIDHeader  = "X-Request-Id"
	maxUpstreamRequestID   = 256
)

// UpstreamRequest records the observable outcome of forwarding one request.
// A protocol ID is a candidate for later site-specific billing verification.
type UpstreamRequest struct {
	ID         string `json:"id,omitempty"`
	Source     string `json:"source,omitempty"`
	IDStatus   string `json:"id_status"`
	Forwarding string `json:"forwarding"`
	HTTPStatus int    `json:"http_status,omitempty"`
}

func captureUpstreamRequest(response *http.Response, expectedHeader, clientKey, groupKey string) UpstreamRequest {
	result := UpstreamRequest{Forwarding: "forwarded", HTTPStatus: response.StatusCode, IDStatus: "missing"}
	if expectedHeader == NewAPIRequestIDHeader || expectedHeader == Sub2APIRequestIDHeader {
		if values := response.Header.Values(expectedHeader); len(values) != 0 {
			result.captureID(expectedHeader, values, "protocol", clientKey, groupKey)
			return result
		}
	}

	for _, header := range [...]string{NewAPIRequestIDHeader, Sub2APIRequestIDHeader, commonRequestIDHeader} {
		if values := response.Header.Values(header); len(values) != 0 {
			if result.Source != "" {
				return UpstreamRequest{Forwarding: result.Forwarding, HTTPStatus: result.HTTPStatus, IDStatus: "ambiguous"}
			}
			result.captureID(header, values, "diagnostic", clientKey, groupKey)
		}
	}
	return result
}

// CaptureUpstreamRequest takes a single header snapshot without treating a common
// diagnostic request ID as a protocol billing identifier.
func CaptureUpstreamRequest(response *http.Response, expectedHeader, clientKey, groupKey string) UpstreamRequest {
	return captureUpstreamRequest(response, expectedHeader, clientKey, groupKey)
}

func (result *UpstreamRequest) captureID(header string, values []string, status, clientKey, groupKey string) {
	result.Source = header
	if len(values) > 1 || strings.Contains(values[0], ",") {
		result.IDStatus = "ambiguous"
		return
	}
	value := strings.Trim(values[0], " \t")
	if !validUpstreamRequestID(value) || value == clientKey || value == groupKey {
		result.IDStatus = "invalid"
		return
	}
	result.ID, result.IDStatus = value, status
}

func validUpstreamRequestID(value string) bool {
	if value == "" || len(value) > maxUpstreamRequestID || strings.HasPrefix(value, "sk-") ||
		strings.HasPrefix(value, "sk_") || strings.HasPrefix(value, "eyJ") && strings.Count(value, ".") == 2 {
		return false
	}
	for _, char := range value {
		if !(char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' ||
			char == '-' || char == '_' || char == '.' || char == ':') {
			return false
		}
	}
	return true
}
