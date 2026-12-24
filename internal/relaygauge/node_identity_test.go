package relaygauge

import (
	"encoding/hex"
	"os"
	"path/filepath"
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
