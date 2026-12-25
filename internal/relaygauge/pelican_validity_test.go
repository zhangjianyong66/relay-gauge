package relaygauge

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/responses"
)

const combinedPelicanFields = `,"auto_pelican_enabled":true,"auto_pelican_request_threshold":200`

func pelicanTestTarget(t *testing.T, entry *store, generate http.HandlerFunc) detectionTarget {
	t.Helper()
	upstream := httptest.NewServer(generate)
	t.Cleanup(upstream.Close)
	saved, err := entry.saveStation(StationInput{Name: "sample", BaseURL: upstream.URL, Model: "gpt-5", APIKey: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	target := detectionTarget{StationID: station.ID, GroupID: station.Groups[0].ID, Model: "gpt-5"}
	setPelicanTestRoutes(t, entry, target)
	return target
}

func pelicanBusinessRequest(entry *store, target detectionTarget, cli bool, respond func() int) int {
	proxy := responses.NewProxy(func(string) error { return nil }, func(string, string) (responses.Upstream, error) {
		return responses.Upstream{StationID: target.StationID, GroupID: target.GroupID, BaseURL: "https://fixture.example/v1", APIKey: "fixture"}, nil
	}, relayTestTransport(func(request *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: respond(), Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"status":"completed","output":[]}`)), Request: request}, nil
	}))
	proxy.SetRecorder(entry.recordCodexRequest)
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"`+target.Model+`"}`))
	request.Header.Set("Authorization", "Bearer "+rand.Text())
	if cli {
		request.Header.Set("Originator", "codex_exec")
		request.Header.Set("User-Agent", "codex_exec/fixture")
	}
	response := httptest.NewRecorder()
	proxy.ServeHTTP(response, request)
	return response.Code
}

func TestPelicanFirstUseParallelMySQL(t *testing.T) {
	entry, _ := openRelayTestStore(t)
	start := time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC)
	setPelicanTestClock(t, start, entry)
	autoSettingsAPI(t, entry, combinedPelicanFields)
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var calls atomic.Int32
	target := pelicanTestTarget(t, entry, func(response http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		started <- struct{}{}
		select {
		case <-release:
			writeGenerationStream(response, "<html><svg>pelican</svg></html>")
		case <-request.Context().Done():
		}
	})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	if code := pelicanBusinessRequest(entry, target, false, func() int { return 200 }); code != 200 {
		t.Fatalf("non-CLI response %d", code)
	}
	state, err := entry.state()
	if err != nil || len(state.(benchmarkState).PelicanDemands)+len(state.(benchmarkState).Runs) != 0 {
		t.Fatalf("non-CLI request triggered detection: %v", err)
	}
	for _, status := range []int{400, 200} {
		finished := make(chan int, 1)
		go func() {
			finished <- pelicanBusinessRequest(entry, target, true, func() int {
				if status == 400 {
					select {
					case <-started:
					case <-time.After(4 * time.Second):
						return 503
					}
				}
				return status
			})
		}()
		select {
		case got := <-finished:
			if got != status {
				t.Fatalf("business status %d, want %d with generation already started", got, status)
			}
		case <-time.After(6 * time.Second):
			t.Fatal("business blocked on generation")
		}
	}
	setPelicanTestClock(t, start.Add(10*time.Minute), entry)
	resume()
	first := waitPelicanWorks(t, entry, 1, "success")
	if calls.Load() != 1 || !slices.Equal(first.PelicanReasons, []string{"first"}) || first.Judgment != nil {
		t.Fatal("expected one first-use work pending review")
	}
	checkPending := func(work runView, reason string) {
		t.Helper()
		page, err := entry.notificationFeed(0, 0, "pending")
		if err != nil || len(page.Items) != 1 || page.Items[0].Run.ID != work.ID || page.Items[0].Event != reason {
			t.Fatalf("missing pending %s notification: %v", reason, err)
		}
	}
	checkPending(first, "first")
	setPelicanTestClock(t, start.Add(2*time.Hour), entry)
	if code := pelicanBusinessRequest(entry, target, true, func() int { return 200 }); code != 200 {
		t.Fatalf("request before review returned %d", code)
	}
	waitPelicanWorks(t, entry, 1, "success")
	autoSettingsAPI(t, entry, `,"auto_pelican_validity_minutes":110`)
	waitPelicanWorks(t, entry, 1, "success")
	if code := pelicanBusinessRequest(entry, target, true, func() int { return 200 }); code != 200 {
		t.Fatalf("request at updated expiry returned %d", code)
	}
	expired := waitPelicanWorks(t, entry, 2, "success")
	if !slices.Equal(expired.PelicanReasons, []string{"expired"}) {
		t.Fatal("changed validity should use the original completion time")
	}
	checkPending(expired, "expired")
}

func TestPelicanSelectionDuringManualTimeoutMySQL(t *testing.T) {
	entry, _ := openRelayTestStore(t)
	started := make(chan struct{})
	release := make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	var calls atomic.Int32
	target := pelicanTestTarget(t, entry, func(response http.ResponseWriter, request *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
			http.Error(response, "fixture timeout", http.StatusGatewayTimeout)
			return
		}
		writeGenerationStream(response, "<html><svg>pelican</svg></html>")
	})
	if _, err := entry.startDetectionRun(target); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("manual work not started")
	}
	autoSettingsAPI(t, entry, combinedPelicanFields)
	finished := make(chan int, 1)
	go func() { finished <- pelicanBusinessRequest(entry, target, true, func() int { return 200 }) }()
	select {
	case code := <-finished:
		if code != 200 {
			t.Fatalf("business response %d", code)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("business waited for the manual slot")
	}
	state, err := entry.state()
	if err != nil || len(state.(benchmarkState).PelicanDemands) != 1 || calls.Load() != 1 {
		t.Fatalf("expected one pending demand while manual generation occupies the group: %v", err)
	}
	resume()
	work := waitPelicanWorks(t, entry, 2, "success")
	if !slices.Equal(work.PelicanReasons, []string{"first"}) || calls.Load() != 2 {
		t.Fatal("manual timeout must not satisfy first-use demand")
	}
}

func TestPelicanValiditySettingsMySQL(t *testing.T) {
	first, second, _ := testNodePair(t)
	check := func(entry *store, fields string, minutes float64) {
		t.Helper()
		saved := autoSettingsAPI(t, entry, fields)
		if saved["auto_pelican_validity_minutes"] != minutes || saved["auto_pelican_next_check_ms"] != nil {
			t.Fatalf("expected combined mode with %v-minute validity and no timer", minutes)
		}
	}
	check(first, combinedPelicanFields, 120)
	for _, minutes := range []int{5, 1440} {
		check(first, fmt.Sprintf(`,"auto_pelican_validity_minutes":%d,"auto_pelican_cooldown_minutes":5`, minutes), float64(minutes))
		check(second, `,"auto_pelican_retry_count":1`, float64(minutes))
	}
	handler := newHandler(second, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	for _, value := range []string{"4", "1441", "null", "5.5", `"120"`} {
		request := newWebJSON("/api/workspace-settings", `{"proxy_url":"","total_timeout_ms":600000,"idle_timeout_ms":120000,"auto_pelican_validity_minutes":`+value+`}`)
		if response := callWeb(handler, request, cookie); response.Code != http.StatusBadRequest {
			t.Fatalf("invalid validity %s: got %d", value, response.Code)
		}
	}
	check(first, "", 1440)
}

func setPelicanTestClock(t *testing.T, at time.Time, entries ...*store) {
	t.Helper()
	for _, entry := range entries {
		if err := entry.withConnection(func(ctx context.Context, conn *sql.Conn) error {
			_, err := conn.ExecContext(ctx, fmt.Sprintf("SET timestamp = %d", at.Unix()))
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func waitPelicanWorks(t *testing.T, entry *store, count int, status string) runView {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		state, err := entry.state()
		if err != nil {
			t.Fatal(err)
		}
		view := state.(benchmarkState)
		if len(view.Runs) == count && view.Runs[0].Status == status && len(view.PelicanDemands) == 0 {
			return view.Runs[0]
		}
		if len(view.Runs) > count || time.Now().After(deadline) {
			t.Fatalf("want %d works, newest %s; got %d runs, %d queued", count, status, len(view.Runs), len(view.PelicanDemands))
		}
	}
}

func TestPelicanIdleExpiryWaitsForFirstRequestAt1500MySQL(t *testing.T) {
	entry, _ := openRelayTestStore(t)
	day := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	setPelicanTestClock(t, day.Add(8*time.Hour), entry)
	autoSettingsAPI(t, entry, combinedPelicanFields)
	var calls atomic.Int32
	target := pelicanTestTarget(t, entry, func(response http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		writeGenerationStream(response, "<html><svg>pelican</svg></html>")
	})
	if _, err := entry.startDetectionRun(target); err != nil {
		t.Fatal(err)
	}
	morning := waitPelicanWorks(t, entry, 1, "success")
	for _, hour := range []time.Duration{10, 15} {
		setPelicanTestClock(t, day.Add(hour*time.Hour), entry)
		if err := entry.processAutoPelican(); err != nil {
			t.Fatal(err)
		}
		if work := waitPelicanWorks(t, entry, 1, "success"); work.ID != morning.ID || calls.Load() != 1 {
			t.Fatalf("%02d:00 without traffic: expected only the 08:00 generation", hour)
		}
	}
	if code := pelicanBusinessRequest(entry, target, true, func() int { return 200 }); code != 200 {
		t.Fatalf("first request at 15:00 returned %d", code)
	}
	expired := waitPelicanWorks(t, entry, 2, "success")
	if calls.Load() != 2 || !slices.Equal(expired.PelicanReasons, []string{"expired"}) {
		t.Fatal("first request at 15:00 should trigger exactly one expired generation")
	}
}

func TestPelicanRollingValidityMySQL(t *testing.T) {
	database := newTestDatabase(t)
	key := bytes.Repeat([]byte{73}, 32)
	identity := enrollTestDatabase(t, database, key)
	open := func(node string) *store {
		entry, err := startTestStoreOnNode(t, database, identity, key, node)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(entry.close)
		return entry
	}
	first := open("first")
	var calls atomic.Int32
	target := pelicanTestTarget(t, first, func(response http.ResponseWriter, request *http.Request) {
		if calls.Add(1) == 3 {
			response.WriteHeader(http.StatusBadGateway)
			return
		}
		writeGenerationStream(response, "<html><svg>pelican</svg></html>")
	})
	day := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	setPelicanTestClock(t, day.Add(-2*time.Minute), first)
	if _, err := first.startDetectionRun(target); err != nil {
		t.Fatal(err)
	}
	waitPelicanWorks(t, first, 1, "success")
	autoSettingsAPI(t, first, combinedPelicanFields)
	use := func(entry *store) {
		if code := pelicanBusinessRequest(entry, target, true, func() int { return 200 }); code != 200 {
			t.Errorf("business status %d", code)
		}
	}
	setPelicanTestClock(t, day.Add(2*time.Minute), first)
	use(first)
	waitPelicanWorks(t, first, 1, "success")
	setPelicanTestClock(t, day.Add(8*time.Hour), first)
	use(first)
	morning := waitPelicanWorks(t, first, 2, "success")
	if !slices.Equal(morning.PelicanReasons, []string{"expired"}) {
		t.Fatal("missing expiration reason")
	}
	first.close()
	first = open("first")
	setPelicanTestClock(t, day.Add(9*time.Hour), first)
	if err := first.saveDetectionJudgment(morning.ID, "pass"); err != nil {
		t.Fatal(err)
	}
	if _, err := first.startDetectionRun(target); err != nil {
		t.Fatal(err)
	}
	waitPelicanWorks(t, first, 3, "error")
	setPelicanTestClock(t, day.Add(10*time.Hour-time.Second), first)
	use(first)
	waitPelicanWorks(t, first, 3, "error")
	second := open("second")
	setPelicanTestClock(t, day.Add(10*time.Hour), first, second)
	var requests sync.WaitGroup
	for index := range 8 {
		entry := []*store{first, second}[index%2]
		requests.Go(func() { use(entry) })
	}
	requests.Wait()
	work := waitPelicanWorks(t, second, 4, "success")
	if !slices.Equal(work.PelicanReasons, []string{"expired"}) || calls.Load() != 4 {
		t.Fatal("simultaneous use should produce exactly one expired work")
	}
	afternoon := day.Add(15 * time.Hour)
	setPelicanTestClock(t, afternoon, first, second)
	if err := first.processAutoPelican(); err != nil {
		t.Fatal(err)
	}
	waitPelicanWorks(t, first, 4, "success")
	use(second)
	if !slices.Equal(waitPelicanWorks(t, first, 5, "success").PelicanReasons, []string{"expired"}) {
		t.Fatal("idle expiration must wait for the next business request")
	}
}
