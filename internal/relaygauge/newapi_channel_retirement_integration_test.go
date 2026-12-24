package relaygauge

import (
	"encoding/hex"
	"net/http"
	"os"
	"reflect"
	"slices"
	"testing"
)

func TestNewAPIChannelRetirementUpgradeAndRollbackMySQL(t *testing.T) {
	previousBinary := os.Getenv("PELICAN_TEST_WORKBENCH_PRE_RETIREMENT")
	if previousBinary == "" {
		t.Skip("set PELICAN_TEST_WORKBENCH_PRE_RETIREMENT to a shared-database build with New API channel management")
	}
	candidate := sharedTestBinaries(t)[0]
	f := newSharedGenerationUpstream(t, newTestDatabase(t), 2)
	dir := writePreflightTestConfig(t, f.config, hex.EncodeToString(f.key))
	upgradeRunCommand(t, previousBinary, dir, "-init-db-identity", "")
	previous := f.startWithConfig(t, previousBinary, dir, "A")

	input := sharedStationInput(2)
	for i := range input.Groups {
		input.Groups[i].Models = []string{input.Groups[i].Model, "gpt-5-mini"}
	}
	func() {
		s, err := connectStore(t.Context(), f.db, f.key)
		if err != nil {
			t.Fatal(err)
		}
		defer s.conn.Close()
		saved, err := s.saveStation(input)
		if err != nil {
			t.Fatal(err)
		}
		f.station = saved.(stationView)
		seedLegacyNewAPIChannelSettings(t, s, legacyChannelOriginFixture, legacyChannelTokenFixture)
	}()
	requireLegacyChannelSettings(t, previous, legacyChannelOriginFixture, legacyChannelTokenFixture)

	prior := previous.submit(t, 0)
	f.waitForUpstream(t, 0, "A").result <- http.StatusOK
	oldRun := previous.waitForRun(t, prior, "success")
	previous.requirePreview(t, prior)
	oldState := previous.state(t)
	if len(oldState.Stations) != 1 || len(oldState.Stations[0].Groups) != len(input.Groups) {
		t.Fatalf("unexpected legacy stations and groups: %+v", oldState.Stations)
	}
	for i, group := range oldState.Stations[0].Groups {
		if !slices.Equal(group.Models, input.Groups[i].Models) {
			t.Fatalf("legacy model list for group %d = %v, want %v", i, group.Models, input.Groups[i].Models)
		}
	}
	oldCiphertexts := upgradeCiphertexts(t, f.db)
	previous.stop()
	previous.waitForExit(t)

	upgradeRunCommand(t, candidate, dir, "-check-db", "")
	upgraded := f.startWithConfig(t, candidate, dir, "B")
	if got := upgraded.state(t); !reflect.DeepEqual(got.Stations, oldState.Stations) || !reflect.DeepEqual(got.Runs, oldState.Runs) {
		t.Fatalf("upgrade changed existing stations, groups, model lists or generation records: %+v", got)
	}
	upgraded.requirePreview(t, prior)
	upgraded.call(t, http.MethodGet, "/api/newapi/channel-settings", nil, http.StatusNotFound)
	upgraded.call(t, http.MethodPost, "/api/newapi/channel-switch", map[string]any{
		"station_id": f.station.ID, "group_id": f.station.Groups[1].ID, "expected_origin": legacyChannelOriginFixture,
	}, http.StatusNotFound)

	added := upgraded.submit(t, 1)
	f.waitForUpstream(t, 1, "B").result <- http.StatusOK
	upgraded.waitForRun(t, added, "success")
	upgraded.requirePreview(t, added)
	if got := upgradeCiphertexts(t, f.db); !reflect.DeepEqual(got, oldCiphertexts) {
		t.Fatal("upgrade or subsequent generation changed stored identity, station and group credentials, or channel token ciphertext")
	}
	upgraded.stop()
	upgraded.waitForExit(t)

	upgradeRunCommand(t, previousBinary, dir, "-check-db", "")
	restored := f.startWithConfig(t, previousBinary, dir, "A")
	requireLegacyChannelSettings(t, restored, legacyChannelOriginFixture, legacyChannelTokenFixture)
	if got := restored.waitForRun(t, prior, "success"); !reflect.DeepEqual(got, oldRun) {
		t.Fatalf("rollback changed the old generation record: %+v", got)
	}
	restored.requirePreview(t, prior)
	restored.requirePreview(t, added)
	restored.stop()
	restored.waitForExit(t)
}
