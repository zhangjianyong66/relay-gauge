package responses

import (
	"encoding/json"
	"testing"
)

func TestTokenCountState(t *testing.T) {
	for _, tc := range []struct {
		name   string
		raw    string
		value  *int64
		status string
	}{
		{name: "zero", raw: "0", value: int64Pointer(0), status: "valid"},
		{name: "negative zero", raw: "-0", value: int64Pointer(0), status: "valid"},
		{name: "positive", raw: "42", value: int64Pointer(42), status: "valid"},
		{name: "integral decimal", raw: "1.0", value: int64Pointer(1), status: "valid"},
		{name: "exponent integer", raw: "1e3", value: int64Pointer(1000), status: "valid"},
		{name: "integral exponent decimal", raw: "1.5e1", value: int64Pointer(15), status: "valid"},
		{name: "null", raw: " null ", status: "missing"},
		{name: "negative", raw: "-1", status: "invalid"},
		{name: "fraction", raw: "1.5", status: "invalid"},
		{name: "fraction with trailing zeros", raw: "1.20", status: "invalid"},
		{name: "overflow", raw: "9223372036854775808", status: "invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value, status := tokenCountState(json.RawMessage(tc.raw))
			if status != tc.status || tc.value == nil != (value == nil) || tc.value != nil && *value != *tc.value {
				t.Fatalf("tokenCountState(%q) = %v, %q, want %v, %q", tc.raw, value, status, tc.value, tc.status)
			}
		})
	}
}

func int64Pointer(value int64) *int64 { return &value }
