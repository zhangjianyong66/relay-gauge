// Package gptmodel identifies and selects GPT text models returned by upstreams.
package gptmodel

import (
	"errors"
	"regexp"
	"slices"
	"strings"
)

// ErrNoModels indicates that no GPT text models are available for selection.
var ErrNoModels = errors.New("no GPT text models are available")

var (
	openAIModelPrefix = regexp.MustCompile(`^openai[/.: _-]+`)
	gptModelPattern   = regexp.MustCompile(`^(chat)?gpt[ ._-]?[0-9]`)
	codexSpecialModel = regexp.MustCompile(`^gpt-daybreak-(blue|red)-latest$`)
	nonChatGPTPattern = regexp.MustCompile(`[-_.](realtime|transcribe|tts|image|embedding)([-_.:]|$)`)
	astraBaseModel    = regexp.MustCompile(`^gpt[ ._-]?6[ ._-]?2[ ._-]?astra$`)
	astraModelPattern = regexp.MustCompile(`^gpt[ ._-]?6[ ._-]?2[ ._-]?astra($|[^a-z0-9])`)
)

func normalizedModel(model string) string {
	return openAIModelPrefix.ReplaceAllString(strings.ToLower(strings.TrimSpace(model)), "")
}

// IsText reports whether model identifies a supported GPT text model.
func IsText(model string) bool {
	id := normalizedModel(model)
	return (gptModelPattern.MatchString(id) || codexSpecialModel.MatchString(id)) && !nonChatGPTPattern.MatchString(id)
}

// FilterText returns the GPT text models in their original order and spelling.
func FilterText(models []string) []string {
	return slices.DeleteFunc(slices.Clone(models), func(model string) bool { return !IsText(model) })
}

// Select chooses from upstream models using the browser import preference order.
func Select(models []string, current, defaultModel string) (model string, defaultMissing bool, err error) {
	models = FilterText(models)
	if len(models) == 0 {
		return "", false, ErrNoModels
	}
	if slices.Contains(models, current) {
		return current, false, nil
	}
	if slices.Contains(models, defaultModel) {
		return defaultModel, false, nil
	}
	preferred := normalizedModel(defaultModel)
	for _, candidate := range models {
		if normalizedModel(candidate) == preferred {
			return candidate, false, nil
		}
	}
	if astraBaseModel.MatchString(preferred) {
		for _, candidate := range models {
			if astraModelPattern.MatchString(normalizedModel(candidate)) {
				return candidate, false, nil
			}
		}
	}
	return models[0], true, nil
}

// PreferAstra chooses a default for server-side relay imports from filtered models.
func PreferAstra(models []string, current string) (string, error) {
	if len(models) == 0 {
		return "", ErrNoModels
	}
	for _, model := range models {
		if astraModelPattern.MatchString(normalizedModel(model)) {
			return model, nil
		}
	}
	if slices.Contains(models, current) {
		return current, nil
	}
	return models[0], nil
}
