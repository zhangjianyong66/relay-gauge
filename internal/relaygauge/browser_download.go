package relaygauge

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"relaygauge/browser-extension"
)

const extensionOriginsEnv = "RELAYGAUGE_EXTENSION_WORKSPACE_ORIGINS"

// Use the authenticated workbench origin unless an explicit list was configured.
func (h *benchmarkHandler) workspaceOrigins(r *http.Request) ([]string, error) {
	raw := strings.TrimSpace(os.Getenv(extensionOriginsEnv))
	parts := strings.Split(raw, ",")
	if raw == "" {
		scheme := "http"
		if r.TLS != nil || h.secureCookie {
			scheme = "https"
		}
		parts = []string{scheme + "://" + r.Host}
	}
	origins := make([]string, 0, len(parts))
	seen := make(map[string]bool, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		u, err := url.Parse(part)
		if err != nil || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
			strings.ContainsAny(part, "*,?#%") || strings.HasSuffix(u.Host, ":") || (u.Path != "" && u.Path != "/") {
			return nil, fmt.Errorf("%s 只接受精确的 HTTP(S) 来源", extensionOriginsEnv)
		}
		if port := u.Port(); port != "" {
			n, err := strconv.ParseUint(port, 10, 16)
			if err != nil || n == 0 {
				return nil, fmt.Errorf("%s 端口无效", extensionOriginsEnv)
			}
		}
		origin := u.Scheme + "://" + strings.ToLower(u.Host) + "/"
		if !seen[origin] {
			seen[origin] = true
			origins = append(origins, origin)
		}
	}
	return origins, nil
}

func extensionAsset(name string, origins []string) ([]byte, error) {
	data, err := browserextension.ReadFile(name)
	if err != nil || name != "manifest.json" {
		return data, err
	}
	var manifest map[string]json.RawMessage
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, err
	}
	matches := make([]string, len(origins))
	for i, origin := range origins {
		matches[i] = origin + "*"
	}
	var hosts []string
	if err := json.Unmarshal(manifest["host_permissions"], &hosts); err != nil {
		return nil, err
	}
	manifest["host_permissions"], err = json.Marshal(append(hosts, matches...))
	if err != nil {
		return nil, err
	}
	manifest["externally_connectable"], err = json.Marshal(map[string][]string{"matches": matches})
	if err != nil {
		return nil, err
	}
	return json.Marshal(manifest)
}

func (h *benchmarkHandler) writeBrowserExtension(w http.ResponseWriter, r *http.Request) {
	origins, err := h.workspaceOrigins(r)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "无法确定浏览器扩展工作台来源。")
		return
	}
	var buffer bytes.Buffer
	archive := zip.NewWriter(&buffer)
	err = fs.WalkDir(browserextension.Assets(), ".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		data, err := extensionAsset(path, origins)
		if err != nil {
			return err
		}
		file, err := archive.Create(path)
		if err != nil {
			return err
		}
		_, err = file.Write(data)
		return err
	})
	if err == nil {
		err = archive.Close()
	} else {
		_ = archive.Close()
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "无法打包浏览器扩展。")
		return
	}
	w.Header().Set("Content-Disposition", `attachment; filename="relaygauge-browser-extension.zip"`)
	writeBody(w, http.StatusOK, "application/zip", buffer.Bytes())
}
