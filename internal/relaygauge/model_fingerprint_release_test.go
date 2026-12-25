package relaygauge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"relaygauge/internal/dubiaspackage"
	"relaygauge/internal/fingerprint"
	"relaygauge/internal/fingerprinttest"
)

func releaseRequest(t *testing.T, entry *store, action string, want int) fingerprintPackageView {
	t.Helper()
	handler := newHandler(entry, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	const path = "/api/model-fingerprint/package"
	request := httptest.NewRequest(http.MethodGet, path, nil)
	if action != "" {
		request = newWebJSON(path, action)
	}
	response := callWeb(handler, request, cookie)
	if response.Code != want {
		t.Fatalf("package control: got %d, want %d", response.Code, want)
	}
	var status fingerprintPackageView
	if err := json.Unmarshal(response.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	return status
}

func releaseFixture(t *testing.T, version string) fingerprintPackage {
	t.Helper()
	return releaseFixtureWithCalibration(t, version, true)
}

func releaseFixtureWithCalibration(t *testing.T, version string, calibrated bool) fingerprintPackage {
	t.Helper()
	dir, _ := fingerprinttest.NewPackage(t, calibrated)
	questions, err := json.Marshal(fingerprintChallenges)
	if err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(dir, dubiaspackage.ManifestName)
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var manifest map[string]any
	if err = json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	manifest["reviewer"] = version
	manifest["questions_sha256"] = fmt.Sprintf("%x", sha256.Sum256(questions))
	data, err = json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string][]byte{manifestPath: data, filepath.Join(dir, dubiaspackage.QuestionsName): questions} {
		if err = os.Chmod(path, 0600); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, body, 0400); err != nil {
			t.Fatal(err)
		}
		if err = os.Chmod(path, 0400); err != nil {
			t.Fatal(err)
		}
	}
	digest, err := dubiaspackage.PackageDigest(dir)
	if err != nil {
		t.Fatal(err)
	}
	return fingerprintPackage{Version: version, Directory: dir, Digest: digest}
}

func releaseAction(pkg fingerprintPackage) string {
	return fmt.Sprintf(`{"action":"activate","version":%q,"digest":%q,"directory":%q}`, pkg.Version, pkg.Digest, pkg.Directory)
}

func TestFingerprintReleaseRequiresIndependentApprovalMySQL(t *testing.T) {
	owner, _, _ := testNodePair(t)
	pkg := releaseFixture(t, "unapproved")
	if err := dubiaspackage.Verify(pkg.Directory, pkg.Digest, true); err != nil {
		t.Fatal(err)
	}
	releaseRequest(t, owner, releaseAction(pkg), 400)
}

func runTestFingerprintScore() {
	dir, digest := fingerprint.ParseEnvironment(os.Environ())
	os.Clearenv()
	if _, err := os.Stat(dir + ".fault"); err == nil {
		const python = "/usr/bin/python3"
		_ = syscall.Exec(python, []string{python, "-I", "-c", fingerprinttest.ScorerScript, "fingerprint-score"}, fingerprint.AllowedEnvironment(dir, digest))
		os.Exit(1)
	}
	if fingerprint.FingerprintScoreCommand(context.Background(), os.Stdin, os.Stdout, []string{dir, digest}) != nil {
		os.Exit(1)
	}
}

func runTestFingerprintVerify() {
	dir, _ := fingerprint.ParseEnvironment(os.Environ())
	if filepath.Base(dir) == "verify" {
		if err := os.WriteFile(dir+".started", nil, 0600); err != nil {
			os.Exit(1)
		}
		for {
			if data, _ := os.ReadFile(dir); string(data) != "hold" {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if fingerprint.FingerprintVerifyCommand() != nil {
		os.Exit(1)
	}
}

func TestFingerprintReleaseVerificationAllowsCancelMySQL(t *testing.T) {
	started := make(chan struct{})
	owner, _, work, id := startFingerprintFixture(t, func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		close(started)
		<-ctx.Done()
		return fingerprintResult{}, ctx.Err()
	})
	waitFingerprintRequest(t, started)
	pkg := releaseFixture(t, "held")
	gate := filepath.Join(t.TempDir(), "verify")
	pkg.Directory = gate
	configureReleases(t, owner, pkg)
	if err := os.WriteFile(gate, []byte("hold"), 0600); err != nil {
		t.Fatal(err)
	}
	checked := make(chan error, 1)
	go func() { checked <- owner.switchFingerprintPackage(pkg) }()
	for {
		if _, err := os.Stat(gate + ".started"); err == nil {
			break
		}
		select {
		case <-checked:
			t.Fatal("self-test did not run in the isolated child")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := owner.cancelFingerprintRun(work, id); err != nil {
		t.Fatal(err)
	}
	select {
	case <-checked:
		t.Fatal("cancel waited for self-test")
	default:
	}
	if err := os.WriteFile(gate, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if <-checked == nil {
		t.Fatal("invalid package accepted")
	}
}

func TestFingerprintInvalidCatalogEvent(t *testing.T) {
	var output bytes.Buffer
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, nil)))
	t.Setenv("RELAYGAUGE_FINGERPRINT_RELEASES", filepath.Join(t.TempDir(), "private-fixture"))
	configureFingerprintRunner(&store{})
	var record map[string]any
	if json.Unmarshal(output.Bytes(), &record) != nil || record["event"] != "fingerprint.catalog_invalid" || strings.Contains(output.String(), "private-fixture") {
		t.Fatal("invalid catalog requires a stable, sanitized event")
	}
}

func writeFingerprintCatalog(t *testing.T, nodes []string, packages ...fingerprintPackage) string {
	t.Helper()
	var items []map[string]any
	for _, pkg := range packages {
		items = append(items, map[string]any{"version": pkg.Version, "directory": pkg.Directory, "digest": pkg.Digest, "reviewed": true, "replayed": true})
	}
	path := filepath.Join(t.TempDir(), "catalog.json")
	data, err := json.Marshal(map[string]any{"nodes": nodes, "packages": items})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func configureReleases(t *testing.T, entry *store, packages ...fingerprintPackage) {
	t.Helper()
	t.Setenv("RELAYGAUGE_FINGERPRINT_RELEASES", writeFingerprintCatalog(t, []string{"node-a", "node-b"}, packages...))
	configureFingerprintRunner(entry)
}

func TestFingerprintReleaseAllNodesAndRollbackMySQL(t *testing.T) {
	owner, peer, _ := testNodePair(t)
	first, second := releaseFixture(t, "v1"), releaseFixture(t, "v2")
	for _, entry := range []*store{owner, peer} {
		configureReleases(t, entry, first, second)
	}
	if releaseRequest(t, owner, releaseAction(first), 200).Enabled {
		t.Fatal("partial readiness enabled release")
	}
	if !releaseRequest(t, peer, releaseAction(first), 200).Enabled || !owner.fingerprintAvailable() {
		t.Fatal("all nodes should serve first release")
	}
	if got := releaseRequest(t, owner, releaseAction(second), 200); got.Version != "v1" || !got.Enabled {
		t.Fatal("partial preparation replaced active release")
	}
	if got := releaseRequest(t, peer, releaseAction(second), 200); got.Version != "v2" || !got.Enabled {
		t.Fatal("second release not activated")
	}
	if got := releaseRequest(t, peer, `{"action":"rollback"}`, 200); got.Version != "v2" {
		t.Fatal("rollback reused stale votes")
	}
	if got := releaseRequest(t, owner, `{"action":"rollback"}`, 200); got.Version != "v1" || !got.Enabled {
		t.Fatal("rollback failed")
	}
	if releaseRequest(t, peer, `{"action":"revoke","version":"v1"}`, 200).Enabled {
		t.Fatal("revoked release still available")
	}
	releaseRequest(t, peer, `{"action":"rollback"}`, 200)
	if got := releaseRequest(t, owner, `{"action":"rollback"}`, 200); got.Version != "v2" || !got.Enabled {
		t.Fatal("revocation lost last accepted version")
	}
	peer.close()
	if got := releaseRequest(t, owner, `{"action":"disable"}`, 200); got.Enabled {
		t.Fatal("disable failed")
	}
	if got := releaseRequest(t, owner, releaseAction(second), 200); got.Enabled {
		t.Fatal("offline node counted as ready")
	}
}

func TestFingerprintReleaseRevokeAndRecheckMySQL(t *testing.T) {
	owner, peer, _ := testNodePair(t)
	first, second := releaseFixture(t, "v1"), releaseFixture(t, "v2")
	for _, entry := range []*store{owner, peer} {
		configureReleases(t, entry, first, second)
		releaseRequest(t, entry, releaseAction(first), 200)
	}
	for _, entry := range []*store{owner, peer} {
		releaseRequest(t, entry, releaseAction(second), 200)
	}
	releaseRequest(t, owner, `{"action":"revoke","version":"v1"}`, 200)
	releaseRequest(t, peer, `{"action":"rollback"}`, 400)
	releaseRequest(t, peer, releaseAction(first), 400)
	if !owner.fingerprintAvailable() {
		t.Fatal("revoking inactive release disabled current version")
	}
	if err := os.Chmod(second.Directory, 0700); err != nil {
		t.Fatal(err)
	}
	if peer.fingerprintAvailable() {
		t.Fatal("writable package advertised as ready")
	}
}

func TestFingerprintCancelAfterPreflightMySQL(t *testing.T) {
	owner, peer, db := testNodePair(t)
	pkg := releaseFixture(t, "cancel")
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		writer.WriteHeader(http.StatusBadRequest)
	}))
	defer upstream.Close()
	saved, err := owner.saveStation(StationInput{Name: "fixture", BaseURL: upstream.URL, Groups: []GroupInput{{Name: "one", Model: "gpt-5-mini", APIKey: "fixture-key"}}})
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	work := insertReviewableWork(t, db, station.ID, station.Groups[0].ID, "direct")
	owner.fingerprintPackage = testFingerprintPackage()
	owner.fingerprintRunner = func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		checks := 0
		runner := configuredFingerprintRunnerWithPreflight(pkg.Directory, pkg.Digest, func(task fingerprintTask) error {
			if err := owner.validateFingerprintTask(task); err != nil {
				return err
			}
			checks++
			if checks == 2 {
				return peer.cancelFingerprintRun(work, task.ID)
			}
			return nil
		})
		return runner(context.WithoutCancel(ctx), task)
	}
	if _, err := owner.startFingerprintRun(work, "fe5a5aa6-9047-4b22-9c30-c340d5710003"); err != nil {
		t.Fatal(err)
	}
	_, result := fingerprintHistoryAt(t, peer, work, "cancelled")
	if calls.Load() != 0 || len(result.Questions) != 1 || result.Questions[0].Sent || result.Questions[0].Status != "cancelled" {
		t.Fatal("peer cancellation committed before send but sampling proceeded")
	}
}

func TestFingerprintReleaseFrozenQueueAndMidSampleMySQL(t *testing.T) {
	for _, event := range []string{"tamper", "revoke", "disable", "switch", "unavailable", "rotate", "missing"} {
		t.Run(event, func(t *testing.T) {
			owner, peer, db := testNodePair(t)
			first, second := releaseFixture(t, "first"), releaseFixture(t, "second")
			for _, entry := range []*store{owner, peer} {
				configureReleases(t, entry, first, second)
				releaseRequest(t, entry, releaseAction(first), 200)
			}
			var calls atomic.Int32
			started, release := make(chan struct{}), make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				count := calls.Add(1)
				if count == 1 {
					close(started)
					select {
					case <-release:
					case <-request.Context().Done():
						return
					case <-time.After(10 * time.Second):
						return
					}
				}
				if count != 1 {
					writer.WriteHeader(http.StatusBadRequest)
					return
				}
				writer.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(writer, "data: {\"type\":\"response.output_text.delta\",\"delta\":%s}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"model\":\"gpt-5-mini\",\"usage\":{\"input_tokens\":100,\"input_tokens_details\":{\"cached_tokens\":0},\"output_tokens\":50,\"total_tokens\":150}}}\n\n", mustJSON(t, numberSequence(296)))
			}))
			defer upstream.Close()
			saved, err := owner.saveStation(StationInput{Name: "fixture", BaseURL: upstream.URL, Groups: []GroupInput{{Name: "one", Model: "gpt-5-mini", APIKey: "fixture-key"}, {Name: "two", Model: "gpt-5-mini", APIKey: "fixture-key"}}})
			if err != nil {
				t.Fatal(err)
			}
			station := saved.(stationView)
			groupID := station.Groups[0].ID
			bindUnavailable := func() {
				connection, err := owner.saveRelayConnection(relayConnection{Provider: "newapi", PanelURL: upstream.URL, BaseURL: upstream.URL, Name: "fixture", AccountID: "42", Session: []byte(`{}`)})
				if err != nil {
					t.Fatal(err)
				}
				hash := relayIdentity("one")
				if _, err := db.Exec(`INSERT INTO relay_group_bindings(group_id,connection_id,remote_id,remote_hash,remote_key_id,stable_id) VALUES(?,?,'one',?,'one',1)`, groupID, connection.ID, hash[:]); err != nil {
					t.Fatal(err)
				}
			}
			work := insertReviewableWork(t, db, station.ID, station.Groups[0].ID, "direct")
			queued := insertReviewableWork(t, db, station.ID, station.Groups[1].ID, "direct")
			if _, err := owner.startFingerprintRun(work, "fe5a5aa6-9047-4b22-9c30-c340d5710001"); err != nil {
				t.Fatal(err)
			}
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("sampling never started")
			}
			if _, err := peer.startFingerprintRun(queued, "fe5a5aa6-9047-4b22-9c30-c340d5710002"); err != nil {
				t.Fatal(err)
			}
			for _, entry := range []*store{owner, peer} {
				releaseRequest(t, entry, releaseAction(second), 200)
			}
			switch event {
			case "unavailable":
				bindUnavailable()
				_, err = db.Exec(`UPDATE relay_group_bindings SET unavailable=1 WHERE group_id=?`, groupID)
			case "rotate":
				sealed, sealErr := owner.encryptGroupKey(groupID, "rotated-fixture")
				if sealErr != nil {
					t.Fatal(sealErr)
				}
				_, err = db.Exec(`UPDATE station_group_secrets SET ciphertext=? WHERE group_id=?`, sealed, groupID)
			case "missing":
				_, err = db.Exec(`DELETE FROM station_group_secrets WHERE group_id=?`, groupID)
			case "tamper":
				path := filepath.Join(first.Directory, dubiaspackage.DetectorName)
				if err := os.Chmod(path, 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("replaced"), 0400); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, 0400); err != nil {
					t.Fatal(err)
				}
			case "revoke":
				releaseRequest(t, peer, `{"action":"revoke","version":"first"}`, 200)
			case "disable":
				releaseRequest(t, peer, `{"action":"disable"}`, 200)
			}
			if err != nil {
				t.Fatal(err)
			}
			close(release)
			for _, id := range []int64{work, queued} {
				deadline := time.Now().Add(9 * time.Second)
				for {
					runs, err := peer.fingerprintRunsForWork(id)
					if err != nil || len(runs) != 1 || runs[0].PackageVersion != "first" || !strings.Contains(string(runs[0].Parameters), first.Digest) {
						t.Fatal("frozen release missing")
					}
					if runs[0].Status == "error" || runs[0].Status == "cancelled" {
						if event == "disable" && (runs[0].Error == nil || !strings.Contains(*runs[0].Error, "停用")) {
							t.Fatal("stop reason missing")
						}
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("run did not stop")
					}
					time.Sleep(30 * time.Millisecond)
				}
			}
			want := int32(1)
			if event == "switch" {
				want = 3
			} else if event == "unavailable" || event == "rotate" || event == "missing" {
				want = 2
				_, history := fingerprintHistoryAt(t, peer, work, "error")
				if len(history.Questions) != 2 || history.Questions[1].Sent || history.Questions[1].Status != "target_invalid" {
					t.Fatal("invalid target used for a subsequent question")
				}
			}
			if calls.Load() != want {
				t.Fatalf("%s: sent %d, want %d", event, calls.Load(), want)
			}
		})
	}
}

func TestFingerprintReleaseDisableAcrossEntriesMySQL(t *testing.T) {
	owner, peer, _ := testNodePair(t)
	owner.fingerprintPackage = testFingerprintPackage()
	owner.fingerprintRunner = func(context.Context, fingerprintTask) (fingerprintResult, error) {
		return testFingerprintResult(), nil
	}
	if !releaseRequest(t, owner, "", 200).Enabled {
		t.Fatal("fixture runner not available")
	}
	releaseRequest(t, peer, `{"action":"disable"}`, 200)
	if releaseRequest(t, owner, "", 200).Enabled || owner.fingerprintAvailable() {
		t.Fatal("other entry still advertises a disabled release")
	}
}
