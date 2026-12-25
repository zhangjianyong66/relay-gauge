package browserextension

import "embed"

//go:embed manifest.json worker.js site.js shuai.js newapi.js nexotoken.js authorize.html authorize.js debug-log.js request-control.js debug.html debug-ui.js desktop.js desktop.html desktop-grant.js
var assets embed.FS

func ReadFile(name string) ([]byte, error) {
	return assets.ReadFile(name)
}

// Assets contains only extension runtime files listed in go:embed.
func Assets() embed.FS { return assets }
