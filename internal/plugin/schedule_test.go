package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cpa-codex-candy-eval/internal/fingerprint"
)

func boolPtr(v bool) *bool        { return &v }
func floatPtr(v float64) *float64 { return &v }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCheckVerdictTable(t *testing.T) {
	candyCorrect := &candyRecord{record: record{Status: "correct"}}
	candyWrong := &candyRecord{record: record{Status: "wrong"}}
	candyFailed := &candyRecord{record: record{Status: "failed"}}
	candySkipped := &candyRecord{record: record{Status: "skipped"}}

	fpMatch := &fingerprintRecord{record: record{Status: "completed"}, ModelMatch: boolPtr(true)}
	fpMismatchHigh := &fingerprintRecord{record: record{Status: "completed"}, ModelMatch: boolPtr(false), Attribution: &fingerprint.Attribution{Probability: floatPtr(0.9)}}
	fpMismatchBoundary := &fingerprintRecord{record: record{Status: "completed"}, ModelMatch: boolPtr(false), Attribution: &fingerprint.Attribution{Probability: floatPtr(0.5)}}
	fpMismatchLow := &fingerprintRecord{record: record{Status: "completed"}, ModelMatch: boolPtr(false), Attribution: &fingerprint.Attribution{Probability: floatPtr(0.3)}}
	fpMismatchNilProb := &fingerprintRecord{record: record{Status: "completed"}, ModelMatch: boolPtr(false), Attribution: &fingerprint.Attribution{Probability: nil}}
	fpPartialMatch := &fingerprintRecord{record: record{Status: "partial"}, ModelMatch: boolPtr(true)}
	fpPartialMismatch := &fingerprintRecord{record: record{Status: "partial"}, ModelMatch: boolPtr(false), Attribution: &fingerprint.Attribution{Probability: floatPtr(0.9)}}
	fpPartialNoMatch := &fingerprintRecord{record: record{Status: "partial"}, ModelMatch: nil}
	fpNotModel := &fingerprintRecord{record: record{Status: "completed"}, ModelMatch: nil}
	fpFailed := &fingerprintRecord{record: record{Status: "failed"}, ModelMatch: nil}
	fpCancelled := &fingerprintRecord{record: record{Status: "cancelled"}, ModelMatch: nil}

	cases := []struct {
		name         string
		candyEnabled bool
		candy        *candyRecord
		fpEnabled    bool
		fp           *fingerprintRecord
		want         string
	}{
		{"wrong + match", true, candyWrong, true, fpMatch, "bad"},
		{"wrong + mismatch high", true, candyWrong, true, fpMismatchHigh, "bad"},
		{"wrong + mismatch low", true, candyWrong, true, fpMismatchLow, "bad"},
		{"wrong + partial mismatch", true, candyWrong, true, fpPartialMismatch, "bad"},
		{"wrong + failed", true, candyWrong, true, fpFailed, "bad"},
		{"wrong + fp disabled", true, candyWrong, false, nil, "bad"},
		{"correct + completed mismatch prob 0.9", true, candyCorrect, true, fpMismatchHigh, "bad"},
		{"correct + completed mismatch prob 0.5", true, candyCorrect, true, fpMismatchBoundary, "bad"},
		{"correct + completed mismatch prob 0.3", true, candyCorrect, true, fpMismatchLow, "unknown"},
		{"correct + completed mismatch prob nil", true, candyCorrect, true, fpMismatchNilProb, "unknown"},
		{"correct + partial mismatch", true, candyCorrect, true, fpPartialMismatch, "unknown"},
		{"failed + completed mismatch prob 0.9", true, candyFailed, true, fpMismatchHigh, "bad"},
		{"failed + completed mismatch prob 0.3", true, candyFailed, true, fpMismatchLow, "unknown"},
		{"failed + partial mismatch", true, candyFailed, true, fpPartialMismatch, "unknown"},
		{"candy disabled + completed mismatch prob 0.9", false, nil, true, fpMismatchHigh, "bad"},
		{"candy disabled + completed mismatch prob 0.3", false, nil, true, fpMismatchLow, "unknown"},
		{"candy disabled + partial mismatch", false, nil, true, fpPartialMismatch, "unknown"},
		{"correct + match", true, candyCorrect, true, fpMatch, "ok"},
		{"correct + partial match", true, candyCorrect, true, fpPartialMatch, "ok"},
		{"candy disabled + match", false, nil, true, fpMatch, "ok"},
		{"correct + fp disabled", true, candyCorrect, false, nil, "ok"},
		{"correct + not_model (nil)", true, candyCorrect, true, fpNotModel, "unknown"},
		{"correct + partial without match", true, candyCorrect, true, fpPartialNoMatch, "unknown"},
		{"correct + fp failed", true, candyCorrect, true, fpFailed, "unknown"},
		{"correct + fp cancelled", true, candyCorrect, true, fpCancelled, "unknown"},
		{"failed + match", true, candyFailed, true, fpMatch, "unknown"},
		{"skipped + match", true, candySkipped, true, fpMatch, "unknown"},
		{"failed + fp disabled", true, candyFailed, false, nil, "unknown"},
		{"candy disabled + fp failed", false, nil, true, fpFailed, "unknown"},
		{"both disabled (pelican only)", false, nil, false, nil, "unknown"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := checkVerdict(tc.candyEnabled, tc.candy, tc.fpEnabled, tc.fp); got != tc.want {
				t.Errorf("checkVerdict = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTierStateMachineTable(t *testing.T) {
	cases := []struct {
		name        string
		prevTier    string
		r0          string
		retests     []string
		wantTier    string
		wantRetests int
		wantWait    time.Duration
	}{
		{"unknown + ok", "unknown", "ok", nil, "healthy", 0, 0},
		{"healthy + ok", "healthy", "ok", nil, "healthy", 0, 0},
		{"unknown + unknown", "unknown", "unknown", nil, "unknown", 0, 0},
		{"healthy + unknown", "healthy", "unknown", nil, "unknown", 0, 0},
		{"healthy + bad,bad,bad", "healthy", "bad", []string{"bad", "bad"}, "degraded", 2, 0},
		{"unknown + bad,bad,bad", "unknown", "bad", []string{"bad", "bad"}, "degraded", 2, 0},
		{"healthy + bad,ok", "healthy", "bad", []string{"ok"}, "unknown", 1, 0},
		{"healthy + bad,unknown", "healthy", "bad", []string{"unknown"}, "unknown", 1, 0},
		{"healthy + bad,bad,ok", "healthy", "bad", []string{"bad", "ok"}, "unknown", 2, 0},
		{"healthy + bad,bad,unknown", "healthy", "bad", []string{"bad", "unknown"}, "unknown", 2, 0},
		{"degraded + bad", "degraded", "bad", nil, "degraded", 0, 0},
		{"degraded + unknown", "degraded", "unknown", nil, "degraded", 0, 0},
		{"degraded + ok -> wait 240s -> ok,ok", "degraded", "ok", []string{"ok", "ok"}, "healthy", 2, 240 * time.Second},
		{"degraded + ok -> wait 240s -> bad", "degraded", "ok", []string{"bad"}, "degraded", 1, 240 * time.Second},
		{"degraded + ok -> wait 240s -> unknown", "degraded", "ok", []string{"unknown"}, "degraded", 1, 240 * time.Second},
		{"degraded + ok -> wait 240s -> ok,bad", "degraded", "ok", []string{"ok", "bad"}, "degraded", 2, 240 * time.Second},
		{"degraded + ok -> wait 240s -> ok,unknown", "degraded", "ok", []string{"ok", "unknown"}, "degraded", 2, 240 * time.Second},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupTest(t)
			var waited time.Duration
			sleepWithContext = func(_ context.Context, d time.Duration) error {
				waited += d
				return nil
			}
			idx := 0
			got, ok := advanceTier(context.Background(), tc.prevTier, tc.r0, func() (string, bool) {
				if idx >= len(tc.retests) {
					t.Fatalf("unexpected extra retest #%d", idx+1)
				}
				v := tc.retests[idx]
				idx++
				return v, true
			})
			if !ok || got != tc.wantTier || idx != tc.wantRetests || waited != tc.wantWait {
				t.Fatalf("got=(%q,%v) retests=%d waited=%v, want=(%q,true) retests=%d waited=%v",
					got, ok, idx, waited, tc.wantTier, tc.wantRetests, tc.wantWait)
			}
		})
	}

	// Cancellation during the 240s recovery wait returns ok=false without changing tier.
	t.Run("cancelled_during_recovery_wait", func(t *testing.T) {
		setupTest(t)
		ctx, cancel := context.WithCancel(context.Background())
		var waited time.Duration
		sleepWithContext = func(c context.Context, d time.Duration) error {
			waited = d
			cancel()
			return c.Err()
		}
		got, ok := advanceTier(ctx, "degraded", "ok", func() (string, bool) {
			t.Fatal("retest must not run after cancel during wait")
			return "", false
		})
		if ok || got != "degraded" || waited != 240*time.Second {
			t.Fatalf("got=(%q,%v) waited=%v", got, ok, waited)
		}
	})
}

func TestScheduleSlotComputationAndRestart(t *testing.T) {
	setupTest(t)
	now := time.Date(2026, 12, 21, 10, 0, 10, 0, shanghaiLoc)
	nowFunc = func() time.Time { return now }
	records.Schedule.LastSlot = "2026-12-20 18:00"
	records.Schedule.Settings.Tests = []string{"candy"}
	pluginCfg.ManagementKey = "key"

	var authCalls atomic.Int32
	hostCall = streamHost(func(method string, _ any) (json.RawMessage, error) {
		switch method {
		case "host.auth.list":
			authCalls.Add(1)
			return json.RawMessage(`{"files":[{"id":"a","name":"a.json","provider":"codex","priority":30}]}`), nil
		case "host.model.execute_stream":
			return mockModelResponse("21"), nil
		}
		return nil, fmt.Errorf("unexpected %s", method)
	})

	// At 10:00:10 with LastSlot = previous day 18:00, one round runs.
	schedulerTick(activeRuns)
	waitActiveRuns()
	if records.Schedule.LastSlot != "2026-12-21 10:00" || len(records.Schedule.Rounds) != 1 || records.Schedule.Rounds[0].Slot != "2026-12-21 10:00" || records.Schedule.Rounds[0].Status != "completed" {
		t.Fatalf("after 10:00:10 tick: lastSlot=%q rounds=%+v", records.Schedule.LastSlot, records.Schedule.Rounds)
	}

	// At 10:00:40, nothing new runs.
	now = time.Date(2026, 12, 21, 10, 0, 40, 0, shanghaiLoc)
	schedulerTick(activeRuns)
	waitActiveRuns()
	if len(records.Schedule.Rounds) != 1 || authCalls.Load() != 1 {
		t.Fatalf("unexpected second run at 10:00:40: rounds=%d authCalls=%d", len(records.Schedule.Rounds), authCalls.Load())
	}

	// Restart (reload persisted state from disk): LastSlot survives and 10:00 is not repeated.
	records, loaded = emptyState(), false
	loadState()
	now = time.Date(2026, 12, 21, 10, 5, 0, 0, shanghaiLoc)
	schedulerTick(activeRuns)
	waitActiveRuns()
	if records.Schedule.LastSlot != "2026-12-21 10:00" || len(records.Schedule.Rounds) != 1 {
		t.Fatalf("after restart: lastSlot=%q rounds=%d", records.Schedule.LastSlot, len(records.Schedule.Rounds))
	}

	// CPA was down past 18:00 (> 60 min in the past -> 19:05): 18:00 is recorded as missed with no tests.
	now = time.Date(2026, 12, 21, 19, 5, 0, 0, shanghaiLoc)
	schedulerTick(activeRuns)
	waitActiveRuns()
	if records.Schedule.LastSlot != "2026-12-21 18:00" || len(records.Schedule.Rounds) != 2 {
		t.Fatalf("missed slot: lastSlot=%q rounds=%+v", records.Schedule.LastSlot, records.Schedule.Rounds)
	}
	missed := records.Schedule.Rounds[1]
	if missed.Status != "missed" || missed.Slot != "2026-12-21 18:00" || missed.Trigger != "schedule" || len(missed.Credentials) != 0 || authCalls.Load() != 1 {
		t.Fatalf("unexpected missed round: %+v authCalls=%d", missed, authCalls.Load())
	}

	// When Enabled is false, slots do not run and are not recorded as missed, while LastSlot still advances.
	records.Schedule.Settings.Enabled = false
	now = time.Date(2026, 12, 22, 19, 5, 0, 0, shanghaiLoc)
	schedulerTick(activeRuns)
	waitActiveRuns()
	if records.Schedule.LastSlot != "2026-12-22 18:00" || len(records.Schedule.Rounds) != 2 {
		t.Fatalf("disabled scheduler should advance LastSlot without running/recording: lastSlot=%q rounds=%d", records.Schedule.LastSlot, len(records.Schedule.Rounds))
	}
	// Re-enabling later at 19:10 does not fire stale slots.
	records.Schedule.Settings.Enabled = true
	now = time.Date(2026, 12, 22, 19, 10, 0, 0, shanghaiLoc)
	schedulerTick(activeRuns)
	waitActiveRuns()
	if len(records.Schedule.Rounds) != 2 {
		t.Fatalf("re-enabling fired stale slots: rounds=%+v", records.Schedule.Rounds)
	}

	// Never run more than one round per wake even if two slots are due within 60 min.
	records.Schedule.Settings.Times = []string{"10:00", "10:15"}
	records.Schedule.LastSlot = "2026-12-22 18:00"
	now = time.Date(2026, 12, 23, 10, 20, 0, 0, shanghaiLoc)
	schedulerTick(activeRuns)
	waitActiveRuns()
	if records.Schedule.LastSlot != "2026-12-23 10:00" || len(records.Schedule.Rounds) != 3 {
		t.Fatalf("first wake must run at most one slot: lastSlot=%q rounds=%d", records.Schedule.LastSlot, len(records.Schedule.Rounds))
	}
	schedulerTick(activeRuns)
	waitActiveRuns()
	if records.Schedule.LastSlot != "2026-12-23 10:15" || len(records.Schedule.Rounds) != 4 {
		t.Fatalf("second wake must run next slot: lastSlot=%q rounds=%d", records.Schedule.LastSlot, len(records.Schedule.Rounds))
	}
}

func TestSchedulerLifecycleSingleGoroutine(t *testing.T) {
	setupTest(t)
	schedulerInterval = 5 * time.Millisecond
	now := time.Date(2026, 12, 21, 9, 0, 0, 0, shanghaiLoc)
	nowFunc = func() time.Time { return now }

	HandleMethod("plugin.register", nil)
	gen1 := activeRuns
	if !gen1.schedulerStarted {
		t.Fatal("register did not start scheduler")
	}
	// Reconfigure while running must not start a second scheduler or swap generation.
	HandleMethod("plugin.reconfigure", nil)
	if activeRuns != gen1 {
		t.Fatal("reconfigure replaced live generation")
	}
	Quiesce()
	if gen1.ctx.Err() == nil {
		t.Fatal("Quiesce did not stop scheduler generation")
	}
	// Reconfigure after Quiesce installs a fresh generation with one scheduler goroutine.
	HandleMethod("plugin.reconfigure", nil)
	if activeRuns == gen1 || !activeRuns.schedulerStarted {
		t.Fatal("reconfigure after Quiesce did not start fresh scheduler")
	}
}

type recordedPatch struct {
	Method      string
	Path        string
	Auth        string
	ContentType string
	Name        string
	Priority    int
}

func TestScheduleRoundDegradeUnknownAndPriorityApplication(t *testing.T) {
	setupTest(t)
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, shanghaiLoc)
	nowFunc = func() time.Time { return now }

	var muAnswers sync.Mutex
	var patches []recordedPatch
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Name     string `json:"name"`
			Priority int    `json:"priority"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode patch body: %v", err)
		}
		muAnswers.Lock()
		patches = append(patches, recordedPatch{
			Method:      r.Method,
			Path:        r.URL.Path,
			Auth:        r.Header.Get("Authorization"),
			ContentType: r.Header.Get("Content-Type"),
			Name:        body.Name,
			Priority:    body.Priority,
		})
		muAnswers.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer srv.Close()

	pluginCfg.ManagementKey = "secret-mgmt-key"
	pluginCfg.ManagementURL = srv.URL

	// Tests: candy + pelican (pelican runs once per credential, never on retests, never affects verdicts).
	records.Schedule.Settings.Tests = []string{"candy", "pelican"}
	records.Schedule.Tiers["a"] = tierState{Tier: "healthy", Since: now.Add(-24 * time.Hour)}
	records.Schedule.Tiers["b"] = tierState{Tier: "healthy", Since: now.Add(-24 * time.Hour)}
	records.Schedule.Tiers["locked"] = tierState{Tier: "healthy", Since: now.Add(-24 * time.Hour)}
	records.Schedule.Settings.Locked = []string{"locked"}

	// a: bad, bad, bad -> degraded (PATCH 1)
	// b: bad, ok -> unknown (PATCH 20)
	// locked: bad, bad, bad -> degraded (NEVER PATCHed)
	candySeq := map[string][]string{
		"a":      {"20", "20", "20"},
		"b":      {"20", "21"},
		"locked": {"20", "20", "20"},
	}
	pelicanCalls := map[string]int{}

	hostCall = streamHost(func(method string, payload any) (json.RawMessage, error) {
		switch method {
		case "host.auth.list":
			return json.RawMessage(`{"files":[
				{"id":"a","name":"a.json","provider":"codex","priority":30},
				{"id":"b","name":"b.json","provider":"codex","priority":30},
				{"id":"locked","name":"c.json","provider":"codex","priority":30},
				{"id":"cooling","name":"d.json","provider":"codex","priority":30,"unavailable":true},
				{"id":"off","name":"e.json","provider":"codex","priority":30,"disabled":true},
				{"id":"claude","name":"f.json","provider":"claude","priority":30},
				{"id":"cfg","name":"g.json","provider":"codex","source":"config","runtime_only":true}
			]}`), nil
		case "host.model.execute_stream":
			authID := payload.(map[string]any)["auth_id"].(string)
			_, prompt := sentTurn(payload)
			muAnswers.Lock()
			defer muAnswers.Unlock()
			if strings.Contains(prompt, "糖果") {
				seq := candySeq[authID]
				ans := seq[0]
				candySeq[authID] = seq[1:]
				return mockModelResponse(ans), nil
			}
			pelicanCalls[authID]++
			return mockModelResponse("```html\n<svg>" + authID + "</svg>\n```"), nil
		}
		return nil, fmt.Errorf("unexpected %s", method)
	})

	resp := scheduleRunResponse([]byte(`{}`))
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST /schedule/run = %d %s", resp.StatusCode, resp.Body)
	}
	waitActiveRuns()

	if len(records.Schedule.Rounds) != 1 {
		t.Fatalf("expected 1 round, got %d", len(records.Schedule.Rounds))
	}
	round := records.Schedule.Rounds[0]
	if round.Status != "completed" || round.Trigger != "manual" || round.Note != "" {
		t.Fatalf("round = %+v", round)
	}
	// Disabled, claude, and config-backed credentials excluded; 4 file-backed enabled Codex credentials remain.
	if len(round.Credentials) != 4 {
		t.Fatalf("got %d credentials, want 4: %+v", len(round.Credentials), round.Credentials)
	}
	byID := map[string]roundCredential{}
	for _, rc := range round.Credentials {
		byID[rc.ID] = rc
	}
	if a := byID["a"]; !slices.Equal(a.Checks, []string{"bad", "bad", "bad"}) || a.TierBefore != "healthy" || a.TierAfter != "degraded" || a.PriorityBefore != 30 || a.PriorityAfter != 1 || !a.Applied || len(a.CandyRecords) != 3 || a.PelicanRecord == "" {
		t.Fatalf("cred a = %+v", a)
	}
	if b := byID["b"]; !slices.Equal(b.Checks, []string{"bad", "ok"}) || b.TierBefore != "healthy" || b.TierAfter != "unknown" || b.PriorityBefore != 30 || b.PriorityAfter != 20 || !b.Applied || len(b.CandyRecords) != 2 || b.PelicanRecord == "" {
		t.Fatalf("cred b = %+v", b)
	}
	if l := byID["locked"]; !slices.Equal(l.Checks, []string{"bad", "bad", "bad"}) || l.TierAfter != "degraded" || l.PriorityBefore != 30 || l.PriorityAfter != 30 || l.Applied {
		t.Fatalf("cred locked = %+v", l)
	}
	if c := byID["cooling"]; c.Skipped != "不可用（冷却或额度耗尽）" || c.TierAfter != "unknown" || c.PriorityAfter != 30 || c.Applied {
		t.Fatalf("cred cooling = %+v", c)
	}
	// Pelican ran strictly once per tested credential (not on retests).
	for _, id := range []string{"a", "b", "locked"} {
		if pelicanCalls[id] != 1 {
			t.Errorf("pelicanCalls[%s] = %d, want 1", id, pelicanCalls[id])
		}
	}
	// Normal per-test history received all records.
	if len(records.Candies["a"]) != 3 || len(records.Candies["b"]) != 2 || len(records.Pelicans["a"]) != 1 {
		t.Fatalf("per-test history counts wrong: a=%d b=%d pel=%d", len(records.Candies["a"]), len(records.Candies["b"]), len(records.Pelicans["a"]))
	}
	// Exactly 2 PATCHes sent (a -> 1, b -> 20) with exact method, path, headers, and JSON body; locked never PATCHed.
	if len(patches) != 2 {
		t.Fatalf("patches = %+v, want 2", patches)
	}
	wantByName := map[string]int{"a": 1, "b": 20}
	for _, p := range patches {
		if p.Method != http.MethodPatch || p.Path != "/v8/management/credentials/fields" || p.Auth != "Bearer secret-mgmt-key" || p.ContentType != "application/json" {
			t.Fatalf("unexpected patch request: %+v", p)
		}
		if wantPrio, ok := wantByName[p.Name]; !ok || p.Priority != wantPrio {
			t.Fatalf("unexpected patch payload: %+v", p)
		}
	}
	if records.Schedule.Tiers["a"].Tier != "degraded" || records.Schedule.Tiers["b"].Tier != "unknown" || records.Schedule.Tiers["locked"].Tier != "degraded" {
		t.Fatalf("tiers = %+v", records.Schedule.Tiers)
	}
	if _, exists := records.Schedule.Tiers["cooling"]; exists {
		t.Fatal("skipped unavailable credential must not have tier updated")
	}
}

func TestScheduleRecoveryWaitAndPriorityPolicies(t *testing.T) {
	t.Run("recovery_240s_wait", func(t *testing.T) {
		setupTest(t)
		now := time.Date(2026, 12, 21, 10, 0, 0, 0, shanghaiLoc)
		nowFunc = func() time.Time { return now }

		var patchedPriority atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Priority int `json:"priority"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			patchedPriority.Store(int32(body.Priority))
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		pluginCfg.ManagementKey = "key"
		pluginCfg.ManagementURL = srv.URL
		records.Schedule.Settings.Tests = []string{"candy"}
		records.Schedule.Tiers["a"] = tierState{Tier: "degraded", Since: now.Add(-12 * time.Hour)}

		var waited time.Duration
		sleepWithContext = func(_ context.Context, d time.Duration) error {
			waited += d
			return nil
		}
		hostCall = streamHost(func(method string, _ any) (json.RawMessage, error) {
			switch method {
			case "host.auth.list":
				return json.RawMessage(`{"files":[{"id":"a","name":"a.json","provider":"codex","priority":1}]}`), nil
			case "host.model.execute_stream":
				return mockModelResponse("21"), nil
			}
			return nil, fmt.Errorf("unexpected %s", method)
		})

		scheduleRunResponse([]byte(`{}`))
		waitActiveRuns()
		rc := records.Schedule.Rounds[0].Credentials[0]
		if waited != 240*time.Second || !slices.Equal(rc.Checks, []string{"ok", "ok", "ok"}) || rc.TierAfter != "healthy" || patchedPriority.Load() != 30 || !rc.Applied {
			t.Fatalf("recovery failed: waited=%v rc=%+v patched=%d", waited, rc, patchedPriority.Load())
		}
	})

	t.Run("all_degraded_sends_no_patch", func(t *testing.T) {
		setupTest(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("all-degraded round must not send any PATCH")
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		pluginCfg.ManagementKey = "key"
		pluginCfg.ManagementURL = srv.URL
		records.Schedule.Settings.Tests = []string{"candy"}
		hostCall = streamHost(func(method string, _ any) (json.RawMessage, error) {
			switch method {
			case "host.auth.list":
				return json.RawMessage(`{"files":[{"id":"a","name":"a.json","provider":"codex","priority":30},{"id":"b","name":"b.json","provider":"codex","priority":30}]}`), nil
			case "host.model.execute_stream":
				return mockModelResponse("20"), nil
			}
			return nil, fmt.Errorf("unexpected %s", method)
		})

		scheduleRunResponse([]byte(`{}`))
		waitActiveRuns()
		round := records.Schedule.Rounds[0]
		if round.Note != "全部凭证判定为降智，疑似上游整体波动，本轮不调整优先级" {
			t.Fatalf("note = %q", round.Note)
		}
		// Tiers are still recorded.
		if records.Schedule.Tiers["a"].Tier != "degraded" || records.Schedule.Tiers["b"].Tier != "degraded" {
			t.Fatalf("tiers not recorded: %+v", records.Schedule.Tiers)
		}
	})

	t.Run("all_degraded_with_active_apikey_fallback_demotes_oauth", func(t *testing.T) {
		setupTest(t)
		var patchMu sync.Mutex
		var patches []recordedPatch
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Name     string `json:"name"`
				Priority int    `json:"priority"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode patch body: %v", err)
			}
			patchMu.Lock()
			patches = append(patches, recordedPatch{Method: r.Method, Path: r.URL.Path, Name: body.Name, Priority: body.Priority})
			patchMu.Unlock()
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		pluginCfg.ManagementKey = "key"
		pluginCfg.ManagementURL = srv.URL
		records.Schedule.Settings.Tests = []string{"candy"}
		hostCall = streamHost(func(method string, payload any) (json.RawMessage, error) {
			switch method {
			case "host.auth.list":
				return json.RawMessage(`{"files":[
					{"id":"a","name":"a.json","provider":"codex","priority":30},
					{"id":"b","name":"b.json","provider":"codex","priority":30},
					{"id":"fallback","name":"fallback","provider":"codex","source":"config:codex[1]","account_type":"api_key","priority":10}
				]}`), nil
			case "host.model.execute_stream":
				if payload.(map[string]any)["auth_id"] == "fallback" {
					t.Errorf("codex api-key fallback must not be probed")
				}
				return mockModelResponse("20"), nil
			}
			return nil, fmt.Errorf("unexpected %s", method)
		})

		scheduleRunResponse([]byte(`{}`))
		waitActiveRuns()
		round := records.Schedule.Rounds[0]
		if round.Note != "全部 OAuth 凭证判定为降智，已降级以切换至 Codex API Key 备用" {
			t.Fatalf("note = %q", round.Note)
		}
		if len(round.Credentials) != 2 || len(patches) != 2 {
			t.Fatalf("creds=%+v patches=%+v", round.Credentials, patches)
		}
		patched := map[string]int{}
		for _, p := range patches {
			patched[p.Name] = p.Priority
		}
		if patched["a"] != 1 || patched["b"] != 1 {
			t.Fatalf("patched = %+v, want a=1 b=1", patched)
		}
		for _, rc := range round.Credentials {
			if rc.TierAfter != "degraded" || rc.PriorityAfter != 1 || !rc.Applied {
				t.Fatalf("unexpected rc = %+v", rc)
			}
		}
	})

	for _, tc := range []struct {
		name     string
		fallback string
	}{
		{"priority_equal_degraded", `{"id":"fallback","provider":"codex","source":"config:codex[1]","priority":1}`},
		{"priority_below_degraded", `{"id":"fallback","provider":"codex","source":"config:codex[1]","priority":0}`},
		{"disabled", `{"id":"fallback","provider":"codex","source":"config:codex[1]","priority":10,"disabled":true}`},
		{"unavailable", `{"id":"fallback","provider":"codex","source":"config:codex[1]","priority":10,"unavailable":true}`},
	} {
		t.Run("all_degraded_guard_blocks_when_fallback_"+tc.name, func(t *testing.T) {
			setupTest(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("fallback %s must keep all-degraded guard active", tc.name)
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()
			pluginCfg.ManagementKey = "key"
			pluginCfg.ManagementURL = srv.URL
			records.Schedule.Settings.Tests = []string{"candy"}
			filesJSON := fmt.Sprintf(`{"files":[{"id":"a","name":"a.json","provider":"codex","priority":30},{"id":"b","name":"b.json","provider":"codex","priority":30},%s]}`, tc.fallback)
			hostCall = streamHost(func(method string, _ any) (json.RawMessage, error) {
				switch method {
				case "host.auth.list":
					return json.RawMessage(filesJSON), nil
				case "host.model.execute_stream":
					return mockModelResponse("20"), nil
				}
				return nil, fmt.Errorf("unexpected %s", method)
			})

			scheduleRunResponse([]byte(`{}`))
			waitActiveRuns()
			round := records.Schedule.Rounds[0]
			if round.Note != "全部凭证判定为降智，疑似上游整体波动，本轮不调整优先级" {
				t.Fatalf("note = %q", round.Note)
			}
			for _, rc := range round.Credentials {
				if rc.Applied || rc.PriorityAfter != 30 {
					t.Fatalf("unexpected rc = %+v", rc)
				}
			}
		})
	}

	t.Run("all_degraded_already_demoted_with_active_fallback_retains_priority", func(t *testing.T) {
		setupTest(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("already-demoted OAuth accounts must not send PATCH")
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		pluginCfg.ManagementKey = "key"
		pluginCfg.ManagementURL = srv.URL
		records.Schedule.Settings.Tests = []string{"candy"}
		hostCall = streamHost(func(method string, _ any) (json.RawMessage, error) {
			switch method {
			case "host.auth.list":
				return json.RawMessage(`{"files":[
					{"id":"a","name":"a.json","provider":"codex","priority":1},
					{"id":"b","name":"b.json","provider":"codex","priority":1},
					{"id":"fallback","name":"fallback","provider":"codex","source":"config:codex[1]","priority":10}
				]}`), nil
			case "host.model.execute_stream":
				return mockModelResponse("20"), nil
			}
			return nil, fmt.Errorf("unexpected %s", method)
		})

		scheduleRunResponse([]byte(`{}`))
		waitActiveRuns()
		round := records.Schedule.Rounds[0]
		if round.Note != "全部 OAuth 凭证判定为降智，已保留当前优先级以使用 Codex API Key 备用" {
			t.Fatalf("note = %q", round.Note)
		}
		for _, rc := range round.Credentials {
			if rc.Applied || rc.PriorityAfter != 1 {
				t.Fatalf("unexpected rc = %+v", rc)
			}
		}
	})

	t.Run("all_degraded_with_active_fallback_and_auto_priority_off", func(t *testing.T) {
		setupTest(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("AutoPriority=false must not send PATCH")
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		pluginCfg.ManagementKey = "key"
		pluginCfg.ManagementURL = srv.URL
		records.Schedule.Settings.Tests = []string{"candy"}
		records.Schedule.Settings.AutoPriority = false
		hostCall = streamHost(func(method string, _ any) (json.RawMessage, error) {
			switch method {
			case "host.auth.list":
				return json.RawMessage(`{"files":[
					{"id":"a","name":"a.json","provider":"codex","priority":30},
					{"id":"b","name":"b.json","provider":"codex","priority":30},
					{"id":"fallback","name":"fallback","provider":"codex","source":"config:codex[1]","priority":10}
				]}`), nil
			case "host.model.execute_stream":
				return mockModelResponse("20"), nil
			}
			return nil, fmt.Errorf("unexpected %s", method)
		})

		scheduleRunResponse([]byte(`{}`))
		waitActiveRuns()
		round := records.Schedule.Rounds[0]
		if round.Note != "自动调整已关闭，仅记录" {
			t.Fatalf("note = %q", round.Note)
		}
		for _, rc := range round.Credentials {
			if rc.PriorityBefore != 30 || rc.PriorityAfter != 1 || rc.Applied {
				t.Fatalf("unexpected rc = %+v", rc)
			}
		}
	})

	t.Run("auto_priority_off", func(t *testing.T) {
		setupTest(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("AutoPriority=false must not send PATCH")
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		pluginCfg.ManagementKey = "key"
		pluginCfg.ManagementURL = srv.URL
		records.Schedule.Settings.Tests = []string{"candy"}
		records.Schedule.Settings.AutoPriority = false
		hostCall = streamHost(func(method string, _ any) (json.RawMessage, error) {
			switch method {
			case "host.auth.list":
				return json.RawMessage(`{"files":[{"id":"a","name":"a.json","provider":"codex","priority":5}]}`), nil
			case "host.model.execute_stream":
				return mockModelResponse("21"), nil
			}
			return nil, fmt.Errorf("unexpected %s", method)
		})

		scheduleRunResponse([]byte(`{}`))
		waitActiveRuns()
		round := records.Schedule.Rounds[0]
		rc := round.Credentials[0]
		if round.Note != "自动调整已关闭，仅记录" || rc.PriorityBefore != 5 || rc.PriorityAfter != 30 || rc.Applied {
			t.Fatalf("auto_priority_off: note=%q rc=%+v", round.Note, rc)
		}
	})

	t.Run("missing_management_key", func(t *testing.T) {
		setupTest(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("missing management-key must not send PATCH")
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		pluginCfg.ManagementKey = ""
		pluginCfg.ManagementURL = srv.URL
		records.Schedule.Settings.Tests = []string{"candy"}
		hostCall = streamHost(func(method string, _ any) (json.RawMessage, error) {
			switch method {
			case "host.auth.list":
				return json.RawMessage(`{"files":[{"id":"a","name":"a.json","provider":"codex","priority":5}]}`), nil
			case "host.model.execute_stream":
				return mockModelResponse("21"), nil
			}
			return nil, fmt.Errorf("unexpected %s", method)
		})

		scheduleRunResponse([]byte(`{}`))
		waitActiveRuns()
		round := records.Schedule.Rounds[0]
		if round.Note != "未配置管理密钥，未调整优先级" || round.Credentials[0].Applied {
			t.Fatalf("missing key: note=%q rc=%+v", round.Note, round.Credentials[0])
		}
	})

	for _, status := range []int{401, 403} {
		t.Run(fmt.Sprintf("http_%d_stops_remaining_patches", status), func(t *testing.T) {
			setupTest(t)
			var patchCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				patchCalls.Add(1)
				w.WriteHeader(status)
			}))
			defer srv.Close()
			pluginCfg.ManagementKey = "bad-key"
			pluginCfg.ManagementURL = srv.URL
			records.Schedule.Settings.Tests = []string{"candy"}
			hostCall = streamHost(func(method string, _ any) (json.RawMessage, error) {
				switch method {
				case "host.auth.list":
					return json.RawMessage(`{"files":[{"id":"a","name":"a.json","provider":"codex","priority":5},{"id":"b","name":"b.json","provider":"codex","priority":5}]}`), nil
				case "host.model.execute_stream":
					return mockModelResponse("21"), nil
				}
				return nil, fmt.Errorf("unexpected %s", method)
			})

			scheduleRunResponse([]byte(`{}`))
			waitActiveRuns()
			round := records.Schedule.Rounds[0]
			wantNote := fmt.Sprintf("管理密钥无效，已停止调整（HTTP %d）", status)
			if patchCalls.Load() != 1 || round.Note != wantNote || round.Credentials[0].Applied || round.Credentials[0].Error != fmt.Sprintf("HTTP %d", status) || round.Credentials[1].Applied || round.Credentials[1].Error != "" {
				t.Fatalf("status=%d calls=%d note=%q creds=%+v", status, patchCalls.Load(), round.Note, round.Credentials)
			}
		})
	}

	t.Run("http_500_and_transport_error_continue", func(t *testing.T) {
		setupTest(t)
		var patchCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if patchCalls.Load() == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		baseTransport := managementHTTPClient.Transport
		managementHTTPClient = &http.Client{
			Timeout:       managementHTTPClient.Timeout,
			CheckRedirect: managementHTTPClient.CheckRedirect,
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if patchCalls.Add(1) == 2 {
					return nil, errors.New("dial failed with Bearer secret-token-xyz and repeat secret-token-xyz " + strings.Repeat("x", 250))
				}
				return baseTransport.RoundTrip(r)
			}),
		}

		pluginCfg.ManagementKey = "secret-token-xyz"
		pluginCfg.ManagementURL = srv.URL
		records.Schedule.Settings.Tests = []string{"candy"}
		hostCall = streamHost(func(method string, _ any) (json.RawMessage, error) {
			switch method {
			case "host.auth.list":
				return json.RawMessage(`{"files":[
					{"id":"a","name":"a.json","provider":"codex","priority":5},
					{"id":"b","name":"b.json","provider":"codex","priority":5},
					{"id":"c","name":"c.json","provider":"codex","priority":5}
				]}`), nil
			case "host.model.execute_stream":
				return mockModelResponse("21"), nil
			}
			return nil, fmt.Errorf("unexpected %s", method)
		})

		scheduleRunResponse([]byte(`{}`))
		waitActiveRuns()
		round := records.Schedule.Rounds[0]
		if patchCalls.Load() != 3 || round.Credentials[0].Applied || round.Credentials[0].Error != "HTTP 500" ||
			round.Credentials[1].Applied ||
			strings.Contains(round.Credentials[1].Error, "secret-token-xyz") ||
			!strings.Contains(round.Credentials[1].Error, "Bearer *** and repeat ***") ||
			len([]rune(round.Credentials[1].Error)) > 201 ||
			!round.Credentials[2].Applied || round.Credentials[2].Error != "" {
			t.Fatalf("calls=%d creds=%+v", patchCalls.Load(), round.Credentials)
		}
	})

	t.Run("redirect_302_not_followed_and_fails", func(t *testing.T) {
		setupTest(t)
		var patchCalls, followedCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/followed" {
				followedCalls.Add(1)
				w.WriteHeader(http.StatusOK)
				return
			}
			if patchCalls.Add(1) == 1 {
				w.Header().Set("Location", "/followed")
				w.WriteHeader(http.StatusFound)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		pluginCfg.ManagementKey = "key"
		pluginCfg.ManagementURL = srv.URL
		records.Schedule.Settings.Tests = []string{"candy"}
		hostCall = streamHost(func(method string, _ any) (json.RawMessage, error) {
			switch method {
			case "host.auth.list":
				return json.RawMessage(`{"files":[{"id":"a","name":"a.json","provider":"codex","priority":5},{"id":"b","name":"b.json","provider":"codex","priority":5}]}`), nil
			case "host.model.execute_stream":
				return mockModelResponse("21"), nil
			}
			return nil, fmt.Errorf("unexpected %s", method)
		})

		scheduleRunResponse([]byte(`{}`))
		waitActiveRuns()
		round := records.Schedule.Rounds[0]
		if followedCalls.Load() != 0 || patchCalls.Load() != 2 ||
			round.Credentials[0].Applied || round.Credentials[0].Error != "HTTP 302" ||
			!round.Credentials[1].Applied || round.Credentials[1].Error != "" {
			t.Fatalf("redirect: followed=%d calls=%d creds=%+v", followedCalls.Load(), patchCalls.Load(), round.Credentials)
		}
	})

	t.Run("invalid_management_url_skips_patches", func(t *testing.T) {
		setupTest(t)
		pluginCfg = pluginConfig{ManagementKey: "key", ManagementURL: "", ManagementURLOK: false}
		records.Schedule.Settings.Tests = []string{"candy"}
		hostCall = streamHost(func(method string, _ any) (json.RawMessage, error) {
			switch method {
			case "host.auth.list":
				return json.RawMessage(`{"files":[{"id":"a","name":"a.json","provider":"codex","priority":5}]}`), nil
			case "host.model.execute_stream":
				return mockModelResponse("21"), nil
			}
			return nil, fmt.Errorf("unexpected %s", method)
		})

		scheduleRunResponse([]byte(`{}`))
		waitActiveRuns()
		round := records.Schedule.Rounds[0]
		if round.Note != "management-url 无效，未调整优先级" || round.Credentials[0].Applied {
			t.Fatalf("invalid url round: note=%q rc=%+v", round.Note, round.Credentials[0])
		}
	})
}

func TestScheduleBusyTimeoutAndCancel(t *testing.T) {
	t.Run("busy_credential_times_out", func(t *testing.T) {
		setupTest(t)
		records.Schedule.Settings.Tests = []string{"candy"}
		scheduleBusyPollInterval = 10 * time.Second
		scheduleBusyWaitTimeout = 30 * time.Minute
		var polls int
		sleepWithContext = func(_ context.Context, d time.Duration) error {
			polls++
			return nil
		}
		running["busy"] = &progress{Test: "candy", Model: "m", Total: 1}
		hostCall = streamHost(func(method string, _ any) (json.RawMessage, error) {
			if method == "host.auth.list" {
				return json.RawMessage(`{"files":[{"id":"busy","name":"busy.json","provider":"codex","priority":20}]}`), nil
			}
			t.Fatalf("busy credential must not execute model requests: %s", method)
			return nil, nil
		})

		scheduleRunResponse([]byte(`{}`))
		waitActiveRuns()
		rc := records.Schedule.Rounds[0].Credentials[0]
		if rc.Skipped != "手动测试占用中" || polls != 180 {
			t.Fatalf("busy timeout: rc=%+v polls=%d", rc, polls)
		}
	})

	t.Run("cancel_single_credential_via_post_cancel", func(t *testing.T) {
		setupTest(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		pluginCfg.ManagementKey = "key"
		pluginCfg.ManagementURL = srv.URL
		records.Schedule.Settings.Tests = []string{"candy"}
		records.Schedule.Tiers["a"] = tierState{Tier: "healthy"}

		aStarted, releaseA := make(chan struct{}), make(chan struct{})
		hostCall = streamHost(func(method string, payload any) (json.RawMessage, error) {
			switch method {
			case "host.auth.list":
				return json.RawMessage(`{"files":[
					{"id":"a","name":"a.json","provider":"codex","priority":30},
					{"id":"b","name":"b.json","provider":"codex","priority":5}
				]}`), nil
			case "host.model.execute_stream":
				if payload.(map[string]any)["auth_id"] == "a" {
					close(aStarted)
					<-releaseA
				}
				return mockModelResponse("21"), nil
			}
			return nil, fmt.Errorf("unexpected %s", method)
		})

		scheduleRunResponse([]byte(`{}`))
		<-aStarted
		if r := cancelResponse([]byte(`{"credential_ids":["a"]}`)); r.StatusCode != 200 {
			close(releaseA)
			t.Fatalf("cancel failed: %s", r.Body)
		}
		close(releaseA)
		waitActiveRuns()

		round := records.Schedule.Rounds[0]
		if round.Status != "completed" {
			t.Fatalf("round status = %q, want completed", round.Status)
		}
		if round.Credentials[0].Skipped != "已取消" || round.Credentials[0].TierAfter != "healthy" || !round.Credentials[1].Applied || round.Credentials[1].TierAfter != "healthy" {
			t.Fatalf("creds = %+v", round.Credentials)
		}
	})
}

func TestScheduleRoutesD6(t *testing.T) {
	setupTest(t)
	now := time.Date(2026, 12, 21, 14, 0, 0, 0, shanghaiLoc)
	nowFunc = func() time.Time { return now }
	pluginCfg.ManagementKey = "super-secret-value"
	configError = "yaml warning"

	// Verify management.register includes the 4 new routes.
	var reg struct {
		Result struct {
			Routes []struct {
				Method string `json:"Method"`
				Path   string `json:"Path"`
			} `json:"routes"`
		} `json:"result"`
	}
	_ = json.Unmarshal(HandleMethod("management.register", nil), &reg)
	for _, want := range []string{"GET /schedule", "PUT /schedule", "POST /schedule/run", "GET /schedule/round"} {
		found := false
		for _, r := range reg.Result.Routes {
			if r.Method+" "+strings.TrimPrefix(r.Path, managementBase) == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("management.register missing route %s", want)
		}
	}

	// Seed 64 completed rounds + 1 missed round (65 total) to test newest-first, max 60 cap, and R1 counts.
	for i := range 64 {
		records.Schedule.Rounds = append(records.Schedule.Rounds, roundRecord{
			ID:      fmt.Sprintf("r-%02d", i),
			Trigger: "schedule",
			Status:  "completed",
			Started: now.Add(-time.Duration(65-i) * time.Minute).UTC(),
			Model:   "gpt-6.3-astra",
			Effort:  "low",
			Credentials: []roundCredential{
				{ID: "a", Name: "a.json", TierAfter: "healthy", Applied: true},
				{ID: "b", Name: "b.json", TierAfter: "unknown", Applied: false},
				{ID: "c", Name: "c.json", TierAfter: "degraded", Applied: true},
				{ID: "d", Name: "d.json", Skipped: "不可用（冷却或额度耗尽）", TierAfter: "unknown", Applied: false},
			},
		})
	}
	records.Schedule.Rounds = append(records.Schedule.Rounds, roundRecord{
		ID:          "r-64",
		Trigger:     "schedule",
		Slot:        "2026-12-21 10:00",
		Status:      "missed",
		Started:     now.Add(-time.Minute).UTC(),
		Model:       "gpt-6.3-astra",
		Effort:      "low",
		Credentials: []roundCredential{},
	})
	records.Schedule.Tiers["a"] = tierState{Tier: "healthy", Since: now.Add(-time.Hour).UTC(), LastRound: "r-64"}
	records.Schedule.Settings.Locked = []string{"off"}

	hostCall = func(method string, _ any) (json.RawMessage, error) {
		if method == "host.auth.list" {
			return json.RawMessage(`{"files":[
				{"id":"b","name":"b.json","email":"b@x.com","provider":"codex","priority":20},
				{"id":"a","name":"a.json","email":"a@x.com","provider":"codex","priority":30},
				{"id":"off","name":"c.json","email":"c@x.com","provider":"codex","priority":1,"disabled":true},
				{"id":"claude","name":"d.json","provider":"claude"}
			]}`), nil
		}
		return nil, fmt.Errorf("unexpected %s", method)
	}

	// GET /schedule
	resp := handleManagement(managementRequest{Method: http.MethodGet, Path: managementBase + "/schedule"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /schedule = %d %s", resp.StatusCode, resp.Body)
	}
	if strings.Contains(string(resp.Body), "super-secret-value") {
		t.Fatal("GET /schedule leaked management-key")
	}
	var payload struct {
		Settings         scheduleSettings   `json:"settings"`
		ManagementKeySet bool               `json:"management_key_set"`
		ConfigError      string             `json:"config_error"`
		NextRun          *string            `json:"next_run"`
		RunningRound     *roundRecord       `json:"running_round"`
		Tiers            []scheduleTierView `json:"tiers"`
		Rounds           []map[string]any   `json:"rounds"`
	}
	if err := json.Unmarshal(resp.Body, &payload); err != nil {
		t.Fatal(err)
	}
	if !payload.ManagementKeySet || payload.ConfigError != "yaml warning" || payload.RunningRound != nil {
		t.Fatalf("unexpected header fields: %+v", payload)
	}
	if payload.NextRun == nil || *payload.NextRun != "2026-12-21T18:00:00+08:00" {
		t.Fatalf("next_run = %v, want 2026-12-21T18:00:00+08:00", payload.NextRun)
	}
	// tiers: all 3 Codex auth files including disabled, ordered by name (a, b, c).
	if len(payload.Tiers) != 3 || payload.Tiers[0].ID != "a" || payload.Tiers[0].Tier != "healthy" || payload.Tiers[1].ID != "b" || payload.Tiers[1].Tier != "unknown" || payload.Tiers[2].ID != "off" || !payload.Tiers[2].Locked {
		t.Fatalf("tiers = %+v", payload.Tiers)
	}
	// rounds: newest first, max 60, without credentials field, with R1 counts.
	if len(payload.Rounds) != 60 || payload.Rounds[0]["id"] != "r-64" || payload.Rounds[59]["id"] != "r-05" {
		t.Fatalf("rounds len=%d first=%v last=%v", len(payload.Rounds), payload.Rounds[0]["id"], payload.Rounds[len(payload.Rounds)-1]["id"])
	}
	if _, hasCreds := payload.Rounds[0]["credentials"]; hasCreds {
		t.Fatal("GET /schedule rounds must omit credentials")
	}
	missedCounts, _ := payload.Rounds[0]["counts"].(map[string]any)
	if missedCounts["credentials"] != float64(0) || missedCounts["healthy"] != float64(0) || missedCounts["adjusted"] != float64(0) {
		t.Fatalf("missed round counts must be all zero: %+v", missedCounts)
	}
	completedCounts, _ := payload.Rounds[1]["counts"].(map[string]any)
	if completedCounts["credentials"] != float64(4) || completedCounts["healthy"] != float64(1) || completedCounts["unknown"] != float64(1) || completedCounts["degraded"] != float64(1) || completedCounts["adjusted"] != float64(2) {
		t.Fatalf("completed round counts = %+v", completedCounts)
	}

	// GET /schedule/round?id= returns full roundRecord; unknown returns 404.
	detail := handleManagement(managementRequest{Method: http.MethodGet, Path: managementBase + "/schedule/round", Query: url.Values{"id": {"r-64"}}})
	if detail.StatusCode != http.StatusOK || !strings.Contains(string(detail.Body), `"credentials":[`) {
		t.Fatalf("GET /schedule/round = %d %s", detail.StatusCode, detail.Body)
	}
	missing := handleManagement(managementRequest{Method: http.MethodGet, Path: managementBase + "/schedule/round", Query: url.Values{"id": {"nope"}}})
	if missing.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown round = %d, want 404", missing.StatusCode)
	}

	// PUT /schedule validation errors return 400 with Chinese message naming the field.
	badSettings := []struct {
		name   string
		mutate func(*scheduleSettings)
	}{
		{"empty_times", func(s *scheduleSettings) { s.Times = []string{} }},
		{"too_many_times", func(s *scheduleSettings) {
			s.Times = []string{"01:00", "02:00", "03:00", "04:00", "05:00", "06:00", "07:00"}
		}},
		{"bad_time_format", func(s *scheduleSettings) { s.Times = []string{"25:00"} }},
		{"duplicate_times", func(s *scheduleSettings) { s.Times = []string{"10:00", "10:00"} }},
		{"empty_tests", func(s *scheduleSettings) { s.Tests = []string{} }},
		{"too_many_tests_before_dedup", func(s *scheduleSettings) { s.Tests = []string{"candy", "candy", "candy", "candy"} }},
		{"unknown_test", func(s *scheduleSettings) { s.Tests = []string{"siwc"} }},
		{"bad_model", func(s *scheduleSettings) { s.Model = "" }},
		{"model_with_effort_for_fp", func(s *scheduleSettings) { s.Model = "gpt-6.3-astra(high)" }},
		{"bad_effort", func(s *scheduleSettings) { s.Effort = "turbo" }},
		{"bad_variant", func(s *scheduleSettings) { s.PelicanVariant = "unknown" }},
		{"priority_out_of_range", func(s *scheduleSettings) { s.Priorities.Healthy = 1001 }},
		{"priority_negative", func(s *scheduleSettings) { s.Priorities.Degraded = -1 }},
		{"priority_order_eq", func(s *scheduleSettings) { s.Priorities = tierPriorities{Healthy: 20, Unknown: 20, Degraded: 1} }},
		{"priority_order_inv", func(s *scheduleSettings) { s.Priorities = tierPriorities{Healthy: 10, Unknown: 20, Degraded: 1} }},
		{"locked_empty", func(s *scheduleSettings) { s.Locked = []string{""} }},
		{"locked_whitespace", func(s *scheduleSettings) { s.Locked = []string{"   "} }},
		{"locked_too_long", func(s *scheduleSettings) { s.Locked = []string{strings.Repeat("a", 513)} }},
		{"locked_control_char", func(s *scheduleSettings) { s.Locked = []string{"a\nb"} }},
		{"locked_nul_char", func(s *scheduleSettings) { s.Locked = []string{"a\x00b"} }},
	}
	for _, tc := range badSettings {
		t.Run("put_invalid_"+tc.name, func(t *testing.T) {
			s := defaultScheduleSettings()
			tc.mutate(&s)
			body, _ := json.Marshal(s)
			r := handleManagement(managementRequest{Method: http.MethodPut, Path: managementBase + "/schedule", Body: body})
			if r.StatusCode != http.StatusBadRequest {
				t.Errorf("%s: got %d %s, want 400", tc.name, r.StatusCode, r.Body)
			}
		})
	}
	// R10: Request body > 64 KiB rejected with 400.
	oversized := make([]byte, maxSchedulePutBody+1)
	for i := range oversized {
		oversized[i] = ' '
	}
	if r := handleManagement(managementRequest{Method: http.MethodPut, Path: managementBase + "/schedule", Body: oversized}); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("oversized PUT /schedule = %d %s, want 400", r.StatusCode, r.Body)
	}

	// Valid PUT /schedule sorts times, normalizes tests order, persists, and returns GET payload (with next_run null when disabled).
	valid := defaultScheduleSettings()
	valid.Enabled = false
	valid.Times = []string{"20:30", "08:15"}
	valid.Tests = []string{"pelican", "candy"}
	valid.Effort = "ultra"
	valid.Priorities = tierPriorities{Healthy: 50, Unknown: 25, Degraded: 0}
	valid.Locked = []string{"a", "a"}
	body, _ := json.Marshal(valid)
	putResp := handleManagement(managementRequest{Method: http.MethodPut, Path: managementBase + "/schedule", Body: body})
	if putResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /schedule = %d %s", putResp.StatusCode, putResp.Body)
	}
	var afterPut struct {
		Settings scheduleSettings `json:"settings"`
		NextRun  *string          `json:"next_run"`
	}
	_ = json.Unmarshal(putResp.Body, &afterPut)
	if !slices.Equal(afterPut.Settings.Times, []string{"08:15", "20:30"}) ||
		!slices.Equal(afterPut.Settings.Tests, []string{"candy", "pelican"}) ||
		!slices.Equal(afterPut.Settings.Locked, []string{"a"}) ||
		afterPut.NextRun != nil {
		t.Fatalf("after PUT = %+v", afterPut)
	}

	// POST /schedule/run returns 202 and concurrent POST /schedule/run returns 409 "巡检正在进行".
	started, release := make(chan struct{}), make(chan struct{})
	hostCall = streamHost(func(method string, _ any) (json.RawMessage, error) {
		switch method {
		case "host.auth.list":
			return json.RawMessage(`{"files":[{"id":"a","name":"a.json","provider":"codex","priority":30}]}`), nil
		case "host.model.execute_stream":
			select {
			case started <- struct{}{}:
			default:
			}
			<-release
			return mockModelResponse("21"), nil
		}
		return nil, fmt.Errorf("unexpected %s", method)
	})
	records.Schedule.Settings.Tests = []string{"candy"}
	run1 := handleManagement(managementRequest{Method: http.MethodPost, Path: managementBase + "/schedule/run", Body: []byte(`{}`)})
	if run1.StatusCode != http.StatusAccepted {
		close(release)
		t.Fatalf("first POST /schedule/run = %d %s", run1.StatusCode, run1.Body)
	}
	var startedResp struct {
		RoundID string `json:"round_id"`
	}
	_ = json.Unmarshal(run1.Body, &startedResp)
	<-started

	// Second concurrent run gets 409 "巡检正在进行".
	run2 := handleManagement(managementRequest{Method: http.MethodPost, Path: managementBase + "/schedule/run", Body: []byte(`{}`)})
	if run2.StatusCode != http.StatusConflict || !strings.Contains(string(run2.Body), "巡检正在进行") {
		close(release)
		t.Fatalf("concurrent POST /schedule/run = %d %s", run2.StatusCode, run2.Body)
	}

	// GET /schedule/round?id=<running> returns the live running round.
	live := handleManagement(managementRequest{Method: http.MethodGet, Path: managementBase + "/schedule/round", Query: url.Values{"id": {startedResp.RoundID}}})
	if live.StatusCode != http.StatusOK || !strings.Contains(string(live.Body), `"status":"running"`) {
		close(release)
		t.Fatalf("live round = %d %s", live.StatusCode, live.Body)
	}
	close(release)
	waitActiveRuns()
}

func TestScheduleFingerprintAndQuiesceCancel(t *testing.T) {
	t.Run("fingerprint_records_saved_with_default_concurrency", func(t *testing.T) {
		setupTest(t)
		records.Schedule.Settings.Tests = []string{"fingerprint"}
		records.Schedule.Settings.Model = "test-model"
		hostCall = streamHost(func(method string, _ any) (json.RawMessage, error) {
			if method == "host.auth.list" {
				return json.RawMessage(`{"files":[{"id":"a","name":"a.json","provider":"codex","priority":30}]}`), nil
			}
			return mockModelResponse(strings.Repeat("10,340,", 160)), nil
		})
		scheduleRunResponse([]byte(`{}`))
		waitActiveRuns()
		rc := records.Schedule.Rounds[0].Credentials[0]
		// Model mismatch on test-model -> bad, bad, bad -> degraded; all-degraded rule skips PATCH.
		if !slices.Equal(rc.Checks, []string{"bad", "bad", "bad"}) || len(rc.FingerprintRecords) != 3 || len(records.Fingerprints["a"]) != 3 || records.Fingerprints["a"][0].Concurrency != 3 {
			t.Fatalf("fingerprint round = %+v, history len=%d", rc, len(records.Fingerprints["a"]))
		}
	})

	t.Run("quiesce_cancels_running_round", func(t *testing.T) {
		setupTest(t)
		records.Schedule.Settings.Tests = []string{"candy"}
		records.Schedule.Tiers["a"] = tierState{Tier: "healthy"}
		started, release := make(chan struct{}), make(chan struct{})
		hostCall = streamHost(func(method string, _ any) (json.RawMessage, error) {
			if method == "host.auth.list" {
				return json.RawMessage(`{"files":[{"id":"a","name":"a.json","provider":"codex","priority":30}]}`), nil
			}
			select {
			case started <- struct{}{}:
			default:
			}
			<-release
			return mockModelResponse("21"), nil
		})
		scheduleRunResponse([]byte(`{}`))
		<-started
		quiesced := make(chan struct{})
		go func() { Quiesce(); close(quiesced) }()
		for deadline := time.Now().Add(time.Second); ; time.Sleep(time.Millisecond) {
			mu.Lock()
			stopping := activeRuns.ctx.Err() != nil
			mu.Unlock()
			if stopping {
				break
			}
			if time.Now().After(deadline) {
				close(release)
				t.Fatal("Quiesce did not cancel activeRuns")
			}
		}
		close(release)
		select {
		case <-quiesced:
		case <-time.After(5 * time.Second):
			t.Fatal("Quiesce did not finish")
		}
		if len(records.Schedule.Rounds) != 1 || records.Schedule.Rounds[0].Status != "cancelled" || records.Schedule.Rounds[0].Credentials[0].Skipped != "已取消" || records.Schedule.Tiers["a"].Tier != "healthy" || runningRound != nil {
			t.Fatalf("cancelled round = %+v, runningRound = %v", records.Schedule.Rounds, runningRound)
		}
	})
}
