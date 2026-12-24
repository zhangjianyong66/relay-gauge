package relaygauge

import (
	"testing"

	"relaygauge/internal/responses"
)

func TestBillingRequestIDHeaderByProvider(t *testing.T) {
	tests := []struct {
		provider string
		want     string
	}{
		{provider: "newapi", want: responses.NewAPIRequestIDHeader},
		{provider: "new-api", want: responses.NewAPIRequestIDHeader},
		{provider: browserNewAPIProvider, want: responses.NewAPIRequestIDHeader},
		{provider: "sub2api", want: responses.Sub2APIRequestIDHeader},
		{provider: browserRelayProvider, want: responses.Sub2APIRequestIDHeader},
		{provider: browserSub2APIProvider, want: responses.Sub2APIRequestIDHeader},
		{provider: "custom", want: ""},
	}
	for _, test := range tests {
		t.Run(test.provider, func(t *testing.T) {
			if got := billingRequestIDHeader(test.provider); got != test.want {
				t.Fatalf("billingRequestIDHeader(%q) = %q, want %q", test.provider, got, test.want)
			}
		})
	}
}
