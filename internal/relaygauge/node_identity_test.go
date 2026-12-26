package relaygauge

import (
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadOrCreateNodeIDPersistsAcrossStarts(t *testing.T) {
	dir := t.TempDir()

	first, err := loadOrCreateNodeID(dir)
	if err != nil {
		t.Fatal(err)
	}
	second, err := loadOrCreateNodeID(dir)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("node ID changed across starts: %q != %q", first, second)
	}
	decoded, err := hex.DecodeString(first)
	if err != nil || len(decoded) != 16 {
		t.Fatalf("node ID is not 16 random bytes in hex: %q, %v", first, err)
	}
}

func TestLoadOrCreateNodeIDRegeneratesAfterFileRemoval(t *testing.T) {
	dir := t.TempDir()

	original, err := loadOrCreateNodeID(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, nodeIDFileName)); err != nil {
		t.Fatal(err)
	}

	regenerated, err := loadOrCreateNodeID(dir)
	if err != nil {
		t.Fatal(err)
	}
	if regenerated == original {
		t.Fatalf("node ID did not change after removing its file: %q", regenerated)
	}

	reloaded, err := loadOrCreateNodeID(dir)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded != regenerated {
		t.Fatalf("regenerated node ID changed across starts: %q != %q", regenerated, reloaded)
	}
}

func TestLoadOrCreateNodeIDSeparatesConfigDirectories(t *testing.T) {
	first, err := loadOrCreateNodeID(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	second, err := loadOrCreateNodeID(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatalf("different config directories received the same node ID %q", first)
	}
}

func TestLoadOrCreateNodeIDRejectsCorruptFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, nodeIDFileName), []byte("not-an-id\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := loadOrCreateNodeID(dir); err == nil {
		t.Fatal("corrupt node ID file was accepted")
	}
}

func TestLoadOrCreateNodeIDUsesPrivatePermissions(t *testing.T) {
	dir := t.TempDir()
	if _, err := loadOrCreateNodeID(dir); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, nodeIDFileName))
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("node ID file permissions = %04o, want 0600", got)
	}
}

func TestServiceNodeLanding(t *testing.T) {
	const id = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	h := newHandler(&store{nodeID: id}, false)
	path := "/service-node/" + id
	r := callWeb(h, httptest.NewRequest("GET", path, nil), nil)
	if r.Code != 200 || !strings.Contains(r.Body.String(), "/login.js") {
		t.Fatalf("expected separate login page, got %d", r.Code)
	}
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	r = callWeb(h, httptest.NewRequest("GET", path, nil), cookie)
	if r.Code != 200 || !strings.Contains(r.Body.String(), "/app.js") {
		t.Fatalf("expected workspace, got %d", r.Code)
	}
	r = callWeb(h, httptest.NewRequest("GET", "/service-node/"+strings.Repeat("b", 32), nil), cookie)
	if r.Code != 409 || !strings.Contains(r.Body.String(), "身份不符") {
		t.Fatalf("mismatched destination: %d", r.Code)
	}
}

func TestServiceNodeConfig(t *testing.T) {
	dir := t.TempDir()
	id := strings.Repeat("a", 32)
	if ns, err := loadServiceNodes(dir, id); err != nil || len(ns) != 0 {
		t.Fatal("missing config must use single-node mode")
	}
	const config = `[{"id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","name":"A","url":"https://a.example"},{"id":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","name":"B","url":"https://b.example/"}]`
	path := filepath.Join(dir, "service-nodes.json")
	load := func(text string) ([]serviceNode, error) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		return loadServiceNodes(dir, id)
	}
	for _, bad := range []string{"http://b.example", "https://a.example:443", "https://b.example/?x", "https://b.example/#x", "https://b.example/path", "https://x@b.example", "https://b.example\\@a.example"} {
		if _, err := load(strings.Replace(config, "https://b.example/", bad, 1)); err == nil {
			t.Error("invalid entry accepted")
		}
	}
	for _, bad := range []string{"[]", strings.Replace(config, id, strings.Repeat("b", 32), 1), strings.Replace(config, id, strings.Repeat("c", 32), 1)} {
		if _, err := load(bad); err == nil {
			t.Error("missing/duplicate node accepted")
		}
	}
	ns, err := load(config)
	if err != nil || len(ns) != 2 {
		t.Fatal("valid config rejected")
	}
	h := newHandler(&store{nodeID: id, serviceNodes: ns}, false)
	if h.activeRequests.node != "A" {
		t.Fatal("unexpected active node name")
	}
	for _, signed := range []bool{false, true} {
		var cookie *http.Cookie
		if signed {
			cookie = &http.Cookie{Name: sessionCookie, Value: h.createSession()}
		}
		r := callWeb(h, httptest.NewRequest("GET", "/service-node/"+id, nil), cookie)
		if strings.Contains(r.Body.String(), "b.example") != signed {
			t.Fatal("workspace node config access")
		}
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadServiceNodes(dir, id); err == nil {
		t.Fatal("public config accepted")
	}
}
