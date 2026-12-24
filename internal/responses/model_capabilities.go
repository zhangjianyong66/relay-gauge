package responses

import (
	_ "embed"
	"encoding/json"
	"maps"
	"slices"
)

// Generated from OpenAI Codex, Apache-2.0. See catalog/NOTICE and catalog/LICENSE.
//
//go:embed catalog/astra.json
var astraJSON []byte

var astra struct {
	Versions []string
	Fields   map[string]any
}

func init() {
	if err := json.Unmarshal(astraJSON, &astra); err != nil {
		panic(err)
	}
	// Both audited CLIs derive the same base text from this literal template.
	astra.Fields["base_instructions"] = astra.Fields["model_messages"].(map[string]any)["instructions_template"].(string)
}

type capabilityProfile string

const (
	profileStable       capabilityProfile = "stable"
	profileExperimental capabilityProfile = "experimental"
	profileCompatible   capabilityProfile = "compatible"
)

// codexModelContext records the context limits advertised by the Codex CLI
// 0.179.0 bundled model catalog. Keep slugs exact so gateway aliases cannot
// silently inherit a window they may not support.
type codexModelContext struct {
	contextWindow    int
	maxContextWindow int
}

type contextCapabilityDiagnostic struct {
	workingWindowTokens          int
	maximumWindowTokens          int
	autoCompactDefaultTokens     int
	autoCompactDefaultPercent    int
	autoCompactValueIsClientSide bool
}

func contextCapabilityFor(model string) (contextCapabilityDiagnostic, bool) {
	context, ok := codexModelContexts[model]
	if !ok {
		return contextCapabilityDiagnostic{}, false
	}
	return contextCapabilityDiagnostic{
		workingWindowTokens:          context.contextWindow,
		maximumWindowTokens:          context.maxContextWindow,
		autoCompactDefaultTokens:     context.contextWindow * 90 / 100,
		autoCompactDefaultPercent:    90,
		autoCompactValueIsClientSide: true,
	}, true
}

func toolOutputTruncationLimit(model, version string, profile capabilityProfile) int {
	const auditedLimit = 10_000
	if model == "gpt-6.3-astra" && profile == profileExperimental && slices.Contains(astra.Versions, version) {
		return 20_000
	}
	return auditedLimit
}

var codexModelContexts = map[string]codexModelContext{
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

// HasCodexModelMetadata reports whether the exact model slug has context
// metadata in the Codex CLI model catalog used by this service.
func HasCodexModelMetadata(model string) bool {
	_, ok := codexModelContexts[model]
	return ok
}

func modelCatalogEntry(model string, priority int, version string, profile capabilityProfile) (map[string]any, bool) {
	context, ok := codexModelContexts[model]
	if !ok {
		return nil, false
	}
	entry := map[string]any{
		"slug": model, "display_name": model, "visibility": "list",
		"supported_in_api": true, "priority": priority,
		"shell_type": "unified_exec", "supported_reasoning_levels": []any{},
		"base_instructions": "",
		"support_verbosity": false, "supports_reasoning_summary_parameter": false,
		"context_window": context.contextWindow, "max_context_window": context.maxContextWindow,
		"truncation_policy":            map[string]any{"mode": "tokens", "limit": toolOutputTruncationLimit(model, version, profile)},
		"experimental_supported_tools": []string{},
	}
	// Advertise only profile-approved request options for the exact model slug.
	if model == "gpt-6.3-astra" && profile != profileCompatible {
		entry["supported_reasoning_levels"] = []map[string]string{
			{"effort": "medium", "description": "Balances speed and reasoning depth for everyday tasks"},
			{"effort": "high", "description": "Greater reasoning depth for complex problems"},
		}
		entry["support_verbosity"] = true
		entry["default_verbosity"] = "medium"
		entry["default_reasoning_level"] = "high"
		if profile == profileExperimental && slices.Contains(astra.Versions, version) {
			maps.Copy(entry, astra.Fields)
		}
	}
	entry["truncation_policy"] = map[string]any{"mode": "tokens", "limit": toolOutputTruncationLimit(model, version, profile)}
	return entry, true
}
