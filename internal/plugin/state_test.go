package plugin

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestStatePersistence(t *testing.T) {
	setupTest(t)
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	nowFunc = func() time.Time { return now }
	for i := range historyMaxCount + 5 {
		at := now.Add(time.Duration(i) * time.Second)
		records.Candies.add("a", candyRecord{record: record{ID: fmt.Sprint(i), Time: at, Status: "correct"}})
		records.SIWC.add("a", siwcRecord{record: record{ID: fmt.Sprint(i), Time: at, Status: "available"}})
	}
	if err := saveState(); err != nil {
		t.Fatal(err)
	}
	records, loaded = emptyState(), false
	loadState()
	if history := records.Candies["a"]; len(history) != historyMaxCount || history[0].ID != "5" || records.SchemaVersion != stateSchemaVersion {
		t.Fatalf("restored history must keep the latest %d records: %+v", historyMaxCount, history)
	}
	if history := records.SIWC["a"]; len(history) != historyMaxCount || history[0].ID != "5" {
		t.Fatal("SIWC history did not survive reload")
	}
	if response := clearRecordsResponse("siwc"); response.StatusCode != 200 || len(records.SIWC) != 0 || len(records.Candies["a"]) != historyMaxCount {
		t.Fatal("clearing SIWC history affected another test")
	}
	running["a"] = &progress{Done: 1, Total: 2}
	clearCandies := managementRequest{Method: http.MethodDelete, Path: managementBase + "/candy/records"}
	if response := handleManagement(clearCandies); response.StatusCode != http.StatusOK || len(records.Candies) != 0 || running["a"].Done != 1 {
		t.Fatalf("clear must remove records and keep runs going: %+v", response)
	}
	records, loaded = emptyState(), false
	loadState()
	if len(records.Candies) != 0 {
		t.Fatal("cleared records reappeared after reloading state")
	}
	records.Candies.add("keep", candyRecord{record: record{ID: "keep-1", Time: now, Status: "correct"}})
	goodPath := statePath
	statePath = filepath.Join(t.TempDir(), "missing", "state.json")
	if response := handleManagement(clearCandies); response.StatusCode != http.StatusInternalServerError || len(records.Candies["keep"]) != 1 || storageError == "" {
		t.Fatalf("a failed save must be reported and keep the records: %+v", response)
	}
	// storageError stays set until a later save succeeds.
	if err := saveState(); err == nil || storageError == "" {
		t.Fatalf("expected save to fail and keep storageError set, got err=%v storageError=%q", err, storageError)
	}
	statePath = goodPath
	if err := saveState(); err != nil || storageError != "" {
		t.Fatalf("successful save must clear storageError, got err=%v storageError=%q", err, storageError)
	}
}

func TestStateMigration(t *testing.T) {
	const at = "2026-10-19T04:49:34.427144308Z"
	for name, file := range map[string]string{
		"0.4.0": `{"results":{"a":[
				{"time":"` + at + `","model":"m","effort":"low","ok":true,"answer":"21","input_tokens":14125,"duration_ms":5},
				{"time":"` + at + `","model":"m","effort":"low","ok":false,"answer":"20"},
				{"time":"` + at + `","model":"m","error":"busy"},
				{"time":"` + at + `","model":"m","skipped":true,"error":"unsupported"}]},
			"detections":{"a":[{"id":"1","time":"` + at + `","model":"m","status":"partial"}]},
			"pelicans":{"a":[{"id":"2","time":"` + at + `","html":"<svg></svg>"},{"id":"3","time":"` + at + `","skipped":true,"error":"unsupported"}]}}`,
		"0.4.5": `{"schema_version":2,"candies":{"a":[{"id":"old","time":"` + at + `","status":"correct"}]}}`,
		"0.3":   `{"results":{},"fingerprints":{"a":[{"id":"probe","mode":"probe","attribution":{"results":{}}}]},"modeltraces":{"a":[{}]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			setupTest(t)
			nowFunc = func() time.Time { return time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC) }
			if err := os.WriteFile(statePath, []byte(file), 0o600); err != nil {
				t.Fatal(err)
			}
			loadState()
			version := 0
			if name == "0.4.5" {
				version = 2
				if records.SIWC == nil || len(records.Candies["a"]) != 1 {
					t.Fatal("SIWC migration lost existing history")
				}
			} else if name == "0.3" {
				if storageError != "" || len(records.Candies) != 0 || len(records.Fingerprints) != 0 {
					t.Fatalf("legacy probe records must be dropped: %+v %s", records, storageError)
				}
			} else {
				var statuses []string
				for _, r := range records.Candies["a"] {
					statuses = append(statuses, r.Status)
				}
				candy, pelicans := records.Candies["a"][0], records.Pelicans["a"]
				if strings.Join(statuses, " ") != "correct wrong failed skipped" || candy.ID != "1792385374427144308" || candy.InputTokens != 14125 ||
					records.Fingerprints["a"][0].Status != "partial" || pelicans[0].Status != "completed" || pelicans[1].Status != "skipped" || pelicans[1].Variant != "original" {
					t.Fatalf("migrated records: %+v", records)
				}
				if pelicans[0].HTML != "" {
					t.Fatalf("migrated pelican must not keep embedded HTML in memory: %q", pelicans[0].HTML)
				}
				var full pelicanRecord
				resp := recordResponse("pelican", url.Values{"credential_id": {"a"}, "id": {"2"}})
				if err := json.Unmarshal(resp.Body, &full); err != nil || full.HTML != "<svg></svg>" {
					t.Fatalf("migrated pelican record = %+v, err = %v", full, err)
				}
			}
			saved, _ := os.ReadFile(statePath)
			backup, _ := os.ReadFile(strings.TrimSuffix(statePath, ".json") + fmt.Sprintf(".v%d.json", version))
			if !bytes.Contains(saved, []byte(fmt.Sprintf(`"schema_version":%d`, stateSchemaVersion))) || bytes.Contains(saved, []byte(`"results"`)) || bytes.Contains(saved, []byte(`<svg>`)) || string(backup) != file {
				t.Fatalf("saved %s, backup %s", saved, backup)
			}
		})
	}
}

func TestStateMigrationV3ToV4(t *testing.T) {
	setupTest(t)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	nowFunc = func() time.Time { return now }

	recentAt := now.Add(-24 * time.Hour).Format(time.RFC3339Nano)
	expiredAt := now.Add(-16 * 24 * time.Hour).Format(time.RFC3339Nano)
	v3 := fmt.Sprintf(`{
		"schema_version": 3,
		"candies": {"a": [{"id": "c1", "time": %q, "model": "m", "status": "correct", "effort": "low"}]},
		"fingerprints": {},
		"pelicans": {
			"a": [
				{"id": "p-old", "time": %q, "model": "m", "status": "completed", "effort": "low", "variant": "original", "html": "<html>old</html>"},
				{"id": "p-new", "time": %q, "model": "m", "status": "completed", "effort": "low", "variant": "original", "html": "<html><svg>pelican</svg></html>"}
			]
		},
		"siwc": {}
	}`, recentAt, expiredAt, recentAt)

	if err := os.WriteFile(statePath, []byte(v3), 0o600); err != nil {
		t.Fatal(err)
	}
	loadState()
	if storageError != "" {
		t.Fatalf("unexpected storageError: %s", storageError)
	}
	if records.SchemaVersion != 4 {
		t.Fatalf("schema_version = %d, want 4", records.SchemaVersion)
	}
	// Verify default v4 Schedule state.
	s := records.Schedule.Settings
	if !s.Enabled || !slices.Equal(s.Times, []string{"10:00", "18:00"}) || s.Model != "gpt-6.3-astra" || s.Effort != "low" ||
		!slices.Equal(s.Tests, []string{"candy", "fingerprint", "pelican"}) || s.PelicanVariant != "original" ||
		!s.AutoPriority || s.Priorities != (tierPriorities{Healthy: 30, Unknown: 20, Degraded: 1}) ||
		len(s.Locked) != 0 || records.Schedule.Tiers == nil || records.Schedule.Rounds == nil {
		t.Fatalf("unexpected default schedule state: %+v", records.Schedule)
	}

	// Verify state file has no HTML and has v4 schema.
	saved, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(saved, []byte("pelican</svg>")) || bytes.Contains(saved, []byte(`"html"`)) {
		t.Fatalf("v4 state file must not contain pelican HTML: %s", saved)
	}
	backup, err := os.ReadFile(strings.TrimSuffix(statePath, ".json") + ".v3.json")
	if err != nil || string(backup) != v3 {
		t.Fatalf("v3 backup mismatch: %v", err)
	}

	// Recent pelican HTML moved to file with mode 0600; expired one not written.
	newPath, _ := pelicanFilePath("p-new")
	info, err := os.Stat(newPath)
	if err != nil {
		t.Fatalf("expected pelican file %s: %v", newPath, err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("pelican file mode = %o, want 0600", info.Mode().Perm())
	}
	rawHTML, _ := os.ReadFile(newPath)
	if string(rawHTML) != "<html><svg>pelican</svg></html>" {
		t.Fatalf("pelican file content = %q", rawHTML)
	}
	oldPath, _ := pelicanFilePath("p-old")
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Fatalf("expired pelican must not create a file: %v", err)
	}

	// GET /pelican/record reads the file.
	resp := recordResponse("pelican", url.Values{"credential_id": {"a"}, "id": {"p-new"}})
	var got pelicanRecord
	if err := json.Unmarshal(resp.Body, &got); err != nil || resp.StatusCode != 200 || got.HTML != "<html><svg>pelican</svg></html>" || got.Error != "" {
		t.Fatalf("recordResponse = %d %+v err=%v", resp.StatusCode, got, err)
	}

	// Missing pelican file returns the record with error "画面文件缺失".
	if err := os.Remove(newPath); err != nil {
		t.Fatal(err)
	}
	resp = recordResponse("pelican", url.Values{"credential_id": {"a"}, "id": {"p-new"}})
	got = pelicanRecord{}
	if err := json.Unmarshal(resp.Body, &got); err != nil || resp.StatusCode != 200 || got.HTML != "" || got.Error != "画面文件缺失" {
		t.Fatalf("missing file response = %d %+v err=%v", resp.StatusCode, got, err)
	}
}

func TestRetentionAndPelicanFileDeletionOnPrune(t *testing.T) {
	setupTest(t)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	nowFunc = func() time.Time { return now }

	// 1. Prune by count on add (> 100 pelicans) deletes the oldest file.
	for i := range historyMaxCount + 3 {
		id := fmt.Sprintf("p-%d", i)
		if err := writePelicanHTML(id, fmt.Sprintf("<svg>%d</svg>", i)); err != nil {
			t.Fatal(err)
		}
		evicted := records.Pelicans.add("a", pelicanRecord{
			record: record{ID: id, Time: now.Add(time.Duration(i) * time.Minute), Status: "completed"},
		})
		deletePelicanFiles(evicted)
	}
	if len(records.Pelicans["a"]) != historyMaxCount || records.Pelicans["a"][0].ID != "p-3" {
		t.Fatalf("pelicans len=%d first=%s", len(records.Pelicans["a"]), records.Pelicans["a"][0].ID)
	}
	for _, gone := range []string{"p-0", "p-1", "p-2"} {
		path, _ := pelicanFilePath(gone)
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("pruned pelican file %s still exists", gone)
		}
	}
	keepPath, _ := pelicanFilePath("p-3")
	if _, err := os.Stat(keepPath); err != nil {
		t.Errorf("retained pelican file p-3 missing: %v", err)
	}

	// 2. Rounds retention: age (15 days) and count (200).
	records.Schedule.Rounds = append(records.Schedule.Rounds, roundRecord{
		ID: "r-old", Trigger: "schedule", Status: "completed", Started: now.Add(-16 * 24 * time.Hour),
	})
	for i := range roundsMaxCount + 10 {
		records.Schedule.Rounds = append(records.Schedule.Rounds, roundRecord{
			ID: fmt.Sprintf("r-%d", i), Trigger: "schedule", Status: "completed", Started: now.Add(-time.Duration(roundsMaxCount+10-i) * time.Minute),
		})
	}
	if err := saveState(); err != nil {
		t.Fatal(err)
	}

	// 3. Advance clock by 15 days + 1 hour so p-3..p-63 expire on loadState; verify their files are deleted.
	now = now.Add(historyMaxAge + time.Hour)
	records, loaded = emptyState(), false
	loadState()
	for i := 3; i <= 59; i++ {
		path, _ := pelicanFilePath(fmt.Sprintf("p-%d", i))
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("expired pelican file p-%d was not deleted on load", i)
		}
	}
	// p-60..p-102 were at base + 60m..102m, which is within 15 days of base + 15d + 60m.
	if len(records.Pelicans["a"]) != 43 || records.Pelicans["a"][0].ID != "p-60" {
		t.Fatalf("age-pruned pelicans len=%d first=%+v", len(records.Pelicans["a"]), records.Pelicans["a"][0])
	}

	// Check rounds retention by count and age directly via readState.
	now = time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	s := emptyState()
	s.Schedule.Rounds = append(s.Schedule.Rounds, roundRecord{ID: "expired", Started: now.Add(-15*24*time.Hour - time.Second)})
	for i := range roundsMaxCount + 5 {
		s.Schedule.Rounds = append(s.Schedule.Rounds, roundRecord{ID: fmt.Sprintf("r-%d", i), Started: now.Add(-time.Duration(roundsMaxCount+5-i) * time.Minute)})
	}
	raw, _ := json.Marshal(s)
	decoded, _, err := readState(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(decoded.Schedule.Rounds) != roundsMaxCount || decoded.Schedule.Rounds[0].ID != "r-5" || decoded.Schedule.Rounds[roundsMaxCount-1].ID != "r-204" {
		t.Fatalf("rounds retention failed: len=%d first=%s last=%s", len(decoded.Schedule.Rounds), decoded.Schedule.Rounds[0].ID, decoded.Schedule.Rounds[len(decoded.Schedule.Rounds)-1].ID)
	}
}

func TestConcurrentStateSaveNewestWins(t *testing.T) {
	setupTest(t)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	nowFunc = func() time.Time { return now }

	var wg sync.WaitGroup
	const workers = 16
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			mu.Lock()
			records.Candies.add(fmt.Sprintf("cred-%d", i), candyRecord{
				record: record{ID: fmt.Sprintf("id-%d", i), Time: now, Status: "correct"},
			})
			snap, err := snapshotStateLocked()
			mu.Unlock()
			if err != nil {
				t.Errorf("snapshot %d: %v", i, err)
				return
			}
			if err := persistState(snap); err != nil {
				t.Errorf("persist %d: %v", i, err)
			}
		}(i)
	}
	wg.Wait()

	data, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	decoded, _, err := readState(data)
	if err != nil {
		t.Fatalf("state file corrupted after concurrent saves: %v", err)
	}
	for i := range workers {
		if len(decoded.Candies[fmt.Sprintf("cred-%d", i)]) != 1 {
			t.Fatalf("missing cred-%d in final persisted snapshot", i)
		}
	}
}

func TestManagementHandleLoadsStateLazily(t *testing.T) {
	setupTest(t)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	nowFunc = func() time.Time { return now }

	existing := emptyState()
	existing.Candies.add("a", candyRecord{record: record{ID: "existing-1", Time: now, Model: "m", Status: "correct"}, Effort: "low"})
	data, _ := json.Marshal(existing)
	if err := os.WriteFile(statePath, data, 0o600); err != nil {
		t.Fatal(err)
	}

	// Do NOT call plugin.register; invoke management.handle directly.
	hostCall = streamHost(func(method string, _ any) (json.RawMessage, error) {
		if method == "host.auth.list" {
			return json.RawMessage(`{"files":[{"id":"a","provider":"codex"}]}`), nil
		}
		return mockModelResponse("21"), nil
	})

	reqBytes, _ := json.Marshal(managementRequest{Method: http.MethodGet, Path: managementBase + "/state"})
	var env struct {
		Result managementResponse `json:"result"`
	}
	if err := json.Unmarshal(HandleMethod("management.handle", reqBytes), &env); err != nil || env.Result.StatusCode != 200 {
		t.Fatalf("state handle failed: %v %+v", err, env)
	}
	if !bytes.Contains(env.Result.Body, []byte("existing-1")) {
		t.Fatalf("lazy load missed existing record: %s", env.Result.Body)
	}

	// Starting a new run must append to the loaded state instead of overwriting with empty state.
	runReq, _ := json.Marshal(managementRequest{
		Method: http.MethodPost,
		Path:   managementBase + "/candy/run",
		Body:   []byte(`{"credential_ids":["a"],"model":"m","effort":"low","runs":1}`),
	})
	HandleMethod("management.handle", runReq)
	waitActiveRuns()

	saved, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(saved, []byte("existing-1")) || len(records.Candies["a"]) != 2 {
		t.Fatalf("existing record was lost after management.handle run: len=%d saved=%s", len(records.Candies["a"]), saved)
	}
}

func TestUnreadableStateIsPreserved(t *testing.T) {
	for _, input := range []string{`{"candies":`, `null`, `{"schema_version":"1"}`, fmt.Sprintf(`{"schema_version":%d}`, stateSchemaVersion+1)} {
		t.Run(input, func(t *testing.T) {
			setupTest(t)
			data := []byte(input)
			if err := os.WriteFile(statePath, data, 0o600); err != nil {
				t.Fatal(err)
			}
			loadState()
			if storageError == "" || saveState() == nil {
				t.Fatal("an unreadable state file must report an error and block saving")
			}
			if got, err := os.ReadFile(statePath); err != nil || !bytes.Equal(got, data) {
				t.Fatal("an unreadable state file was overwritten")
			}
		})
	}
}

func TestUniqueRecordIDsAndAtomicCreateTemp(t *testing.T) {
	setupTest(t)
	fixed := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

	// R3: Concurrent newRecord calls at the exact same timestamp produce unique IDs.
	const n = 100
	ids := make([]string, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ids[i] = newRecord("m", fixed).ID
		}(i)
	}
	wg.Wait()
	seen := make(map[string]bool, n)
	for _, id := range ids {
		if seen[id] {
			t.Fatalf("duplicate record ID generated: %s", id)
		}
		seen[id] = true
	}

	// R3: writeFileAtomic uses os.CreateTemp and never follows a pre-existing <path>.tmp symlink.
	decoy := filepath.Join(t.TempDir(), "decoy.txt")
	if err := os.WriteFile(decoy, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(decoy, statePath+".tmp"); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(statePath, []byte(`{"ok":true}`)); err != nil {
		t.Fatalf("writeFileAtomic failed: %v", err)
	}
	gotDecoy, _ := os.ReadFile(decoy)
	if string(gotDecoy) != "untouched" {
		t.Fatalf("symlink decoy was modified: %q", gotDecoy)
	}
}

func TestPelicanDirSymlinkProtection(t *testing.T) {
	setupTest(t)

	// R4: Absent pelicanDir is created with mode 0700 on first write.
	if err := writePelicanHTML("p1", "<svg>ok</svg>"); err != nil {
		t.Fatalf("writePelicanHTML: %v", err)
	}
	info, err := os.Lstat(pelicanDir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("pelicanDir stat = %v %v, want dir 0700", info, err)
	}

	// Symlink inside pelicanDir pointing outside must not be read.
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("top-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(pelicanDir, "escape.html")); err != nil {
		t.Fatal(err)
	}
	if content, err := readPelicanHTML("escape"); err == nil || strings.Contains(content, "top-secret") {
		t.Fatalf("readPelicanHTML followed file symlink: content=%q err=%v", content, err)
	}

	// R4: Symlink at pelicanDir fails create, read, and delete with "画面目录异常".
	targetDir := t.TempDir()
	victim := filepath.Join(targetDir, "victim.html")
	if err := os.WriteFile(victim, []byte("keep-me"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlinkDir := filepath.Join(t.TempDir(), "pelicans-link")
	if err := os.Symlink(targetDir, symlinkDir); err != nil {
		t.Fatal(err)
	}
	pelicanDir = symlinkDir

	if err := writePelicanHTML("new", "<svg/>"); err == nil || err.Error() != "画面目录异常" {
		t.Fatalf("writePelicanHTML on symlink dir = %v, want 画面目录异常", err)
	}
	if _, err := os.Stat(filepath.Join(targetDir, "new.html")); !os.IsNotExist(err) {
		t.Fatal("writePelicanHTML wrote through symlink")
	}
	if _, err := readPelicanHTML("victim"); err == nil || err.Error() != "画面目录异常" {
		t.Fatalf("readPelicanHTML on symlink dir = %v, want 画面目录异常", err)
	}
	if err := removePelicanHTML("victim"); err == nil || err.Error() != "画面目录异常" {
		t.Fatalf("removePelicanHTML on symlink dir = %v, want 画面目录异常", err)
	}
	if data, err := os.ReadFile(victim); err != nil || string(data) != "keep-me" {
		t.Fatalf("removePelicanHTML deleted through symlink: %v %q", err, data)
	}

	// GET /pelican/record surfaces "画面目录异常".
	records.Pelicans.add("a", pelicanRecord{record: record{ID: "victim", Time: nowFunc(), Status: "completed"}})
	resp := recordResponse("pelican", url.Values{"credential_id": {"a"}, "id": {"victim"}})
	var got pelicanRecord
	if err := json.Unmarshal(resp.Body, &got); err != nil || got.Error != "画面目录异常" || got.HTML != "" {
		t.Fatalf("recordResponse on symlink dir = %+v err=%v", got, err)
	}
}
