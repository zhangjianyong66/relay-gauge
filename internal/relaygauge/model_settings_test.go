package relaygauge

import (
	"bytes"
	"testing"
)

func TestModelSettingsMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	s, db := openRelayTestStore(t)
	initial, err := s.loadDefaultGPTModel()
	if err != nil || initial != initialDefaultGPTModel {
		t.Fatalf("initial default = %q, %v", initial, err)
	}
	if _, err := s.saveDefaultGPTModel("claude-sonnet"); err != errGPTModelRequired {
		t.Fatalf("saving non-GPT default: %v", err)
	}
	if saved, err := s.saveDefaultGPTModel(" gpt-5-mini "); err != nil || saved != "gpt-5-mini" {
		t.Fatalf("saved default = %q, %v", saved, err)
	}
	created, err := s.saveStation(StationInput{
		Name: "fixture", BaseURL: "https://relay.example/v1",
		Groups: []GroupInput{
			{Name: "first", Model: "gpt-5", Models: []string{"gpt-5", "openai/GPT-5-Mini"}, APIKey: "first-key", Multiplier: 1},
			{Name: "second", Model: "gpt-5", Models: []string{"gpt-5", "gpt-4o"}, APIKey: "second-key", Multiplier: 2},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	station := created.(stationView)
	first, second := station.Groups[0], station.Groups[1]
	if _, err := s.saveGroupGPTModel(station.ID, first.ID, "gpt-5-mini"); err == nil {
		t.Fatal("accepted a model ID that this group does not expose")
	}
	if saved, err := s.saveGroupGPTModel(station.ID, second.ID, "gpt-4o"); err != nil || saved.Model != "gpt-4o" {
		t.Fatalf("saved second group = %#v, %v", saved, err)
	}
	var stationModel string
	if err := db.QueryRow("SELECT model FROM stations WHERE id = ?", station.ID).Scan(&stationModel); err != nil || stationModel != "gpt-5" {
		t.Fatalf("station model after second group change = %q, %v", stationModel, err)
	}
	if _, err := s.saveGroupGPTModel(station.ID, first.ID, "openai/GPT-5-Mini"); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT model FROM stations WHERE id = ?", station.ID).Scan(&stationModel); err != nil || stationModel != "openai/GPT-5-Mini" {
		t.Fatalf("station model after first group change = %q, %v", stationModel, err)
	}
	s.close()
	reopened, err := startTestStore(t, db, readTestTarget(t, db), bytes.Repeat([]byte{73}, 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reopened.close)
	if restored, err := reopened.loadDefaultGPTModel(); err != nil || restored != "gpt-5-mini" {
		t.Fatalf("restored default = %q, %v", restored, err)
	}
}
