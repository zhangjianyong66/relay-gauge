package openai

import (
	"errors"
	"net/url"
	"strconv"
	"strings"
)

var errInvalidBaseURL = errors.New("Base URL 必须是有效的 HTTP 或 HTTPS 地址。")

func ChatEndpoint(baseURL string) (string, error) {
	return apiEndpoint(baseURL, "/chat/completions", "")
}

func responsesEndpoint(baseURL string) (string, error) {
	return apiEndpoint(baseURL, "/responses", "/chat/completions")
}

func apiEndpoint(baseURL, resource, previousResource string) (string, error) {
	for _, character := range baseURL {
		if character < 33 || character > 126 || strings.ContainsRune(`\?#`, character) {
			return "", errInvalidBaseURL
		}
	}
	endpoint, err := url.Parse(baseURL)
	if err != nil {
		return "", errInvalidBaseURL
	}
	if endpoint.Scheme != "http" && endpoint.Scheme != "https" || endpoint.Hostname() == "" || endpoint.User != nil || endpoint.Port() == "0" {
		return "", errors.New("Base URL 必须是有效的 HTTP 或 HTTPS 地址，且不能包含认证信息。")
	}
	if port := endpoint.Port(); port != "" {
		value, err := strconv.ParseUint(port, 10, 16)
		if err != nil {
			return "", errInvalidBaseURL
		}
		if value == 0 {
			return "", errors.New("Base URL 必须是有效的 HTTP 或 HTTPS 地址，且不能包含认证信息。")
		}
	}
	path := strings.TrimRight(endpoint.EscapedPath(), "/")
	if path == "" {
		path = "/v1"
	}
	if !strings.HasSuffix(path, resource) {
		path = strings.TrimSuffix(path, previousResource) + resource
	}
	endpoint.RawPath = path
	endpoint.Path, err = url.PathUnescape(path)
	if err != nil {
		return "", errInvalidBaseURL
	}
	return endpoint.String(), nil
}

func ModelsEndpoint(baseURL string) (string, error) {
	chatURL, err := ChatEndpoint(baseURL)
	if err != nil {
		return "", err
	}
	endpoint, err := url.Parse(chatURL)
	if err != nil {
		return "", errInvalidBaseURL
	}
	path := strings.TrimSuffix(endpoint.EscapedPath(), "/chat/completions") + "/models"
	endpoint.RawPath = path
	endpoint.Path, err = url.PathUnescape(path)
	if err != nil {
		return "", errInvalidBaseURL
	}
	return endpoint.String(), nil
}
