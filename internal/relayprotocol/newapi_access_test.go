package relayprotocol

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"
)

func TestPersonalRevealBatch(t *testing.T) {
	keys := []Key{{ID: "2", Name: "model-check-a", GroupID: "a", Usable: true}, {ID: "3", Name: "model-check-b", GroupID: "b", Usable: true}}
	session := PersonalSession("nap_fixture")
	for _, test := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"valid", 200, `{"success":true,"data":{"keys":{"2":"fixture-a","3":"sk-fixture-b"}}}`, nil},
		{"missing", 200, `{"success":true,"data":{"keys":{"2":"fixture-a"}}}`, ErrUnavailable},
		{"masked", 200, `{"success":true,"data":{"keys":{"2":"fixture-a","3":"fi***"}}}`, ErrUnavailable},
		{"expired", 401, "", ErrUnauthorized},
		{"denied", 403, "", ErrUnauthorized},
		{"limited", 429, "", nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			relay, _ := mockNewAPIRelay(t, func(w http.ResponseWriter, r *http.Request) {
				var payload struct{ IDs []int64 }
				if r.Method != "POST" || r.URL.Path != "/api/token/batch/keys" || r.Header.Get("Authorization") != "Bearer nap_fixture" || json.NewDecoder(r.Body).Decode(&payload) != nil || !slices.Equal(payload.IDs, []int64{2, 3}) {
					t.Error("unexpected reveal request")
				}
				w.WriteHeader(test.status)
				fmt.Fprint(w, test.body)
			})
			got, err := relay.RevealBatch(t.Context(), session, keys)
			if test.status == 429 {
				var httpErr *HTTPError
				if !errors.As(err, &httpErr) || httpErr.StatusCode != 429 {
					t.Fatal("rate limit lost")
				}
			} else if !errors.Is(err, test.want) {
				t.Fatalf("error: %v", err)
			}
			if err == nil && (got["2"] != "sk-fixture-a" || got["3"] != "sk-fixture-b") {
				t.Fatal("invalid key normalization")
			}
			if err != nil && got != nil {
				t.Error("partial result returned")
			}
		})
	}
	relay, _ := mockNewAPIRelay(t, func(http.ResponseWriter, *http.Request) { t.Error("ordinary key sent to reveal endpoint") })
	keys[1].Name = "other"
	if _, err := relay.RevealBatch(t.Context(), session, keys); !errors.Is(err, ErrRejected) {
		t.Fatal(err)
	}
}
