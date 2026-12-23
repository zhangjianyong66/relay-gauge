package web

import "embed"

//go:embed *.html *.css *.js
var assets embed.FS

func ReadFile(name string) ([]byte, error) {
	return assets.ReadFile(name)
}
