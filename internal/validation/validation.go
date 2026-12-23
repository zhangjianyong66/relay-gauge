package validation

import "unicode/utf8"

type Error string

func (e Error) Error() string { return string(e) }

func GroupText(label, value string) error {
	if value == "" {
		return Error(label + "不能为空。")
	}
	if !utf8.ValidString(value) {
		return Error(label + "含有无效字符。")
	}
	if len(value) > 65535 {
		return Error(label + "超出长度限制。")
	}
	return nil
}

func APIKey(value string) bool {
	for _, char := range []byte(value) {
		if char < 33 || char > 126 {
			return false
		}
	}
	return true
}
