package relaygauge

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPelicanChangedCooldownAfterFailedFirstUseMySQL(t *testing.T) {
	first, peer, _ := testNodePair(t)
	start := time.Date(2030, 1, 2, 8, 0, 0, 0, time.UTC)
	setPelicanTestClock(t, start, first, peer)
	target := pelicanTestTarget(t, first, func(response http.ResponseWriter, request *http.Request) {
		writeGenerationStream(response, stubPreview)
	})
	setCountThreshold(t, first, 2)
	reviewBusinessRequest(t, first, target, 400)
	work := waitPelicanWorks(t, peer, 1, "success")
	if err := peer.saveDetectionJudgment(work.ID, "pass"); err != nil {
		t.Fatal(err)
	}
	setPelicanTestClock(t, start.Add(5*time.Minute), first, peer)
	reviewBusinessRequest(t, peer, target, 200)
	autoSettingsAPI(t, first, `,"auto_pelican_cooldown_minutes":7`)
	setPelicanTestClock(t, start.Add(7*time.Minute), first, peer)
	reviewBusinessRequest(t, first, target, 400)
	waitPelicanWorks(t, peer, 1, "success")
	reviewBusinessRequest(t, peer, target, 200)
	if !slices.Equal(waitPelicanWorks(t, first, 2, "success").PelicanReasons, []string{"count"}) {
		t.Fatal("expected count trigger seven minutes after generation, not after saving settings")
	}
}

func TestPelicanMaximumSlowdownMySQL(t *testing.T) {
	first, peer, database := testNodePair(t)
	start := time.Date(2030, 1, 2, 8, 0, 0, 0, time.UTC)
	setPelicanTestClock(t, start, first, peer)
	target := pelicanTestTarget(t, first, func(response http.ResponseWriter, request *http.Request) {
		writeGenerationStream(response, stubPreview)
	})
	for count := 1; count <= 6; count++ {
		if _, err := first.startDetectionRun(target); err != nil {
			t.Fatal(err)
		}
		work := waitPelicanWorks(t, peer, count, "success")
		if err := peer.saveDetectionJudgment(work.ID, "pass"); err != nil {
			t.Fatal(err)
		}
	}
	autoSettingsAPI(t, first, `,"auto_pelican_enabled":true,"auto_pelican_request_threshold":4294967295`)
	if _, err := database.Exec(`UPDATE pelican_progress SET request_count=17179869178
		WHERE station_id=? AND group_id=? AND model=?`, target.StationID, target.GroupID, target.Model); err != nil {
		t.Fatal(err)
	}
	setPelicanTestClock(t, start.Add(15*time.Minute), first, peer)
	reviewBusinessRequest(t, peer, target, 200)
	waitPelicanWorks(t, first, 6, "success")
	reviewBusinessRequest(t, first, target, 200)
	if !slices.Equal(waitPelicanWorks(t, peer, 7, "success").PelicanReasons, []string{"count"}) {
		t.Fatal("expected one count trigger at 17,179,869,180 requests")
	}
}

func TestPelicanMergedSubscriptionsMySQL(t *testing.T) {
	received := make(chan string, 4)
	mockRecoveryGeneration(t, func(response http.ResponseWriter, request *http.Request) {
		switch {
		case request.URL.String() == robotURL:
			received <- robotText(t, request, true)
			fmt.Fprint(response, `{"code":0}`)
		case request.URL.Host == "merged.fixture.example":
			writeGenerationStream(response, stubPreview)
		default:
			t.Error("unexpected outbound request")
		}
	})
	first, second, _ := testNodePair(t)
	target := recoveryRelay(t, first, "https://merged.fixture.example", "merged", qualityModel)
	setPelicanTestRoutes(t, first, target)
	setCountThreshold(t, first, 1)
	start := time.Date(2030, 1, 2, 9, 0, 0, 0, time.UTC)
	setPelicanTestClock(t, start, first, second)
	admin := robotAdmin(t, first)
	admin(robotPath, robotConfig, 200)
	for _, channel := range []string{"feishu", "browser"} {
		admin(subscriptionsPath, fmt.Sprintf(`{"channel":%q,"enabled":true,"events":["count"]}`, channel), 200)
	}
	if _, err := first.startDetectionRun(target); err != nil {
		t.Fatal(err)
	}
	work := waitPelicanWorks(t, second, 1, "success")
	if err := second.saveDetectionJudgment(work.ID, "pass"); err != nil {
		t.Fatal(err)
	}
	reminderUse(t, second, start.Add(time.Minute), target, "in-cooldown")
	due := start.Add(2 * time.Hour)
	setPelicanTestClock(t, due, first, second)
	if err := first.pelicanChannelSelected(target); err != nil {
		t.Fatal(err)
	}
	waitPelicanWorks(t, second, 2, "success")
	var cursor int64
	for _, round := range []int{1, 2} {
		page, err := second.desktopNotifications(cursor)
		if err != nil || len(page.Items) != 1 || page.Items[0].Event != "count" || page.Items[0].Round != round {
			t.Fatalf("missing count subscription round %d: %+v %v", round, page, err)
		}
		cursor = page.Cursor
		if text := nextRobotText(t, received); !strings.Contains(text, "触发原因：请求量达标") || !strings.HasSuffix(text, fmt.Sprintf("#notification=%d", cursor)) {
			t.Fatalf("robot did not match count round %d", round)
		}
		if round == 1 {
			reminderUse(t, second, due.Add(time.Minute), target, "after-merged")
			if err := first.processReviewReminders(due.Add(15 * time.Minute)); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestPelicanReviewAndRestoreMySQL(t *testing.T) {
	var generations, forwarded atomic.Int32
	received := make(chan string, 12)
	mockRecoveryGeneration(t, func(response http.ResponseWriter, request *http.Request) {
		switch {
		case request.URL.String() == robotURL && request.Method == http.MethodPost:
			received <- robotText(t, request, true)
			fmt.Fprint(response, `{"code":0}`)
		case request.URL.Host == "primary.fixture.example":
			generations.Add(1)
			writeGenerationStream(response, stubPreview)
		default:
			t.Error("unexpected outbound request")
		}
	})
	first, peer, _ := testNodePair(t)
	target := recoveryRelay(t, first, "https://primary.fixture.example", "primary", qualityModel)
	setPelicanTestRoutes(t, first, target)
	setCountThreshold(t, first, 200)
	plan := recoveryScenario{first: first, second: peer, start: time.Date(2030, 1, 2, 9, 1, 0, 0, time.UTC)}
	plan.tick(t, 0)
	admin := robotAdmin(t, first)
	admin(robotPath, robotConfig, 200)
	admin(subscriptionsPath, robotSubscription, 200)
	admin(subscriptionsPath, `{"channel":"browser","enabled":true,"events":["first","quality_paused","recovery"]}`, 200)
	observer, reviewer := newHandler(first, false), newHandler(peer, false)
	watch := &http.Cookie{Name: sessionCookie, Value: observer.createSession()}
	judge := &http.Cookie{Name: sessionCookie, Value: reviewer.createSession()}
	post := qualityRelay(t, first, func(host string) {
		if host != "primary" {
			t.Error("unexpected selected channel")
		}
		forwarded.Add(1)
	})
	var cursor int64
	poll := func() desktopPage {
		t.Helper()
		path := fmt.Sprintf("/api/notifications/browser?after=%d", cursor)
		result := callWeb(observer, httptest.NewRequest(http.MethodGet, path, nil), watch)
		var page desktopPage
		if result.Code != 200 || json.Unmarshal(result.Body.Bytes(), &page) != nil {
			t.Fatal("desktop poll failed")
		}
		return page
	}
	delivered := func(work runView, event string, round int) {
		t.Helper()
		text := nextRobotText(t, received)
		items := reminderFeed(t, peer, cursor)
		page := poll()
		if len(items) != 1 || items[0].Run.ID != work.ID || items[0].Event != event || items[0].Round != round ||
			len(page.Items) != 1 || page.Items[0].ID != items[0].ID || page.Items[0].Round != round || page.Items[0].Event != event ||
			!strings.HasSuffix(text, "https://workspace.example.test"+items[0].Link) {
			t.Fatalf("expected one matching workbench, desktop and robot event for %s round %d", event, round)
		}
		cursor = page.Cursor
	}
	review := func(work runView, judgment string) {
		t.Helper()
		request := newWebJSON(fmt.Sprintf("/api/runs/%d/judgment", work.ID), fmt.Sprintf(`{"judgment":%q}`, judgment))
		if result := callWeb(reviewer, request, judge); result.Code != 200 {
			t.Fatalf("review returned HTTP %d", result.Code)
		}
		if page, err := first.notificationFeed(0, 0, "pending"); err != nil || len(page.Items) != 0 {
			t.Fatal("reviewed work remained pending on the other entry")
		}
	}
	if code := pelicanBusinessRequest(first, target, true, func() int { return 200 }); code != 200 {
		t.Fatalf("first business request returned HTTP %d", code)
	}
	work := waitPelicanWorks(t, peer, 1, "success")
	delivered(work, "first", 1)
	reminderUse(t, peer, plan.start.Add(time.Minute), target, "active")
	plan.tick(t, 15)
	if err := first.processReviewReminders(time.Time{}); err != nil {
		t.Fatal(err)
	}
	delivered(work, "first", 2)
	review(work, "fail")
	if post().Code != 503 || post().Code != 503 || forwarded.Load() != 0 {
		t.Fatal("failed work must pause forwarding")
	}
	delivered(work, "quality_paused", 1)
	plan.expect(t, "waiting", 3, 45)
	plan.tick(t, 45)
	recovered := waitPelicanWorks(t, first, 2, "success")
	delivered(recovered, "recovery", 1)
	plan.expect(t, "review", 2, 0)
	qualityOverrideRequest(t, peer, target, http.MethodPost, "15", 200)
	if post().Code != 200 {
		t.Fatal("temporary release did not restore forwarding")
	}
	plan.expect(t, "review", 2, 0)
	reminderUse(t, first, plan.start.Add(46*time.Minute), target, "active-after-recovery")
	review(recovered, "pass")
	plan.tick(t, 61)
	plan.expect(t, "", 0, 0)
	if err := first.processReviewReminders(time.Time{}); err != nil {
		t.Fatal(err)
	}
	if post().Code != 200 || forwarded.Load() != 2 || generations.Load() != 2 {
		t.Fatal("passed route did not resume independently of the expired override")
	}
	if len(reminderFeed(t, first, cursor)) != 0 || len(poll().Items) != 0 || len(received) != 0 {
		t.Fatal("unexpected reminder after review on the other entry")
	}
}
