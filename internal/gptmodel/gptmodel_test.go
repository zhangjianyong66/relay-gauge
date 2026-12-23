package gptmodel

import (
	"reflect"
	"testing"
)

func TestIsText(t *testing.T) {
	for _, test := range []struct {
		model string
		want  bool
	}{
		{"gpt-5", true},
		{"chatgpt 5", true},
		{"openai/GPT-6.2-Astra", true},
		{"gpt-daybreak-blue-latest", true},
		{"openai/GPT-DAYBREAK-RED-LATEST", true},
		{"gpt-4o-realtime", false},
		{"gpt-4o-image", false},
		{"claude-sonnet", false},
	} {
		if got := IsText(test.model); got != test.want {
			t.Errorf("IsText(%q) = %t, want %t", test.model, got, test.want)
		}
	}
}

func TestFilterTextPreservesInput(t *testing.T) {
	models := []string{"claude-sonnet", "openai/GPT-5", "gpt-4o-realtime", "gpt-5"}
	before := append([]string(nil), models...)
	want := []string{"openai/GPT-5", "gpt-5"}
	if got := FilterText(models); !reflect.DeepEqual(got, want) {
		t.Fatalf("FilterText() = %#v, want %#v", got, want)
	}
	if !reflect.DeepEqual(models, before) {
		t.Fatalf("FilterText modified input: got %#v, want %#v", models, before)
	}
}

func TestSelect(t *testing.T) {
	for _, test := range []struct {
		name, current, defaultModel string
		models                      []string
		want                        string
		missing                     bool
		wantErr                     error
	}{
		{name: "initial Astra alias", defaultModel: "gpt-6.2-astra", models: []string{"gpt-5", "openai/GPT6.2Astra"}, want: "openai/GPT6.2Astra"},
		{name: "configured Astra alias", defaultModel: "GPT 6.2 Astra", models: []string{"gpt-5", "openai/GPT6.2Astra"}, want: "openai/GPT6.2Astra"},
		{name: "retains current", current: "gpt-5", defaultModel: "gpt-6.2-astra", models: []string{"gpt-5", "gpt-6.2-astra"}, want: "gpt-5"},
		{name: "configured model", current: "gpt-4", defaultModel: "gpt-5-mini", models: []string{"gpt-6.2-astra", "openai/GPT-5-Mini"}, want: "openai/GPT-5-Mini"},
		{name: "exact preferred ID", defaultModel: "gpt-5", models: []string{"openai/GPT-5", "gpt-5"}, want: "gpt-5"},
		{name: "fallback", current: "gpt-4", defaultModel: "gpt-5-mini", models: []string{"claude-sonnet", "gpt-5", "gpt-6.2-astra"}, want: "gpt-5", missing: true},
		{name: "no text models", defaultModel: "gpt-6.2-astra", models: []string{"gpt-4o-realtime", "claude-sonnet"}, wantErr: ErrNoModels},
	} {
		t.Run(test.name, func(t *testing.T) {
			model, missing, err := Select(test.models, test.current, test.defaultModel)
			if model != test.want || missing != test.missing || err != test.wantErr {
				t.Fatalf("Select() = (%q, %t, %v), want (%q, %t, %v)", model, missing, err, test.want, test.missing, test.wantErr)
			}
		})
	}
}

func TestPreferAstra(t *testing.T) {
	for _, test := range []struct {
		name    string
		models  []string
		current string
		want    string
		wantErr error
	}{
		{name: "Astra precedes current", models: []string{"gpt-5", "openai/GPT6.2Astra"}, current: "gpt-5", want: "openai/GPT6.2Astra"},
		{name: "current precedes first", models: []string{"gpt-5", "gpt-4"}, current: "gpt-4", want: "gpt-4"},
		{name: "first fallback", models: []string{"gpt-5", "gpt-4"}, current: "gpt-3", want: "gpt-5"},
		{name: "empty", wantErr: ErrNoModels},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := PreferAstra(test.models, test.current)
			if got != test.want || err != test.wantErr {
				t.Fatalf("PreferAstra() = (%q, %v), want (%q, %v)", got, err, test.want, test.wantErr)
			}
		})
	}
}
