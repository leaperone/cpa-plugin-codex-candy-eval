package plugin

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cpa-codex-candy-eval/internal/fingerprint"
)

func waitActiveRuns() {
	mu.Lock()
	gen := activeRuns
	mu.Unlock()
	gen.wg.Wait()
}

func setupTest(t *testing.T) {
	t.Helper()
	previousCredentials := configuredCredentials
	previousCodexCache := codexMetaCache
	previousHost, previousPath, previousPelicanDir, previousLoaded := hostCall, statePath, pelicanDir, loaded
	previousLoadError, previousStorageError := stateLoadError, storageError
	previousRecords, previousRunning, previousInspections := records, running, inspections
	previousActiveRuns, previousRetryDelay := activeRuns, retryDelay
	previousCfg, previousCfgErr := pluginCfg, configError
	previousNow := nowFunc
	previousStateSeq, previousPending, previousSavedSeq := stateSeq, pendingSnapshot, savedSeq
	previousRunningRound, previousLastRoundID := runningRound, lastRoundID
	previousLastRecordID := lastRecordID.Load()
	previousSchedInterval, previousRecoveryWait := schedulerInterval, scheduleRecoveryWait
	previousBusyPoll, previousBusyTimeout := scheduleBusyPollInterval, scheduleBusyWaitTimeout
	previousSleep := sleepWithContext
	previousHTTPClient := managementHTTPClient
	t.Cleanup(func() {
		Quiesce()
		configuredCredentials = previousCredentials
		codexMetaCache = previousCodexCache
		hostCall, statePath, pelicanDir, loaded = previousHost, previousPath, previousPelicanDir, previousLoaded
		stateLoadError, storageError = previousLoadError, previousStorageError
		records, running, inspections = previousRecords, previousRunning, previousInspections
		activeRuns, retryDelay = previousActiveRuns, previousRetryDelay
		pluginCfg, configError = previousCfg, previousCfgErr
		nowFunc = previousNow
		stateSeq, pendingSnapshot, savedSeq = previousStateSeq, previousPending, previousSavedSeq
		runningRound, lastRoundID = previousRunningRound, previousLastRoundID
		lastRecordID.Store(previousLastRecordID)
		schedulerInterval, scheduleRecoveryWait = previousSchedInterval, previousRecoveryWait
		scheduleBusyPollInterval, scheduleBusyWaitTimeout = previousBusyPoll, previousBusyTimeout
		sleepWithContext = previousSleep
		managementHTTPClient = previousHTTPClient
	})
	dir := t.TempDir()
	configuredCredentials = map[string]credential{}
	codexMetaCache = map[string]cachedCodexMeta{}
	statePath, pelicanDir, loaded = filepath.Join(dir, "state.json"), filepath.Join(dir, "pelicans"), false
	stateLoadError, storageError = nil, ""
	records, running, inspections = emptyState(), map[string]*progress{}, map[string]inspection{}
	activeRuns = newRunGeneration()
	pluginCfg, configError = defaultPluginConfig(), ""
	nowFunc = time.Now
	stateSeq, pendingSnapshot, savedSeq = 0, stateSnapshot{}, 0
	runningRound, lastRoundID = nil, 0
	lastRecordID.Store(0)
	schedulerInterval = 30 * time.Second
	scheduleRecoveryWait = 240 * time.Second
	scheduleBusyPollInterval = 10 * time.Second
	scheduleBusyWaitTimeout = 30 * time.Minute
	sleepWithContext = defaultSleepWithContext
	retryDelay = time.Millisecond
	hostCall = func(method string, _ any) (json.RawMessage, error) {
		t.Errorf("unexpected host call: %s", method)
		return nil, fmt.Errorf("unexpected host call: %s", method)
	}
}

func TestRegistration(t *testing.T) {
	setupTest(t)
	var reg struct {
		Result struct {
			Metadata map[string]any `json:"metadata"`
		} `json:"result"`
	}
	_ = json.Unmarshal(HandleMethod("plugin.register", nil), &reg)
	// CLIProxyAPI refuses to register a plugin when any of these is empty.
	for _, field := range []string{"Name", "Version", "Author", "GitHubRepository"} {
		if value, _ := reg.Result.Metadata[field].(string); value == "" {
			t.Errorf("metadata %s is empty", field)
		}
	}
	if version, _ := reg.Result.Metadata["Version"].(string); version != "0.5.2-lp.1" {
		t.Errorf("metadata Version = %q, want 0.5.2-lp.1", version)
	}
	hostCall = func(string, any) (json.RawMessage, error) { return json.RawMessage(`{"files":[]}`), nil }
	for path, status := range map[string]int{"/state/": http.StatusOK, "/missing": http.StatusNotFound} {
		request, _ := json.Marshal(managementRequest{Method: http.MethodGet, Path: managementBase + path})
		var env struct {
			Result managementResponse `json:"result"`
		}
		if json.Unmarshal(HandleMethod("management.handle", request), &env); env.Result.StatusCode != status {
			t.Errorf("GET %s = %d, want %d", path, env.Result.StatusCode, status)
		}
	}
}

// The page inlines its template parts, and an inline script ends at the first "</script" anywhere in its text.
func TestPage(t *testing.T) {
	page := string(uiHTML)
	variants, _ := json.Marshal(pelicanVariants)
	for _, want := range []string{"版本 v" + pluginVersion, "<code>" + html.EscapeString(candyPrompt) + "</code>", "PELICAN_VARIANTS = " + string(variants) + ";",
		"FINGERPRINT_REQUESTS = 3;", fingerprint.License} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if placeholder := regexp.MustCompile(`/\*[A-Z_]+\*/|<!--[A-Z_]+-->`).FindString(page); placeholder != "" {
		t.Errorf("unresolved placeholder %s", placeholder)
	}
	if got, want := strings.Count(strings.ToLower(page), "</script"), strings.Count(uiTemplate, "</script>"); got != want {
		t.Errorf("page has %d closing script tags, its template %d", got, want)
	}
}

func TestStateCredentialPlans(t *testing.T) {
	setupTest(t)
	token := func(plan string) string {
		claims, _ := json.Marshal(map[string]any{"https://api.openai.com/auth": map[string]string{"chatgpt_plan_type": plan}})
		return "header." + base64.RawURLEncoding.EncodeToString(claims) + ".signature"
	}
	files := []hostAuthFile{
		{ID: "free", Name: "a.json", Provider: "codex", PlanType: " free "},
		{ID: "plus", Name: "b.json", Provider: "codex", AuthIndex: "plus"},
		{ID: "prolite", Name: "c.json", Provider: "codex", AuthIndex: "prolite", Disabled: true},
		{ID: "invalid", Name: "f.json", Provider: "codex", AuthIndex: "invalid"},
		{ID: "missing", Name: "g.json", Provider: "codex", AuthIndex: "missing"},
		{ID: "no-index", Name: "h.json", Provider: "codex"},
	}
	hostCall = func(method string, payload any) (json.RawMessage, error) {
		if method == "host.auth.list" {
			return json.Marshal(map[string]any{"files": files})
		}
		if method != "host.auth.get" {
			t.Fatalf("unexpected host call: %s", method)
		}
		index := payload.(map[string]string)["auth_index"]
		metadata := map[string]string{"access_token": "private-access-token"}
		switch index {
		case "plus":
			metadata["plan_type"] = index
			metadata["id_token"] = token("free") // Explicit metadata takes precedence.
		case "prolite":
			metadata["id_token"] = token(index)
		case "invalid":
			metadata["id_token"] = "malformed.jwt.token"
		case "missing":
			return nil, fmt.Errorf("auth file unavailable")
		default:
			t.Fatalf("unexpected credential read: %s", index)
		}
		return json.Marshal(map[string]any{"json": metadata})
	}
	response := stateResponse()
	var state struct {
		Credentials []credentialView `json:"credentials"`
	}
	if err := json.Unmarshal(response.Body, &state); err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("state response = %d, decode error = %v", response.StatusCode, err)
	}
	want := []string{"free", "plus", "prolite", "", "", ""}
	if len(state.Credentials) != len(want) {
		t.Fatalf("got %d credentials, want %d", len(state.Credentials), len(want))
	}
	for i, plan := range want {
		if state.Credentials[i].PlanType != plan || state.Credentials[i].Candies == nil {
			t.Errorf("credential %s: plan = %q, want %q; candies = %v", state.Credentials[i].ID, state.Credentials[i].PlanType, plan, state.Credentials[i].Candies)
		}
	}
	if !state.Credentials[2].Disabled {
		t.Error("disabled credential lost its status")
	}
	for _, secret := range [][]byte{[]byte("private-access-token"), []byte("id_token"), []byte("signature")} {
		if bytes.Contains(response.Body, secret) {
			t.Errorf("state response contains credential data: %s", secret)
		}
	}
}

func TestStateEnrichCodexCache(t *testing.T) {
	setupTest(t)
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	nowFunc = func() time.Time { return now }

	var getCalls atomic.Int32
	failGet := false
	plan := "pro"
	useSIWC := true

	hostCall = func(method string, _ any) (json.RawMessage, error) {
		if method == "host.auth.list" {
			return json.RawMessage(`{"files":[{"id":"codex-1","name":"a.json","provider":"codex","auth_index":"idx-1"}]}`), nil
		}
		if method == "host.auth.get" {
			getCalls.Add(1)
			if failGet {
				return nil, fmt.Errorf("temporary host error")
			}
			return json.Marshal(map[string]any{
				"json": map[string]any{
					"plan_type": plan,
					"use_siwc":  useSIWC,
					"siwc": map[string]string{
						"access_token":  "a",
						"refresh_token": "r",
						"client_id":     "c",
					},
				},
			})
		}
		return nil, fmt.Errorf("unexpected %s", method)
	}

	readStateView := func() credentialView {
		resp := stateResponse()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("state = %d %s", resp.StatusCode, resp.Body)
		}
		var out struct {
			Credentials []credentialView `json:"credentials"`
		}
		if err := json.Unmarshal(resp.Body, &out); err != nil || len(out.Credentials) != 1 {
			t.Fatalf("decode = %v, creds = %+v", err, out.Credentials)
		}
		return out.Credentials[0]
	}

	// First call fetches from host.auth.get.
	v := readStateView()
	if getCalls.Load() != 1 || v.PlanType != "pro" || !v.SIWCBound || !v.UseSIWC {
		t.Fatalf("initial = %+v calls=%d", v, getCalls.Load())
	}

	// Second call within 60 s reuses cached result without calling host.auth.get.
	now = now.Add(30 * time.Second)
	v = readStateView()
	if getCalls.Load() != 1 || v.PlanType != "pro" || !v.SIWCBound || !v.UseSIWC {
		t.Fatalf("cached = %+v calls=%d", v, getCalls.Load())
	}

	// After 60 s, host.auth.get error preserves last known values instead of resetting them.
	now = now.Add(31 * time.Second)
	failGet = true
	v = readStateView()
	if getCalls.Load() != 2 || v.PlanType != "pro" || !v.SIWCBound || !v.UseSIWC {
		t.Fatalf("fallback on error = %+v calls=%d", v, getCalls.Load())
	}

	// When host.auth.get recovers, new values are picked up.
	failGet = false
	plan = "plus"
	useSIWC = false
	v = readStateView()
	if getCalls.Load() != 3 || v.PlanType != "plus" || !v.SIWCBound || v.UseSIWC {
		t.Fatalf("recovered = %+v calls=%d", v, getCalls.Load())
	}
}

func TestQuiesceStopsTests(t *testing.T) {
	setupTest(t)
	gate, started := make(chan struct{}), make(chan struct{}, 3)
	hostCall = streamHost(func(method string, _ any) (json.RawMessage, error) {
		if method == "host.auth.list" {
			return json.RawMessage(`{"files":[{"id":"candy","provider":"codex"},{"id":"fingerprint","provider":"codex"}]}`), nil
		}
		select {
		case started <- struct{}{}:
		default:
		}
		<-gate
		return mockModelResponse("21"), nil
	})
	defer func() { close(gate); waitActiveRuns() }()
	candy := []byte(`{"credential_ids":["candy"],"model":"gpt-5.5","runs":10}`)
	fingerprint := []byte(`{"credential_ids":["fingerprint"],"model":"gpt-5.5","concurrency":2}`)
	if candyRunResponse(candy).StatusCode != 200 || fingerprintRunResponse(fingerprint).StatusCode != 200 {
		t.Fatal("could not start tests")
	}
	for range 3 {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("test did not start")
		}
	}
	stopped := make(chan struct{})
	go func() { Quiesce(); close(stopped) }()
	for deadline := time.Now().Add(time.Second); ; time.Sleep(time.Millisecond) {
		mu.Lock()
		stopping := activeRuns.ctx.Err() != nil
		mu.Unlock()
		if stopping {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("plugin did not enter quiesce")
		}
	}
	if candyRunResponse(candy).StatusCode != 503 || fingerprintRunResponse(fingerprint).StatusCode != 503 {
		t.Fatal("quiescing plugin accepted new tasks")
	}
	for range 3 {
		gate <- struct{}{}
	}
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("plugin did not finish in-flight tasks")
	}
	// Abandoned requests leave no candy record; the fingerprint run keeps what it collected.
	if len(records.Candies["candy"]) != 0 || records.Fingerprints["fingerprint"][0].Status != "cancelled" || len(running) != 0 {
		t.Fatal("quiesce did not stop the tests")
	}
	HandleMethod("plugin.reconfigure", nil)
	if activeRuns.ctx.Err() != nil {
		t.Fatal("reconfiguration did not resume the plugin")
	}
}

func TestQuiesceReconfigureNoRace(t *testing.T) {
	setupTest(t)
	oldGate, newGate := make(chan struct{}), make(chan struct{})
	oldStarted, newStarted := make(chan struct{}, 1), make(chan struct{}, 1)
	hostCall = streamHost(func(method string, payload any) (json.RawMessage, error) {
		if method == "host.auth.list" {
			return json.RawMessage(`{"files":[{"id":"old","provider":"codex"},{"id":"new","provider":"codex"}]}`), nil
		}
		authID := payload.(map[string]any)["auth_id"].(string)
		if authID == "old" {
			select {
			case oldStarted <- struct{}{}:
			default:
			}
			<-oldGate
		} else {
			select {
			case newStarted <- struct{}{}:
			default:
			}
			<-newGate
		}
		return mockModelResponse("21"), nil
	})
	if r := candyRunResponse([]byte(`{"credential_ids":["old"],"model":"gpt-5.5","runs":1}`)); r.StatusCode != 200 {
		t.Fatalf("start old: %s", r.Body)
	}
	<-oldStarted

	quiesceDone := make(chan struct{})
	go func() { Quiesce(); close(quiesceDone) }()
	for deadline := time.Now().Add(time.Second); ; time.Sleep(time.Millisecond) {
		mu.Lock()
		stopping := activeRuns.ctx.Err() != nil
		mu.Unlock()
		if stopping {
			break
		}
		if time.Now().After(deadline) {
			close(oldGate)
			close(newGate)
			t.Fatal("quiesce did not start")
		}
	}

	// Reconfigure while Quiesce is still waiting on the old generation's WaitGroup.
	HandleMethod("plugin.reconfigure", nil)
	if r := candyRunResponse([]byte(`{"credential_ids":["new"],"model":"gpt-5.5","runs":1}`)); r.StatusCode != 200 {
		close(oldGate)
		close(newGate)
		t.Fatalf("new generation run rejected: %d %s", r.StatusCode, r.Body)
	}
	<-newStarted

	close(oldGate)
	select {
	case <-quiesceDone:
	case <-time.After(5 * time.Second):
		close(newGate)
		t.Fatal("quiesce did not complete")
	}
	close(newGate)
	waitActiveRuns()

	if len(records.Candies["new"]) != 1 || records.Candies["new"][0].Status != "correct" {
		t.Fatalf("new generation run did not complete: %+v", records.Candies["new"])
	}
}
