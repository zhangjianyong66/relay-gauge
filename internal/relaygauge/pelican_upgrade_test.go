package relaygauge

import (
	"bytes"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestPelicanPendingWorkPrecisionMySQL(t *testing.T) {
	entry, db := openRelayTestStore(t)
	first := robotWork(t, entry, 1, "manual", "success")
	second := robotWork(t, entry, 1, "manual", "success")
	for _, scenario := range []struct {
		name, firstTime, secondTime string
		want                        int64
	}{
		{"second-boundary", "2026-12-21T09:00:00+01:00", "2026-12-21T07:59:59.999999999Z", first},
		{"nanoseconds", "2026-12-21T08:00:00.100000001Z", "2026-12-21T08:00:00.1Z", first},
		{"equal-instants", "2026-12-21T08:00:00.1Z", "2026-12-21T03:00:00.100-05:00", second},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			if _, err := db.Exec(`UPDATE runs SET created_at=IF(id=?, ?, ?) WHERE id IN (?, ?)`,
				first, scenario.firstTime, scenario.secondTime, first, second); err != nil {
				t.Fatal(err)
			}
			page, err := entry.notificationFeed(0, 0, "pending")
			if err != nil || len(page.Items) != 1 {
				t.Fatalf("expected one pending work, got %d: %v", len(page.Items), err)
			}
			if got := page.Items[0].Run.ID; got != scenario.want {
				t.Fatalf("pending run %d, want %d", got, scenario.want)
			}
		})
	}
}

func TestPelicanUpgradeHistoryOnlyMySQL(t *testing.T) {
	for _, zone := range []string{"+00:00", "+08:00"} {
		for _, binding := range []string{"prepared", "interpolated"} {
			t.Run(zone+"/"+binding, func(t *testing.T) {
				t.Setenv("RELAYGAUGE_TEST_INTERPOLATE", map[string]string{"prepared": "0", "interpolated": "1"}[binding])
				testPelicanHistoryUpgrade(t, zone)
			})
		}
	}
}

func testPelicanHistoryUpgrade(t *testing.T, zone string) {
	db := newTestDatabaseInZone(t, zone)
	var actualZone string
	if err := db.QueryRow("SELECT @@session.time_zone").Scan(&actualZone); err != nil || actualZone != zone {
		t.Fatalf("session time zone %q, want %q: %v", actualZone, zone, err)
	}
	key := bytes.Repeat([]byte{73}, 32)
	identity := enrollTestDatabase(t, db, key)
	for _, statement := range []string{
		`CREATE TABLE runs(id BIGINT AUTO_INCREMENT PRIMARY KEY, station_id BIGINT, station_name TEXT, base_url TEXT,
		model TEXT, created_at VARCHAR(32), status ENUM('running','success','error'), error TEXT, html LONGTEXT)`,
		`CREATE TABLE run_groups(run_id BIGINT PRIMARY KEY, group_id BIGINT, group_name TEXT, multiplier DECIMAL(18,8))`,
		`CREATE TABLE run_detection(run_id BIGINT PRIMARY KEY, judgment ENUM('pass','fail'), timed_out BOOLEAN DEFAULT FALSE)`,
		`INSERT INTO runs(station_id,model,created_at,status,html) VALUES
		(1,'gpt-5','2026-12-21T09:00:00+01:00','success','<svg/>'),
		(1,'gpt-5','2026-12-21T07:59:59.999999999Z','success','<svg/>'),
		(1,'gpt-5','unknown','success','<svg/>')`,
		`INSERT INTO run_groups(run_id,group_id) VALUES (1,2),(2,2),(3,2)`,
		`INSERT INTO run_detection(run_id,judgment) VALUES (3,'fail')`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	entry, err := startTestStore(t, db, identity, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(entry.close)
	if qualityAdmin(t, entry, "", 200) != "notify_only" {
		t.Fatal("history-only upgrade applied strict policy")
	}
	var last int64
	var plans int
	if err := db.QueryRow(`SELECT last_success_ms,(SELECT COUNT(*) FROM pelican_recovery_plans) FROM pelican_progress
		WHERE station_id=1 AND group_id=2 AND model='gpt-5'`).Scan(&last, &plans); err != nil {
		t.Fatal(err)
	}
	if last != time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC).UnixMilli() || plans != 0 {
		t.Fatalf("last success %d, recovery plans %d", last, plans)
	}
	page, err := entry.notificationFeed(0, 0, "pending")
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("expected one pending historical work, got %d: %v", len(page.Items), err)
	}
	if got := page.Items[0].Run.ID; got != 1 {
		t.Fatalf("pending historical work %d, want 1", got)
	}
	if err := entry.saveNotificationSubscription("browser", notificationSubscription{true, []string{"manual", "first"}}); err != nil {
		t.Fatal(err)
	}
	if desktop, err := entry.desktopNotifications(0); err != nil || len(desktop.Items) != 0 {
		t.Fatalf("historical work produced a desktop alert: %v", err)
	}
}

func TestPelicanUpgradeMySQL(t *testing.T) {
	for _, legacy := range []struct {
		mode                     string
		enabled                  bool
		threshold, retries, want int
	}{
		{"time", false, 17, 4, 200},
		{"requests", true, 200, 0, 200},
		{"requests", true, 211, 1, 211},
	} {
		t.Run(fmt.Sprintf("%s-%d", legacy.mode, legacy.threshold), func(t *testing.T) {
			seed, db := openRelayTestStore(t)
			var calls atomic.Int32
			target := pelicanTestTarget(t, seed, func(response http.ResponseWriter, request *http.Request) {
				calls.Add(1)
				writeGenerationStream(response, "<html><svg>pelican</svg></html>")
			})
			amount := "0.29"
			record := countBusinessRecord("legacy-request", target)
			record.CostAmount, record.CostUnit = &amount, "USD"
			if err := seed.recordCodexRequest(record); err != nil {
				t.Fatal(err)
			}
			seed.close()
			exec := func(statement string, args ...any) {
				t.Helper()
				if _, err := db.Exec(statement, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec(`DELETE FROM codex_quality_settings`)
			exec(`UPDATE auto_pelican_settings SET enabled=?, interval_minutes=45, next_check_ms=1`, legacy.enabled)
			exec(`UPDATE auto_pelican_request_settings SET mode=?,request_threshold=?,request_count=190,retry_count=?`, legacy.mode, legacy.threshold, legacy.retries)
			exec(`CREATE TABLE IF NOT EXISTS auto_pelican_counted_requests (id BIGINT AUTO_INCREMENT PRIMARY KEY,request_id VARCHAR(80) NOT NULL)`)
			exec(`INSERT INTO auto_pelican_counted_requests(request_id) VALUES ('legacy-request')`)
			exec(`INSERT INTO auto_pelican_targets(station_id,group_id,model,instance_id) VALUES (?,?,'gpt-5','')`, target.StationID, target.GroupID)
			at := time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC)
			var judged, pending int64
			for index := range 5 {
				work := insertReviewableWork(t, db, target.StationID, target.GroupID, "direct")
				created := at.Add(time.Duration(index-3) * time.Minute)
				if legacy.enabled && index == 3 {
					created = at.Add(-time.Minute)
					exec(`INSERT INTO run_generation_metrics(run_id,started_at_ms,duration_ms,character_count,failure_kind) VALUES (?,?,60000,45,'')`, work, created.UnixMilli())
				}
				exec(`UPDATE runs SET created_at=?,model='gpt-5' WHERE id=?`, created.Format(time.RFC3339), work)
				if index < 3 {
					judged = work
					exec(`INSERT INTO run_detection(run_id,judgment) VALUES (?,'pass')`, work)
				} else if index == 4 {
					exec(`UPDATE runs SET status='error',html=NULL WHERE id=?`, work)
				} else {
					pending = work
					if legacy.enabled {
						exec(`INSERT INTO workspace_notifications(kind,source_id,outcome) VALUES ('detection',?,'success')`, work)
					}
				}
			}
			identity := readTestTarget(t, db)
			entries := make([]*store, 2)
			var startup sync.WaitGroup
			for index, node := range []string{"first", "second"} {
				entry, err := connectStore(t.Context(), db, bytes.Repeat([]byte{73}, 32))
				if err != nil {
					t.Fatal(err)
				}
				entry.nodeID = node
				if err := entry.verifyDatabase(t.Context(), identity); err != nil {
					t.Fatal(err)
				}
				if _, err := entry.conn.ExecContext(t.Context(), fmt.Sprintf("SET timestamp = %d", at.Add(time.Hour).Unix())); err != nil {
					t.Fatal(err)
				}
				entries[index] = entry
			}
			for _, entry := range entries {
				startup.Go(func() {
					if err := entry.start(t.Context(), identity.Database); err != nil {
						t.Error(err)
						return
					}
					t.Cleanup(entry.close)
				})
			}
			startup.Wait()
			if t.Failed() {
				return
			}
			first, second := entries[0], entries[1]
			var discarded int
			if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM auto_pelican_counted_requests) + (SELECT COUNT(*) FROM pelican_backoffs)
				+ (SELECT request_count FROM auto_pelican_request_settings WHERE id=1) + (SELECT SUM(request_count) FROM pelican_progress)`).Scan(&discarded); err != nil || discarded != 0 {
				t.Fatalf("unexpected old counts or backoff: %d, %v", discarded, err)
			}
			for _, entry := range entries {
				settings, err := entry.workspaceSettings()
				if err != nil || settings.Enabled != legacy.enabled || int(settings.RequestThreshold) != legacy.want || settings.RetryCount != legacy.retries || settings.ValidityMinutes != 120 || settings.CooldownMinutes != 15 || !settings.PassSlowdown || !settings.PendingLimit || !settings.RecoveryEnabled {
					t.Fatalf("unexpected migrated settings: threshold %d retries %d: %v", settings.RequestThreshold, settings.RetryCount, err)
				}
				if policy := qualityAdminSettings(t, entry, "", 200); policy.Policy != "notify_only" || !policy.NeedsConfirmation {
					t.Fatal("upgrade changed quality routing or lost the confirmation prompt")
				}
				requests, err := entry.listCodexRequests()
				if err != nil || len(requests) != 1 || requests[0].CostAmount == nil || *requests[0].CostAmount != amount {
					t.Fatalf("lost business cost: %v", err)
				}
				page, err := entry.notificationFeed(0, 0, "pending")
				if err != nil || len(page.Items) != 1 {
					t.Fatalf("lost pending work: %v", err)
				}
				waitPelicanWorks(t, entry, 5, "error")
				state, err := entry.state()
				if err != nil {
					t.Fatal(err)
				}
				if !slices.ContainsFunc(state.(benchmarkState).DetectionConclusions, func(conclusion detectionConclusion) bool {
					return conclusion.detectionTarget == target && conclusion.Pending && conclusion.LatestWorkID == pending && conclusion.JudgedRunID != nil && *conclusion.JudgedRunID == judged && conclusion.Judgment != nil && *conclusion.Judgment == "pass"
				}) {
					t.Fatal("lost historical review or pending work")
				}
			}
			if !legacy.enabled {
				autoSettingsAPI(t, first, `,"auto_pelican_enabled":true`)
			}
			checkSlowdown := legacy.threshold == 211
			if checkSlowdown {
				autoSettingsAPI(t, first, `,"auto_pelican_pending_limit":false,"auto_pelican_request_threshold":1`)
			}
			setPelicanTestClock(t, at.Add(70*time.Minute), entries...)
			if pelicanBusinessRequest(second, target, true, func() int { return 200 }) != 200 {
				t.Fatal("business failed")
			}
			waitPelicanWorks(t, first, 5, "error")
			qualityAdmin(t, first, "strict", 200)
			first.close()
			second.close()
			restarted := secondRelayTestStore(t, db)
			if policy := qualityAdminSettings(t, restarted, "", 200); policy.Policy != "strict" || policy.NeedsConfirmation {
				t.Fatal("repeated migration reset policy")
			}
			setPelicanTestClock(t, at.Add(119*time.Minute), restarted)
			if pelicanBusinessRequest(restarted, target, true, func() int { return 200 }) != 200 {
				t.Fatal("business failed before expiry")
			}
			if checkSlowdown {
				work := waitPelicanWorks(t, restarted, 6, "success")
				if !slices.Equal(work.PelicanReasons, []string{"count"}) || calls.Load() != 1 {
					t.Fatalf("expected second success to meet doubled threshold, got %v", work.PelicanReasons)
				}
				return
			}
			waitPelicanWorks(t, restarted, 5, "error")
			setPelicanTestClock(t, at.Add(120*time.Minute), restarted)
			if pelicanBusinessRequest(restarted, target, true, func() int { return 200 }) != 200 {
				t.Fatal("business failed at expiry")
			}
			work := waitPelicanWorks(t, restarted, 6, "success")
			if !slices.Equal(work.PelicanReasons, []string{"expired"}) || calls.Load() != 1 {
				t.Fatalf("expected one expiry, got %v and %d calls", work.PelicanReasons, calls.Load())
			}
		})
	}
}
