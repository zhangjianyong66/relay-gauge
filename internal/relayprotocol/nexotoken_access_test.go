package relayprotocol

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestNexoTokenQuotes(t *testing.T) {
	responses := map[string]string{
		"/api/auth/verify":         `{"success":true,"data":{"id":42}}`,
		"/api/user/channel-groups": `{"success":true,"channels":[{"group_key":"gpt.fast","display_name":"Fast"},{"group_key":"slow","display_name":"Slow"},{"group_key":"marketplace","display_name":"Market"},{"group_key":"locked","display_name":"Locked","selectable":false}]}`,
		"/api/models/config":       `{"success":true,"models":[{"group_key":"gpt.fast","platform_group_multiplier":0},{"group_key":"slow","platform_group_multiplier":1},{"group_key":"slow","platform_group_multiplier":2}]}`,
	}
	api := NewNexoTokenAccess(relayTestTransport(func(r *http.Request) (*http.Response, error) {
		body, ok := responses[r.URL.Path]
		if !ok || r.Method != "GET" || r.URL.Scheme != "https" || r.Host != "www.nexotoken.net" || r.Header.Get("Authorization") != "Bearer nexo_pat_fixture" || r.Header.Get("Cookie") != "" {
			t.Fatal("unexpected request", r.URL)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	}))
	s := PersonalSession("nexo_pat_fixture")
	if uid, err := api.Account(t.Context(), s); err != nil || uid != "42" {
		t.Fatal(uid, err)
	}
	groups, err := api.Groups(t.Context(), s)
	if err != nil || len(groups) != 4 || groups[0].MultiplierMissing || groups[0].Multiplier != 0 || !groups[1].MultiplierMissing || !groups[2].Ineligible || !groups[3].Ineligible {
		t.Fatal(groups, err)
	}
	responses["/api/user/channel-groups"] = `{"success":true,"channels":[],"has_more":true}`
	if _, err := api.Groups(t.Context(), s); !errors.Is(err, ErrUnavailable) {
		t.Fatal("partial catalog accepted", err)
	}
}

func TestNexoTokenDedicatedKeys(t *testing.T) {
	status := 200
	api := NewNexoTokenAccess(relayTestTransport(func(r *http.Request) (*http.Response, error) {
		var body string
		switch r.Method + " " + r.URL.Path {
		case "GET /api/user/apikeys":
			body = `{"success":true,"data":[{"id":1,"name":"ordinary","channel":"","isActive":true,"protocol":"openai"},{"id":2,"name":"model-check-abc","channel":"fast","isActive":true,"protocol":"openai","userId":42}]}`
		case "POST /api/user/apikeys/2/reveal":
			body = `{"success":true,"data":{"key":"sk-fixture"}}`
		case "POST /api/user/apikeys":
			body = `{"success":true,"data":{"id":3}}`
		default:
			t.Fatal(r.URL)
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	}))
	s := PersonalSession("nexo_pat_fixture")
	s.UserID = "42"
	ctx := t.Context()
	keys, err := api.Keys(ctx, s, "")
	if err != nil || len(keys) != 1 || !keys[0].Usable {
		t.Fatal(keys, err)
	}
	for _, i := range [][2]string{{"fast", "1"}, {"slow", "2"}} {
		if _, err := api.Reveal(ctx, s, i[0], i[1]); !errors.Is(err, ErrRejected) {
			t.Fatal(err)
		}
	}
	if got, err := api.Reveal(ctx, s, "fast", "2"); err != nil || got != "sk-fixture" {
		t.Fatal("readback failed", err)
	}
	if k, err := api.Create(ctx, s, "other", "relaygauge-0123456789abcdef01234567", ""); err != nil || k.ID != "3" {
		t.Fatal(k.ID, err)
	}
	if k, err := api.Create(ctx, s, "other", "model-check-0123456789abcdef01234567", ""); err != nil || k.ID != "3" {
		t.Fatal(k.ID, err)
	}
	for _, tc := range []struct {
		status int
		want   error
	}{{403, ErrRejected}, {401, ErrUnauthorized}, {429, ErrUnavailable}, {302, ErrUnavailable}} {
		status = tc.status
		if _, err = api.Reveal(ctx, s, "fast", "2"); !errors.Is(err, tc.want) {
			t.Fatal(status, err)
		}
	}
}
