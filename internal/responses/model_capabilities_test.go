package responses

import (
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestModelCatalogCapabilities(t *testing.T) {
	w := httptest.NewRecorder()
	writeResponsesModels(w, []string{"gpt-image-1", "gpt-6.3-astra", "gpt-5.5", "gpt-6.2-sol"}, "", profileStable)
	var catalog struct {
		Models []struct {
			Slug             string
			Priority         int
			ContextWindow    int                                    `json:"context_window"`
			MaxContextWindow int                                    `json:"max_context_window"`
			Levels           []struct{ Effort, Description string } `json:"supported_reasoning_levels"`
			Default          json.RawMessage                        `json:"default_reasoning_level"`
			DefaultVerbosity string                                 `json:"default_verbosity"`
			Truncation       struct {
				Mode  string
				Limit int
			} `json:"truncation_policy"`
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &catalog); err != nil {
		t.Fatal(err)
	}
	want := []string{"gpt-6.3-astra", "gpt-5.5", "gpt-6.2-sol"}
	if len(catalog.Models) != len(want) {
		t.Fatal(w.Body.String())
	}
	for i, m := range catalog.Models {
		wantDefault := json.RawMessage(nil)
		wantVerbosity := ""
		if m.Slug == "gpt-6.3-astra" {
			wantDefault = json.RawMessage(`"high"`)
			wantVerbosity = "medium"
		}
		if m.Slug != want[i] || m.Priority != i || string(m.Default) != string(wantDefault) || m.DefaultVerbosity != wantVerbosity || m.Levels == nil || m.Truncation.Mode != "tokens" || m.Truncation.Limit != 10000 {
			t.Fatalf("unexpected metadata: %+v", m)
		}
		wantWindow, wantMax := 272000, 272000
		switch m.Slug {
		case "gpt-6.3-astra":
			wantMax = 872000
		case "gpt-6.2-sol":
			wantWindow, wantMax = 500000, 872000
		}
		if m.ContextWindow != wantWindow || m.MaxContextWindow != wantMax {
			t.Errorf("%s context windows = (%d, %d), want (%d, %d)", m.Slug, m.ContextWindow, m.MaxContextWindow, wantWindow, wantMax)
		}
		var got, levels []string
		if i == 0 {
			levels = []string{"medium", "high"}
		}
		for _, level := range m.Levels {
			if level.Description == "" {
				t.Error("missing effort description")
			}
			got = append(got, level.Effort)
		}
		if !slices.Equal(got, levels) {
			t.Errorf("%s levels %v, want %v", m.Slug, got, levels)
		}
	}
}

func TestModelCatalogRejectsUnknownSlug(t *testing.T) {
	for _, model := range []string{"gpt-5.4", "gpt-6.3-astra-custom", "GPT-6.3-ASTRA", "gpt-99"} {
		if HasCodexModelMetadata(model) {
			t.Errorf("HasCodexModelMetadata(%q) = true, want false", model)
		}
	}
	w := httptest.NewRecorder()
	writeResponsesModels(w, []string{"gpt-6.3-astra", "gpt-6.3-astra-custom"}, "0.180.0", profileStable)
	if w.Code != 503 || !strings.Contains(w.Body.String(), "model_catalog_metadata_missing") || !strings.Contains(w.Body.String(), "gpt-6.3-astra-custom") {
		t.Fatalf("unknown model catalog response = %d %s", w.Code, w.Body)
	}
}

func TestCodexModelContextsMatchPinnedCatalog(t *testing.T) {
	want := map[string]codexModelContext{
		"gpt-6.3-astra":            {contextWindow: 272_000, maxContextWindow: 872_000},
		"gpt-6.2-sol":              {contextWindow: 500_000, maxContextWindow: 872_000},
		"gpt-6.2-astra":            {contextWindow: 272_000, maxContextWindow: 872_000},
		"gpt-6-astra":              {contextWindow: 272_000, maxContextWindow: 872_000},
		"gpt-6.1-sol":              {contextWindow: 500_000, maxContextWindow: 872_000},
		"gpt-6.1-terra":            {contextWindow: 500_000, maxContextWindow: 872_000},
		"gpt-6-sol":                {contextWindow: 272_000, maxContextWindow: 872_000},
		"gpt-6-luna":               {contextWindow: 272_000, maxContextWindow: 872_000},
		"gpt-5.6-sol":              {contextWindow: 272_000, maxContextWindow: 872_000},
		"gpt-5.6-terra":            {contextWindow: 272_000, maxContextWindow: 872_000},
		"gpt-5.6-luna":             {contextWindow: 272_000, maxContextWindow: 872_000},
		"gpt-daybreak-blue-latest": {contextWindow: 272_000, maxContextWindow: 872_000},
		"gpt-daybreak-red-latest":  {contextWindow: 372_000, maxContextWindow: 372_000},
		"gpt-5.5":                  {contextWindow: 272_000, maxContextWindow: 272_000},
	}
	if !reflect.DeepEqual(codexModelContexts, want) {
		t.Fatalf("pinned Codex context map = %#v, want %#v", codexModelContexts, want)
	}
}

func TestContextCapabilityDiagnosticSeparatesWindowAndDefaultCompaction(t *testing.T) {
	got, ok := contextCapabilityFor("gpt-6.3-astra")
	if !ok {
		t.Fatal("Astra context diagnostic missing")
	}
	want := contextCapabilityDiagnostic{
		workingWindowTokens:          272_000,
		maximumWindowTokens:          872_000,
		autoCompactDefaultTokens:     244_800,
		autoCompactDefaultPercent:    90,
		autoCompactValueIsClientSide: true,
	}
	if got != want {
		t.Fatalf("Astra context diagnostic = %#v, want %#v", got, want)
	}
	if _, ok := contextCapabilityFor("unknown"); ok {
		t.Fatal("unknown model received context diagnostics")
	}
}
