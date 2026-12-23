package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"modelcheck/internal/gptmodel"
)

func FetchModels(ctx context.Context, baseURL, apiKey string, transport http.RoundTripper) ([]string, error) {
	endpoint, err := ModelsEndpoint(baseURL)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, ModelsTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, errAPIConnection
	}
	request.Header.Set("Authorization", "Bearer "+apiKey)

	// RoundTrip sends one request and does not follow upstream redirects.
	response, err := transport.RoundTrip(request)
	if err != nil {
		return nil, apiReadError(err)
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		return nil, fmt.Errorf("API 返回重定向（HTTP %d），请检查 Base URL。", response.StatusCode)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("API 请求失败（HTTP %d）。", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, MaxResponseBytes+1))
	if err != nil {
		return nil, apiReadError(err)
	}
	if len(body) > MaxResponseBytes {
		return nil, errors.New("API 响应超出大小限制。")
	}
	return ParseModels(body)
}

func ParseModels(body []byte) ([]string, error) {
	body = bytes.TrimPrefix(body, []byte("\xef\xbb\xbf"))
	var response struct {
		Data json.RawMessage `json:"data"`
	}
	if !utf8.Valid(body) || json.Unmarshal(body, &response) != nil || len(response.Data) == 0 {
		return nil, errors.New("API 模型列表响应无效。")
	}
	trimmedData := bytes.TrimSpace(response.Data)
	if bytes.Equal(trimmedData, []byte("null")) {
		return nil, errors.New("API 模型列表响应无效。")
	}
	var models []struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(response.Data, &models) != nil || models == nil {
		return nil, errors.New("API 模型列表响应无效。")
	}
	ids := make([]string, 0, len(models))
	seen := make(map[string]struct{}, len(models))
	for _, model := range models {
		if strings.TrimSpace(model.ID) == "" {
			return nil, errors.New("API 模型列表响应无效。")
		}
		if !gptmodel.IsText(model.ID) {
			continue
		}
		if _, exists := seen[model.ID]; exists {
			continue
		}
		seen[model.ID] = struct{}{}
		ids = append(ids, model.ID)
	}
	return ids, nil
}
