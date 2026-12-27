package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"
	"unicode"

	"cpa-codex-candy-eval/internal/fingerprint"
)

const (
	slotLayout              = "2006-01-02 15:04"
	scheduleMissedAfter     = 60 * time.Minute
	scheduleMaxConcurrency  = 4
	scheduleRoundsPageLimit = 60
	maxSchedulePutBody      = 64 << 10
	maxLockedIDBytes        = 512
)

var (
	shanghaiLoc = mustLoadShanghai()

	// Injectable timings and HTTP client for unit tests.
	schedulerInterval        = 30 * time.Second
	scheduleRecoveryWait     = 240 * time.Second
	scheduleBusyPollInterval = 10 * time.Second
	scheduleBusyWaitTimeout  = 30 * time.Minute
	sleepWithContext         = defaultSleepWithContext

	managementHTTPClient = &http.Client{
		Timeout:       15 * time.Second,
		Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	// Guarded by mu.
	runningRound *roundRecord
	lastRoundID  int64
)

func mustLoadShanghai() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		panic("failed to load Asia/Shanghai timezone: " + err.Error())
	}
	return loc
}

func defaultSleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

var scheduleTestOrder = []string{"candy", "fingerprint", "pelican"}

func validateScheduleSettings(in scheduleSettings) (scheduleSettings, string) {
	if len(in.Times) < 1 || len(in.Times) > 6 {
		return scheduleSettings{}, "巡检时间须设置 1–6 个"
	}
	times := make([]string, len(in.Times))
	for i, raw := range in.Times {
		t := strings.TrimSpace(raw)
		if !validSlotTime(t) {
			return scheduleSettings{}, "巡检时间格式无效，应为 HH:MM"
		}
		times[i] = t
	}
	sort.Strings(times)
	for i := 1; i < len(times); i++ {
		if times[i] == times[i-1] {
			return scheduleSettings{}, "巡检时间不能重复"
		}
	}

	if len(in.Tests) > len(scheduleTestOrder) {
		return scheduleSettings{}, "测试项目最多选择 3 项"
	}
	testSet := map[string]bool{}
	for _, raw := range in.Tests {
		name := strings.TrimSpace(raw)
		if !slices.Contains(scheduleTestOrder, name) {
			return scheduleSettings{}, "测试项目无效"
		}
		testSet[name] = true
	}
	tests := make([]string, 0, len(testSet))
	for _, name := range scheduleTestOrder {
		if testSet[name] {
			tests = append(tests, name)
		}
	}
	if len(tests) == 0 {
		return scheduleSettings{}, "测试项目至少选择一项"
	}

	model := strings.TrimSpace(in.Model)
	allowEffortSuffix := !testSet["fingerprint"]
	if !validModelName(model, allowEffortSuffix) {
		if !allowEffortSuffix && strings.ContainsAny(model, "()") {
			return scheduleSettings{}, "模型名称无效（指纹检测不支持推理强度后缀）"
		}
		return scheduleSettings{}, "模型名称无效"
	}

	effort := strings.TrimSpace(in.Effort)
	if !validEffort(effort, false) {
		return scheduleSettings{}, "推理强度无效"
	}

	variant := strings.TrimSpace(in.PelicanVariant)
	if _, ok := findPelicanVariant(variant); !ok {
		return scheduleSettings{}, "鹈鹕版本无效"
	}

	p := in.Priorities
	if p.Healthy < 0 || p.Healthy > 1000 {
		return scheduleSettings{}, "健康优先级须为 0–1000"
	}
	if p.Unknown < 0 || p.Unknown > 1000 {
		return scheduleSettings{}, "未判定优先级须为 0–1000"
	}
	if p.Degraded < 0 || p.Degraded > 1000 {
		return scheduleSettings{}, "降智优先级须为 0–1000"
	}
	if !(p.Healthy > p.Unknown && p.Unknown > p.Degraded) {
		return scheduleSettings{}, "优先级必须满足 健康 > 未判定 > 降智"
	}

	if len(in.Locked) > maxCredentialIDs {
		return scheduleSettings{}, "锁定凭证数量不能超过 500 个"
	}
	for _, id := range in.Locked {
		if strings.IndexFunc(id, unicode.IsControl) >= 0 {
			return scheduleSettings{}, "锁定凭证标识含有非法字符"
		}
		if strings.TrimSpace(id) == "" {
			return scheduleSettings{}, "锁定凭证标识不能为空"
		}
		if len(id) > maxLockedIDBytes {
			return scheduleSettings{}, "锁定凭证标识长度不能超过 512 字节"
		}
	}
	locked, msg := normalizeCredentialIDs(in.Locked)
	if msg != "" {
		return scheduleSettings{}, "锁定凭证数量不能超过 500 个"
	}
	if locked == nil {
		locked = []string{}
	}

	return scheduleSettings{
		Enabled:        in.Enabled,
		Times:          times,
		Model:          model,
		Effort:         effort,
		Tests:          tests,
		PelicanVariant: variant,
		AutoPriority:   in.AutoPriority,
		Priorities:     p,
		Locked:         locked,
	}, ""
}

func validSlotTime(s string) bool {
	if len(s) != 5 || s[2] != ':' {
		return false
	}
	for _, i := range []int{0, 1, 3, 4} {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	hour, _ := strconv.Atoi(s[:2])
	minute, _ := strconv.Atoi(s[3:])
	return hour >= 0 && hour <= 23 && minute >= 0 && minute <= 59
}

func parseSlotClock(hhmm string) (hour, minute int) {
	hour, _ = strconv.Atoi(hhmm[:2])
	minute, _ = strconv.Atoi(hhmm[3:])
	return hour, minute
}

func cloneScheduleSettings(s scheduleSettings) scheduleSettings {
	s.Times = slices.Clone(s.Times)
	s.Tests = slices.Clone(s.Tests)
	if s.Locked == nil {
		s.Locked = []string{}
	} else {
		s.Locked = slices.Clone(s.Locked)
	}
	return s
}

func cloneRoundRecord(r roundRecord) roundRecord {
	r.Credentials = cloneRoundCredentials(r.Credentials)
	return r
}

func cloneRoundCredentials(list []roundCredential) []roundCredential {
	if list == nil {
		return []roundCredential{}
	}
	out := make([]roundCredential, len(list))
	for i, c := range list {
		c.Checks = slices.Clone(c.Checks)
		c.CandyRecords = slices.Clone(c.CandyRecords)
		c.FingerprintRecords = slices.Clone(c.FingerprintRecords)
		out[i] = c
	}
	return out
}

func nextRoundIDLocked(at time.Time) string {
	id := at.UnixNano()
	if id <= lastRoundID {
		id = lastRoundID + 1
	}
	lastRoundID = id
	return fmt.Sprint(id)
}

type slotEntry struct {
	label string
	at    time.Time
}

// latestSlotBefore returns the latest configured slot strictly before cutoff in Asia/Shanghai.
func latestSlotBefore(cutoff time.Time, times []string) (slotEntry, bool) {
	if len(times) == 0 {
		return slotEntry{}, false
	}
	c := cutoff.In(shanghaiLoc)
	for dayOffset := 0; dayOffset >= -1; dayOffset-- {
		d := c.AddDate(0, 0, dayOffset)
		for i := len(times) - 1; i >= 0; i-- {
			h, m := parseSlotClock(times[i])
			t := time.Date(d.Year(), d.Month(), d.Day(), h, m, 0, 0, shanghaiLoc)
			if t.Before(c) {
				return slotEntry{label: t.Format(slotLayout), at: t}, true
			}
		}
	}
	return slotEntry{}, false
}

// computeDueSlots returns every scheduled slot newer than lastSlot and <= now in chronological order.
// When lastSlot is empty, initLastSlot initializes it to the latest slot before now-60m so fresh installs
// do not fabricate missed rounds from before installation while still running any currently due slot.
func computeDueSlots(now time.Time, times []string, lastSlot string) (due []slotEntry, initLastSlot string) {
	if len(times) == 0 {
		return nil, ""
	}
	nowCST := now.In(shanghaiLoc)
	var afterTime time.Time
	if lastSlot != "" {
		if parsed, err := time.ParseInLocation(slotLayout, lastSlot, shanghaiLoc); err == nil {
			afterTime = parsed
		}
	}
	if afterTime.IsZero() {
		if base, ok := latestSlotBefore(nowCST.Add(-scheduleMissedAfter), times); ok {
			afterTime = base.at
			initLastSlot = base.label
		} else {
			return nil, ""
		}
	}
	minStart := nowCST.Add(-historyMaxAge)
	scanStart := afterTime
	if scanStart.Before(minStart) {
		scanStart = minStart
	}
	startDay := time.Date(scanStart.Year(), scanStart.Month(), scanStart.Day(), 0, 0, 0, 0, shanghaiLoc)
	endDay := time.Date(nowCST.Year(), nowCST.Month(), nowCST.Day(), 0, 0, 0, 0, shanghaiLoc)
	for day := startDay; !day.After(endDay); day = day.AddDate(0, 0, 1) {
		for _, hhmm := range times {
			if !validSlotTime(hhmm) {
				continue
			}
			h, m := parseSlotClock(hhmm)
			slotTime := time.Date(day.Year(), day.Month(), day.Day(), h, m, 0, 0, shanghaiLoc)
			if !slotTime.After(afterTime) {
				continue
			}
			if slotTime.After(nowCST) {
				return due, initLastSlot
			}
			due = append(due, slotEntry{label: slotTime.Format(slotLayout), at: slotTime})
		}
	}
	return due, initLastSlot
}

// nextScheduledRun returns the next RFC3339 slot time in Asia/Shanghai, or nil when disabled.
func nextScheduledRun(now time.Time, settings scheduleSettings, lastSlot string) *string {
	if !settings.Enabled || len(settings.Times) == 0 {
		return nil
	}
	nowCST := now.In(shanghaiLoc)
	var lastTime time.Time
	if lastSlot != "" {
		lastTime, _ = time.ParseInLocation(slotLayout, lastSlot, shanghaiLoc)
	}
	startDay := time.Date(nowCST.Year(), nowCST.Month(), nowCST.Day(), 0, 0, 0, 0, shanghaiLoc)
	for dayOffset := 0; dayOffset <= 2; dayOffset++ {
		day := startDay.AddDate(0, 0, dayOffset)
		for _, hhmm := range settings.Times {
			if !validSlotTime(hhmm) {
				continue
			}
			h, m := parseSlotClock(hhmm)
			slotTime := time.Date(day.Year(), day.Month(), day.Day(), h, m, 0, 0, shanghaiLoc)
			if !slotTime.After(nowCST) {
				continue
			}
			if !lastTime.IsZero() && !slotTime.After(lastTime) {
				continue
			}
			formatted := slotTime.Format(time.RFC3339)
			return &formatted
		}
	}
	return nil
}

// startSchedulerLocked launches the single scheduler goroutine for gen; call with mu held.
func startSchedulerLocked(gen *runGeneration) {
	if gen.schedulerStarted || gen.ctx.Err() != nil {
		return
	}
	gen.schedulerStarted = true
	gen.schedWG.Add(1)
	go runSchedulerLoop(gen)
}

func runSchedulerLoop(gen *runGeneration) {
	defer gen.schedWG.Done()
	ticker := time.NewTicker(schedulerInterval)
	defer ticker.Stop()
	for {
		select {
		case <-gen.ctx.Done():
			return
		case <-ticker.C:
			schedulerTick(gen)
		}
	}
}

// schedulerTick evaluates due slots once and starts at most one round.
func schedulerTick(gen *runGeneration) {
	mu.Lock()
	if gen.ctx.Err() != nil {
		mu.Unlock()
		return
	}
	now := nowFunc()
	settings := cloneScheduleSettings(records.Schedule.Settings)
	if runningRound != nil {
		// Do not start another round while one is running; still advance LastSlot if disabled.
		if !settings.Enabled {
			due, initLastSlot := computeDueSlots(now, settings.Times, records.Schedule.LastSlot)
			dirty := false
			if initLastSlot != "" && records.Schedule.LastSlot == "" {
				records.Schedule.LastSlot = initLastSlot
				dirty = true
			}
			if len(due) > 0 {
				records.Schedule.LastSlot = due[len(due)-1].label
				dirty = true
			}
			var snap stateSnapshot
			var snapErr error
			if dirty {
				snap, snapErr = snapshotStateLocked()
			}
			mu.Unlock()
			if dirty && snapErr == nil {
				_ = persistState(snap)
			}
			return
		}
		mu.Unlock()
		return
	}

	due, initLastSlot := computeDueSlots(now, settings.Times, records.Schedule.LastSlot)
	dirty := false
	if initLastSlot != "" && records.Schedule.LastSlot == "" {
		records.Schedule.LastSlot = initLastSlot
		dirty = true
	}

	var round *roundRecord
	if !settings.Enabled {
		if len(due) > 0 {
			records.Schedule.LastSlot = due[len(due)-1].label
			dirty = true
		}
	} else {
		for _, slot := range due {
			if now.Sub(slot.at) > scheduleMissedAfter {
				missed := roundRecord{
					ID:          nextRoundIDLocked(slot.at),
					Trigger:     "schedule",
					Slot:        slot.label,
					Status:      "missed",
					Started:     slot.at.UTC(),
					Model:       settings.Model,
					Effort:      settings.Effort,
					Credentials: []roundCredential{},
				}
				records.Schedule.Rounds = pruneRounds(append(records.Schedule.Rounds, missed), now)
				records.Schedule.LastSlot = slot.label
				dirty = true
				continue
			}
			records.Schedule.LastSlot = slot.label
			dirty = true
			r := roundRecord{
				ID:          nextRoundIDLocked(now),
				Trigger:     "schedule",
				Slot:        slot.label,
				Status:      "running",
				Started:     now.UTC(),
				Model:       settings.Model,
				Effort:      settings.Effort,
				Credentials: []roundCredential{},
			}
			runningRound = &r
			cp := cloneRoundRecord(r)
			round = &cp
			gen.wg.Add(1)
			break
		}
	}

	var (
		snap    stateSnapshot
		snapErr error
	)
	if dirty {
		snap, snapErr = snapshotStateLocked()
	}
	mu.Unlock()

	// Persist LastSlot before the round starts so a crash mid-round does not repeat it.
	if dirty && snapErr == nil {
		_ = persistState(snap)
	}
	if round != nil {
		go executeScheduleRound(gen, *round, settings)
	}
}

func startManualRound() (string, int, string) {
	mu.Lock()
	gen := activeRuns
	if gen.ctx.Err() != nil {
		mu.Unlock()
		return "", http.StatusServiceUnavailable, "插件正在停止，请稍后重试"
	}
	if runningRound != nil {
		mu.Unlock()
		return "", http.StatusConflict, "巡检正在进行"
	}
	now := nowFunc()
	settings := cloneScheduleSettings(records.Schedule.Settings)
	r := roundRecord{
		ID:          nextRoundIDLocked(now),
		Trigger:     "manual",
		Status:      "running",
		Started:     now.UTC(),
		Model:       settings.Model,
		Effort:      settings.Effort,
		Credentials: []roundCredential{},
	}
	runningRound = &r
	cp := cloneRoundRecord(r)
	gen.wg.Add(1)
	mu.Unlock()

	go executeScheduleRound(gen, cp, settings)
	return cp.ID, http.StatusAccepted, ""
}

func executeScheduleRound(gen *runGeneration, round roundRecord, settings scheduleSettings) {
	defer gen.wg.Done()
	defer func() {
		if recovered := recover(); recovered != nil {
			finishRound(round, fmt.Sprintf("巡检异常：%v", recovered), true)
		}
	}()

	auths, err := credentials()
	if err != nil {
		round.Note = err.Error()
		finishRound(round, "", gen.ctx.Err() != nil)
		return
	}

	codexAuths := make([]credential, 0, len(auths))
	for _, auth := range auths {
		if auth.Source == credentialSourceFile && auth.Provider == "codex" && !auth.Disabled {
			codexAuths = append(codexAuths, auth)
		}
	}

	results := make([]roundCredential, len(codexAuths))
	mu.Lock()
	for i, auth := range codexAuths {
		tierBefore := "unknown"
		if existing, ok := records.Schedule.Tiers[auth.ID]; ok && existing.Tier != "" {
			tierBefore = existing.Tier
		}
		rc := roundCredential{
			ID:             auth.ID,
			Name:           auth.Name,
			TierBefore:     tierBefore,
			TierAfter:      tierBefore,
			PriorityBefore: auth.Priority,
			PriorityAfter:  auth.Priority,
		}
		if auth.Unavailable {
			rc.Skipped = "不可用（冷却或额度耗尽）"
		}
		results[i] = rc
	}
	if runningRound != nil && runningRound.ID == round.ID {
		runningRound.Credentials = cloneRoundCredentials(results)
	}
	mu.Unlock()

	sem := make(chan struct{}, scheduleMaxConcurrency)
	var credWG sync.WaitGroup
	for i, auth := range codexAuths {
		if results[i].Skipped != "" {
			continue
		}
		credWG.Add(1)
		go func(idx int, auth credential, initial roundCredential) {
			defer credWG.Done()
			rc := runScheduledCredential(gen.ctx, sem, auth, initial, settings)
			results[idx] = rc
			mu.Lock()
			if runningRound != nil && runningRound.ID == round.ID && idx < len(runningRound.Credentials) {
				runningRound.Credentials[idx] = cloneRoundCredentials([]roundCredential{rc})[0]
			}
			mu.Unlock()
		}(i, auth, results[i])
	}
	credWG.Wait()

	round.Credentials = results
	if gen.ctx.Err() != nil {
		finishRound(round, "", true)
		return
	}

	applyRoundPriorities(gen.ctx, &round, settings, auths)
	finishRound(round, "", false)
}

func finishRound(round roundRecord, overrideNote string, cancelled bool) {
	now := nowFunc().UTC()
	round.Finished = now
	if overrideNote != "" {
		round.Note = overrideNote
	}
	if cancelled {
		round.Status = "cancelled"
	} else {
		round.Status = "completed"
	}
	if round.Credentials == nil {
		round.Credentials = []roundCredential{}
	}

	mu.Lock()
	if !cancelled {
		if records.Schedule.Tiers == nil {
			records.Schedule.Tiers = map[string]tierState{}
		}
		for _, rc := range round.Credentials {
			if rc.Skipped != "" {
				continue
			}
			prev, existed := records.Schedule.Tiers[rc.ID]
			since := now
			if existed && prev.Tier == rc.TierAfter {
				since = prev.Since
			}
			records.Schedule.Tiers[rc.ID] = tierState{
				Tier:      rc.TierAfter,
				Since:     since,
				LastRound: round.ID,
			}
		}
	}
	records.Schedule.Rounds = pruneRounds(append(records.Schedule.Rounds, cloneRoundRecord(round)), now)
	if runningRound != nil && runningRound.ID == round.ID {
		runningRound = nil
	}
	snap, snapErr := snapshotStateLocked()
	mu.Unlock()
	if snapErr == nil {
		_ = persistState(snap)
	}
}

func claimScheduleCredential(roundCtx context.Context, auth credential, settings scheduleSettings) (context.Context, context.CancelFunc, *progress, string) {
	var waited time.Duration
	for {
		mu.Lock()
		if roundCtx.Err() != nil {
			mu.Unlock()
			return nil, nil, nil, "已取消"
		}
		if running[auth.ID] == nil {
			credCtx, credCancel := context.WithCancel(roundCtx)
			p := &progress{
				Test:   "schedule",
				Model:  settings.Model,
				Total:  len(settings.Tests),
				cancel: credCancel,
			}
			running[auth.ID] = p
			mu.Unlock()
			return credCtx, credCancel, p, ""
		}
		mu.Unlock()

		if waited >= scheduleBusyWaitTimeout {
			return nil, nil, nil, "手动测试占用中"
		}
		wait := min(scheduleBusyPollInterval, scheduleBusyWaitTimeout-waited)
		if err := sleepWithContext(roundCtx, wait); err != nil {
			return nil, nil, nil, "已取消"
		}
		waited += wait
	}
}

func runScheduledCredential(roundCtx context.Context, sem chan struct{}, auth credential, rc roundCredential, settings scheduleSettings) roundCredential {
	credCtx, credCancel, p, skipped := claimScheduleCredential(roundCtx, auth, settings)
	if skipped != "" {
		rc.Skipped = skipped
		return rc
	}
	defer func() {
		credCancel()
		mu.Lock()
		if running[auth.ID] == p {
			delete(running, auth.ID)
		}
		mu.Unlock()
	}()

	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	case <-credCtx.Done():
		rc.Skipped = "已取消"
		return rc
	}

	candyEnabled := slices.Contains(settings.Tests, "candy")
	fpEnabled := slices.Contains(settings.Tests, "fingerprint")
	pelicanEnabled := slices.Contains(settings.Tests, "pelican")
	variant, _ := findPelicanVariant(settings.PelicanVariant)

	cancelled := func() roundCredential {
		rc.Skipped = "已取消"
		rc.TierAfter = rc.TierBefore
		return rc
	}

	runCheck := func(includePelican bool) (string, bool) {
		var candyRec *candyRecord
		var fpRec *fingerprintRecord

		if candyEnabled {
			r := evaluateCandy(credCtx, auth, settings.Model, settings.Effort)
			if credCtx.Err() != nil {
				return "", false
			}
			mu.Lock()
			records.Candies.add(auth.ID, r)
			if includePelican {
				p.Done++
			}
			snap, err := snapshotStateLocked()
			mu.Unlock()
			if err == nil {
				_ = persistState(snap)
			}
			candyRec = &r
			rc.CandyRecords = append(rc.CandyRecords, r.ID)
		}

		if fpEnabled {
			r := evaluateFingerprint(credCtx, auth, settings.Model, fingerprint.ChallengeCount, nil)
			mu.Lock()
			records.Fingerprints.add(auth.ID, r)
			if includePelican && credCtx.Err() == nil {
				p.Done++
			}
			snap, err := snapshotStateLocked()
			mu.Unlock()
			if err == nil {
				_ = persistState(snap)
			}
			if credCtx.Err() != nil {
				return "", false
			}
			fpRec = &r
			rc.FingerprintRecords = append(rc.FingerprintRecords, r.ID)
		}

		if includePelican && pelicanEnabled {
			r := evaluatePelican(credCtx, auth, settings.Model, settings.Effort, variant)
			if credCtx.Err() != nil {
				return "", false
			}
			var wroteFile bool
			if r.Status == "completed" && r.HTML != "" {
				if err := writePelicanHTML(r.ID, r.HTML); err != nil {
					r.Status, r.Error = "failed", "保存画面文件失败："+err.Error()
				} else {
					wroteFile = true
				}
			}
			r.HTML = ""
			mu.Lock()
			if credCtx.Err() != nil {
				mu.Unlock()
				if wroteFile {
					_ = removePelicanHTML(r.ID)
				}
				return "", false
			}
			evicted := records.Pelicans.add(auth.ID, r)
			p.Done++
			snap, err := snapshotStateLocked()
			mu.Unlock()
			if err == nil {
				_ = persistState(snap)
			}
			deletePelicanFiles(evicted)
			rc.PelicanRecord = r.ID
		}

		return checkVerdict(candyEnabled, candyRec, fpEnabled, fpRec), true
	}

	r0, ok := runCheck(true)
	if !ok {
		return cancelled()
	}
	rc.Checks = append(rc.Checks, r0)

	newTier, ok := advanceTier(credCtx, rc.TierBefore, r0, func() (string, bool) {
		v, ok := runCheck(false)
		if ok {
			rc.Checks = append(rc.Checks, v)
		}
		return v, ok
	})
	if !ok {
		return cancelled()
	}
	rc.TierAfter = newTier
	return rc
}

// checkVerdict computes one check's verdict ("ok", "bad", or "unknown") per D4 and R11.
func checkVerdict(candyEnabled bool, candy *candyRecord, fpEnabled bool, fp *fingerprintRecord) string {
	candyBad := candyEnabled && candy != nil && candy.Status == "wrong"
	fpBad := fpEnabled && fp != nil && fp.Status == "completed" &&
		fp.ModelMatch != nil && !*fp.ModelMatch &&
		fp.Attribution != nil && fp.Attribution.Probability != nil && *fp.Attribution.Probability >= 0.5
	if candyBad || fpBad {
		return "bad"
	}
	candyOK := candyEnabled && candy != nil && candy.Status == "correct"
	fpOK := fpEnabled && fp != nil && (fp.Status == "completed" || fp.Status == "partial") && fp.ModelMatch != nil && *fp.ModelMatch
	switch {
	case candyEnabled && fpEnabled:
		if candyOK && fpOK {
			return "ok"
		}
	case candyEnabled:
		if candyOK {
			return "ok"
		}
	case fpEnabled:
		if fpOK {
			return "ok"
		}
	}
	return "unknown"
}

// advanceTier runs the D4 tier state machine given prior tier P and first check verdict R0.
func advanceTier(ctx context.Context, prevTier, r0 string, retest func() (string, bool)) (string, bool) {
	if prevTier != "degraded" {
		switch r0 {
		case "ok":
			return "healthy", true
		case "unknown":
			return "unknown", true
		case "bad":
			r1, ok := retest()
			if !ok {
				return prevTier, false
			}
			if r1 != "bad" {
				return "unknown", true
			}
			r2, ok := retest()
			if !ok {
				return prevTier, false
			}
			if r2 == "bad" {
				return "degraded", true
			}
			return "unknown", true
		default:
			return "unknown", true
		}
	}

	// prevTier == "degraded"
	switch r0 {
	case "bad", "unknown":
		return "degraded", true
	case "ok":
		if err := sleepWithContext(ctx, scheduleRecoveryWait); err != nil {
			return prevTier, false
		}
		r1, ok := retest()
		if !ok {
			return prevTier, false
		}
		if r1 != "ok" {
			return "degraded", true
		}
		r2, ok := retest()
		if !ok {
			return prevTier, false
		}
		if r2 == "ok" {
			return "healthy", true
		}
		return "degraded", true
	default:
		return "degraded", true
	}
}

func desiredPriority(p tierPriorities, tier string) int {
	switch tier {
	case "healthy":
		return p.Healthy
	case "degraded":
		return p.Degraded
	default:
		return p.Unknown
	}
}

func hasCodexAPIKeyFallback(auths []credential, degradedPriority int) bool {
	for _, auth := range auths {
		if auth.Source == credentialSourceProvider &&
			auth.Provider == "codex" &&
			!auth.Disabled &&
			!auth.Unavailable &&
			auth.Priority > degradedPriority {
			return true
		}
	}
	return false
}

func applyRoundPriorities(ctx context.Context, round *roundRecord, settings scheduleSettings, auths []credential) {
	judged, degraded := 0, 0
	for _, rc := range round.Credentials {
		if rc.Skipped != "" {
			continue
		}
		judged++
		if rc.TierAfter == "degraded" {
			degraded++
		}
	}
	// Step 2: all-degraded guard, bypassed when a higher-priority Codex API key fallback is active.
	allDegraded := judged > 0 && degraded == judged
	if allDegraded && !hasCodexAPIKeyFallback(auths, settings.Priorities.Degraded) {
		round.Note = "全部凭证判定为降智，疑似上游整体波动，本轮不调整优先级"
		return
	}

	locked := make(map[string]bool, len(settings.Locked))
	for _, id := range settings.Locked {
		locked[id] = true
	}

	// Step 3: find credentials needing a priority change.
	type change struct {
		idx     int
		desired int
	}
	var changes []change
	for i := range round.Credentials {
		rc := &round.Credentials[i]
		if rc.Skipped != "" || locked[rc.ID] {
			continue
		}
		desired := desiredPriority(settings.Priorities, rc.TierAfter)
		if rc.PriorityBefore == desired {
			continue
		}
		changes = append(changes, change{idx: i, desired: desired})
	}
	if len(changes) == 0 {
		if allDegraded {
			round.Note = "全部 OAuth 凭证判定为降智，已保留当前优先级以使用 Codex API Key 备用"
		}
		return
	}

	// Step 4: AutoPriority off — record desired changes without applying.
	if !settings.AutoPriority {
		for _, ch := range changes {
			round.Credentials[ch.idx].PriorityAfter = ch.desired
			round.Credentials[ch.idx].Applied = false
		}
		round.Note = "自动调整已关闭，仅记录"
		return
	}

	// Step 5: management-key missing or management-url invalid.
	mu.Lock()
	cfg := pluginCfg
	mu.Unlock()
	if cfg.ManagementKey == "" {
		round.Note = "未配置管理密钥，未调整优先级"
		return
	}
	baseURL, ok := validateManagementURL(cfg.ManagementURL)
	if !cfg.ManagementURLOK || !ok {
		round.Note = "management-url 无效，未调整优先级"
		return
	}

	// Step 6: PATCH each remaining credential directly against CPA's management API.
	patchURL := baseURL.JoinPath("v8", "management", "credentials", "fields").String()
	for _, ch := range changes {
		rc := &round.Credentials[ch.idx]
		rc.PriorityAfter = ch.desired
		body, err := json.Marshal(map[string]any{"name": rc.ID, "priority": ch.desired})
		if err != nil {
			rc.Error = sanitizeRoundError(err.Error(), cfg.ManagementKey)
			continue
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPatch, patchURL, bytes.NewReader(body))
		if err != nil {
			rc.Applied = false
			rc.Error = sanitizeRoundError(err.Error(), cfg.ManagementKey)
			continue
		}
		req.Header.Set("Authorization", "Bearer "+cfg.ManagementKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := managementHTTPClient.Do(req)
		if err != nil {
			rc.Applied = false
			rc.Error = sanitizeRoundError(err.Error(), cfg.ManagementKey)
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			rc.Applied = true
			continue
		}
		rc.Applied = false
		rc.Error = fmt.Sprintf("HTTP %d", resp.StatusCode)
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			round.Note = fmt.Sprintf("管理密钥无效，已停止调整（HTTP %d）", resp.StatusCode)
			return
		}
	}
	if allDegraded && round.Note == "" {
		round.Note = "全部 OAuth 凭证判定为降智，已降级以切换至 Codex API Key 备用"
	}
}

// D6 management routes.

type scheduleTierView struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Email    string    `json:"email"`
	Tier     string    `json:"tier"`
	Since    time.Time `json:"since,omitzero"`
	Priority int       `json:"priority"`
	Locked   bool      `json:"locked"`
}

type roundCounts struct {
	Credentials int `json:"credentials"`
	Healthy     int `json:"healthy"`
	Unknown     int `json:"unknown"`
	Degraded    int `json:"degraded"`
	Adjusted    int `json:"adjusted"`
}

type roundSummary struct {
	ID       string      `json:"id"`
	Trigger  string      `json:"trigger"`
	Slot     string      `json:"slot,omitempty"`
	Status   string      `json:"status"`
	Started  time.Time   `json:"started"`
	Finished time.Time   `json:"finished,omitzero"`
	Model    string      `json:"model"`
	Effort   string      `json:"effort"`
	Note     string      `json:"note,omitempty"`
	Counts   roundCounts `json:"counts"`
}

func summarizeRound(r roundRecord) roundSummary {
	var counts roundCounts
	if r.Status != "missed" {
		counts.Credentials = len(r.Credentials)
		for _, rc := range r.Credentials {
			if rc.Skipped == "" {
				switch rc.TierAfter {
				case "healthy":
					counts.Healthy++
				case "degraded":
					counts.Degraded++
				default:
					counts.Unknown++
				}
			}
			if rc.Applied {
				counts.Adjusted++
			}
		}
	}
	return roundSummary{
		ID:       r.ID,
		Trigger:  r.Trigger,
		Slot:     r.Slot,
		Status:   r.Status,
		Started:  r.Started,
		Finished: r.Finished,
		Model:    r.Model,
		Effort:   r.Effort,
		Note:     r.Note,
		Counts:   counts,
	}
}

func scheduleGetResponse() managementResponse {
	auths, err := credentials()
	if err != nil {
		return jsonError(http.StatusBadGateway, err.Error())
	}

	now := nowFunc()
	mu.Lock()
	settings := cloneScheduleSettings(records.Schedule.Settings)
	keySet := pluginCfg.ManagementKey != ""
	cfgErr := configError
	nextRun := nextScheduledRun(now, settings, records.Schedule.LastSlot)
	var active *roundRecord
	if runningRound != nil {
		cp := cloneRoundRecord(*runningRound)
		active = &cp
	}

	locked := make(map[string]bool, len(settings.Locked))
	for _, id := range settings.Locked {
		locked[id] = true
	}

	tiers := []scheduleTierView{}
	for _, auth := range auths {
		if auth.Source != credentialSourceFile || auth.Provider != "codex" {
			continue
		}
		tier := "unknown"
		var since time.Time
		if ts, ok := records.Schedule.Tiers[auth.ID]; ok && ts.Tier != "" {
			tier = ts.Tier
			since = ts.Since
		}
		tiers = append(tiers, scheduleTierView{
			ID:       auth.ID,
			Name:     auth.Name,
			Email:    auth.Email,
			Tier:     tier,
			Since:    since,
			Priority: auth.Priority,
			Locked:   locked[auth.ID],
		})
	}

	allRounds := records.Schedule.Rounds
	limit := min(len(allRounds), scheduleRoundsPageLimit)
	rounds := make([]roundSummary, 0, limit)
	for i := len(allRounds) - 1; i >= len(allRounds)-limit; i-- {
		rounds = append(rounds, summarizeRound(allRounds[i]))
	}
	mu.Unlock()

	return jsonResponse(http.StatusOK, map[string]any{
		"settings":           settings,
		"management_key_set": keySet,
		"config_error":       cfgErr,
		"next_run":           nextRun,
		"running_round":      active,
		"tiers":              tiers,
		"rounds":             rounds,
	})
}

func schedulePutResponse(body []byte) managementResponse {
	if len(body) > maxSchedulePutBody {
		return jsonError(http.StatusBadRequest, "巡检设置请求体不能超过 64 KB")
	}
	var in scheduleSettings
	if err := json.Unmarshal(body, &in); err != nil {
		return jsonError(http.StatusBadRequest, "请求格式错误："+err.Error())
	}
	validated, msg := validateScheduleSettings(in)
	if msg != "" {
		return jsonError(http.StatusBadRequest, msg)
	}

	mu.Lock()
	previous := records.Schedule.Settings
	prevPending := pendingSnapshot
	records.Schedule.Settings = validated
	snap, err := snapshotStateLocked()
	mu.Unlock()
	if err == nil {
		err = persistState(snap)
	}
	if err != nil {
		mu.Lock()
		if stateSeq == snap.seq {
			records.Schedule.Settings = previous
			pendingSnapshot = prevPending
		}
		mu.Unlock()
		return jsonError(http.StatusInternalServerError, "保存巡检设置失败："+err.Error())
	}
	return scheduleGetResponse()
}

func scheduleRunResponse(body []byte) managementResponse {
	if len(bytes.TrimSpace(body)) > 0 {
		var req map[string]any
		if err := json.Unmarshal(body, &req); err != nil {
			return jsonError(http.StatusBadRequest, "请求格式错误")
		}
	}
	roundID, status, msg := startManualRound()
	if msg != "" {
		return jsonError(status, msg)
	}
	return jsonResponse(status, map[string]string{"round_id": roundID})
}

func scheduleRoundResponse(id string) managementResponse {
	id = strings.TrimSpace(id)
	if id == "" {
		return jsonError(http.StatusNotFound, "巡检记录不存在")
	}
	mu.Lock()
	defer mu.Unlock()
	if runningRound != nil && runningRound.ID == id {
		return jsonResponse(http.StatusOK, cloneRoundRecord(*runningRound))
	}
	for i := len(records.Schedule.Rounds) - 1; i >= 0; i-- {
		if records.Schedule.Rounds[i].ID == id {
			return jsonResponse(http.StatusOK, cloneRoundRecord(records.Schedule.Rounds[i]))
		}
	}
	return jsonError(http.StatusNotFound, "巡检记录不存在")
}
