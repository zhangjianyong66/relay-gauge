package relaygauge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"relaygauge/internal/responses"
)

func TestGroupRankingsHTTPRequiresSessionAndValidPeriod(t *testing.T) {
	handler := newHandler(nil, false)
	session := handler.createSession()
	for _, tc := range []struct {
		path    string
		session string
		status  int
	}{
		{"/api/group-rankings", "", http.StatusUnauthorized},
		{"/api/group-rankings/requests?station_id=1&group_id=1", "", http.StatusUnauthorized},
		{"/api/group-rankings?period=90d", session, http.StatusBadRequest},
		{"/api/group-rankings?passed_only=true&exclude_failed=true", session, http.StatusBadRequest},
		{"/api/group-rankings/requests?station_id=1&group_id=1&exclude_failed=invalid", session, http.StatusBadRequest},
		{"/api/group-rankings?period=7d", session, http.StatusServiceUnavailable},
	} {
		request := httptest.NewRequest(http.MethodGet, tc.path, nil)
		if tc.session != "" {
			request.AddCookie(&http.Cookie{Name: sessionCookie, Value: tc.session})
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != tc.status {
			t.Errorf("GET %s = %d, want %d: %s", tc.path, response.Code, tc.status, response.Body)
		}
	}
}

func TestGroupRankingsMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	s, db := openRelayTestStore(t)
	t.Run("reads beside the work connection", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		done := make(chan error, 1)
		s.connMu.Lock()
		defer s.connMu.Unlock()
		go func() {
			_, err := s.listGroupRankings(ctx, time.Time{}, "", false)
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("rankings waited for the work connection")
		}
		cancel()
		if _, err := s.listGroupRankings(ctx, time.Time{}, "", false); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled request returned %v", err)
		}
	})

	handler := newTestHandler(t, s, "ranking-test", false)
	session := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	getJSON := func(t *testing.T, query string, result any) {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, "/api/group-rankings"+query, nil)
		request.AddCookie(session)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", query, response.Code, response.Body)
		}
		if err := json.Unmarshal(response.Body.Bytes(), result); err != nil {
			t.Fatal(err)
		}
	}
	get := func(t *testing.T, query string) groupRankings {
		t.Helper()
		var result groupRankings
		getJSON(t, query, &result)
		return result
	}
	if empty := get(t, ""); len(empty.Groups) != 0 || empty.Groups == nil || len(empty.Models) != 0 || empty.Models == nil {
		t.Fatalf("empty response = %+v, want two empty arrays", empty)
	}

	const (
		gpt     = "gpt-5"
		mini    = "gpt-5-mini"
		legacy  = "gpt-99-fixture"
		cached  = "gpt-5.4"
		dollars = "USD"
	)
	importGroup := func(name string, multiplier float64, models ...string) (int64, int64) {
		t.Helper()
		url := "https://" + name + ".fixture.example"
		connection, err := s.saveRelayConnection(relayConnection{
			Provider: "newapi", PanelURL: url, BaseURL: url + "/v1", Name: name, AccountID: "42", Session: []byte("{}"),
		})
		if err != nil {
			t.Fatal(err)
		}
		group, err := s.saveRelayGroup(t.Context(), relayGroupInput{
			ConnectionID: connection.ID, Revision: connection.Revision, RemoteID: name, RemoteKeyID: name + "-id",
			Name: name, Model: models[0], Models: models, APIKey: name + "-secret", Multiplier: multiplier, StableID: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		var stationID int64
		if err := db.QueryRow("SELECT station_id FROM station_groups WHERE id = ?", group.ID).Scan(&stationID); err != nil {
			t.Fatal(err)
		}
		return group.ID, stationID
	}
	alpha, alphaStation := importGroup("alpha", 0.2, gpt, mini, cached)
	beta, betaStation := importGroup("beta", 0.8, gpt)
	free, freeStation := importGroup("free", 0, gpt)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("UPDATE station_groups SET multiplier = 4 WHERE id = ?", alpha)
	unavailable, _ := importGroup("unavailable", 0.5, gpt)
	exec("UPDATE relay_group_bindings SET unavailable = 1 WHERE group_id = ?", unavailable)
	// An imported station may also have active groups without an upstream quote.
	addGroup := func(stationID int64, name string, active bool) int64 {
		t.Helper()
		result, err := db.Exec(`INSERT INTO station_groups (station_id, position, name, model, multiplier, active)
			VALUES (?, 1, ?, ?, 1, ?)`, stationID, name, gpt, active)
		if err != nil {
			t.Fatal(err)
		}
		id, err := result.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	unknown := addGroup(betaStation, "unknown", true)
	unquoted := addGroup(betaStation, "unquoted", true)
	remoteHash := relayIdentity("unquoted")
	// The earlier binding schema recorded a configured group multiplier without its source.
	exec(`INSERT INTO relay_group_bindings (group_id, connection_id, remote_id, remote_hash, remote_key_id, stable_id)
		SELECT ?, id, 'unquoted', ?, 'unquoted-key', 1 FROM relay_connections WHERE station_id = ?`,
		unquoted, remoteHash[:], betaStation)
	addGroup(betaStation, "inactive", false)
	if _, err := s.saveStationGroups(StationInput{Name: "unimported", BaseURL: "https://unimported.fixture.example/v1", Model: gpt, APIKey: "test-key"}); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	record := func(id, model string, stationID, groupID int64, days int, input, output *int64, amount, unit string) {
		t.Helper()
		started := now.AddDate(0, 0, -days)
		entry := responses.RequestRecord{
			ID: id, Protocol: "responses", Model: model, StationID: stationID, StationName: "station at request time",
			GroupID: groupID, GroupName: "group at request time", StartedAt: started,
			FinishedAt: started.Add(time.Second), Status: "success",
			InputTokens: input, OutputTokens: output, CachedTokens: input, CostUnit: unit,
		}
		if amount != "" {
			entry.CostAmount = &amount
		}
		if err := s.recordCodexRequest(entry); err != nil {
			t.Fatal(err)
		}
	}
	var zero, gptInput, gptOutput, miniOutput int64 = 0, 800_000, 100_000, 500_000
	record("paid", gpt, alphaStation, alpha, 1, &gptInput, &gptOutput, "3", dollars) // $2 standard, including all cached input.
	record("zero", gpt, alphaStation, alpha, 1, &zero, &gptOutput, "0.00", dollars)  // $1 standard.
	record("mini", mini, alphaStation, alpha, 1, &zero, &miniOutput, "0.4", dollars) // $1 standard.
	record("missing-amount", gpt, alphaStation, alpha, 1, &gptInput, &gptOutput, "", dollars)
	record("missing-unit", gpt, alphaStation, alpha, 1, &gptInput, &gptOutput, "300", "")
	record("missing-usage", gpt, alphaStation, alpha, 1, nil, &gptOutput, "300", dollars)
	record("zero-standard", gpt, alphaStation, alpha, 1, &zero, &zero, "300", dollars)
	record("unknown-price", legacy, alphaStation, alpha, 1, &gptInput, &gptOutput, "300", dollars)
	record("other-currency", gpt, betaStation, beta, 1, &gptInput, &gptOutput, "300", "CNY")
	record("old", gpt, betaStation, beta, 20, &zero, &gptOutput, "0.1", dollars)
	record("oldest", mini, betaStation, beta, 60, &zero, &miniOutput, "0", dollars)
	record("unmatched", gpt, 0, 0, 1, &gptInput, &gptOutput, "300", dollars)
	record("wrong-station", gpt, betaStation, alpha, 1, &gptInput, &gptOutput, "300", dollars)
	addMatchedBill := func(id, amount, standard string) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO codex_relay_request_costs (request_id, currency, standard_amount, estimate_recorded)
			VALUES (?, 'USD', ?, 1)`, id, standard); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO codex_relay_billing (request_id, status, attempt, next_at, provider, raw_amount, raw_unit, amount, currency)
			VALUES (?, 'matched', 1, UTC_TIMESTAMP(6), 'newapi', ?, 'quota', ?, 'USD')`, id, amount, amount); err != nil {
			t.Fatal(err)
		}
	}
	addMatchedBill("paid", "3", "2")
	addMatchedBill("zero", "0.00", "1")
	addMatchedBill("mini", "0.4", "1")
	for index := 0; index < 101; index++ {
		exec(`INSERT INTO codex_relay_requests (id, model, group_id, group_name, started_at, status)
			VALUES (?, ?, ?, 'old name', ?, 'success')`, "legacy-"+strconv.Itoa(index), gpt, alpha, now.AddDate(0, 0, -60))
	}

	// $2 standard with $1.10 cache-adjusted usage, plus two $1 output-only requests.
	exec(`UPDATE codex_relay_request_costs SET input_price_per_million='1.25',
        output_price_per_million=IF(request_id='mini','2','10')`)
	exec(`INSERT INTO codex_cache_estimates(request_id,basis,calculated_at)
        VALUES('paid','{"version":2,"cached_price":"0.125","quote":"0"}',UTC_TIMESTAMP(6))`)
	type wantGroup struct {
		id             int64
		total, samples int64
		estimated      float64
	}
	freeGroup := wantGroup{id: free, estimated: 0}
	unknownGroup := wantGroup{id: unknown}
	unquotedGroup := wantGroup{id: unquoted}
	for _, tc := range []struct {
		name  string
		query string
		want  []wantGroup
	}{
		{
			"default week", "",
			[]wantGroup{freeGroup, {alpha, 8, 3, 0.18902439024390244}, {id: beta, total: 1}, unknownGroup, unquotedGroup},
		},
		{
			"selected model", "?period=7d&model=gpt-5",
			[]wantGroup{freeGroup, {alpha, 6, 2, 0.18421052631578946}, {id: beta, total: 1}, unknownGroup, unquotedGroup},
		},
		{
			"selected model reorders groups", "?period=7d&model=gpt-5-mini",
			[]wantGroup{freeGroup, {alpha, 1, 1, 0.2}, {id: beta, total: 0}, unknownGroup, unquotedGroup},
		},
		{
			"month extends history", "?period=30d",
			[]wantGroup{freeGroup, {alpha, 8, 3, 0.18902439024390244}, {id: beta, total: 2}, unknownGroup, unquotedGroup},
		},
		{
			"all history includes legacy requests", "?period=all",
			[]wantGroup{freeGroup, {alpha, 109, 3, 0.18902439024390244}, {id: beta, total: 3}, unknownGroup, unquotedGroup},
		},
		{
			"reported zero without a matched bill is excluded", "?period=all&model=gpt-5-mini",
			[]wantGroup{freeGroup, {alpha, 1, 1, 0.2}, {id: beta, total: 1}, unknownGroup, unquotedGroup},
		},
		{
			"exact model ID and preserved quote", "?period=all&model=GPT-5",
			[]wantGroup{freeGroup, {alpha, 0, 0, 0}, {id: beta, total: 0}, unknownGroup, unquotedGroup},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := get(t, tc.query)
			if !slices.Equal(got.Models, []string{gpt, mini, cached, legacy}) {
				t.Fatalf("models = %v", got.Models)
			}
			if slices.ContainsFunc(got.Groups, func(item groupRanking) bool { return item.GroupID == unavailable }) {
				t.Errorf("unavailable group appeared in ranking: %+v", got.Groups)
			}
			if len(got.Groups) != len(tc.want) {
				t.Fatalf("groups = %+v, want %d rows", got.Groups, len(tc.want))
			}
			for index, want := range tc.want {
				got := got.Groups[index]
				if got.GroupID != want.id || got.Total != want.total || got.Comparable != 0 || got.Matched != 0 {
					t.Errorf("row %d = %+v, want %+v", index, got, want)
				}
				quote, quoted := map[int64]float64{alpha: 0.2, beta: 0.8, free: 0}[want.id]
				if quoted != (got.DeclaredMultiplier != nil) || quoted && *got.DeclaredMultiplier != quote {
					t.Errorf("row %d has an incorrect declared multiplier: %+v", index, got)
				}
				hasHistory := want.samples > 0
				if got.ActualMultiplier != nil {
					t.Errorf("row %d has an incorrect historical multiplier: %+v", index, got)
				}
				if got.EstimatedCount != want.samples || (!hasHistory && (got.Multiplier != nil || got.Source != "unknown")) ||
					(hasHistory && (got.Source != "estimated" || got.Multiplier == nil || math.Abs(*got.Multiplier-want.estimated) > 1e-12)) {
					t.Errorf("unexpected estimate: %+v, want %+v", got, want)
				}
				if want.id == unknown && (got.GroupName != "unknown" || got.StationID != betaStation || got.StationName != "beta") {
					t.Errorf("unbound group = %+v", got)
				}
				if want.id == unquoted && (got.GroupName != "unquoted" || got.StationID != betaStation || got.StationName != "beta") {
					t.Errorf("older imported group without a station quote = %+v", got)
				}
			}
		})
	}

	// The two reported amounts would overflow if summed as float64 before division.
	record("large-first", gpt, betaStation, beta, 1, &zero, &gptOutput, "1e308", dollars)
	record("large-second", gpt, betaStation, beta, 1, &zero, &gptOutput, "1e308", dollars)
	var one int64 = 1
	record("unrepresentable-listed", gpt, freeStation, free, 1, &zero, &one, "1e308", dollars)
	record("unrepresentable-unknown", gpt, betaStation, unquoted, 1, &zero, &one, "1e308", dollars)
	t.Run("current quote reprices unbilled usage and late bills never replace estimates", func(t *testing.T) {
		exec(`INSERT INTO codex_relay_request_costs(request_id,currency,standard_amount,input_price_per_million,output_price_per_million,estimate_recorded)
            VALUES ('old','USD','1','1.25','10',1)`)
		defer exec("DELETE FROM codex_relay_request_costs WHERE request_id='old'")
		defer exec("UPDATE relay_group_quotes SET multiplier=0.8 WHERE group_id=?", beta)
		check := func(want float64) {
			t.Helper()
			rankings := get(t, "?period=30d&model=gpt-5")
			var first groupRanking
			for _, candidate := range rankings.Groups {
				if candidate.GroupID == beta {
					first = candidate
					break
				}
			}
			if first.GroupID != beta || first.EstimatedCount != 1 || first.Matched != 0 || first.Multiplier == nil || math.Abs(*first.Multiplier-want) > 1e-12 {
				t.Fatalf("expected beta at %v, got %+v; all=%+v", want, first, rankings.Groups)
			}
		}
		exec("UPDATE relay_group_quotes SET multiplier=0.04 WHERE group_id=?", beta)
		check(0.04)
		exec("UPDATE relay_group_quotes SET multiplier=0.035 WHERE group_id=?", beta)
		check(0.035)
		exec(`INSERT INTO codex_relay_billing (request_id,status,attempt,next_at,provider,amount,currency)
            VALUES ('old','matched',1,UTC_TIMESTAMP(6),'newapi','9','USD')`)
		defer exec("DELETE FROM codex_relay_billing WHERE request_id='old'")
		check(0.035)
		exec("UPDATE relay_group_quotes SET multiplier=0 WHERE group_id=?", beta)
		check(0)
	})

	t.Run("large amounts preserve a finite multiplier and sample counts", func(t *testing.T) {
		rankings := get(t, "?period=7d&model=gpt-5")
		got := make(map[int64]groupRanking, len(rankings.Groups))
		for _, group := range rankings.Groups {
			got[group.GroupID] = group
		}
		history := got[beta]
		if history.Source != "unknown" || history.Total != 3 || history.Matched != 0 || history.Comparable != 0 || history.Multiplier != nil {
			t.Errorf("large upstream reports unexpectedly affected estimates: %+v", history)
		}
		listed := got[free]
		if listed.Source != "unknown" || listed.Total != 1 || listed.Comparable != 0 || listed.Multiplier != nil {
			t.Errorf("unrepresentable ratio with a quote = %+v", listed)
		}
		unknown := got[unquoted]
		if unknown.Source != "unknown" || unknown.Total != 1 || unknown.Comparable != 0 || unknown.Multiplier != nil {
			t.Errorf("unrepresentable ratio without a quote = %+v", unknown)
		}
	})

	t.Run("metric samples are independent of cost availability and honor model and time", func(t *testing.T) {
		groupID, stationID := importGroup("metrics", 0.9, gpt, mini)
		ptr := func(value int64) *int64 { return &value }
		for _, sample := range []struct {
			id, model, status     string
			station               int64
			days                  int
			firstByte, duration   time.Duration
			input, output, cached *int64
		}{
			{"metrics-without-cost", gpt, "success", stationID, 1, 125 * time.Millisecond, time.Second, ptr(100), ptr(10), ptr(50)},
			{"metrics-without-cache", gpt, "success", stationID, 1, 250 * time.Millisecond, 3 * time.Second, ptr(200), ptr(30), nil},
			{"metrics-failed", gpt, "error", stationID, 1, 0, time.Second, nil, nil, nil},
			{"metrics-canceled", gpt, "disconnected", stationID, 1, 500 * time.Millisecond, 2 * time.Second, ptr(100), ptr(0), ptr(50)},
			{"metrics-canceled-before-first-byte", gpt, "disconnected", stationID, 1, 0, time.Second, nil, nil, nil},
			{"metrics-old", gpt, "success", stationID, 20, 0, 5 * time.Second, ptr(900), ptr(10), ptr(900)},
			{"metrics-other-model", mini, "success", stationID, 1, 0, 2 * time.Second, ptr(100), ptr(40), ptr(0)},
			{"metrics-other-station", gpt, "success", betaStation, 1, 0, 9 * time.Second, ptr(100), ptr(900), ptr(90)},
		} {
			start := now.AddDate(0, 0, -sample.days)
			entry := responses.RequestRecord{
				ID: sample.id, Protocol: "chat_completions", Model: sample.model, StationID: sample.station,
				GroupID: groupID, StartedAt: start, FinishedAt: start.Add(sample.duration), Status: sample.status,
				InputTokens: sample.input, OutputTokens: sample.output, CachedTokens: sample.cached,
			}
			if sample.firstByte != 0 {
				entry.FirstByteAt = start.Add(sample.firstByte)
			}
			if err := s.recordCodexRequest(entry); err != nil {
				t.Fatal(err)
			}
		}
		type rankingMetrics struct {
			groupRanking
			SuccessRate  *float64 `json:"success_rate"`
			FirstByte    *float64 `json:"avg_first_byte_ms"`
			Duration     *float64 `json:"avg_duration_ms"`
			Speed        *float64 `json:"output_tps"`
			CacheRate    *float64 `json:"cache_rate"`
			CacheSamples int64    `json:"cache_samples"`
		}
		for _, tc := range []struct {
			query                                      string
			total, cached                              int64
			success, firstByte, duration, speed, cache float64
		}{
			{"?model=gpt-5&period=7d", 5, 2, 2.0 / 3, 875.0 / 3, 2000, 40.0 / 6, 50.0 / 300},
			{"?model=gpt-5&period=30d", 6, 3, 0.75, 875.0 / 3, 3000, 50.0 / 11, 950.0 / 1200},
			{"?model=gpt-5-mini&period=7d", 1, 1, 1, 0, 2000, 20, 0},
		} {
			var result struct {
				Groups []rankingMetrics `json:"groups"`
			}
			getJSON(t, tc.query, &result)
			index := slices.IndexFunc(result.Groups, func(group rankingMetrics) bool { return group.GroupID == groupID })
			if index < 0 {
				t.Fatalf("%s: missing metrics group", tc.query)
			}
			group := result.Groups[index]
			if group.Total != tc.total || group.CacheSamples != tc.cached || group.Comparable != 0 || group.Source != "unknown" {
				t.Errorf("%s: unexpected sample coverage: %+v", tc.query, group)
			}
			for _, metric := range []struct {
				name   string
				actual *float64
				want   float64
			}{
				{"success", group.SuccessRate, tc.success}, {"complete duration", group.Duration, tc.duration},
				{"output speed", group.Speed, tc.speed}, {"cache", group.CacheRate, tc.cache},
			} {
				if metric.actual == nil || math.Abs(*metric.actual-metric.want) > 1e-9 {
					t.Errorf("%s: %s = %v, want %g", tc.query, metric.name, metric.actual, metric.want)
				}
			}
			if tc.firstByte == 0 && group.FirstByte != nil || tc.firstByte != 0 && (group.FirstByte == nil || math.Abs(*group.FirstByte-tc.firstByte) > 1e-9) {
				t.Errorf("%s: unexpected average first-byte time: %v", tc.query, group.FirstByte)
			}
		}
	})

	t.Run("request detail uses the ranking model, period, and station snapshot including legacy requests", func(t *testing.T) {
		rankingPath := "/api/group-rankings?period=7d&model=gpt-5"
		call := func(path string) *httptest.ResponseRecorder {
			request := httptest.NewRequest(http.MethodGet, path, nil)
			request.AddCookie(session)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			return response
		}
		var ranking struct {
			From string `json:"from"`
		}
		if response := call(rankingPath); response.Code != http.StatusOK {
			t.Fatalf("loading rankings: %d %s", response.Code, response.Body)
		} else if err := json.Unmarshal(response.Body.Bytes(), &ranking); err != nil {
			t.Fatal(err)
		}
		if _, err := time.Parse(time.RFC3339Nano, ranking.From); err != nil {
			t.Fatalf("ranking did not return its lower bound: %v", err)
		}
		exec(`INSERT INTO codex_relay_requests (id, model, group_id, group_name, started_at, status)
			VALUES ('legacy-within-period', ?, ?, 'old name', ?, 'success')`, gpt, alpha, now.AddDate(0, 0, -1))

		query := url.Values{
			"station_id": {strconv.FormatInt(alphaStation, 10)},
			"group_id":   {strconv.FormatInt(alpha, 10)},
			"model":      {gpt},
			"from":       {ranking.From},
		}
		path := "/api/group-rankings/requests?" + query.Encode()
		response := call(path)
		if response.Code != http.StatusOK {
			t.Fatalf("loading ranking requests: %d %s", response.Code, response.Body)
		}
		var items codexChannelRequestsResult
		if err := json.Unmarshal(response.Body.Bytes(), &items); err != nil {
			t.Fatal(err)
		}
		ids := make([]string, 0, len(items.Requests))
		for _, item := range items.Requests {
			ids = append(ids, item.ID)
			if item.ID == "legacy-within-period" && item.StationID != nil {
				t.Errorf("legacy request should preserve its missing station snapshot: %+v", item)
			}
		}
		slices.Sort(ids)
		want := []string{"legacy-within-period", "missing-amount", "missing-unit", "missing-usage", "paid", "zero", "zero-standard"}
		if !slices.Equal(ids, want) || items.HasMore {
			t.Errorf("ranking request IDs = %v, want %v", ids, want)
		}
		query.Del("station_id")
		if response := call("/api/group-rankings/requests?" + query.Encode()); response.Code != http.StatusBadRequest {
			t.Errorf("missing station returned %d: %s", response.Code, response.Body)
		}
	})

	t.Run("passing models define the same ranking and paginated samples", func(t *testing.T) {
		work := func(stationID, groupID int64, model, createdAt string) int64 {
			t.Helper()
			result, err := db.Exec(`INSERT INTO runs (station_id, station_name, base_url, model, created_at, status, html)
				VALUES (?, 'fixture', 'https://fixture.example', ?, ?, 'success', '<svg/>')`, stationID, model, createdAt)
			if err != nil {
				t.Fatal(err)
			}
			id, err := result.LastInsertId()
			if err != nil {
				t.Fatal(err)
			}
			exec("INSERT INTO run_groups (run_id, group_id, group_name) VALUES (?, ?, 'fixture')", id, groupID)
			return id
		}
		judge := func(id int64, judgment string) {
			t.Helper()
			request := newWebJSON(fmt.Sprintf("/api/runs/%d/judgment", id), fmt.Sprintf(`{"judgment":%q}`, judgment))
			if response := callWeb(handler, request, session); response.Code != http.StatusOK {
				t.Fatalf("judge work: %d %s", response.Code, response.Body)
			}
		}
		oldGPT := work(alphaStation, alpha, gpt, "2026-01-01T10:00:00+09:00")
		judge(oldGPT, "fail")
		judge(work(alphaStation, alpha, gpt, "2026-01-01T02:00:00Z"), "pass")
		pending := work(alphaStation, alpha, gpt, "2026-01-01T11:00:00+08:00")
		judge(work(alphaStation, alpha, mini, "2026-01-01T12:00:00Z"), "pass")
		judge(work(alphaStation, alpha, cached, "2026-01-01T01:00:00Z"), "fail")
		judge(work(betaStation, beta, cached, "2026-01-01T02:00:00Z"), "pass")
		record("failed-model-cost", cached, alphaStation, alpha, 1, &gptInput, &gptOutput, "20", dollars)
		if err := s.recordCodexRequest(responses.RequestRecord{
			ID: "failed-model-error", Protocol: "responses", Model: cached, StationID: alphaStation,
			GroupID: alpha, StartedAt: now, FinishedAt: now.Add(time.Second), Status: "error",
		}); err != nil {
			t.Fatal(err)
		}

		getAlpha := func(query string) groupRanking {
			t.Helper()
			result := get(t, query)
			for _, group := range result.Groups {
				if group.GroupID == alpha {
					return group
				}
			}
			t.Fatalf("GET %s: missing alpha: %+v", query, result.Groups)
			return groupRanking{}
		}
		candidate := getAlpha("?period=all&model=gpt-5&passed_only=true")
		if candidate.ActualMultiplier != nil ||
			candidate.DeclaredMultiplier == nil || *candidate.DeclaredMultiplier != 0.2 ||
			candidate.Total < 101 || candidate.EstimatedCount != 2 {
			t.Fatalf("all-history routing candidate = %+v", candidate)
		}
		all := getAlpha("?period=7d")
		filtered := getAlpha("?period=7d&passed_only=true")
		if all.Total-filtered.Total != 3 || all.EstimatedCount != 3 || filtered.EstimatedCount != 3 ||
			filtered.Multiplier == nil || math.Abs(*filtered.Multiplier-0.18902439024390244) > 1e-12 ||
			filtered.CacheSamples != 3 || all.CacheSamples != 5 ||
			filtered.SuccessRate == nil || *filtered.SuccessRate != 1 || all.SuccessRate == nil || *all.SuccessRate >= 1 {
			t.Fatalf("unfiltered and passing samples = %+v and %+v", all, filtered)
		}
		if groups := get(t, "?period=7d&model=gpt-5.4&passed_only=true").Groups; len(groups) != 1 || groups[0].GroupID != beta {
			t.Fatalf("rankings for a model passed only at beta = %+v", groups)
		}
		t.Run("latest group judgment controls visibility while failed model requests stay excluded", func(t *testing.T) {
			hidden, hiddenStation := importGroup("failedonly", 0.3, cached)
			judge(work(hiddenStation, hidden, cached, "2026-01-01T03:00:00Z"), "fail")
			has := func(groups []groupRanking, id int64) bool {
				return slices.ContainsFunc(groups, func(g groupRanking) bool { return g.GroupID == id })
			}
			mixed, mixedStation := importGroup("mixed", 0.4, cached, mini)
			judge(work(mixedStation, mixed, cached, "2026-01-01T03:00:00Z"), "fail")
			judge(work(mixedStation, mixed, mini, "2026-01-01T04:00:00Z"), "pass")
			pendingGroup, pendingStation := importGroup("pending", 0.5, cached)
			judge(work(pendingStation, pendingGroup, cached, "2026-01-01T03:00:00Z"), "fail")
			work(pendingStation, pendingGroup, mini, "2026-01-02T03:00:00Z")
			record("older-unjudged", legacy, hiddenStation, hidden, 20, nil, nil, "", dollars)
			record("recent-failed", cached, hiddenStation, hidden, 1, nil, nil, "", dollars)
			ranked := get(t, "?period=7d&exclude_failed=true")
			if !has(ranked.Groups, mixed) || has(ranked.Groups, pendingGroup) {
				t.Fatal("the latest group judgment should decide visibility, even when another model is unjudged")
			}
			month := get(t, "?period=30d&exclude_failed=true")
			if has(month.Groups, hidden) {
				t.Fatal("a latest failed judgment should hide the group even when unjudged historical requests exist")
			}
			var history codexChannelRequestsResult
			getJSON(t, fmt.Sprintf("/requests?station_id=%d&group_id=%d&from=%s&exclude_failed=true", hiddenStation, hidden, url.QueryEscape(month.From)), &history)
			if len(history.Requests) != 1 || history.Requests[0].ID != "older-unjudged" {
				t.Fatal("expected only the older unjudged request")
			}
			if routes := get(t, "?period=all&model=gpt-5-mini&passed_only=true").Groups; len(routes) != 2 || !has(routes, alpha) || !has(routes, mixed) {
				t.Fatal("only groups with a passing judgment for the selected model should become route candidates")
			}
			if has(ranked.Groups, hidden) || !has(ranked.Groups, alpha) || !has(ranked.Groups, mixed) || has(ranked.Groups, pendingGroup) || !has(ranked.Groups, free) || getAlpha("?period=7d&exclude_failed=true").Total != all.Total-2 {
				t.Fatalf("unexpected mixed-model filter: %+v", ranked.Groups)
			}
			selected := get(t, "?period=30d&model=gpt-5.4&exclude_failed=true").Groups
			if !has(selected, alpha) || has(selected, hidden) || !has(selected, mixed) || !has(selected, beta) || !has(selected, free) {
				t.Fatalf("single model: %+v", selected)
			}
			query := url.Values{"station_id": {strconv.FormatInt(alphaStation, 10)}, "group_id": {strconv.FormatInt(alpha, 10)}, "from": {ranked.From}, "exclude_failed": {"true"}}
			for _, model := range []string{"", gpt, legacy, cached} {
				query.Set("model", model)
				var page codexChannelRequestsResult
				getJSON(t, "/requests?"+query.Encode(), &page)
				want := int64(0)
				if model != cached {
					want = getAlpha("?period=7d&exclude_failed=true&model=" + model).Total
					if want == 0 {
						t.Fatalf("missing fixture %q", model)
					}
				}
				if int64(len(page.Requests)) != want || slices.ContainsFunc(page.Requests, func(r codexRelayRequestView) bool { return r.Model == cached }) {
					t.Errorf("%q: detail count %d want %d without failures", model, len(page.Requests), want)
				}
			}
			query.Del("model")
			query.Del("from")
			seen := map[string]bool{}
			for {
				var page codexChannelRequestsResult
				getJSON(t, "/requests?"+query.Encode(), &page)
				for _, item := range page.Requests {
					if seen[item.ID] || item.Model == cached {
						t.Fatalf("unexpected request in pagination: %s", item.ID)
					}
					seen[item.ID] = true
				}
				if !page.HasMore {
					break
				}
				last := page.Requests[len(page.Requests)-1]
				query.Set("before_time", last.StartedAt)
				query.Set("before_id", last.ID)
			}
			if len(seen) <= codexChannelPageSize || !seen["unknown-price"] || int64(len(seen)) != getAlpha("?period=all&exclude_failed=true").Total {
				t.Fatalf("filtered pagination returned %d requests", len(seen))
			}
		})
		query := url.Values{
			"station_id":  {strconv.FormatInt(alphaStation, 10)},
			"group_id":    {strconv.FormatInt(alpha, 10)},
			"passed_only": {"true"},
		}
		readPage := func() codexChannelRequestsResult {
			t.Helper()
			var result codexChannelRequestsResult
			getJSON(t, "/requests?"+query.Encode(), &result)
			for _, item := range result.Requests {
				if item.Model != gpt && item.Model != mini {
					t.Errorf("passing request page included %s (%s)", item.ID, item.Model)
				}
			}
			return result
		}
		firstPage := readPage()
		if !firstPage.HasMore || len(firstPage.Requests) != codexChannelPageSize {
			t.Fatalf("first passing page has %d rows, has more %t", len(firstPage.Requests), firstPage.HasMore)
		}
		last := firstPage.Requests[len(firstPage.Requests)-1]
		query.Set("before_time", last.StartedAt)
		query.Set("before_id", last.ID)
		secondPage := readPage()
		if secondPage.HasMore || len(firstPage.Requests)+len(secondPage.Requests) != int(getAlpha("?period=all&passed_only=true").Total) {
			t.Errorf("second passing page has %d rows, has more %t", len(secondPage.Requests), secondPage.HasMore)
		}
		query.Del("before_time")
		query.Del("before_id")
		judge(pending, "fail")
		judge(oldGPT, "pass")
		updated := getAlpha("?period=7d&passed_only=true")
		if updated.Total != 1 || updated.EstimatedCount != 1 || updated.Multiplier == nil ||
			math.Abs(*updated.Multiplier-0.2) > 1e-12 {
			t.Errorf("ranking after latest model judgment changed = %+v", updated)
		}
		if page := readPage(); page.HasMore || len(page.Requests) != 1 || page.Requests[0].Model != mini {
			t.Errorf("request page after latest model judgment changed = %+v", page)
		}
	})
	if os.Getenv("RELAYGAUGE_TEST_PARALLEL_DB") == "1" {
		rankingMigration(t, db, "install")
		if _, err := db.Exec("UPDATE group_ranking_meta SET serving=1"); err != nil {
			t.Fatal(err)
		}
		drainRanking(t, db)
		exec("UPDATE codex_relay_billing SET amount='99' WHERE request_id='paid'")
		var pendingBills int
		if err := db.QueryRow("SELECT COUNT(*) FROM (" + rankingPendingSQL + ") p").Scan(&pendingBills); err != nil || pendingBills != 0 {
			t.Fatalf("historical bill triggered ranking work: %d, %v", pendingBills, err)
		}
		for _, model := range []string{"", gpt, cached, legacy} {
			for _, since := range []time.Time{now.AddDate(0, 0, -7), now.AddDate(0, 0, -30), {}} {
				compareRankingFiltered(t, db, since, model, false, true)
			}
		}
		for _, passed := range []bool{true, false} {
			for _, m := range []string{"", "gpt-5"} {
				compareRanking(t, db, time.Time{}, m, passed)
				compareRanking(t, db, time.Now().UTC().Add(-7*24*time.Hour), m, passed)
			}
		}
	}
}

func TestGroupRankingsUseMatchedBillingTotalsMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	s, db := openRelayTestStore(t)
	baseURL := "https://billing-ranking.fixture.example"
	connection, err := s.saveRelayConnection(relayConnection{
		Provider: "newapi", PanelURL: baseURL, BaseURL: baseURL + "/v1", Name: "billing-ranking", AccountID: "42", Session: []byte("{}"),
	})
	if err != nil {
		t.Fatal(err)
	}
	group, err := s.saveRelayGroup(t.Context(), relayGroupInput{
		ConnectionID: connection.ID, Revision: connection.Revision, RemoteID: "rank", RemoteKeyID: "rank-key",
		Name: "rank", Model: "gpt-5.4", Models: []string{"gpt-5.4"}, APIKey: "rank-secret", Multiplier: 0.8, StableID: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	var stationID int64
	if err := db.QueryRow("SELECT station_id FROM station_groups WHERE id = ?", group.ID).Scan(&stationID); err != nil {
		t.Fatal(err)
	}
	var input, output int64 = 100_000, 10_000
	started := time.Now().UTC().Add(-time.Minute)
	record := func(id, amount string) {
		t.Helper()
		item := responses.RequestRecord{ID: id, Protocol: "responses", Model: "gpt-5.4", StationID: stationID,
			StationName: "billing-ranking", GroupID: group.ID, GroupName: "rank", StartedAt: started,
			FinishedAt: started.Add(time.Second), Status: "success", InputTokens: &input, OutputTokens: &output,
		}
		if amount != "" {
			item.CostAmount, item.CostUnit = &amount, "USD"
		}
		if err := s.recordCodexRequest(item); err != nil {
			t.Fatal(err)
		}
	}
	addBill := func(id, status, amount, currency, standard string) {
		t.Helper()
		if standard != "" {
			if _, err := db.Exec(`INSERT INTO codex_relay_request_costs (request_id, currency, standard_amount, estimate_recorded)
				VALUES (?, 'USD', ?, 1)`, id, standard); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := db.Exec(`INSERT INTO codex_relay_billing (request_id, status, reason, attempt, next_at, provider, raw_amount, raw_unit, amount, currency)
			VALUES (?, ?, NULL, 1, UTC_TIMESTAMP(6), 'newapi', ?, 'quota', NULLIF(?, ''), NULLIF(?, ''))`,
			id, status, amount, amount, currency); err != nil {
			t.Fatal(err)
		}
	}
	record("bill-paid", "0.20")
	addBill("bill-paid", "matched", "0.20", "USD", "0.4")
	record("bill-zero", "0.99")
	addBill("bill-zero", "matched", "0", "USD", "0.4")
	record("bill-quota-only", "0.01")
	addBill("bill-quota-only", "matched", "", "", "0.4")
	record("upstream-only", "5.00")
	if _, err := db.Exec(`INSERT INTO codex_relay_requests (id, model, group_id, group_name, started_at, finished_at, status)
		VALUES ('old-billing', 'gpt-5.4', ?, 'old', ?, ?, 'success')`, group.ID, started.Add(-24*time.Hour), started.Add(-24*time.Hour+time.Second)); err != nil {
		t.Fatal(err)
	}

	result, err := s.listGroupRankings(t.Context(), time.Time{}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, got := range result.Groups {
		if got.GroupID != group.ID {
			continue
		}
		if got.Total != 5 || got.Matched != 0 || got.Comparable != 0 || got.ActualMultiplier != nil || got.EstimatedCount != 0 || got.Source != "unknown" || got.Multiplier != nil {
			t.Fatalf("ranking should ignore old bills and response amounts: %+v", got)
		}
		return
	}
	t.Fatal("ranking omitted billing group")
}
