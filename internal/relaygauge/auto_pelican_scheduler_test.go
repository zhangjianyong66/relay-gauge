package relaygauge

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/responses"
)

func TestAutoPelicanGeneratesHistoryAndNotificationMySQL(t *testing.T) {
	s, _ := openRelayTestStore(t)
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"<html><svg>pelican</svg></html>\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
	}))
	defer upstream.Close()
	saved, err := s.saveStation(StationInput{Name: "automatic", BaseURL: upstream.URL, Model: "gpt-5", APIKey: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	now := time.Now().UTC().Add(5 * time.Minute)
	if err := s.recordCodexRequest(responses.RequestRecord{ID: "auto-source", CodexCLI: true, StationID: station.ID, GroupID: station.Groups[0].ID, Model: "gpt-5", Status: "success", StartedAt: now.Add(-time.Minute), FinishedAt: now.Add(-time.Second)}); err != nil {
		t.Fatal(err)
	}
	autoSettingsAPI(t, s, `,"auto_pelican_enabled":true,"auto_pelican_interval_minutes":5`)
	if err := s.processAutoPelican(now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(8 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		state, err := s.state()
		if err != nil {
			t.Fatal(err)
		}
		runs := state.(benchmarkState).Runs
		if len(runs) == 1 && runs[0].Status == "success" {
			summary, err := s.notificationSummary()
			if err != nil || summary.Unread != 1 {
				t.Fatalf("notification %+v, %v", summary, err)
			}
			if calls.Load() != 1 {
				t.Fatalf("calls %d", calls.Load())
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("runs %+v, calls %d", runs, calls.Load())
		}
	}
}

func TestAutoPelicanSerializesAndDeduplicatesModelsMySQL(t *testing.T) {
	s, _ := openRelayTestStore(t)
	started := make(chan string, 8)
	release := make(chan struct{}, 8)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return
		}
		started <- body.Model
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"<html><svg>pelican</svg></html>\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
	}))
	defer upstream.Close()
	defer s.close()
	saved, err := s.saveStation(StationInput{Name: "serial", BaseURL: upstream.URL, Model: "gpt-5", APIKey: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	now := time.Now().UTC().Add(5*time.Minute + time.Second)
	record := func(id, model string, at time.Time) {
		t.Helper()
		if err := s.recordCodexRequest(responses.RequestRecord{ID: id, CodexCLI: true, StationID: station.ID, GroupID: station.Groups[0].ID, Model: model, Status: "success", StartedAt: at.Add(-time.Second), FinishedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	record("serial-1", "gpt-5", now.Add(-time.Second))
	record("serial-2", "gpt-5-mini", now.Add(-time.Second))
	autoSettingsAPI(t, s, `,"auto_pelican_enabled":true,"auto_pelican_interval_minutes":5`)
	if err := s.processAutoPelican(now); err != nil {
		t.Fatal(err)
	}
	select {
	case model := <-started:
		if model != "gpt-5" {
			t.Fatalf("first model %s", model)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first did not start")
	}
	select {
	case model := <-started:
		t.Fatalf("parallel model %s", model)
	case <-time.After(100 * time.Millisecond):
	}
	record("serial-3", "gpt-5", now.Add(5*time.Minute-time.Second))
	record("serial-4", "gpt-5-mini", now.Add(5*time.Minute-time.Second))
	if err := s.processAutoPelican(now.Add(5 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	release <- struct{}{}
	select {
	case model := <-started:
		if model != "gpt-5-mini" {
			t.Fatalf("second model %s", model)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second did not start")
	}
	release <- struct{}{}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		state, err := s.state()
		if err != nil {
			t.Fatal(err)
		}
		runs := state.(benchmarkState).Runs
		if len(runs) == 2 && runs[0].Status == "success" && runs[1].Status == "success" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("runs %+v", runs)
		}
	}
	select {
	case model := <-started:
		t.Fatalf("duplicate model %s", model)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestAutoPelicanWaitsForSlotsAndCancelsQueuedMySQL(t *testing.T) {
	s, _ := openRelayTestStore(t)
	started := make(chan string, 16)
	release := make(chan struct{}, 16)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		started <- body.Model
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"<html><svg>pelican</svg></html>\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
	}))
	defer upstream.Close()
	defer s.close()
	var stations []stationView
	for i := 0; i < 6; i++ {
		saved, err := s.saveStation(StationInput{Name: fmt.Sprintf("slots-%d", i), BaseURL: upstream.URL, Model: "gpt-5", APIKey: "fixture"})
		if err != nil {
			t.Fatal(err)
		}
		stations = append(stations, saved.(stationView))
	}
	for _, station := range stations[:4] {
		if _, err := s.startDetectionRun(detectionTarget{station.ID, station.Groups[0].ID, "gpt-5"}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 4; i++ {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("manual did not start")
		}
	}
	now := time.Now().Add(5*time.Minute + time.Second)
	for i, station := range stations {
		if err := s.recordCodexRequest(responses.RequestRecord{ID: fmt.Sprintf("slots-%d", i), CodexCLI: true, StationID: station.ID, GroupID: station.Groups[0].ID, Model: "gpt-5-mini", Status: "success", StartedAt: now.Add(-time.Minute), FinishedAt: now.Add(-time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	autoSettingsAPI(t, s, `,"auto_pelican_enabled":true,"auto_pelican_interval_minutes":5`)
	if err := s.processAutoPelican(now); err != nil {
		t.Fatal(err)
	}
	state, err := s.state()
	if err != nil {
		t.Fatal(err)
	}
	if len(state.(benchmarkState).Runs) != 6 {
		t.Fatalf("busy manual groups were not skipped: %+v", state)
	}
	select {
	case model := <-started:
		t.Fatalf("exceeded slots: %s", model)
	case <-time.After(100 * time.Millisecond):
	}
	release <- struct{}{}
	select {
	case model := <-started:
		if model != "gpt-5-mini" {
			t.Fatalf("automatic model %s", model)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("queued automatic did not start")
	}
	autoSettingsAPI(t, s, `,"auto_pelican_enabled":false,"auto_pelican_interval_minutes":5`)
	for i := 0; i < 4; i++ {
		release <- struct{}{}
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		state, err := s.state()
		if err != nil {
			t.Fatal(err)
		}
		done := 0
		failed := 0
		for _, run := range state.(benchmarkState).Runs {
			if run.Status == "success" {
				done++
			}
			if run.Status == "error" {
				failed++
			}
		}
		if done == 5 && failed == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("runs %+v", state)
		}
	}
	summary, err := s.notificationSummary()
	if err != nil || summary.Unread != 6 {
		t.Fatalf("terminal notifications %+v, %v", summary, err)
	}
	select {
	case model := <-started:
		t.Fatalf("cancelled model started: %s", model)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestAutoPelicanSharedEntriesClaimOneCheckMySQL(t *testing.T) {
	first, second, _ := testNodePair(t)
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "fixture failure", http.StatusBadGateway)
	}))
	defer upstream.Close()
	saved, err := first.saveStation(StationInput{Name: "shared auto", BaseURL: upstream.URL, Model: "gpt-5", APIKey: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	now := time.Now().Add(5*time.Minute + time.Second)
	record := func(id string, at time.Time) {
		t.Helper()
		if err := first.recordCodexRequest(responses.RequestRecord{ID: id, CodexCLI: true, StationID: station.ID, GroupID: station.Groups[0].ID, Model: "gpt-5", Status: "success", StartedAt: at.Add(-time.Second), FinishedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	record("shared-auto-1", now.Add(-time.Second))
	autoSettingsAPI(t, first, `,"auto_pelican_enabled":true,"auto_pelican_interval_minutes":5`)
	errors := make(chan error, 2)
	go func() { errors <- first.processAutoPelican(now) }()
	go func() { errors <- second.processAutoPelican(now) }()
	for i := 0; i < 2; i++ {
		if err := <-errors; err != nil {
			t.Fatal(err)
		}
	}
	wait := func(want int) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			state, err := first.state()
			if err != nil {
				t.Fatal(err)
			}
			runs := state.(benchmarkState).Runs
			done := len(runs) == want
			for _, run := range runs {
				done = done && run.Status == "error"
			}
			if done {
				summary, err := second.notificationSummary()
				if err != nil || summary.Unread != int64(want) {
					t.Fatalf("notifications %+v %v", summary, err)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("runs %+v", runs)
			}
		}
	}
	wait(1)
	record("shared-auto-2", now.Add(5*time.Minute-time.Second))
	if err := second.processAutoPelican(now.Add(5 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	wait(2)
	if calls.Load() != 2 {
		t.Fatalf("calls %d", calls.Load())
	}
}
