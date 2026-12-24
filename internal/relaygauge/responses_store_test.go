package relaygauge

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"relaygauge/internal/responses"
)

func saveCodexFixtureGroup(t *testing.T, s *store, name string, models ...string) int64 {
	t.Helper()
	url := "https://" + name + ".fixture.example"
	connection, err := s.saveRelayConnection(relayConnection{
		Provider: "newapi", PanelURL: url, BaseURL: url + "/v1",
		Name: name, AccountID: "42", Session: []byte("{}"),
	})
	if err != nil {
		t.Fatal(err)
	}
	group, err := s.saveRelayGroup(t.Context(), relayGroupInput{
		ConnectionID: connection.ID, Revision: connection.Revision, RemoteID: name,
		RemoteKeyID: name + "-id", Name: name, Model: models[0], Models: models,
		APIKey: name + "-secret", Multiplier: 1, StableID: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return group.ID
}

func requireCodexRoutes(t *testing.T, s *store, want map[string]int64) codexRelaySettings {
	t.Helper()
	settings, err := s.codexRelaySettings()
	if err != nil {
		t.Fatal(err)
	}
	if settings.Routes == nil || !maps.Equal(settings.Routes, want) {
		t.Fatalf("Codex routes = %v, want %v", settings.Routes, want)
	}
	return settings
}

func TestCodexKeyRevealMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	s, db := openRelayTestStore(t)
	wantHidden := func() {
		t.Helper()
		if key, id, err := s.revealCodexKey(); err == nil || key != "" || id != "" {
			t.Fatal("unexpected key disclosure")
		}
	}
	wantHidden()
	key, _, err := s.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	var ciphertext []byte
	if err := db.QueryRow("SELECT ciphertext FROM codex_client_secret WHERE id = 1").Scan(&ciphertext); err != nil {
		t.Fatal(err)
	}
	if len(ciphertext) == 0 || bytes.Contains(ciphertext, []byte(key)) {
		t.Fatal("expected only an encrypted copy of the key")
	}
	// An older service writes only the digest. The old ciphertext must never be shown.
	legacy := sha256.Sum256([]byte("legacy-client-fixture"))
	if _, err := db.Exec("UPDATE codex_relay_settings SET key_digest = ? WHERE id = 1", legacy[:]); err != nil {
		t.Fatal(err)
	}
	if settings := requireCodexRoutes(t, s, nil); settings.KeyViewable || settings.KeyID != codexKeyID(legacy[:]) {
		t.Fatal("legacy key should have an identifier but no reveal option")
	}
	wantHidden()
	if err := s.authorizeCodexKey("legacy-client-fixture"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.issueCodexKey(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE codex_client_secret SET ciphertext = ? WHERE id = 1", ciphertext); err != nil {
		t.Fatal(err)
	}
	wantHidden()
	if err := s.revokeCodexKey(); err != nil {
		t.Fatal(err)
	}
	wantHidden()
	var cleared bool
	if err := db.QueryRow("SELECT key_digest IS NULL AND ciphertext IS NULL FROM codex_client_secret WHERE id = 1").Scan(&cleared); err != nil || !cleared {
		t.Fatal("revocation must clear the stored secret", err)
	}
}

func TestCodexModelRouteMigrationMySQL(t *testing.T) {
	const modelA, modelB = "gpt-6.3-astra", "gpt-5.5"
	for _, source := range []string{"database", "legacy-file"} {
		t.Run(source, func(t *testing.T) {
			first, db := openRelayTestStore(t)
			original := saveCodexFixtureGroup(t, first, "original", modelA, modelB)
			replacement := saveCodexFixtureGroup(t, first, "replacement", modelA)
			saveCodexRoutePassingWork(t, first, db, replacement, modelA)
			second, err := startTestStore(t, db, readTestTarget(t, db), bytes.Repeat([]byte{73}, 32))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(second.close)
			dirA, dirB := t.TempDir(), t.TempDir()
			clientKey := "file-client-fixture"
			if source == "database" {
				clientKey, _, err = first.issueCodexKey()
				if err != nil {
					t.Fatal(err)
				}
				if _, err := db.Exec("UPDATE codex_relay_settings SET group_id = ? WHERE id = 1", original); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := first.bootstrapCodexRelay(dirA); err != nil {
					t.Fatal(err)
				}
				requireCodexRoutes(t, first, map[string]int64{})
			}
			legacyFile := fmt.Sprintf(`{"group_id":%d,"client_key":"file-client-fixture"}`, original)
			if err := os.WriteFile(filepath.Join(dirB, "codex-relay.json"), []byte(legacyFile), 0600); err != nil {
				t.Fatal(err)
			}
			// A non-Codex model in the legacy catalog never gets a route.
			if _, err := db.Exec(`UPDATE station_group_models
				SET models_json = JSON_ARRAY_APPEND(models_json, '$', 'gpt-5-image') WHERE group_id = ?`, original); err != nil {
				t.Fatal(err)
			}

			start := make(chan struct{})
			results := make(chan error, 2)
			for entry, dir := range map[*store]string{first: dirA, second: dirB} {
				go func() {
					<-start
					results <- entry.bootstrapCodexRelay(dir)
				}()
			}
			close(start)
			for range 2 {
				if err := <-results; err != nil {
					t.Fatal(err)
				}
			}
			initial := map[string]int64{modelA: original, modelB: original}
			for _, entry := range []*store{first, second} {
				settings := requireCodexRoutes(t, entry, initial)
				if settings.GroupID != original || settings.KeyID == "" {
					t.Fatalf("legacy compatibility metadata = group %d key %q", settings.GroupID, settings.KeyID)
				}
				if !slices.Equal(settings.Groups[0].Models, []string{modelA, modelB}) {
					t.Fatalf("group model catalog = %v", settings.Groups[0].Models)
				}
				if err := entry.authorizeCodexKey(clientKey); err != nil {
					t.Fatal("legacy client key no longer authenticates", err)
				}
				if key, id, err := entry.revealCodexKey(); err != nil || key != clientKey || id != settings.KeyID || !settings.KeyViewable {
					t.Fatal("issued or imported key cannot be displayed", err)
				}
				if _, err := entry.responsesUpstream(clientKey, modelB); err != nil {
					t.Fatal("legacy model no longer has an upstream", err)
				}
			}

			if err := second.saveCodexModelRoute(modelA, replacement); err != nil {
				t.Fatal(err)
			}
			if err := first.bootstrapCodexRelay(dirB); err != nil {
				t.Fatal(err)
			}
			requireCodexRoutes(t, first, map[string]int64{modelA: replacement, modelB: original})
			upstream, err := first.responsesUpstream(clientKey, modelA)
			if err != nil || upstream.BaseURL != "https://replacement.fixture.example/v1" {
				t.Fatalf("migration overwrote a subsequent route update, upstream lookup error %v", err)
			}
		})
	}
}

func TestCodexModelRouteWritesAndAvailabilityMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	first, db := openRelayTestStore(t)
	second, err := startTestStore(t, db, readTestTarget(t, db), bytes.Repeat([]byte{73}, 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(second.close)
	const modelA, modelB = "gpt-6.3-astra", "gpt-5.5"
	groupA := saveCodexFixtureGroup(t, first, "first", modelA)
	groupB := saveCodexFixtureGroup(t, first, "second", modelB, "GPT-5-mini")
	saveCodexRoutePassingWork(t, first, db, groupA, modelA)
	saveCodexRoutePassingWork(t, first, db, groupB, modelB)

	key, _, err := first.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := second.responsesUpstream(key, "")
	if err != nil || catalog.Models == nil || len(catalog.Models) != 0 {
		t.Fatalf("before routes: catalog = %v, error %v", catalog.Models, err)
	}
	if _, err := second.responsesUpstream("invalid-fixture", modelA); !errors.Is(err, responses.ErrUnauthorized) {
		t.Fatalf("invalid key with a missing route = %v", err)
	}

	start := make(chan struct{})
	results := make(chan error, 2)
	go func() {
		<-start
		results <- first.saveCodexModelRoute(modelA, groupA)
	}()
	go func() {
		<-start
		results <- second.saveCodexModelRoute(modelB, groupB)
	}()
	close(start)
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	for _, entry := range []*store{first, second} {
		requireCodexRoutes(t, entry, map[string]int64{modelA: groupA, modelB: groupB})
		catalog, err := entry.responsesUpstream(key, "")
		if err != nil || !slices.Equal(catalog.Models, []string{modelB, modelA}) {
			t.Fatalf("configured catalog = %v, error %v", catalog.Models, err)
		}
		upstream, err := entry.responsesUpstream(key, modelB)
		if err != nil || upstream.BaseURL != "https://second.fixture.example/v1" || upstream.APIKey != "second-secret" {
			t.Fatalf("wrong model upstream credentials, lookup error %v", err)
		}
		if _, err := entry.responsesUpstream(key, "GPT-5-mini"); !errors.Is(err, responses.ErrUnconfigured) {
			t.Fatalf("different model spelling unexpectedly routed = %v", err)
		}
	}
	if err := second.saveCodexModelRoute(modelA, groupB); err == nil {
		t.Fatal("accepted a group that does not offer the requested model")
	}
	if _, err := db.Exec("UPDATE relay_group_bindings SET unavailable = 1 WHERE group_id = ?", groupA); err != nil {
		t.Fatal(err)
	}
	for _, entry := range []*store{first, second} {
		requireCodexRoutes(t, entry, map[string]int64{modelA: groupA, modelB: groupB})
		catalog, err := entry.responsesUpstream(key, "")
		if err != nil || !slices.Equal(catalog.Models, []string{modelB}) {
			t.Fatalf("catalog with unavailable group = %v, error %v", catalog.Models, err)
		}
		if _, err := entry.responsesUpstream(key, modelA); !errors.Is(err, responses.ErrUnavailable) {
			t.Fatalf("saved route with an unavailable group = %v", err)
		}
	}
	if err := second.revokeCodexKey(); err != nil {
		t.Fatal(err)
	}
	if _, err := first.responsesUpstream(key, modelA); !errors.Is(err, responses.ErrUnauthorized) {
		t.Fatalf("revoked key with unavailable route = %v", err)
	}
	var digest []byte
	if err := db.QueryRow("SELECT key_digest FROM codex_relay_settings WHERE id = 1").Scan(&digest); err != nil && !errors.Is(err, sql.ErrNoRows) || digest != nil {
		t.Fatalf("revoked key digest was retained, read error %v", err)
	}
}
