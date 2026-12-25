package relaygauge

import (
	"bytes"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/dubiaspackage"
)

const fingerprintRunsAPI = "/api/model-fingerprint/runs"
const fingerprintControlAPI = "/api/model-fingerprint/package"

type fingerprintReply struct {
	question int
	count    int
	model    string
	scenario string
	started  chan struct{}
}

func (reply fingerprintReply) text() string {
	switch reply.scenario {
	case "ascending":
		return numberSequence(reply.count)
	case "oversized":
		return strings.Repeat("1 ", 65537)
	case "mixed":
		return "private-error-marker " + numberSequence(50)
	}
	random := rand.New(rand.NewPCG(265, uint64(reply.question)))
	var text strings.Builder
	for index := range reply.count {
		fmt.Fprintf(&text, "%d ", random.IntN(160)+1+195*(index%2))
	}
	return text.String()
}

type fingerprintUpstream struct {
	steps  chan fingerprintReply
	calls  atomic.Int32
	active atomic.Int32
}

func (upstream *fingerprintUpstream) serve(t *testing.T) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		upstream.calls.Add(1)
		if upstream.active.Add(1) != 1 {
			t.Error("concurrent fingerprint requests")
		}
		defer upstream.active.Add(-1)
		var reply fingerprintReply
		select {
		case reply = <-upstream.steps:
		default:
			t.Error("unexpected upstream request or retry")
			writer.WriteHeader(400)
			return
		}
		var input struct {
			generationResponsesRequest
			Limit int `json:"max_output_tokens"`
		}
		if request.Method != "POST" || request.URL.Path != "/v1/responses" || json.NewDecoder(request.Body).Decode(&input) != nil ||
			input.Model != "gpt-5-mini" || !input.Stream || input.Store == nil || *input.Store || input.Limit != 4096 || input.Reasoning["effort"] != "low" || input.Tools != nil {
			t.Error("unexpected sampling parameters")
			writer.WriteHeader(400)
			return
		}
		content, _ := json.Marshal(input.Input)
		prompt, _ := json.Marshal(fingerprintChallenges[reply.question-1].Prompt)
		if string(content) != fmt.Sprintf(`[{"content":[{"text":%s,"type":"input_text"}],"role":"user","type":"message"}]`, prompt) {
			t.Errorf("wrong prompt for question %d", reply.question)
		}
		if reply.started != nil {
			close(reply.started)
			select {
			case <-request.Context().Done():
				return
			case <-time.After(15 * time.Second):
				t.Error("upstream gate timed out")
				return
			}
		}
		if reply.scenario == "http" {
			http.Error(writer, "private-error-marker", 503)
			return
		}
		writer.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(writer, "data: {\"type\":\"response.output_text.delta\",\"delta\":%q}\n\n", reply.text())
		output := ""
		switch reply.scenario {
		case "refusal-delta":
			fmt.Fprint(writer, `data: {"type":"response.refusal.delta","delta":"private-error-marker"}`+"\n\n")
		case "refusal-done":
			fmt.Fprint(writer, `data: {"type":"response.refusal.done","refusal":"private-error-marker"}`+"\n\n")
		case "refusal-part":
			fmt.Fprint(writer, `data: {"type":"response.content_part.done","part":{"type":"refusal","refusal":"private-error-marker"}}`+"\n\n")
		case "refusal-item":
			fmt.Fprint(writer, `data: {"type":"response.output_item.done","item":{"type":"message","content":[{"type":"refusal","refusal":"private-error-marker"}]}}`+"\n\n")
		case "refusal-completed":
			output = `"output":[{"type":"message","content":[{"type":"output_text"},{"type":"refusal","refusal":"private-error-marker"}]}],`
		case "disconnect":
			return
		case "failed":
			fmt.Fprint(writer, `data: {"type":"response.failed","response":{"error":{"message":"private-error-marker"}}}`+"\n\n")
			return
		case "truncated":
			fmt.Fprint(writer, `data: {"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":40},"output_tokens":50,"total_tokens":150}}}`+"\n\n")
			return
		}
		fmt.Fprintf(writer, `data: {"type":"response.completed","response":{%s"status":"completed","model":%q,"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":40},"output_tokens":50,"total_tokens":150}}}`+"\n\n", output, reply.model)
	}
}

func checkFingerprintPrivacy(t *testing.T, data []byte) {
	t.Helper()
	for _, marker := range []string{"fixture-key", "response.output_text.delta", "Authorization:", "Cookie:", "private-error-marker", numberSequence(16), strings.Repeat("1 ", 32)} {
		if bytes.Contains(data, []byte(marker)) {
			t.Fatal("sensitive marker in history or process log")
		}
	}
	for number := 1; number <= 3; number++ {
		if bytes.Contains(data, []byte(fingerprintReply{question: number, count: 12}.text())) {
			t.Fatal("answer fragment in history or process log")
		}
	}
}

type fingerprintEntry struct{ sharedWorkbench }

func (entry fingerprintEntry) api(t *testing.T, path string, payload any, status int, result any) {
	t.Helper()
	method := http.MethodPost
	if payload == nil {
		method = http.MethodGet
	}
	data, err := entry.request(t.Context(), method, path, payload, status)
	if err != nil {
		t.Fatalf("%s %s: expected HTTP %d (%s)", method, path, status, strings.SplitN(err.Error(), "\n", 2)[0])
	}
	checkFingerprintPrivacy(t, data)
	if result != nil && json.Unmarshal(data, result) != nil {
		t.Fatalf("invalid response from %s", path)
	}
}

func (entry fingerprintEntry) submitRun(t *testing.T, work int64, sequence, status int) int64 {
	t.Helper()
	var accepted struct{ ID int64 }
	entry.api(t, fingerprintRunsAPI, map[string]any{"work_id": work, "submission_id": fmt.Sprintf("fe5a5aa6-9047-4b22-9c30-%012d", sequence)}, status, &accepted)
	if status == 202 && accepted.ID < 1 {
		t.Fatal("missing accepted run ID")
	}
	return accepted.ID
}

func (entry fingerprintEntry) history(t *testing.T, work int64) []fingerprintRunView {
	t.Helper()
	var runs []fingerprintRunView
	entry.api(t, fmt.Sprintf("%s?work_id=%d", fingerprintRunsAPI, work), nil, 200, &runs)
	for _, run := range runs {
		if run.WorkID != work {
			t.Fatal("history crossed works")
		}
	}
	return runs
}

func (entry fingerprintEntry) wait(t *testing.T, work, id int64, want string) (fingerprintRunView, fingerprintResult) {
	t.Helper()
	deadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) {
		for _, run := range entry.history(t, work) {
			if run.ID != id || run.Status != want && (run.Status == "queued" || run.Status == "running") {
				continue
			}
			if run.Status != want {
				t.Fatalf("run %d: got %s, want %s", id, run.Status, want)
			}
			var result fingerprintResult
			if len(run.Result) != 0 && json.Unmarshal(run.Result, &result) != nil {
				t.Fatal("unreadable historical result")
			}
			return run, result
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("run %d did not reach %s", id, want)
	return fingerprintRunView{}, fingerprintResult{}
}

func startFingerprintEntry(t *testing.T, dir, catalog, upstream string) fingerprintEntry {
	t.Helper()
	process := launchTestWorkbench(t, currentWorkbench(t), dir, []string{
		"RELAYGAUGE_FINGERPRINT_RELEASES=" + catalog, "HTTP_PROXY=" + upstream, "HTTPS_PROXY=" + upstream, "NO_PROXY=127.0.0.1",
	})
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 5 * time.Second, Jar: jar}
	t.Cleanup(client.CloseIdleConnections)
	entry := fingerprintEntry{sharedWorkbench{testWorkbench: process, client: client}}
	entry.api(t, "/api/login", map[string]string{"password": preflightAccessPassword}, 200, nil)
	return entry
}

func TestGenerationFingerprintEndToEndMySQL(t *testing.T) {
	db := newTestDatabase(t)
	upstream := &fingerprintUpstream{steps: make(chan fingerprintReply, 3)}
	server := httptest.NewServer(upstream.serve(t))
	t.Cleanup(server.Close)
	key := bytes.Repeat([]byte{81}, 32)
	target := enrollTestDatabase(t, db, key)
	setup, err := startTestStore(t, db, target, key)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := setup.saveStation(StationInput{Name: "synthetic", BaseURL: server.URL, Groups: []GroupInput{
		{Name: "one", Model: "gpt-5-mini", APIKey: "fixture-key", Multiplier: 2},
		{Name: "two", Model: "gpt-5-mini", APIKey: "fixture-key", Multiplier: 2},
	}})
	setup.close()
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	work := insertReviewableWork(t, db, station.ID, station.Groups[0].ID, "direct")
	sameGroup := insertReviewableWork(t, db, station.ID, station.Groups[0].ID, "direct")
	other := insertReviewableWork(t, db, station.ID, station.Groups[1].ID, "direct")
	if _, err := db.ExecContext(t.Context(), `UPDATE official_price_sync_runs SET next_at=UTC_TIMESTAMP(6)+INTERVAL 1 DAY WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `REPLACE INTO official_model_prices(model,data) VALUES ('gpt-5-mini','{"version":"synthetic","active":{"input":"1","cached":"0.5","output":"5"}}')`); err != nil {
		t.Fatal(err)
	}
	config := preflightTestTarget(t, db)
	var dirs, nodes []string
	for range 2 {
		dir := writePreflightTestConfig(t, config, hex.EncodeToString(key))
		node, err := loadOrCreateNodeID(dir)
		if err != nil {
			t.Fatal(err)
		}
		dirs, nodes = append(dirs, dir), append(nodes, node)
	}
	calibrated := releaseFixture(t, "synthetic-calibrated")
	rankingOnly := releaseFixtureWithCalibration(t, "synthetic-ranking", false)
	trusted := map[string]string{
		"synthetic-calibrated": "d81047b0f7bd0e61a0775c276de39f719bb0c75863559e5325664717204fd130",
		"synthetic-ranking":    "b6341b37654891dcaef19c700cccf9cbb6e3fbc3f8d67ca874fc6b68403e3084",
	}
	for _, pkg := range []fingerprintPackage{calibrated, rankingOnly} {
		if pkg.Digest != trusted[pkg.Version] {
			t.Fatalf("review changed synthetic package %s: %s", pkg.Version, pkg.Digest)
		}
	}
	catalog := writeFingerprintCatalog(t, nodes, calibrated, rankingOnly)
	first := startFingerprintEntry(t, dirs[0], catalog, server.URL)
	second := startFingerprintEntry(t, dirs[1], catalog, server.URL)
	var before, after benchmarkState
	first.api(t, "/api/state", nil, 200, &before)
	if len(before.Runs) != 3 || len(before.Stations) != 1 {
		t.Fatal("unexpected initial state")
	}
	first.submitRun(t, work, 1, 400)
	if upstream.calls.Load() != 0 {
		t.Fatal("disabled service contacted upstream")
	}
	for index, pkg := range []fingerprintPackage{calibrated, rankingOnly} {
		vote := map[string]string{"action": "activate", "version": pkg.Version}
		var pending fingerprintPackageView
		first.api(t, fingerprintControlAPI, vote, 200, &pending)
		if pending.Ready != 1 || pending.Required != 2 || pending.Pending != pkg.Version || pending.Digest == pkg.Digest {
			t.Fatal("one vote published a release or did not record readiness")
		}
		var active fingerprintPackageView
		second.api(t, fingerprintControlAPI, vote, 200, &active)
		if !active.Enabled || active.Digest != pkg.Digest {
			t.Fatal("release not activated on both entries")
		}
		counts := []int{296, 310 + index, 327}
		for question, count := range counts {
			upstream.steps <- fingerprintReply{question: question + 1, count: count, model: "synthetic-returned"}
		}
		id := first.submitRun(t, work, index+2, 202)
		if second.submitRun(t, work, index+2, 202) != id {
			t.Fatal("duplicate submission created another run")
		}
		run, result := second.wait(t, work, id, "success")
		if run.PackageVersion != pkg.Version || !bytes.Contains(run.Parameters, []byte(pkg.Digest)) || !bytes.Contains(run.Parameters, []byte(fingerprintQuestionSetSHA256)) || run.Model != "gpt-5-mini" || len(result.Questions) != 3 || upstream.calls.Load() != int32(3*(index+1)) {
			t.Fatal("unexpected historical snapshot or request count")
		}
		for number, question := range result.Questions {
			if !question.Completed || question.Number != number+1 || question.Parsed != counts[number] || question.Scoring != counts[number] || !question.ResponseModelDiffers || question.ReturnedModel != "synthetic-returned" ||
				valueOrZero(question.InputTokens) != 100 || valueOrZero(question.CachedTokens) != 40 || valueOrZero(question.OutputTokens) != 50 || question.Currency != "USD" || valueOrEmpty(question.EstimateUSD) != "0.00066" {
				t.Fatalf("question %d: incorrect completion, usage or fee", number+1)
			}
		}
		if valueOrEmpty(result.EstimateUSD) != "0.00198" || result.RequestedMatch != "not_in_reference" || result.RequestedRank != -1 || len(result.Ranking) != 89 || result.Ranking[0].Score < 8 || result.Calibration != []string{"calibrated", "unavailable"}[index] {
			t.Fatal("incorrect total, high-score explanation or calibration")
		}
		for rank, candidate := range result.Ranking {
			if candidate.Rank != rank+1 || candidate.ID != fmt.Sprintf("synthetic-%02d", rank) || (candidate.Probability != nil) != (index == 0) {
				t.Fatalf("incorrect candidate or probability at rank %d", rank+1)
			}
		}
	}
	if len(second.history(t, other)) != 0 || len(first.history(t, work)) != 2 {
		t.Fatal("work histories not isolated")
	}
	checkFingerprintBoundaries(t, upstream, first, second, work)
	checkFingerprintQueue(t, db, upstream, first, second, work, sameGroup, other)
	beforeInterrupt := upstream.calls.Load()
	for _, question := range []int{2, 1} {
		started := make(chan struct{})
		if question == 2 {
			upstream.steps <- fingerprintReply{question: 1, count: 296, model: "gpt-5-mini"}
		}
		upstream.steps <- fingerprintReply{question: question, started: started}
		interrupted := first.submitRun(t, work, 39+question, 202)
		waitFingerprintRequest(t, started)
		if err := first.process.Kill(); err != nil {
			t.Fatal(err)
		}
		<-first.done
		checkFingerprintLog(t, first)
		stopped, partial := second.wait(t, work, interrupted, "error")
		var facts struct {
			SendUnknown bool `json:"send_unknown"`
		}
		if json.Unmarshal(stopped.Result, &facts) != nil || !facts.SendUnknown || len(partial.Questions) != question || partial.Questions[question-1].Status != "send_unknown" || len(partial.Ranking) != 0 || partial.EstimateUSD != nil {
			t.Fatalf("question %d: interruption was not recorded as uncertain", question)
		}
		if question == 2 && valueOrEmpty(partial.Questions[0].EstimateUSD) != "0.00066" {
			t.Fatal("interruption lost first question cost")
		}
		if question == 1 {
			second.stop()
			checkFingerprintLog(t, second)
			second = startFingerprintEntry(t, dirs[1], catalog, server.URL)
		}
		first = startFingerprintEntry(t, dirs[0], catalog, server.URL)
		if first.submitRun(t, work, 39+question, 202) != interrupted {
			t.Fatal("replayed an uncertain submission on restart")
		}
		vote := map[string]string{"action": "activate", "version": calibrated.Version}
		var status fingerprintPackageView
		first.api(t, fingerprintControlAPI, vote, 200, &status)
		if status.Enabled || status.Ready != 1 || status.Pending != calibrated.Version {
			t.Fatal("restart reused votes from previous instances")
		}
		first.submitRun(t, work, 50+question, 400)
		if question == 1 {
			second.submitRun(t, work, 53, 400)
		}
		second.api(t, fingerprintControlAPI, vote, 200, &status)
		if !status.Enabled || status.Ready != 0 {
			t.Fatal("matching fresh votes did not restore the release")
		}
	}
	first.api(t, fingerprintControlAPI, map[string]string{"action": "revoke", "version": rankingOnly.Version}, 200, nil)
	second.api(t, fingerprintControlAPI, map[string]string{"action": "activate", "version": rankingOnly.Version}, 400, nil)
	second.api(t, fingerprintControlAPI, map[string]string{"action": "disable"}, 200, nil)
	first.submitRun(t, work, 43, 400)
	second.submitRun(t, work, 42, 400)
	if err := os.Chmod(rankingOnly.Directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(rankingOnly.Directory, dubiaspackage.DetectorName)); err != nil {
		t.Fatal(err)
	}
	history := first.history(t, work)
	if len(history) < 2 || history[0].PackageVersion != calibrated.Version || history[1].PackageVersion != rankingOnly.Version || !bytes.Contains(history[1].Result, []byte("synthetic-88")) || len(second.history(t, sameGroup)) != 0 {
		t.Fatal("history changed after restart, disable or package removal")
	}
	first.api(t, "/api/state", nil, 200, &after)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("fingerprinting changed works, reviews, groups or routes")
	}
	var sideEffects int
	if err := db.QueryRowContext(t.Context(), `SELECT (SELECT COUNT(*) FROM codex_relay_requests)+(SELECT COUNT(*) FROM run_detection)+(SELECT COUNT(*) FROM auto_pelican_targets)+(SELECT COUNT(*) FROM model_fingerprint_runs WHERE status IN ('queued','running'))`).Scan(&sideEffects); err != nil || sideEffects != 0 {
		t.Fatal("unexpected relay, review, automatic generation or active run")
	}
	rows, err := db.QueryContext(t.Context(), `SELECT CONCAT_WS('|', error, result_json, price_json, parameters_json, source_egress_json, sampling_egress_json) FROM model_fingerprint_runs`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var persisted int
	for rows.Next() {
		var record []byte
		if err := rows.Scan(&record); err != nil {
			t.Fatal(err)
		}
		checkFingerprintPrivacy(t, record)
		persisted++
	}
	if rows.Err() != nil || persisted != len(history)+len(second.history(t, other)) {
		t.Fatal("history does not match persisted runs")
	}
	for _, entry := range []fingerprintEntry{first, second} {
		entry.stop()
		checkFingerprintLog(t, entry)
	}
	if upstream.calls.Load()-beforeInterrupt != 3 {
		t.Fatal("interrupted run replayed or disabled entry contacted upstream")
	}
}

func checkFingerprintLog(t *testing.T, entry fingerprintEntry) {
	t.Helper()
	log, err := os.ReadFile(entry.logPath)
	if err != nil || len(log) == 0 {
		t.Fatal("missing workbench log")
	}
	checkFingerprintPrivacy(t, log)
}

func waitFingerprintRequest(t *testing.T, started <-chan struct{}) {
	t.Helper()
	select {
	case <-started:
	case <-time.After(6 * time.Second):
		t.Fatal("request did not reach loopback upstream")
	}
}

func checkFingerprintQueue(t *testing.T, db *sql.DB, upstream *fingerprintUpstream, first, second fingerprintEntry, work, sameGroup, other int64) {
	t.Helper()
	before := upstream.calls.Load()
	started := make(chan struct{})
	upstream.steps <- fingerprintReply{question: 1, count: 296, model: "gpt-5-mini"}
	upstream.steps <- fingerprintReply{question: 2, started: started}
	running := first.submitRun(t, work, 30, 202)
	waitFingerprintRequest(t, started)
	second.submitRun(t, sameGroup, 31, 409)
	second.submitRun(t, other, 30, 400)
	queued := second.submitRun(t, other, 32, 202)
	first.wait(t, other, queued, "queued")
	cancel := func(entry fingerprintEntry, workID, id int64, status int) {
		t.Helper()
		entry.api(t, fmt.Sprintf("%s/%d/cancel", fingerprintRunsAPI, id), map[string]int64{"work_id": workID}, status, nil)
	}
	cancel(first, work, queued, 404)
	cancel(first, other, queued, 202)
	_, cancelled := first.wait(t, other, queued, "cancelled")
	if len(cancelled.Questions) != 0 || len(cancelled.Ranking) != 0 || upstream.calls.Load()-before != 2 {
		t.Fatal("queued cancellation initiated sampling")
	}
	expiring := second.submitRun(t, other, 34, 202)
	first.wait(t, other, expiring, "queued")
	if _, err := db.ExecContext(t.Context(), `UPDATE model_fingerprint_runs SET created_at=CURRENT_TIMESTAMP(3)-INTERVAL 5 MINUTE WHERE id=? AND status='queued'`, expiring); err != nil {
		t.Fatal(err)
	}
	expired, result := first.wait(t, other, expiring, "error")
	if expired.QueueMS != 300000 || !strings.Contains(valueOrEmpty(expired.Error), "排队超时") || len(result.Questions) != 0 || upstream.calls.Load()-before != 2 {
		t.Fatal("queued run did not expire without sending")
	}
	frozen := second.submitRun(t, other, 33, 202)
	first.wait(t, other, frozen, "queued")
	for _, entry := range []fingerprintEntry{first, second} {
		entry.api(t, fingerprintControlAPI, map[string]string{"action": "rollback"}, 200, nil)
	}
	var active fingerprintPackageView
	first.api(t, fingerprintControlAPI, nil, 200, &active)
	if !active.Enabled || active.Version != "synthetic-calibrated" {
		t.Fatal("rollback did not activate the preceding release")
	}
	for number, count := range []int{296, 311, 327} {
		upstream.steps <- fingerprintReply{question: number + 1, count: count, model: "gpt-5-mini"}
	}
	cancel(second, work, running, 202)
	_, stopped := second.wait(t, work, running, "cancelled")
	if len(stopped.Ranking) != 0 || len(stopped.Questions) != 2 || valueOrEmpty(stopped.Questions[0].EstimateUSD) != "0.00066" || stopped.EstimateUSD != nil {
		t.Fatal("in-flight cancellation lost known fees, invented a total or retained a ranking")
	}
	run, result := first.wait(t, other, frozen, "success")
	if run.PackageVersion != "synthetic-ranking" || result.Calibration != "unavailable" || len(result.Ranking) != 89 || upstream.calls.Load()-before != 5 {
		t.Fatal("queued run switched package, missed scoring or retried after cancellation")
	}
}

func checkFingerprintBoundaries(t *testing.T, upstream *fingerprintUpstream, first, second fingerprintEntry, work int64) {
	t.Helper()
	for index, test := range []struct {
		name   string
		counts []int
		status string
	}{
		{"http", []int{0}, "request_failed"},
		{"failed", []int{296, 311}, "request_failed"},
		{"disconnect", []int{296, 311}, "response_incomplete"},
		{"truncated", []int{296, 311}, "response_incomplete"},
		{"refusal-delta", []int{296, 311}, "refused"},
		{"refusal-done", []int{296, 311}, "refused"},
		{"refusal-part", []int{296, 311}, "refused"},
		{"refusal-item", []int{296, 311}, "refused"},
		{"refusal-completed", []int{296, 311}, "refused"},
		{"oversized", []int{0}, "response_too_large"},
		{"empty", []int{0}, "empty_answer"},
		{"mixed", []int{50}, "insufficient_numbers"},
		{"below-first", []int{162}, "insufficient_numbers"},
		{"below-second", []int{163, 171}, "insufficient_numbers"},
		{"below-third", []int{163, 172, 179}, "insufficient_numbers"},
		{"changed-model", []int{296, 311}, "response_model_mismatch"},
		{"ascending", []int{296, 311, 327}, "completed"},
		{"minimum", []int{163, 172, 180}, ""},
		{"missing-model", []int{326, 311, 327}, ""},
	} {
		if !t.Run(test.name, func(t *testing.T) {
			before := upstream.calls.Load()
			for number, count := range test.counts {
				reply := fingerprintReply{question: number + 1, count: count, model: "gpt-5-mini"}
				if number+1 == len(test.counts) || test.name == "ascending" {
					reply.scenario = test.name
				}
				if reply.scenario == "changed-model" {
					reply.model = "unexpected"
				} else if test.name == "missing-model" {
					reply.model = ""
				}
				upstream.steps <- reply
			}
			id := second.submitRun(t, work, 10+index, 202)
			want := "error"
			if test.status == "" {
				want = "success"
			}
			run, result := first.wait(t, work, id, want)
			if len(result.Questions) != len(test.counts) || int(upstream.calls.Load()-before) != len(test.counts) {
				t.Fatal("unexpected retries, lost questions or continued after failure")
			}
			last := result.Questions[len(result.Questions)-1]
			if want == "success" {
				if len(result.Ranking) != 89 || result.Calibration != "unavailable" {
					t.Fatal("incomplete or calibrated ranking")
				}
			} else if run.Error == nil || last.Status != test.status || len(result.Ranking) != 0 || result.RequestedMatch != "" || result.RequestedRank != 0 || result.Calibration != "" {
				t.Fatalf("failure leaked a conclusion or had unexpected reason: %s", last.Status)
			}
			if test.name == "ascending" && *run.Error != "数字序列形态与参考样本不符。" {
				t.Fatal("ascending sequence not identified by scorer")
			}
			if test.status == "refused" && (last.Completed || last.Parsed != 0 || last.Scoring != 0 || *run.Error != "上游拒答。") {
				t.Fatal("refusal treated as a valid answer")
			}
			if (test.name == "truncated" || test.status == "refused") && (valueOrEmpty(result.EstimateUSD) != "0.00132" || valueOrEmpty(last.EstimateUSD) != "0.00066") {
				t.Fatal("unsuccessful answer lost observed usage")
			}
			switch test.name {
			case "http", "failed", "disconnect":
				if last.EstimateUSD != nil || result.EstimateUSD != nil {
					t.Fatal("missing usage was converted to a known cost")
				}
			}
			for number, question := range result.Questions {
				if (question.Completed || question.Status == "insufficient_numbers") && question.Parsed != test.counts[number] {
					t.Fatalf("wrong parsed count at question %d", number+1)
				}
				if test.name == "missing-model" && (!question.ResponseModelMissing || question.ReturnedModel != "" || question.Scoring != []int{296, 311, 327}[number]) {
					t.Fatal("missing model or excess numbers misrepresented")
				}
			}
		}) {
			t.FailNow()
		}
	}
}
