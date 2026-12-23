package responses

import (
	"reflect"
	"testing"
)

func TestAstraCatalogFieldsAreScopedToAuditedClientVersions(t *testing.T) {
	for _, version := range []string{"0.179.0", "0.180.0"} {
		entry, ok := modelCatalogEntry("gpt-6.3-astra", 0, version, profileExperimental)
		if !ok {
			t.Fatalf("modelCatalogEntry(%q) missing", version)
		}
		for key, want := range astra.Fields {
			if got := entry[key]; !reflect.DeepEqual(got, want) {
				t.Errorf("version %s field %q = %#v, want %#v", version, key, got, want)
			}
		}
		if entry["base_instructions"] != astra.Fields["base_instructions"] {
			t.Errorf("version %s did not receive the audited base instructions", version)
		}
	}

	for _, version := range []string{"", "0.178.0", "0.181.0", "unknown"} {
		entry, ok := modelCatalogEntry("gpt-6.3-astra", 0, version, profileExperimental)
		if !ok {
			t.Fatalf("modelCatalogEntry(%q) missing", version)
		}
		if _, exists := entry["tool_mode"]; exists {
			t.Errorf("unaudited version %q received version-specific tool_mode", version)
		}
		if entry["context_window"] != 272000 || entry["max_context_window"] != 872000 {
			t.Errorf("version %q lost the stable context metadata", version)
		}
	}
}

func TestAstraCapabilityProfiles(t *testing.T) {
	stable, _ := modelCatalogEntry("gpt-6.3-astra", 0, "0.180.0", profileStable)
	if stable["default_reasoning_level"] != "high" || stable["default_verbosity"] != "medium" {
		t.Fatalf("stable defaults = %#v, want high reasoning and medium verbosity", stable)
	}
	if _, ok := stable["tool_mode"]; ok {
		t.Fatal("stable profile exposed experimental tool metadata")
	}
	experimental, _ := modelCatalogEntry("gpt-6.3-astra", 0, "0.180.0", profileExperimental)
	if _, ok := experimental["tool_mode"]; !ok {
		t.Fatal("experimental profile omitted audited tool metadata")
	}
	compatible, _ := modelCatalogEntry("gpt-6.3-astra", 0, "0.180.0", profileCompatible)
	if compatible["support_verbosity"] != false || len(compatible["supported_reasoning_levels"].([]any)) != 0 {
		t.Fatalf("compatibility profile exposed Astra capabilities: %#v", compatible)
	}
}
