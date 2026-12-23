package modelcheck

import (
	"testing"
	"time"
)

func TestStationSyncSuccessRequiresCompleteResults(t *testing.T) {
	if stationSyncSucceeded(nil) {
		t.Fatal("empty result counted as success")
	}
	successful := []relaySyncResult{{Status: "added"}, {Status: "updated"}, {Status: "multiplier_changed"}}
	if !stationSyncSucceeded(successful) {
		t.Fatal("completed changes should count as success")
	}
	for _, status := range []string{"disconnected", "failed", "skipped", "unsupported", "unavailable", "models_pending", "prerequisite_pending"} {
		if stationSyncSucceeded(append(successful, relaySyncResult{Status: status})) {
			t.Errorf("%s counted as success", status)
		}
	}
}

func TestStationSyncSnapshotsUseEachCompletionTime(t *testing.T) {
	now := time.Now().UTC()
	job := &relaySyncJob{shared: true, clock: now, Status: "running", Total: 2, active: []relaySyncStation{
		{StationID: 10, ConnectionID: 1}, {StationID: 20, ConnectionID: 2},
	}}
	service := &relayService{}
	service.finishRelaySyncStation(job, 1, []relaySyncResult{{Status: "updated"}, {Kind: "channel", Status: "channel_pending"}})
	job.clock = now.Add(time.Minute)
	service.finishRelaySyncStation(job, 2, nil)
	first, second := job.finishedStations[10], job.finishedStations[20]
	if !first.UpdatedAt.Equal(now) || len(first.Results) != 1 || !second.UpdatedAt.Equal(job.clock) || second.Results[0].Status != "skipped" {
		t.Fatalf("unexpected snapshots: %+v", job.finishedStations)
	}
}

func TestStationSyncManualSnapshotAcrossNodesMySQL(t *testing.T) {
	db, sqlDB := openRelayTestStore(t)
	service, reader := newRelayService(db), newRelayService(secondRelayTestStore(t, sqlDB))
	station := saveRelaySyncTestStation(t, db, relayConnection{Name: "快照测试", Provider: browserSub2APIProvider, PanelURL: "https://fixture.example.com", BaseURL: "https://fixture.example.com/v1", AccountID: browserAccountID("sub2api", "53"), Session: []byte(`{}`)}, "7")
	syncStation := func(owner string, results ...relaySyncResult) relayStationSyncStatus {
		t.Helper()
		req := browserStationRequest{Owner: owner, ConnectionID: station.ID, Action: "start"}
		if ready, err := service.browserStation(req, "session"); err != nil || !ready["ready"] {
			t.Fatalf("start: %v %v", ready, err)
		}
		req.Action, req.Results = "finish", results
		if _, err := service.browserStation(req, "session"); err != nil {
			t.Fatal(err)
		}
		if _, err := service.browserStation(req, "session"); err == nil {
			t.Fatal("accepted an expired lease")
		}
		state, err := reader.relaySyncStatus("")
		if err != nil {
			t.Fatal(err)
		}
		return state["station_statuses"].(map[int64]relayStationSyncStatus)[station.StationID]
	}
	ok := syncStation("first", relaySyncResult{Status: "updated"})
	failed := syncStation("second", relaySyncResult{Kind: "station", Status: "failed", Code: "login_required", Origin: "https://wrong.example.com"})
	if ok.UpdatedAt.IsZero() || failed.LastSuccessAt == nil || !failed.LastSuccessAt.Equal(ok.UpdatedAt) || !failed.UpdatedAt.After(ok.UpdatedAt) || failed.Results[0].Origin != station.PanelURL {
		t.Fatalf("unexpected history: %+v -> %+v", ok, failed)
	}
}
