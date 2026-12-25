package relaygauge

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/mod/semver"
	"relaygauge/internal/responses"
)

func codexCLIVersionNumber(version string) string {
	return strings.TrimPrefix(version, "codex-cli ")
}

func codexFixtureCommand(ctx context.Context, bin, home string, args ...string) *exec.Cmd {
	options := []string{"--disable", "plugins", "--disable", "shell_snapshot"}
	cmd := exec.CommandContext(ctx, bin, append(options, args...)...)
	cmd.Dir = home
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "CODEX_HOME=" + home, "GIT_ALLOW_PROTOCOL="}
	return cmd
}

func TestResponsesCodexHTTPSCatalogAndRouting(t *testing.T) {
	bin := os.Getenv("RELAYGAUGE_TEST_CODEX")
	if bin == "" {
		t.Skip("set RELAYGAUGE_TEST_CODEX to the codex executable")
	}
	if os.Getenv("PELICAN_TEST_MYSQL_SOCKET") == "" {
		t.Fatal("Codex acceptance requires a disposable MySQL socket")
	}
	store, db := openRelayTestStore(t)
	const (
		clientKey   = "fixture-client"
		password    = "fixture-admin"
		movingModel = "gpt-6.3-astra"
		visionModel = "gpt-5.5"
		extraModel  = "gpt-6.2-sol"
	)

	finishA := make(chan struct{})
	newGateway := func(group, key string, models []string, hold <-chan struct{}) (*httptest.Server, *atomic.Int32) {
		calls := new(atomic.Int32)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			var input struct {
				Model  string
				Stream bool
				Input  []struct {
					Content []struct {
						Type string
					}
				}
			}
			if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" || r.Header.Get("Authorization") != "Bearer "+key ||
				json.NewDecoder(r.Body).Decode(&input) != nil || !input.Stream || !slices.Contains(models, input.Model) {
				t.Errorf("unexpected request at gateway %s for model %q", group, input.Model)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if input.Model == visionModel && (len(input.Input) != 1 || len(input.Input[0].Content) != 1 || input.Input[0].Content[0].Type != "input_image") {
				t.Error("vision fixture did not receive the image input")
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":%q}\n\n", group+":"+input.Model)
			w.(http.Flusher).Flush()
			if hold != nil && input.Model == movingModel {
				select {
				case <-hold:
				case <-r.Context().Done():
					return
				}
			}
			fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":%q}}\n\n", "completed-"+group)
		}))
		t.Cleanup(server.Close)
		return server, calls
	}
	modelsA, modelsB := []string{movingModel, extraModel}, []string{visionModel, movingModel}
	const keyA, keyB = "fixture-dedicated-a", "fixture-dedicated-b"
	gatewayA, callsA := newGateway("A", keyA, modelsA, finishA)
	gatewayB, callsB := newGateway("B", keyB, modelsB, nil)
	importGroup := func(gateway, group, key string, models []string) int64 {
		conn, err := store.saveRelayConnection(relayConnection{Provider: "newapi", PanelURL: gateway, BaseURL: gateway + "/v1", Name: group, AccountID: "42", Session: []byte(`{}`)})
		if err != nil {
			t.Fatal(err)
		}
		result, err := store.saveRelayGroup(t.Context(), relayGroupInput{ConnectionID: conn.ID, Revision: conn.Revision, RemoteID: group, RemoteKeyID: key, Name: group, Model: models[0], Models: models, APIKey: key, Multiplier: 1, StableID: true})
		if err != nil {
			t.Fatal(err)
		}
		return result.ID
	}
	groupA := importGroup(gatewayA.URL, "A", keyA, modelsA)
	groupB := importGroup(gatewayB.URL, "B", keyB, modelsB)

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "codex-relay.json"), []byte(`{"client_key":"`+clientKey+`"}`), 0600); err != nil {
		t.Fatal(err)
	}
	h := newTestHandler(t, store, password, true)
	if err := store.bootstrapCodexRelay(dir); err != nil {
		t.Fatal(err)
	}
	// The real proxy transport rejects loopback upstreams. Use the test transport for the two fixtures.
	h.responses = responses.NewProxy(store.authorizeCodexKey, store.responsesUpstream, http.DefaultTransport)
	h.responses.SetTransportOverride(http.DefaultTransport)
	var codexCatalogRequests atomic.Int32
	proxy, caFile := newCodexFixtureHTTPS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" && r.URL.Query().Get("client_version") != "" {
			if r.Method != http.MethodGet || r.TLS == nil || r.Header.Get("Authorization") != "Bearer "+clientKey {
				t.Error("Codex did not request the catalog over HTTPS with its client Key")
			}
			codexCatalogRequests.Add(1)
		}
		h.ServeHTTP(w, r)
	}))
	client := proxy.Client()
	client.Timeout = 10 * time.Second
	var cookie *http.Cookie
	request := func(method, path, key, body string) *http.Response {
		req, err := http.NewRequestWithContext(t.Context(), method, proxy.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if strings.HasPrefix(path, "/api/") {
			req.Header.Set("Origin", proxy.URL)
			if cookie != nil {
				req.AddCookie(cookie)
			}
		}
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	read := func(res *http.Response, status int) []byte {
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil || status != res.StatusCode {
			t.Fatalf("%s: HTTP %d, want %d; read error %v; body %s", res.Request.URL.Path, res.StatusCode, status, err, body)
		}
		return body
	}
	login := request(http.MethodPost, "/api/login", "", `{"password":"`+password+`"}`)
	read(login, http.StatusOK)
	if len(login.Cookies()) != 1 || login.Cookies()[0].Name != sessionCookie {
		t.Fatalf("login returned invalid cookies: %d", len(login.Cookies()))
	}
	cookie = login.Cookies()[0]
	saveRoute := func(model string, group int64) {
		saveCodexRoutePassingWork(t, store, db, group, model)
		read(request(http.MethodPost, "/api/codex/routes", "", fmt.Sprintf(`{"model":%q,"group_id":%d}`, model, group)), http.StatusOK)
	}
	saveRoute(movingModel, groupA)
	saveRoute(visionModel, groupB)
	var settings codexRelaySettings
	if err := json.Unmarshal(read(request(http.MethodGet, "/api/codex/relay-settings", "", ""), http.StatusOK), &settings); err != nil {
		t.Fatal(err)
	}
	if len(settings.Groups) != 2 || settings.Groups[0].StationID <= 0 || settings.Groups[1].StationID <= 0 ||
		settings.Groups[0].StationID == settings.Groups[1].StationID ||
		settings.Routes[movingModel] != groupA || settings.Routes[visionModel] != groupB {
		t.Fatal("workspace settings must expose both stations and their saved routes")
	}
	read(request(http.MethodGet, "/v1/models", "wrong", ""), http.StatusUnauthorized)

	config := fmt.Sprintf(`model_provider = "relaygauge"
[model_providers.relaygauge]
name = "RelayGauge"
base_url = "%s/v1"
env_key = "RELAYGAUGE_API_KEY"
wire_api = "responses"
supports_websockets = false
request_max_retries = 0
stream_max_retries = 0
`, proxy.URL)
	checkCatalog := func(want ...string) {
		var catalog struct {
			Models []struct{ Slug string }
		}
		if err := json.Unmarshal(read(request(http.MethodGet, "/v1/models", clientKey, ""), http.StatusOK), &catalog); err != nil {
			t.Fatal(err)
		}
		var returned []string
		for _, model := range catalog.Models {
			returned = append(returned, model.Slug)
		}
		slices.Sort(returned)
		slices.Sort(want)
		if !slices.Equal(returned, want) {
			t.Fatalf("HTTPS model catalog = %v, want %v", returned, want)
		}
		before := codexCatalogRequests.Load()
		cliModels := codexFixtureModels(t, bin, config, caFile, clientKey)
		if codexCatalogRequests.Load() <= before {
			t.Fatalf("Codex did not refresh the HTTPS catalog: model list %v", cliModels)
		}
		slices.Sort(cliModels)
		if !slices.Equal(cliModels, want) {
			t.Fatalf("Codex model list = %v, want %v", cliModels, want)
		}
	}
	checkCatalog(movingModel, visionModel)
	saveRoute(extraModel, groupA)
	checkCatalog(movingModel, visionModel, extraModel)

	textBody := fmt.Sprintf(`{"model":%q,"stream":true}`, movingModel)
	active := request(http.MethodPost, "/v1/responses", clientKey, textBody)
	defer active.Body.Close()
	firstStream := bufio.NewReader(active.Body)
	line, err := firstStream.ReadString('\n')
	if err != nil || active.StatusCode != http.StatusOK || !strings.Contains(line, "A:"+movingModel) {
		t.Fatalf("first stream: HTTP %d, first event %q, read error %v", active.StatusCode, line, err)
	}
	saveRoute(movingModel, groupB)
	checkResponse := func(body, group, model string) {
		result := string(read(request(http.MethodPost, "/v1/responses", clientKey, body), http.StatusOK))
		if !strings.Contains(result, group+":"+model) || !strings.Contains(result, "completed-"+group) {
			t.Fatalf("response for %s through group %s: %s", model, group, result)
		}
	}
	checkResponse(textBody, "B", movingModel)
	close(finishA)
	remaining, err := io.ReadAll(firstStream)
	if err != nil || !bytes.Contains(remaining, []byte("completed-A")) {
		t.Fatalf("original stream completion: %s, read error %v", remaining, err)
	}
	checkResponse(fmt.Sprintf(`{"model":%q,"stream":true,"input":[{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,fixture"}]}]}`, visionModel), "B", visionModel)
	checkResponse(fmt.Sprintf(`{"model":%q,"stream":true}`, extraModel), "A", extraModel)
	if _, err := db.Exec("UPDATE relay_group_bindings SET unavailable=1 WHERE group_id=?", groupB); err != nil {
		t.Fatal(err)
	}
	unavailable := read(request(http.MethodPost, "/v1/responses", clientKey, textBody), http.StatusServiceUnavailable)
	var failure struct {
		Error struct{ Code, Message string }
	}
	if err := json.Unmarshal(unavailable, &failure); err != nil || failure.Error.Code != "model_route_unavailable" || !strings.Contains(failure.Error.Message, movingModel) {
		t.Fatalf("unavailable route response: %s", unavailable)
	}
	read(request(http.MethodDelete, "/api/codex/routes", "", fmt.Sprintf(`{"model":%q}`, extraModel)), http.StatusOK)
	checkCatalog()
	if callsA.Load() != 2 || callsB.Load() != 2 {
		t.Fatalf("upstream calls: A=%d, B=%d; want 2 each", callsA.Load(), callsB.Load())
	}
}

func newCodexFixtureHTTPS(t *testing.T, handler http.Handler) (*httptest.Server, string) {
	t.Helper()
	now := time.Now()
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "RelayGauge test CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caPub, caKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, caPub, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2), IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
		NotBefore: ca.NotBefore, NotAfter: ca.NotAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafPub, leafKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, ca, leafPub, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caFile := filepath.Join(t.TempDir(), "test-ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(handler)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}}}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server, caFile
}

func codexFixtureModels(t *testing.T, bin, config, caFile, clientKey string) []string {
	t.Helper()
	// A fresh CLI home forces a remote refresh independently of Codex's catalog cache.
	codexHome := t.TempDir()
	if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := codexFixtureCommand(ctx, bin, codexHome, "app-server")
	cmd.Env = append(cmd.Env, "NVM_DIR="+os.Getenv("NVM_DIR"), "CODEX_CA_CERTIFICATE="+caFile, "RELAYGAUGE_API_KEY="+clientKey)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	wait := sync.OnceFunc(func() {
		cancel()
		_ = cmd.Wait()
	})
	defer wait()
	send := func(message string) {
		if _, err := fmt.Fprintln(in, message); err != nil {
			wait()
			t.Fatalf("write Codex app-server request: %v\n%s", err, &stderr)
		}
	}
	scanner := bufio.NewScanner(out)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	receive := func(id int) json.RawMessage {
		for scanner.Scan() {
			var message struct {
				ID            int
				Result, Error json.RawMessage
			}
			if err := json.Unmarshal(scanner.Bytes(), &message); err != nil {
				t.Fatalf("decode Codex app-server response: %v, %s", err, scanner.Bytes())
			}
			if message.ID == id {
				if len(message.Error) != 0 {
					t.Fatalf("Codex app-server request %d returned %s", id, message.Error)
				}
				return message.Result
			}
		}
		wait()
		t.Fatalf("missing Codex app-server response %d: %v\n%s", id, scanner.Err(), &stderr)
		return nil
	}
	send(`{"method":"initialize","id":1,"params":{"clientInfo":{"name":"relaygauge-test","title":"RelayGauge Test","version":"1.0"}}}`)
	receive(1)
	send(`{"method":"initialized"}`)
	send(`{"method":"model/list","id":2,"params":{"limit":100}}`)
	var result struct {
		Data []struct{ Model string }
	}
	if err := json.Unmarshal(receive(2), &result); err != nil {
		t.Fatal(err)
	}
	var models []string
	for _, model := range result.Data {
		models = append(models, model.Model)
	}
	return models
}

// Exercise an explicit loopback catalog without touching the user's cache or a database.
func TestAstraCLI(t *testing.T) {
	bin := os.Getenv("RELAYGAUGE_TEST_CODEX")
	if bin == "" {
		t.Skip("set RELAYGAUGE_TEST_CODEX to an audited codex executable")
	}
	versionOutput, err := codexFixtureCommand(t.Context(), bin, t.TempDir(), "--version").Output()
	if err != nil {
		t.Fatalf("read Codex CLI version: %v", err)
	}
	version := strings.TrimSpace(string(versionOutput))
	versionNumber := codexCLIVersionNumber(version)
	if !semver.IsValid("v"+versionNumber) || semver.Compare("v"+versionNumber, "v0.179.0") < 0 {
		t.Fatalf("TestAstraCLI requires Codex CLI 0.179.0 or newer, got %q", version)
	}
	t.Run("offline_features", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		output, err := codexFixtureCommand(ctx, bin, t.TempDir(), "features", "list").Output()
		if err != nil {
			t.Fatalf("read effective CLI features: %v", err)
		}
		features := make(map[string]string)
		for line := range strings.Lines(string(output)) {
			if fields := strings.Fields(line); len(fields) >= 2 {
				features[fields[0]] = fields[len(fields)-1]
			}
		}
		for _, name := range []string{"plugins", "shell_snapshot"} {
			if features[name] != "false" {
				t.Errorf("CLI fixture must disable %s", name)
			}
		}
	})
	t.Run("tools", func(t *testing.T) { checkAstraTools(t, bin, version) })
	t.Run("concurrent_agents", func(t *testing.T) { checkAstraConcurrentAgents(t, bin) })
	t.Run("context_compaction", func(t *testing.T) { checkAstraContextCompaction(t, bin) })
	t.Run("mcp_reasoning_verbosity", func(t *testing.T) { checkAstraMCPMatrix(t, bin) })
	const model = "gpt-6.3-astra"
	for _, effort := range []string{"low", "medium", "high", "xhigh", "max", "ultra", "persistent", ""} {
		name := effort
		if name == "" {
			name = "unset"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var calls, catalogs atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var body struct {
					Model     string
					Reasoning struct{ Effort *string }
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Model != model {
					t.Errorf("invalid CLI request: %v, model %q", err, body.Model)
				}
				want := effort
				switch effort {
				case "xhigh", "max", "ultra":
					want = "high" // CLI caps these at the highest advertised effort.
				case "persistent":
					want = "disabled"
				case "":
					// With a synthetic medium catalog default, unset must remain
					// omitted so the request uses the selected model's default.
					want = ""
				}
				got := body.Reasoning.Effort
				if (want == "") != (got == nil) || (got != nil && *got != want) {
					actual := "<unset>"
					if got != nil {
						actual = *got
					}
					t.Errorf("unexpected CLI effort for %q, want %q, got %q", effort, want, actual)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, `data: {"type":"response.output_item.done","item":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"fixture-ok"}]}}

data: {"type":"response.completed","response":{"id":"resp_test"}}

`)
			}))
			defer upstream.Close()
			proxy := responses.NewProxy(func(string) error { return nil }, func(_, requested string) (responses.Upstream, error) {
				if requested == "" {
					catalogs.Add(1)
				}
				return responses.Upstream{BaseURL: upstream.URL + "/v1", APIKey: "fixture", Models: []string{model}}, nil
			}, upstream.Client().Transport)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if (effort != "" && effort != "persistent") || r.Method != http.MethodGet || r.URL.Path != "/v1/models" {
					proxy.ServeHTTP(w, r)
					return
				}
				recorder := httptest.NewRecorder()
				proxy.ServeHTTP(recorder, r)
				var catalog struct {
					Models []map[string]any `json:"models"`
				}
				if err := json.Unmarshal(recorder.Body.Bytes(), &catalog); err != nil {
					t.Errorf("decode synthetic model catalog: %v", err)
					recorder.Result().Write(w)
					return
				}
				for _, entry := range catalog.Models {
					if entry["slug"] == model {
						entry["default_reasoning_level"] = "medium"
					}
				}
				body, err := json.Marshal(catalog)
				if err != nil {
					t.Errorf("encode synthetic model catalog: %v", err)
					recorder.Result().Write(w)
					return
				}
				for key, values := range recorder.Header() {
					for _, value := range values {
						w.Header().Add(key, value)
					}
				}
				w.WriteHeader(recorder.Code)
				_, _ = w.Write(body)
			}))
			defer server.Close()
			home := t.TempDir()
			cfg := fmt.Sprintf("model = %q\n", model)
			if effort != "" {
				cfg += fmt.Sprintf("model_reasoning_effort = %q\n", effort)
			}
			cfg += fmt.Sprintf(`model_provider = "fixture"
[model_providers.fixture]
name = "Fixture"
base_url = "%[1]s/v1"
model_catalog_url = "%[1]s/v1/models"
env_key = "FIXTURE_KEY"
wire_api = "responses"
request_max_retries = 0
stream_max_retries = 0
[analytics]
enabled = false
`, server.URL)
			if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfg), 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			cmd := astraFixtureCommand(ctx, bin, home, "exec", "--ephemeral", "--skip-git-repo-check", "--sandbox", "read-only", "Protocol check")
			output, err := cmd.CombinedOutput()
			if err != nil || calls.Load() != 1 || catalogs.Load() == 0 || !bytes.Contains(output, []byte("fixture-ok")) {
				t.Fatalf("CLI %v, calls %d, catalogs %d", err, calls.Load(), catalogs.Load())
			}
		})
	}
}
