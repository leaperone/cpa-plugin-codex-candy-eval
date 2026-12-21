package plugin

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	historyMaxAge   = 15 * 24 * time.Hour
	historyMaxCount = 100
	roundsMaxCount  = 200
)

var nowFunc = time.Now

type hasRecord interface {
	base() record
}

// history holds the records of one test per credential ID, oldest first.
type history[T hasRecord] map[string][]T

func (h history[T]) add(id string, r T) []T {
	kept, removed := pruneRecords(append(h[id], r), nowFunc(), historyMaxCount)
	if len(kept) == 0 {
		delete(h, id)
	} else {
		h[id] = kept
	}
	return removed
}

// recent returns a non-nil copy of h keeping records within historyMaxAge and at most historyMaxCount
// per credential, plus any removed records.
func recent[T hasRecord](h history[T]) (history[T], []T) {
	out := history[T]{}
	now := nowFunc()
	var removed []T
	for id, list := range h {
		kept, dropped := pruneRecords(list, now, historyMaxCount)
		removed = append(removed, dropped...)
		if len(kept) > 0 {
			out[id] = kept
		}
	}
	return out, removed
}

func pruneRecords[T hasRecord](list []T, now time.Time, maxCount int) (kept, removed []T) {
	cutoff := now.Add(-historyMaxAge)
	kept = make([]T, 0, min(len(list), maxCount))
	for _, r := range list {
		if r.base().Time.Before(cutoff) {
			removed = append(removed, r)
			continue
		}
		kept = append(kept, r)
	}
	if len(kept) > maxCount {
		excess := len(kept) - maxCount
		removed = append(removed, kept[:excess]...)
		kept = slices.Clone(kept[excess:])
	}
	return kept, removed
}

func pruneRounds(rounds []roundRecord, now time.Time) []roundRecord {
	cutoff := now.Add(-historyMaxAge)
	kept := make([]roundRecord, 0, min(len(rounds), roundsMaxCount))
	for _, r := range rounds {
		if r.Started.Before(cutoff) {
			continue
		}
		kept = append(kept, r)
	}
	if len(kept) > roundsMaxCount {
		kept = slices.Clone(kept[len(kept)-roundsMaxCount:])
	}
	return kept
}

type scheduleSettings struct {
	Enabled        bool           `json:"enabled"`
	Times          []string       `json:"times"`
	Model          string         `json:"model"`
	Effort         string         `json:"effort"`
	Tests          []string       `json:"tests"`
	PelicanVariant string         `json:"pelican_variant"`
	AutoPriority   bool           `json:"auto_priority"`
	Priorities     tierPriorities `json:"priorities"`
	Locked         []string       `json:"locked"`
}

type tierPriorities struct {
	Healthy  int `json:"healthy"`
	Unknown  int `json:"unknown"`
	Degraded int `json:"degraded"`
}

type scheduleState struct {
	Settings scheduleSettings     `json:"settings"`
	LastSlot string               `json:"last_slot"`
	Tiers    map[string]tierState `json:"tiers"`
	Rounds   []roundRecord        `json:"rounds"`
}

type tierState struct {
	Tier      string    `json:"tier"`
	Since     time.Time `json:"since"`
	LastRound string    `json:"last_round"`
}

type roundRecord struct {
	ID          string            `json:"id"`
	Trigger     string            `json:"trigger"`
	Slot        string            `json:"slot,omitempty"`
	Status      string            `json:"status"`
	Started     time.Time         `json:"started"`
	Finished    time.Time         `json:"finished,omitzero"`
	Model       string            `json:"model"`
	Effort      string            `json:"effort"`
	Note        string            `json:"note,omitempty"`
	Credentials []roundCredential `json:"credentials"`
}

type roundCredential struct {
	ID                 string   `json:"id"`
	Name               string   `json:"name"`
	Skipped            string   `json:"skipped,omitempty"`
	Checks             []string `json:"checks,omitempty"`
	CandyRecords       []string `json:"candy_records,omitempty"`
	FingerprintRecords []string `json:"fingerprint_records,omitempty"`
	PelicanRecord      string   `json:"pelican_record,omitempty"`
	TierBefore         string   `json:"tier_before"`
	TierAfter          string   `json:"tier_after"`
	PriorityBefore     int      `json:"priority_before"`
	PriorityAfter      int      `json:"priority_after"`
	Applied            bool     `json:"applied"`
	Error              string   `json:"error,omitempty"`
}

func defaultScheduleSettings() scheduleSettings {
	return scheduleSettings{
		Enabled:        true,
		Times:          []string{"10:00", "18:00"},
		Model:          "gpt-6.3-astra",
		Effort:         "low",
		Tests:          []string{"candy", "fingerprint", "pelican"},
		PelicanVariant: "original",
		AutoPriority:   true,
		Priorities:     tierPriorities{Healthy: 30, Unknown: 20, Degraded: 1},
		Locked:         []string{},
	}
}

func defaultScheduleState() scheduleState {
	return scheduleState{
		Settings: defaultScheduleSettings(),
		Tiers:    map[string]tierState{},
		Rounds:   []roundRecord{},
	}
}

// state is everything the plugin persists, in the layout of schema stateSchemaVersion.
type state struct {
	SchemaVersion int                        `json:"schema_version"`
	Candies       history[candyRecord]       `json:"candies"`
	Fingerprints  history[fingerprintRecord] `json:"fingerprints"`
	Pelicans      history[pelicanRecord]     `json:"pelicans"`
	SIWC          history[siwcRecord]        `json:"siwc"`
	Schedule      scheduleState              `json:"schedule"`
}

func emptyState() state {
	return state{
		SchemaVersion: stateSchemaVersion,
		Candies:       history[candyRecord]{},
		Fingerprints:  history[fingerprintRecord]{},
		Pelicans:      history[pelicanRecord]{},
		SIWC:          history[siwcRecord]{},
		Schedule:      defaultScheduleState(),
	}
}

// record is what the records of every test have.
type record struct {
	ID         string    `json:"id"`
	Time       time.Time `json:"time"`
	Model      string    `json:"model"`
	Status     string    `json:"status"`
	Error      string    `json:"error,omitempty"`
	DurationMS int64     `json:"duration_ms"`
	usage
}

func (r record) base() record { return r }

var lastRecordID atomic.Int64

func nextRecordID(at time.Time) string {
	want := at.UnixNano()
	for {
		prev := lastRecordID.Load()
		next := want
		if next <= prev {
			next = prev + 1
		}
		if lastRecordID.CompareAndSwap(prev, next) {
			return fmt.Sprint(next)
		}
	}
}

func newRecord(model string, at time.Time) record {
	return record{ID: nextRecordID(at), Time: at.UTC(), Model: model}
}

const unsupportedModelMessage = "已跳过：此凭证不支持所选模型"

func skippedRecord(model string) record {
	r := newRecord(model, nowFunc())
	r.Status, r.Error = "skipped", unsupportedModelMessage
	return r
}

type stateSnapshot struct {
	seq  uint64
	data []byte
}

var (
	statePath  = "plugins/" + pluginID + "-state.json"
	pelicanDir = "plugins/" + pluginID + "-pelicans"

	loadMu sync.Mutex
	saveMu sync.Mutex

	// records is the state of every test, guarded by mu.
	records = emptyState()
	loaded  bool
	// stateLoadError keeps a state file the plugin could not read or back up from being replaced.
	stateLoadError error
	storageError   string

	stateSeq        uint64
	pendingSnapshot stateSnapshot
	savedSeq        uint64
)

// loadState reads the state file once. A file of an older schema is migrated, backed up beside the state
// file as it was, and saved in the current schema.
func loadState() {
	mu.Lock()
	if loaded {
		mu.Unlock()
		return
	}
	mu.Unlock()

	loadMu.Lock()
	defer loadMu.Unlock()

	mu.Lock()
	if loaded {
		mu.Unlock()
		return
	}
	path := statePath
	mu.Unlock()

	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		mu.Lock()
		loaded = true
		mu.Unlock()
		return
	}
	var (
		s              state
		version        int
		migratedHTML   map[string]string
		prunedPelicans []pelicanRecord
	)
	if err == nil {
		s, version, migratedHTML, prunedPelicans, err = readStateDetailed(data)
	}
	if err != nil {
		mu.Lock()
		loaded = true
		blockSavingLocked("测试记录读取失败", err)
		mu.Unlock()
		return
	}

	if version < stateSchemaVersion {
		backup := fmt.Sprintf("%s.v%d.json", strings.TrimSuffix(path, ".json"), version)
		if err := writeFileAtomic(backup, data); err != nil {
			mu.Lock()
			loaded = true
			blockSavingLocked("旧版测试记录备份失败", err)
			mu.Unlock()
			return
		}
		for id, html := range migratedHTML {
			if err := writePelicanHTML(id, html); err != nil {
				mu.Lock()
				loaded = true
				blockSavingLocked("旧版鹈鹕画面迁移失败", err)
				mu.Unlock()
				return
			}
		}
	}

	var (
		snap    stateSnapshot
		snapErr error
	)
	mu.Lock()
	records = s
	loaded = true
	if version < stateSchemaVersion {
		snap, snapErr = snapshotStateLocked()
	}
	mu.Unlock()

	if version < stateSchemaVersion && snapErr == nil {
		_ = persistState(snap)
	}
	deletePelicanFiles(prunedPelicans)
}

func blockSavingLocked(reason string, err error) {
	stateLoadError = fmt.Errorf("%s，为保护原文件已暂停保存：%w", reason, err)
	storageError = stateLoadError.Error()
}

// marshalStateLocked serializes records without pelican HTML. Call with mu held.
func marshalStateLocked() ([]byte, error) {
	stored := records
	stored.Pelicans = make(history[pelicanRecord], len(records.Pelicans))
	for id, list := range records.Pelicans {
		stored.Pelicans[id] = summaries(list)
	}
	return json.Marshal(stored)
}

// snapshotStateLocked builds the JSON snapshot under mu so disk I/O runs after releasing mu.
func snapshotStateLocked() (stateSnapshot, error) {
	if stateLoadError != nil {
		return stateSnapshot{}, stateLoadError
	}
	data, err := marshalStateLocked()
	if err != nil {
		storageError = "测试记录保存失败：" + err.Error()
		return stateSnapshot{}, err
	}
	stateSeq++
	snap := stateSnapshot{seq: stateSeq, data: data}
	pendingSnapshot = snap
	return snap, nil
}

// persistState writes the newest snapshot to disk, serialised by saveMu. Must not be called with mu held.
func persistState(snap stateSnapshot) error {
	saveMu.Lock()
	defer saveMu.Unlock()

	mu.Lock()
	loadErr := stateLoadError
	latest := pendingSnapshot
	path := statePath
	mu.Unlock()

	if loadErr != nil {
		return loadErr
	}
	if latest.seq == 0 {
		latest = snap
	}
	if latest.seq <= savedSeq {
		return nil
	}
	if err := writeFileAtomic(path, latest.data); err != nil {
		mu.Lock()
		if stateLoadError == nil {
			storageError = "测试记录保存失败：" + err.Error()
		}
		mu.Unlock()
		return err
	}
	savedSeq = latest.seq
	mu.Lock()
	if stateLoadError == nil {
		storageError = ""
	}
	mu.Unlock()
	return nil
}

func saveState() error {
	mu.Lock()
	snap, err := snapshotStateLocked()
	mu.Unlock()
	if err != nil {
		return err
	}
	return persistState(snap)
}

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

var errInvalidPelicanDir = errors.New("画面目录异常")

func checkPelicanDir(create bool) error {
	info, err := os.Lstat(pelicanDir)
	if errors.Is(err, os.ErrNotExist) {
		if !create {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(pelicanDir), 0o700); err != nil {
			return err
		}
		if err := os.Mkdir(pelicanDir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		info, err = os.Lstat(pelicanDir)
		if err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errInvalidPelicanDir
	}
	return nil
}

func pelicanFilePath(id string) (string, error) {
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, `/\`) {
		return "", errors.New("无效的记录标识")
	}
	return filepath.Join(pelicanDir, id+".html"), nil
}

func writePelicanHTML(id, html string) error {
	path, err := pelicanFilePath(id)
	if err != nil {
		return err
	}
	if err := checkPelicanDir(true); err != nil {
		return err
	}
	return writeFileAtomic(path, []byte(html))
}

func readPelicanHTML(id string) (string, error) {
	if _, err := pelicanFilePath(id); err != nil {
		return "", err
	}
	if err := checkPelicanDir(false); err != nil {
		return "", err
	}
	root, err := os.OpenRoot(pelicanDir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	f, err := root.Open(id + ".html")
	if err != nil {
		return "", err
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func removePelicanHTML(id string) error {
	if _, err := pelicanFilePath(id); err != nil {
		return err
	}
	if err := checkPelicanDir(false); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	root, err := os.OpenRoot(pelicanDir)
	if err != nil {
		return err
	}
	defer root.Close()
	err = root.Remove(id + ".html")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func deletePelicanFiles(evicted []pelicanRecord) {
	for _, r := range evicted {
		if r.ID != "" {
			_ = removePelicanHTML(r.ID)
		}
	}
}

func recordResponse(test string, query url.Values) managementResponse {
	credentialID, id := query.Get("credential_id"), query.Get("id")
	mu.Lock()
	var found any
	switch test {
	case "fingerprint":
		found = findRecord(records.Fingerprints[credentialID], id)
	case "pelican":
		found = findRecord(records.Pelicans[credentialID], id)
	}
	mu.Unlock()
	if found == nil {
		return jsonError(http.StatusNotFound, "记录不存在，可能已被清空")
	}
	if r, ok := found.(pelicanRecord); ok {
		if r.Status == "completed" {
			html, err := readPelicanHTML(r.ID)
			if err != nil {
				r.HTML = ""
				switch {
				case errors.Is(err, os.ErrNotExist):
					r.Error = "画面文件缺失"
				case errors.Is(err, errInvalidPelicanDir):
					r.Error = errInvalidPelicanDir.Error()
				default:
					r.Error = "读取画面文件失败：" + err.Error()
				}
			} else {
				r.HTML = html
			}
		}
		found = r
	}
	return jsonResponse(http.StatusOK, found)
}

// findRecord returns the record with id, or nil.
func findRecord[T hasRecord](history []T, id string) any {
	if i := slices.IndexFunc(history, func(r T) bool { return r.base().ID == id }); i >= 0 {
		return history[i]
	}
	return nil
}

// clearRecordsResponse deletes the records of test, or of every test for "all".
func clearRecordsResponse(test string) managementResponse {
	mu.Lock()
	previous := records
	prevPending := pendingSnapshot
	var clearedPelicans []pelicanRecord
	collectPelicans := func() {
		for _, list := range records.Pelicans {
			clearedPelicans = append(clearedPelicans, list...)
		}
	}
	switch test {
	case "siwc":
		records.SIWC = history[siwcRecord]{}
	case "candy":
		records.Candies = history[candyRecord]{}
	case "fingerprint":
		records.Fingerprints = history[fingerprintRecord]{}
	case "pelican":
		collectPelicans()
		records.Pelicans = history[pelicanRecord]{}
	case "all":
		collectPelicans()
		records.Candies = history[candyRecord]{}
		records.Fingerprints = history[fingerprintRecord]{}
		records.Pelicans = history[pelicanRecord]{}
		records.SIWC = history[siwcRecord]{}
	default:
		mu.Unlock()
		return jsonError(http.StatusBadRequest, "未知测试类型")
	}
	snap, err := snapshotStateLocked()
	mu.Unlock()
	if err == nil {
		err = persistState(snap)
	}
	if err != nil {
		mu.Lock()
		if stateSeq == snap.seq {
			records = previous
			pendingSnapshot = prevPending
		}
		mu.Unlock()
		return jsonError(http.StatusInternalServerError, "清空测试记录失败："+err.Error())
	}
	deletePelicanFiles(clearedPelicans)
	return jsonResponse(http.StatusOK, map[string]bool{"cleared": true})
}
