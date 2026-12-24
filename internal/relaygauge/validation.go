package relaygauge

import "relaygauge/internal/validation"

func validateGroupText(label, value string) error {
	return validation.GroupText(label, value)
}

func validAPIKey(value string) bool {
	return validation.APIKey(value)
}
