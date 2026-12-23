package modelcheck

import "modelcheck/internal/validation"

func validateGroupText(label, value string) error {
	return validation.GroupText(label, value)
}

func validAPIKey(value string) bool {
	return validation.APIKey(value)
}
