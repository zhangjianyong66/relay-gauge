package relaygauge

import "relaygauge/internal/gptmodel"

const (
	errGPTModelRequired    = validationError("工作台仅支持检测 GPT 模型，请填写 GPT 模型名称。")
	errNoGPTModels         = validationError("此 API Key 未返回可检测的 GPT 模型。")
	initialDefaultGPTModel = "gpt-6.2-astra"
)

func isGPTModel(model string) bool {
	return gptmodel.IsText(model)
}

func validateGPTModel(model string) error {
	if err := validateGroupText("模型", model); err != nil {
		return err
	}
	if !isGPTModel(model) {
		return errGPTModelRequired
	}
	return nil
}

func filterGPTModels(models []string) []string {
	return gptmodel.FilterText(models)
}

// selectGPTModel returns the upstream ID without changing its spelling.
func selectGPTModel(models []string, current, defaultModel string) (model string, defaultMissing bool, err error) {
	model, defaultMissing, err = gptmodel.Select(models, current, defaultModel)
	return model, defaultMissing, mapGPTModelError(err)
}

// Selection preserves the upstream model ID exactly, including provider prefixes.
func preferredGPTModel(models []string, current string) (string, error) {
	model, err := gptmodel.PreferAstra(models, current)
	return model, mapGPTModelError(err)
}

func mapGPTModelError(err error) error {
	if err == gptmodel.ErrNoModels {
		return errNoGPTModels
	}
	return err
}
