package relaygauge

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

func recoveryRelay(t *testing.T, entry *store, baseURL, name string, models ...string) detectionTarget {
	t.Helper()
	connection, err := entry.saveRelayConnection(relayConnection{Provider: "newapi", PanelURL: baseURL,
		BaseURL: baseURL, Name: name, AccountID: name, Session: []byte(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	group, err := entry.saveRelayGroup(t.Context(), relayGroupInput{ConnectionID: connection.ID, Revision: connection.Revision,
		RemoteID: name, RemoteKeyID: name, Name: name, Model: models[0], Models: models, APIKey: "fixture", Multiplier: 1, StableID: true})
	if err != nil {
		t.Fatal(err)
	}
	connection, err = entry.loadRelayConnection(connection.ID)
	if err != nil {
		t.Fatal(err)
	}
	return detectionTarget{connection.StationID, group.ID, models[0]}
}

type recoveryScenario struct {
	first, second *store
	database      *sql.DB
	target        detectionTarget
	start         time.Time
	initial       int64
}

func mockRecoveryGeneration(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	previous := safeRelayTransport
	safeRelayTransport = relayTestTransport(func(request *http.Request) (*http.Response, error) {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response.Result(), nil
	})
	t.Cleanup(func() { safeRelayTransport = previous })
}

func newRecoveryScenario(t *testing.T, handler http.HandlerFunc) recoveryScenario {
	t.Helper()
	mockRecoveryGeneration(t, handler)
	first, second, database := testNodePair(t)
	target := recoveryRelay(t, first, "https://sample.fixture.example", "sample", "gpt-5")
	setPelicanTestRoutes(t, first, target)
	setCountThreshold(t, first, 200)
	start := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
	setPelicanTestClock(t, start, first, second)
	if _, err := first.startDetectionRun(target); err != nil {
		t.Fatal(err)
	}
	work := waitPelicanWorks(t, second, 1, "success")
	if err := second.saveDetectionJudgment(work.ID, "fail"); err != nil {
		t.Fatal(err)
	}
	return recoveryScenario{first, second, database, target, start, work.ID}
}

func (scenario recoveryScenario) tick(t *testing.T, minute int) {
	t.Helper()
	now := scenario.start.Add(time.Duration(minute) * time.Minute)
	setPelicanTestClock(t, now, scenario.first, scenario.second)
	results := make(chan error, 2)
	for _, entry := range []*store{scenario.first, scenario.second} {
		go func() { results <- entry.processAutoPelican() }()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
}

func (scenario recoveryScenario) expect(t *testing.T, state string, remaining, due int) {
	t.Helper()
	handler := newHandler(scenario.first, false)
	response := callWeb(handler, httptest.NewRequest(http.MethodGet, "/api/codex/routes", nil), &http.Cookie{Name: sessionCookie, Value: handler.createSession()})
	var result struct {
		Routes []struct {
			Channels []struct {
				Recovery struct {
					State     string `json:"state"`
					Remaining int    `json:"remaining"`
					DueMS     int64  `json:"due_ms"`
				} `json:"recovery"`
			} `json:"channels"`
		} `json:"routes"`
	}
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &result) != nil || len(result.Routes) != 1 || len(result.Routes[0].Channels) != 1 {
		t.Fatalf("cannot read recovery plan: HTTP %d", response.Code)
	}
	plan := result.Routes[0].Channels[0].Recovery
	if plan.State != state || plan.Remaining != remaining || due > 0 && plan.DueMS != scenario.start.Add(time.Duration(due)*time.Minute).UnixMilli() {
		t.Fatalf("got %+v, want %s with %d remaining, due after %d minutes", plan, state, remaining, due)
	}
}

func TestPelicanRecoveryDueAtClaimMySQL(t *testing.T) {
	var attempts atomic.Int32
	scenario := newRecoveryScenario(t, func(response http.ResponseWriter, request *http.Request) {
		if attempts.Add(1) == 1 {
			writeGenerationStream(response, "<html><svg>pelican</svg></html>")
			return
		}
		response.WriteHeader(http.StatusBadGateway)
	})
	setCountThreshold(t, scenario.first, 1)
	blockPelicanExit(t, scenario.database, scenario.first, scenario.target)
	resume := blockPelicanExit(t, scenario.database, scenario.second, scenario.target)
	setPelicanTestClock(t, scenario.start.Add(29*time.Minute), scenario.first, scenario.second)
	if err := scenario.first.recordCodexRequest(countBusinessRecord("before-due", scenario.target)); err != nil {
		t.Fatal(err)
	}
	scenario.expect(t, "waiting", 3, 30)
	setPelicanTestClock(t, scenario.start.Add(30*time.Minute), scenario.second)
	resume()
	if err := scenario.second.drainAutoPelican(); err != nil {
		t.Fatal(err)
	}
	work := waitPelicanWorks(t, scenario.first, 2, "error")
	scenario.expect(t, "backoff", 2, 35)
	if attempts.Load() != 2 || !slices.Equal(work.PelicanReasons, []string{"count", "recovery"}) {
		t.Fatalf("expected one merged attempt, got %v after %d calls", work.PelicanReasons, attempts.Load())
	}
}

func TestPelicanRecoveryHumanStepsMySQL(t *testing.T) {
	scenario := newRecoveryScenario(t, func(response http.ResponseWriter, request *http.Request) {
		writeGenerationStream(response, "<html><svg>pelican</svg></html>")
	})
	for index, minute := range []int{30, 92, 214} {
		scenario.tick(t, minute-1)
		scenario.expect(t, "waiting", 3-index, minute)
		waitPelicanWorks(t, scenario.second, index+1, "success")
		scenario.tick(t, minute)
		work := waitPelicanWorks(t, scenario.second, index+2, "success")
		if !slices.Equal(work.PelicanReasons, []string{"recovery"}) {
			t.Fatalf("unexpected reasons: %v", work.PelicanReasons)
		}
		scenario.tick(t, minute+2)
		scenario.expect(t, "review", 2-index, 0)
		if page, err := scenario.second.notificationFeed(0, 0, "exceptions"); err != nil || len(page.Items) != 0 {
			t.Fatalf("premature exhaustion: %v", err)
		}
		if err := scenario.first.saveDetectionJudgment(work.ID, "fail"); err != nil {
			t.Fatal(err)
		}
	}
	scenario.tick(t, 500)
	scenario.expect(t, "exhausted", 0, 0)
	waitPelicanWorks(t, scenario.first, 4, "success")
	page, err := scenario.second.notificationFeed(0, 0, "exceptions")
	if err != nil || len(page.Items) != 1 || page.Items[0].Event != "recovery_exhausted" || page.Items[0].Result != "fail" || page.Items[0].Link == "" {
		t.Fatalf("missing exhaustion result or link: %v", err)
	}
	if _, err := scenario.second.startDetectionRun(scenario.target); err != nil {
		t.Fatal(err)
	}
	manual := waitPelicanWorks(t, scenario.first, 5, "success")
	scenario.expect(t, "review", 0, 0)
	scenario.restart(t, true, http.StatusBadRequest)
	if err := scenario.first.saveDetectionJudgment(manual.ID, "fail"); err != nil {
		t.Fatal(err)
	}
	scenario.expect(t, "exhausted", 0, 0)
	scenario.restart(t, false, http.StatusBadRequest)
	scenario.expect(t, "exhausted", 0, 0)
	scenario.restart(t, true, http.StatusOK)
	scenario.restart(t, true, http.StatusBadRequest)
	scenario.expect(t, "waiting", 3, 530)
	scenario.tick(t, 530)
	waitPelicanWorks(t, scenario.first, 6, "success")
	scenario.expect(t, "review", 2, 0)
}

func (scenario recoveryScenario) restart(t *testing.T, confirm bool, status int) {
	t.Helper()
	handler := newHandler(scenario.second, false)
	request := newWebJSON("/api/codex/quality/recovery/restart", fmt.Sprintf(`{"station_id":%d,"group_id":%d,"model":%q,"confirm":%t}`,
		scenario.target.StationID, scenario.target.GroupID, scenario.target.Model, confirm))
	response := callWeb(handler, request, &http.Cookie{Name: sessionCookie, Value: handler.createSession()})
	if response.Code != status {
		t.Fatalf("restart: got HTTP %d, want %d", response.Code, status)
	}
}

func TestPelicanRecoveryManualMySQL(t *testing.T) {
	var calls atomic.Int32
	scenario := newRecoveryScenario(t, func(response http.ResponseWriter, request *http.Request) {
		if calls.Add(1) == 2 {
			response.WriteHeader(502)
			return
		}
		writeGenerationStream(response, "<html><svg>pelican</svg></html>")
	})
	autoSettingsAPI(t, scenario.first, `,"auto_pelican_retry_count":3`)
	scenario.tick(t, 5)
	if err := scenario.first.saveDetectionJudgment(scenario.initial, "fail"); err != nil {
		t.Fatal(err)
	}
	if err := scenario.second.setQualityOverride(scenario.target, 30); err != nil {
		t.Fatal(err)
	}
	if _, err := scenario.first.startDetectionRun(scenario.target); err != nil {
		t.Fatal(err)
	}
	waitPelicanWorks(t, scenario.second, 2, "error")
	scenario.expect(t, "waiting", 3, 30)
	if _, err := scenario.second.startDetectionRun(scenario.target); err != nil {
		t.Fatal(err)
	}
	manual := waitPelicanWorks(t, scenario.first, 3, "success")
	scenario.tick(t, 40)
	scenario.expect(t, "review", 3, 0)
	if err := scenario.second.saveDetectionJudgment(manual.ID, "fail"); err != nil {
		t.Fatal(err)
	}
	if err := scenario.first.saveDetectionJudgment(scenario.initial, "pass"); err != nil {
		t.Fatal(err)
	}
	scenario.expect(t, "waiting", 3, 100)
	scenario.tick(t, 100)
	waitPelicanWorks(t, scenario.second, 4, "success")
	if _, err := scenario.first.startDetectionRun(scenario.target); err != nil {
		t.Fatal(err)
	}
	latest := waitPelicanWorks(t, scenario.first, 5, "success")
	scenario.expect(t, "review", 2, 0)
	if err := scenario.second.saveDetectionJudgment(latest.ID, "pass"); err != nil {
		t.Fatal(err)
	}
	scenario.tick(t, 500)
	scenario.expect(t, "", 0, 0)
	if calls.Load() != 5 {
		t.Fatalf("unexpected attempts: %d", calls.Load())
	}
}

func TestPelicanRecoveryLatestReviewMySQL(t *testing.T) {
	scenario := newRecoveryScenario(t, func(response http.ResponseWriter, request *http.Request) {
		writeGenerationStream(response, "<html><svg>pelican</svg></html>")
	})
	for index, minute := range []int{30, 90, 210} {
		scenario.tick(t, minute)
		work := waitPelicanWorks(t, scenario.first, index+2, "success")
		if index < 2 {
			if err := scenario.first.saveDetectionJudgment(work.ID, "fail"); err != nil {
				t.Fatal(err)
			}
		}
	}
	var firstReview int64
	for index := range 2 {
		if _, err := scenario.second.startDetectionRun(scenario.target); err != nil {
			t.Fatal(err)
		}
		manual := waitPelicanWorks(t, scenario.first, index+5, "success")
		if index == 0 {
			firstReview = manual.ID
		}
		if err := scenario.second.saveDetectionJudgment(manual.ID, "fail"); err != nil {
			t.Fatal(err)
		}
		scenario.expect(t, "exhausted", 0, 0)
		page, err := scenario.first.notificationFeed(0, 0, "exceptions")
		if err != nil || len(page.Items) != 1 || page.Items[0].Run.ID != firstReview || page.Items[0].Event != "recovery_exhausted" {
			t.Fatalf("expected exactly one exhaustion notice for the first manual review, got %d: %v", len(page.Items), err)
		}
	}
}

func TestPelicanRecoverySettingsMySQL(t *testing.T) {
	first, second, _ := testNodePair(t)
	const field = "auto_pelican_recovery_enabled"
	if autoSettingsAPI(t, first, combinedPelicanFields)[field] != true {
		t.Fatal("automatic recovery must default to enabled")
	}
	autoSettingsAPI(t, second, `,"auto_pelican_recovery_enabled":false`)
	saved := autoSettingsAPI(t, first, `,"auto_pelican_pending_limit":false`)
	if saved[field] != false || saved["auto_pelican_enabled"] != true {
		t.Fatal("recovery switch must persist independently across entries")
	}
	handler := newHandler(second, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	request := newWebJSON("/api/workspace-settings", `{"proxy_url":"","total_timeout_ms":600000,"idle_timeout_ms":120000,"auto_pelican_recovery_enabled":null}`)
	if response := callWeb(handler, request, cookie); response.Code != http.StatusBadRequest {
		t.Fatal("accepted null recovery setting")
	}
}

func TestPelicanRecoveryTechnicalStepsMySQL(t *testing.T) {
	for _, path := range []string{"retry-three", "retry-zero", "second-success"} {
		t.Run(path, func(t *testing.T) {
			var calls atomic.Int32
			started := make(chan struct{}, 1)
			finish := make(chan int)
			scenario := newRecoveryScenario(t, func(response http.ResponseWriter, request *http.Request) {
				if calls.Add(1) > 1 {
					select {
					case started <- struct{}{}:
					case <-request.Context().Done():
						return
					}
					select {
					case status := <-finish:
						if status != http.StatusOK {
							response.WriteHeader(status)
							return
						}
					case <-request.Context().Done():
						return
					}
				}
				writeGenerationStream(response, "<html><svg>pelican</svg></html>")
			})
			attempts := 1
			if path == "retry-three" {
				attempts = 4
				autoSettingsAPI(t, scenario.first, `,"auto_pelican_retry_count":3`)
			}
			run := func(index, start, end, status int) runView {
				t.Helper()
				scenario.tick(t, start-1)
				if calls.Load() != int32(1+index*attempts) {
					t.Fatal("started before due")
				}
				scenario.tick(t, start)
				for attempt := range attempts {
					select {
					case <-started:
					case <-time.After(5 * time.Second):
						t.Fatalf("task %d attempt %d not started", index+1, attempt+1)
					}
					scenario.expect(t, "running", 2-index, 0)
					if attempt == attempts-1 {
						scenario.tick(t, end)
					}
					finish <- status
				}
				if status == http.StatusOK {
					return waitPelicanOutcome(t, scenario.first, index+2, "success", "recovery")
				}
				return waitPelicanWorks(t, scenario.second, index+2, "error")
			}
			run(0, 30, 32, 502)
			scenario.expect(t, "backoff", 2, 37)
			if path == "second-success" {
				work := run(1, 37, 38, 200)
				scenario.tick(t, 40)
				if err := scenario.second.saveDetectionJudgment(work.ID, "fail"); err != nil {
					t.Fatal(err)
				}
				scenario.expect(t, "waiting", 1, 100)
				last := run(2, 100, 101, 200)
				scenario.expect(t, "review", 0, 0)
				if err := scenario.first.saveDetectionJudgment(last.ID, "pass"); err != nil {
					t.Fatal(err)
				}
				scenario.expect(t, "", 0, 0)
				routes, err := scenario.second.listResponsesRoutes()
				if err != nil || routes[0].SelectedGroupID != scenario.target.GroupID || routes[0].QualityStatus != "pass" {
					t.Fatalf("passed channel not restored: %v", err)
				}
			} else {
				run(1, 37, 39, 502)
				scenario.expect(t, "backoff", 1, 54)
				last := run(2, 54, 56, 502)
				scenario.expect(t, "exhausted", 0, 0)
				page, err := scenario.first.notificationFeed(0, 0, "exceptions")
				if err != nil || len(page.Items) != 4 {
					t.Fatalf("expected 3 final failures and 1 exhaustion notice, got %d: %v", len(page.Items), err)
				}
				var exhausted int
				for _, item := range page.Items {
					if item.Event == "recovery_exhausted" && item.Run.ID == last.ID && item.Result == "error" && item.Link != "" {
						exhausted++
					}
				}
				if exhausted != 1 {
					t.Fatal("expected one exhaustion notice with the final failed work")
				}
			}
			scenario.tick(t, 500)
			if calls.Load() != int32(1+3*attempts) {
				t.Fatalf("unexpected automatic attempt count: %d", calls.Load()-1)
			}
		})
	}
}

func TestPelicanRecoveryQueueRecheckMySQL(t *testing.T) {
	for _, change := range []string{"switch", "freeze", "remove", "pass", "local-exit"} {
		t.Run(change, func(t *testing.T) {
			var calls atomic.Int32
			started, release := make(chan struct{}), make(chan struct{})
			scenario := newRecoveryScenario(t, func(response http.ResponseWriter, request *http.Request) {
				if calls.Add(1) == 2 {
					close(started)
					select {
					case <-release:
					case <-request.Context().Done():
					}
					response.WriteHeader(502)
					return
				}
				writeGenerationStream(response, "<html><svg>pelican</svg></html>")
			})
			if _, err := scenario.first.startDetectionRun(scenario.target); err != nil {
				t.Fatal(err)
			}
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("manual blocker not started")
			}
			scenario.tick(t, 30)
			scenario.tick(t, 65)
			scenario.expect(t, "waiting", 3, 30)
			queue := func(want int) {
				t.Helper()
				state, err := scenario.second.state()
				if err != nil || len(state.(benchmarkState).PelicanDemands) != want {
					t.Fatalf("expected %d pending recovery demands: %v", want, err)
				}
			}
			queue(1)
			switch change {
			case "local-exit":
				resume := blockPelicanExit(t, scenario.database, scenario.first, scenario.target)
				blockPelicanExit(t, scenario.database, scenario.second, scenario.target)
				close(release)
				for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
					state, err := scenario.second.state()
					if err != nil || time.Now().After(deadline) {
						t.Fatalf("manual detection did not finish: %v", err)
					}
					if state.(benchmarkState).Runs[0].Status == "error" {
						break
					}
				}
				scenario.tick(t, 70)
				queue(1)
				resume()
				scenario.tick(t, 71)
				waitPelicanWorks(t, scenario.second, 3, "success")
				scenario.expect(t, "review", 2, 0)
				return
			case "switch":
				autoSettingsAPI(t, scenario.second, `,"auto_pelican_recovery_enabled":false`)
				queue(0)
			case "freeze":
				freezeCodexRouteForTest(t, scenario.database, scenario.target.Model, scenario.target.GroupID)
			case "remove":
				if err := scenario.second.deleteResponsesRoute(scenario.target.Model); err != nil {
					t.Fatal(err)
				}
			case "pass":
				if err := scenario.second.saveDetectionJudgment(scenario.initial, "pass"); err != nil {
					t.Fatal(err)
				}
			}
			close(release)
			waitPelicanWorks(t, scenario.second, 2, "error")
			scenario.tick(t, 70)
			queue(0)
			if calls.Load() != 2 {
				t.Fatal("invalidated plan was still run")
			}
		})
	}
}

func TestPelicanRecoveryQuotaAfterRestartMySQL(t *testing.T) {
	var calls atomic.Int32
	scenario := newRecoveryScenario(t, func(response http.ResponseWriter, request *http.Request) {
		if calls.Add(1) > 1 {
			response.WriteHeader(504)
			return
		}
		writeGenerationStream(response, "<html><svg>pelican</svg></html>")
	})
	scenario.tick(t, 30)
	waitPelicanWorks(t, scenario.first, 2, "timeout")
	scenario.expect(t, "backoff", 2, 35)
	autoSettingsAPI(t, scenario.first, `,"auto_pelican_enabled":false,"auto_pelican_request_threshold":200`)
	scenario.first.close()
	scenario.second.close()
	scenario.first = secondRelayTestStore(t, scenario.database)
	scenario.second = secondRelayTestStore(t, scenario.database)
	scenario.tick(t, 40)
	scenario.expect(t, "backoff", 2, 35)
	waitPelicanWorks(t, scenario.first, 2, "timeout")
	autoSettingsAPI(t, scenario.first, combinedPelicanFields+`,"auto_pelican_recovery_enabled":false`)
	scenario.tick(t, 45)
	reviewBusinessRequest(t, scenario.first, scenario.target, 200)
	scenario.expect(t, "backoff", 2, 35)
	waitPelicanWorks(t, scenario.first, 2, "timeout")
	autoSettingsAPI(t, scenario.second, `,"auto_pelican_recovery_enabled":true`)
	scenario.tick(t, 45)
	waitPelicanWorks(t, scenario.first, 3, "timeout")
	scenario.expect(t, "backoff", 1, 60)
	scenario.tick(t, 60)
	waitPelicanWorks(t, scenario.first, 4, "timeout")
	scenario.expect(t, "exhausted", 0, 0)
	page, err := scenario.first.notificationFeed(0, 0, "exceptions")
	if err != nil || !slices.ContainsFunc(page.Items, func(item notification) bool {
		return item.Event == "recovery_exhausted" && item.Result == "timeout"
	}) {
		t.Fatalf("missing timeout notice: %v", err)
	}
	scenario.tick(t, 500)
	if calls.Load() != 4 {
		t.Fatalf("unexpected attempts after restart: %d", calls.Load())
	}
}
