package relaygauge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/proxysub"
	"relaygauge/internal/relaytransport"
)

func TestSiteEgressHTTPMySQL(t *testing.T) {
	s, peer, db := testNodePair(t)
	id := saveCodexFixtureGroup(t, s, "egress", "gpt-5.5")
	cs, err := s.listRelayConnections()
	if err != nil {
		t.Fatal(err)
	}
	c := cs[0]
	second, err := s.saveRelayGroup(t.Context(), relayGroupInput{ConnectionID: c.ID, Revision: c.Revision, RemoteID: "two", RemoteKeyID: "second-id", Name: "second", Model: "gpt-5.6-sol", Models: []string{"gpt-5.6-sol"}, APIKey: "second-secret", Multiplier: 1, StableID: true})
	if err != nil {
		t.Fatal(err)
	}
	for model, group := range map[string]int64{"gpt-5.5": id, "gpt-5.6-sol": second.ID} {
		saveCodexRoutePassingWork(t, s, db, group, model)
		if err := s.saveCodexModelRoute(model, group); err != nil {
			t.Fatal(err)
		}
	}
	key, _, err := s.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	var connects, public, models atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "CONNECT" || r.Host != "egress.fixture.example:443" {
			t.Errorf("unexpected proxy target %s %s", r.Method, r.Host)
		}
		connects.Add(1)
		w.WriteHeader(403)
	}))
	defer proxy.Close()
	v, err := s.createProxyEndpoint(proxyEndpointInput{Name: "controlled", URL: proxy.URL})
	if err != nil {
		t.Fatal(err)
	}
	node := v.Nodes[0].ID
	s.probes.transport = func(n *proxysub.Node) http.RoundTripper {
		return relayTestTransport(func(r *http.Request) (*http.Response, error) {
			if r.Method != "GET" || !r.Close || r.URL.Host != "egress.fixture.example" {
				t.Errorf("unexpected probe %s %s", r.Method, r.URL.Host)
			}
			status := 200
			switch r.Header.Get("Authorization") {
			case "":
				public.Add(1)
			case "Bearer egress-secret", "Bearer second-secret":
				models.Add(1)
				if r.URL.Path != "/v1/models" {
					t.Errorf("not catalog: %s", r.URL.Path)
				}
				if n == nil {
					time.Sleep(12 * time.Millisecond)
				}
				if r.Header.Get("Authorization") == "Bearer second-secret" && n == nil {
					status = 429
				}
			default:
				t.Error("wrong group credential")
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-5.5"}]}`))}, nil
		})
	}
	h := newHandler(s, false)
	h.sessions["test"] = time.Now().Add(time.Hour)
	call := func(path, body string, want int) string {
		t.Helper()
		method := "POST"
		if body == "" {
			method = "GET"
		}
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "test"})
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s got %d want %d: %s", path, w.Code, want, w.Body.String())
		}
		return w.Body.String()
	}
	config := func(mode, proxyID string, version int64) siteEgress {
		t.Helper()
		body := ""
		if mode != "" {
			body = fmt.Sprintf(`{"station_id":%d,"mode":%q,"proxy_node_id":%q,"config_version":%d}`, c.StationID, mode, proxyID, version)
		}
		raw := call("/api/site-egress", body, 200)
		if strings.Contains(raw, "secret") {
			t.Fatal("credential in status")
		}
		var view egressView
		if err := json.Unmarshal([]byte(raw), &view); err != nil || len(view.Sites) != 1 {
			t.Fatalf("bad view: %v", err)
		}
		return view.Sites[0]
	}
	if e := config("", "", 0); e.Current != "direct" || e.Mode != "direct" {
		t.Fatal("new site not direct")
	}
	fixed := config("fixed", node, 0)
	frozen, err := s.responsesUpstream(key, "gpt-5.5")
	if err != nil {
		t.Fatal(err)
	}
	direct := config("direct", "", fixed.Version)
	req, _ := http.NewRequest("GET", "https://egress.fixture.example/v1/models", nil)
	if _, err = frozen.Transport.RoundTrip(req); err == nil || connects.Load() != 1 {
		t.Fatal("in-flight transport was replaced")
	}
	auto := config("auto", "", direct.Version)
	for deadline := time.Now().Add(5 * time.Second); !auto.Chosen && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
		auto = config("", "", 0)
	}
	if auto.Current != node || !auto.Chosen || models.Load() != 12 || public.Load() != 6 || connects.Load() != 1 {
		t.Fatalf("auto=%+v, catalogs=%d, public=%d, proxy=%d", auto, models.Load(), public.Load(), connects.Load())
	}
	if auto.Probe.Status != "waiting" || auto.Probe.Phase != "已完成" || auto.Probe.StartedAt == 0 || auto.Probe.CompletedAt == 0 || auto.Probe.UpdatedAt == 0 {
		t.Fatalf("probe status=%+v", auto.Probe)
	}
	if !auto.Comparison.Comparable || auto.Comparison.Best != node || auto.Comparison.Current != "direct" || !auto.Comparison.Switched {
		t.Fatalf("comparison=%+v", auto.Comparison)
	}
	score := auto.Routes[node]
	if len(score.Groups) != 2 || score.Score != score.Groups[0].Score || !strings.Contains(score.Groups[1].Reason, "排除") {
		t.Fatalf("group scores: %+v", score)
	}
	if v, err := peer.egressView(); err != nil || v.Sites[0].Mode != "direct" || len(v.Sites[0].Routes) != 0 {
		t.Fatal("shared database leaked selection")
	}
	call("/v1/responses", `{"model":"gpt-5.5"}`, 502)
	call("/v1/chat/completions", `{"model":"gpt-5.6-sol"}`, 502)
	if connects.Load() != 3 {
		t.Fatal("generation retried or bypassed proxy")
	}
	if got := config("", "", 0); len(got.Routes[node].Failures) != 2 {
		t.Fatalf("expected two attributed failures: %+v", got.Routes[node])
	}
	call("/v1/responses", `{"model":"gpt-5.5"}`, 502)
	e := config("", "", 0)
	if e.Current != "direct" || e.Routes[node].Until == 0 {
		t.Fatal("did not select direct backup")
	}
	e = config("stop", "", e.Version)
	if e.Mode != "direct" || len(e.Routes) != 0 || len(e.History) == 0 {
		t.Fatal("stop did not pin last route and preserve history")
	}
}

func TestSiteEgressNoRouteMySQL(t *testing.T) {
	s, db := openRelayTestStore(t)
	id := saveCodexFixtureGroup(t, s, "unreachable", "gpt-5.5")
	saveCodexRoutePassingWork(t, s, db, id, "gpt-5.5")
	if err := s.saveCodexModelRoute("gpt-5.5", id); err != nil {
		t.Fatal(err)
	}
	key, _, err := s.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	h := newHandler(s, false)
	up, err := s.responsesUpstream(key, "gpt-5.5")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{}, 1)
	cancelled := make(chan struct{})
	s.probes.transport = func(*proxysub.Node) http.RoundTripper {
		return relayTestTransport(func(req *http.Request) (*http.Response, error) {
			started <- struct{}{}
			<-req.Context().Done()
			close(cancelled)
			return nil, context.Canceled
		})
	}
	if err := s.configureEgress(egressInput{StationID: up.StationID, Mode: "auto"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("no immediate probe")
	}
	var count int
	h.responses.SetTransportOverride(relayTestTransport(func(*http.Request) (*http.Response, error) { count++; return nil, errRelayAddress }))
	// A staged pause simulates the third confirmed failure without external traffic.
	for range 3 {
		s.observeTrip(trafficKey{station: up.StationID, version: 1}, egressSnapshot{}, &routeTrip{err: relaytransport.ErrUnavailable}, false, 0)
	}
	r := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"gpt-5.5"}`))
	r.Header.Set("Authorization", "Bearer "+key)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var payload struct {
		Error struct{ Code, Message string }
	}
	if count != 0 || w.Code != 503 || json.Unmarshal(w.Body.Bytes(), &payload) != nil ||
		payload.Error.Code != "relay_unavailable" || !strings.Contains(payload.Error.Message, "暂无可用代理路线") {
		t.Fatalf("blocked request forwarded %d, status %d, error %+v", count, w.Code, payload.Error)
	}
	if err := s.configureEgress(egressInput{StationID: up.StationID, Version: 1, Mode: "stop"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("stop did not cancel")
	}
	view, err := s.egressView()
	if err != nil || len(view.Sites) != 1 || view.Sites[0].Probe.Status != "cancelled" || view.Sites[0].Probe.Reason != "管理员停用探测" {
		t.Fatalf("cancelled probe status=%+v, err=%v", view.Sites, err)
	}
}

func TestSiteEgressSlowWindow(t *testing.T) {
	var w trafficWindow
	now := time.Unix(1_000_000, 0)
	for i, d := range []int{1000, 1000, 1000, 1000, 1000, 1500, 1500, 1500, 3000, 3000, 3000} {
		if w.add(now.Add(time.Duration(i)*time.Second), time.Duration(d)*time.Millisecond) != (i == 7) {
			t.Fatalf("trigger at %d", i)
		}
	}
	if w.add(now.Add(11*time.Minute), 5*time.Second) {
		t.Fatal("expired samples counted")
	}
}

func TestSiteEgressParallelGatesAndPriorities(t *testing.T) {
	var slots probeSlots
	for range 20 {
		if !slots.acquire(t.Context(), 1, 1) {
			t.Fatal("slot not granted")
		}
	}
	granted := make(chan int64, 4)
	for _, item := range []struct {
		id       int64
		priority int
	}{{1, 1}, {1, 1}, {2, 1}, {3, 0}} {
		go func() {
			if slots.acquire(t.Context(), item.id, item.priority) {
				granted <- item.id
			}
		}()
	}
	deadline := time.Now().Add(time.Second)
	for {
		slots.mu.Lock()
		n := len(slots.waiting)
		slots.mu.Unlock()
		if n == 4 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("did not queue above 20")
		}
		time.Sleep(time.Millisecond)
	}
	for _, want := range []int64{3, 1, 2, 1} {
		slots.release()
		select {
		case got := <-granted:
			if got != want {
				t.Fatalf("got %d want %d", got, want)
			}
		case <-time.After(time.Second):
			t.Fatal("slot leaked")
		}
	}
}

func TestSiteEgressFaultAttribution(t *testing.T) {
	for _, tc := range []struct {
		status int
		failed bool
	}{{401, false}, {429, false}, {400, false}, {503, true}} {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			var attempts atomic.Int32
			scheduler := probeScheduler{transport: func(n *proxysub.Node) http.RoundTripper {
				return relayTestTransport(func(r *http.Request) (*http.Response, error) {
					status := 200
					if n != nil && r.Header.Get("Authorization") != "" {
						attempts.Add(1)
						status = tc.status
					}
					return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(`{"data":[]}`))}, nil
				})
			}}
			j := &probeJob{ctx: t.Context(), current: "direct", inputs: probeInputs{base: "https://test.example/v1", nodes: map[string]*proxysub.Node{"direct": nil, "other": {Name: "alt"}}, groups: []probeGroup{{1, "a", "one", "https://test.example/v1"}, {2, "b", "two", "https://test.example/v1"}}}}
			out := scheduler.measure(j)
			_, counted := out.health["other"]
			if counted != tc.failed || out.routes["direct"].Score != 0 || !out.complete {
				t.Fatalf("incorrect attribution: %+v", out)
			}
			if tc.failed && attempts.Load() != 3 {
				t.Fatal("did not stop failed route")
			}
		})
	}
}
