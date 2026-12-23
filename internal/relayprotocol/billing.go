package relayprotocol

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// BillingQuery identifies one request in the billing system. The identifier is
// captured from the billing layer response header and is compared verbatim.
type BillingQuery struct {
	RequestID   string
	RemoteKeyID string
}

// BillingRecord is the minimum auditable part of a station usage row.
type BillingRecord struct {
	Status       string
	Reason       string
	RequestID    string
	RawAmount    string
	RawUnit      string
	QuotaPerUnit string
	Amount       string
	Currency     string
	BillingType  string
	DetailID     string
	RetryAfter   time.Duration
}

// BillingQuerier is an optional capability. Protocol implementations that do
// not expose a verified usage endpoint simply do not implement it.
type BillingQuerier interface {
	QueryBilling(context.Context, *Session, string, BillingQuery) (BillingRecord, error)
}

func billingStatus(reason string) BillingRecord {
	return BillingRecord{Status: "unavailable", Reason: reason}
}

func matchedBilling(requestID, rawAmount, rawUnit, amount, currency, billingType, detailID string) BillingRecord {
	return BillingRecord{Status: "matched", RequestID: requestID, RawAmount: rawAmount, RawUnit: rawUnit,
		Amount: amount, Currency: currency, BillingType: billingType, DetailID: detailID}
}

func sub2APIBillingType(value any) string {
	switch decimalString(value) {
	case "0":
		return "wallet"
	case "1":
		return "subscription"
	default:
		return decimalString(value)
	}
}

func classifyBillingHTTPError(err error) (BillingRecord, bool) {
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) {
		return BillingRecord{}, false
	}
	if httpErr.StatusCode == http.StatusTooManyRequests || httpErr.RetryAfter > 0 {
		return BillingRecord{Status: "retryable", Reason: "rate_limited", RetryAfter: httpErr.RetryAfter}, true
	}
	if httpErr.StatusCode == http.StatusUnauthorized {
		return billingStatus("authorization_expired"), true
	}
	if httpErr.StatusCode == http.StatusForbidden {
		return billingStatus("authorization_insufficient"), true
	}
	if httpErr.StatusCode == http.StatusNotFound || httpErr.StatusCode == http.StatusMethodNotAllowed {
		return billingStatus("unsupported"), true
	}
	return BillingRecord{}, false
}

func decimalString(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case json.Number:
		return v.String()
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	default:
		return ""
	}
}

func exactAmount(raw, unit, perUnit string) (string, bool) {
	if raw == "" || perUnit == "" {
		return "", false
	}
	a, ok := new(big.Rat).SetString(raw)
	if !ok || a.Sign() < 0 {
		return "", false
	}
	b, ok := new(big.Rat).SetString(perUnit)
	if !ok || b.Sign() <= 0 {
		return "", false
	}
	return a.Quo(a, b).FloatString(30), true
}

func parseNewAPILog(body []byte, requestID, keyID string) (BillingRecord, error) {
	var envelope struct {
		Success *bool           `json:"success"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil || envelope.Success == nil {
		return BillingRecord{}, ErrUnavailable
	}
	if !*envelope.Success {
		return billingStatus("authorization_insufficient"), nil
	}
	var payload struct {
		Items []map[string]any `json:"items"`
		Total int              `json:"total"`
	}
	if json.Unmarshal(envelope.Data, &payload) != nil {
		_ = json.Unmarshal(envelope.Data, &payload.Items)
	}
	var found *BillingRecord
	for _, item := range payload.Items {
		id := decimalString(item["request_id"])
		if id != requestID || decimalString(item["type"]) != "2" {
			continue
		}
		if keyID != "" && decimalString(item["token_id"]) != keyID {
			continue
		}
		raw := decimalString(item["quota"])
		if _, err := strconv.ParseUint(raw, 10, 64); err != nil {
			return BillingRecord{}, ErrUnavailable
		}
		candidate := matchedBilling(id, raw, "quota", "", "", "", decimalString(item["id"]))
		if found != nil {
			return BillingRecord{Status: "conflict", Reason: "multiple_candidates"}, nil
		}
		found = &candidate
	}
	if found == nil {
		return billingStatus("not_found"), nil
	}
	return *found, nil
}

func (r *newAPIRelay) QueryBilling(ctx context.Context, session *Session, key string, query BillingQuery) (BillingRecord, error) {
	if query.RequestID == "" {
		return billingStatus("request_id_missing"), nil
	}
	var headers http.Header
	var cookies []*http.Cookie
	var err error
	path := "/api/log/token"
	if session != nil {
		headers, cookies, err = newAPISessionAuth(session)
		path = "/api/log/self"
	} else if key != "" {
		headers = relayBearer(key)
	} else {
		return billingStatus("authorization_insufficient"), nil
	}
	if err != nil {
		return billingStatus("authorization_expired"), nil
	}
	var items []map[string]any
	if session == nil {
		var raw json.RawMessage
		if _, err := r.request(ctx, http.MethodGet, path, nil, headers, cookies, nil, &raw); err != nil {
			if result, ok := classifyBillingHTTPError(err); ok {
				return result, nil
			}
			return BillingRecord{}, err
		}
		var envelope struct {
			Success *bool           `json:"success"`
			Data    json.RawMessage `json:"data"`
		}
		if json.Unmarshal(raw, &envelope) != nil || envelope.Success == nil || !*envelope.Success {
			return billingStatus("authorization_insufficient"), nil
		}
		if json.Unmarshal(envelope.Data, &items) != nil {
			return BillingRecord{}, ErrUnavailable
		}
	} else {
		const maxPages = 20
		total := -1
		for page := 1; page <= maxPages; page++ {
			values := url.Values{"type": {"2"}, "request_id": {query.RequestID}, "p": {strconv.Itoa(page)}, "page_size": {"100"}}
			var raw json.RawMessage
			if _, err := r.request(ctx, http.MethodGet, path, values, headers, cookies, nil, &raw); err != nil {
				if result, ok := classifyBillingHTTPError(err); ok {
					return result, nil
				}
				return BillingRecord{}, err
			}
			var envelope struct {
				Success *bool           `json:"success"`
				Data    json.RawMessage `json:"data"`
			}
			var payload struct {
				Items []map[string]any `json:"items"`
				Total int              `json:"total"`
			}
			if json.Unmarshal(raw, &envelope) != nil || envelope.Success == nil {
				return BillingRecord{}, ErrUnavailable
			}
			if !*envelope.Success {
				return billingStatus("authorization_insufficient"), nil
			}
			if json.Unmarshal(envelope.Data, &payload) != nil || payload.Items == nil || payload.Total < 0 {
				return BillingRecord{}, ErrUnavailable
			}
			if total >= 0 && total != payload.Total || len(payload.Items) == 0 && total > len(items) || payload.Total > 0 && len(items)+len(payload.Items) > payload.Total {
				return BillingRecord{Status: "retryable", Reason: "incomplete_results"}, nil
			}
			total = payload.Total
			items = append(items, payload.Items...)
			if len(items) >= payload.Total {
				break
			}
			if page == maxPages {
				return BillingRecord{Status: "retryable", Reason: "incomplete_results"}, nil
			}
		}
	}
	raw, _ := json.Marshal(map[string]any{"success": true, "data": map[string]any{"items": items}})
	if query.RemoteKeyID == "" {
		return billingStatus("identity_missing"), nil
	}
	result, err := parseNewAPILog(raw, query.RequestID, query.RemoteKeyID)
	if err != nil || result.Status != "matched" {
		return result, err
	}
	if result.Amount == "" {
		var status newAPIResponse[map[string]any]
		if _, err := r.request(ctx, http.MethodGet, "/api/status", nil, nil, nil, nil, &status); err == nil && status.Data != nil {
			perUnit := decimalString(status.Data["quota_per_unit"])
			result.QuotaPerUnit = perUnit
			if amount, ok := exactAmount(result.RawAmount, result.RawUnit, perUnit); ok {
				result.Amount, result.Currency = amount, "USD"
			} else {
				result.Reason = "conversion_unavailable"
			}
		} else {
			result.Reason = "conversion_unavailable"
		}
	}
	return result, nil
}

func parseSub2APIUsage(data json.RawMessage, requestID, keyID string) (BillingRecord, error) {
	var payload struct {
		Items []map[string]any `json:"items"`
	}
	if json.Unmarshal(data, &payload) != nil {
		return BillingRecord{}, ErrUnavailable
	}
	var found *BillingRecord
	for _, item := range payload.Items {
		if decimalString(item["request_id"]) != requestID || decimalString(item["api_key_id"]) != keyID {
			continue
		}
		candidate := matchedBilling(requestID, decimalString(item["actual_cost"]), "USD", decimalString(item["actual_cost"]), "USD", sub2APIBillingType(item["billing_type"]), decimalString(item["id"]))
		if found != nil {
			return BillingRecord{Status: "conflict", Reason: "multiple_candidates"}, nil
		}
		found = &candidate
	}
	if found == nil {
		return billingStatus("not_found"), nil
	}
	return *found, nil
}

func (r *sub2APIRelay) QueryBilling(ctx context.Context, session *Session, key string, query BillingQuery) (BillingRecord, error) {
	if session == nil || session.AccessToken == "" || query.RequestID == "" || query.RemoteKeyID == "" {
		return billingStatus("authorization_insufficient"), nil
	}
	const maxPages = 100
	var items []map[string]any
	for page := 1; page <= maxPages; page++ {
		values := url.Values{"page": {strconv.Itoa(page)}, "page_size": {"100"}, "api_key_id": {query.RemoteKeyID}}
		var response struct {
			Code *int            `json:"code"`
			Data json.RawMessage `json:"data"`
		}
		if _, err := r.request(ctx, http.MethodGet, "/api/v1/usage", values, relayBearer(session.AccessToken), nil, nil, &response); err != nil {
			if result, ok := classifyBillingHTTPError(err); ok {
				return result, nil
			}
			return BillingRecord{}, err
		}
		if response.Code == nil || *response.Code != 0 {
			return billingStatus("authorization_insufficient"), nil
		}
		var payload struct {
			Items []map[string]any `json:"items"`
			Total int              `json:"total"`
			Pages int              `json:"pages"`
			Page  int              `json:"page"`
		}
		if json.Unmarshal(response.Data, &payload) != nil || payload.Items == nil || payload.Page != 0 && payload.Page != page {
			return BillingRecord{}, ErrUnavailable
		}
		items = append(items, payload.Items...)
		if page == payload.Pages || payload.Pages == 0 && (len(payload.Items) == 0 || payload.Total == 0 && len(payload.Items) < 100) || payload.Total > 0 && len(items) >= payload.Total {
			break
		}
		if page == maxPages {
			return BillingRecord{Status: "retryable", Reason: "incomplete_results"}, nil
		}
	}
	data, _ := json.Marshal(map[string]any{"items": items})
	return parseSub2APIUsage(data, "client:"+query.RequestID, query.RemoteKeyID)
}

func (r sub2APIMCPRelay) QueryBilling(ctx context.Context, session *Session, _ string, query BillingQuery) (BillingRecord, error) {
	if query.RequestID == "" {
		return billingStatus("request_id_missing"), nil
	}
	const maxPages = 100
	var items []map[string]any
	for page := 1; page <= maxPages; page++ {
		var data struct {
			Items []map[string]any `json:"items"`
			Total int              `json:"total"`
			Pages int              `json:"pages"`
			Page  int              `json:"page"`
		}
		arguments := map[string]any{"query": map[string]any{"page": page, "page_size": 100, "api_key_id": query.RemoteKeyID}}
		if err := sub2APIMCPTool(ctx, r, session, "user_list_usage", arguments, &data); err != nil {
			return BillingRecord{}, err
		}
		if data.Items == nil || data.Page != 0 && data.Page != page {
			return BillingRecord{}, ErrUnavailable
		}
		items = append(items, data.Items...)
		if page == data.Pages || data.Pages == 0 && (len(data.Items) == 0 || data.Total == 0 && len(data.Items) < 100) || data.Total > 0 && len(items) >= data.Total {
			break
		}
		if page == maxPages {
			return BillingRecord{Status: "retryable", Reason: "incomplete_results"}, nil
		}
	}
	encoded, _ := json.Marshal(map[string]any{"items": items})
	return parseSub2APIUsage(encoded, "client:"+query.RequestID, query.RemoteKeyID)
}

var _ BillingQuerier = (*newAPIRelay)(nil)
var _ BillingQuerier = (*sub2APIRelay)(nil)
var _ BillingQuerier = sub2APIMCPRelay{}
