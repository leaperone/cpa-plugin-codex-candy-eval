package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	"cpa-codex-candy-eval/internal/fingerprint"
)

const (
	fingerprintGlobalConcurrency = 6
	fingerprintMaxText           = 64000
	deepseekFlash                = "deepseek-v4.1-flash-1214"
)

func fingerprintModelID(model, flash string) string {
	model = strings.ToLower(strings.TrimSpace(model))
	model = model[strings.LastIndex(model, "/")+1:]
	switch model {
	case "gpt-6.1-sol":
		return "gpt-6-astra"
	case "deepseek-flash":
		return flash
	}
	return model
}

type fingerprintSample struct {
	fingerprint.Challenge
	Attempts int    `json:"attempts,omitempty"`
	Text     string `json:"text,omitempty"`
	Error    string `json:"error,omitempty"`
	Parsed   int    `json:"parsed_numbers"`
	Valid    bool   `json:"accepted"`
}

type fingerprintRecord struct {
	record
	ModelMatch       *bool                    `json:"model_match,omitempty"`
	DetectorRevision string                   `json:"detector_revision"`
	Concurrency      int                      `json:"concurrency,omitempty"`
	Samples          []fingerprintSample      `json:"samples"`
	Attribution      *fingerprint.Attribution `json:"attribution,omitempty"`
}

// Save the verdict with the ranking so a change to a rolling alias cannot relabel past runs.
func (r *fingerprintRecord) compareModel(flash string) {
	if r.Attribution == nil || r.ModelMatch != nil {
		return
	}
	if r.Attribution.Decision == "not_model" || strings.TrimSpace(r.Attribution.Prediction) == "" {
		return
	}
	matched := fingerprintModelID(r.Model, flash) == fingerprintModelID(r.Attribution.Prediction, flash)
	r.ModelMatch = &matched
}

func (r fingerprintRecord) summary() fingerprintRecord {
	r.Samples = nil
	if r.Attribution != nil {
		attribution := *r.Attribution
		attribution.Results, attribution.Diagnostics = nil, nil
		r.Attribution = &attribution
	}
	return r
}

type fingerprintRunRequest struct {
	runRequest
	Concurrency int `json:"concurrency"`
}

var fingerprintSlots = make(chan struct{}, fingerprintGlobalConcurrency)

func fingerprintRunResponse(body []byte) managementResponse {
	var req fingerprintRunRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return jsonError(http.StatusBadRequest, "请求格式错误")
	}
	req.Model = strings.TrimSpace(req.Model)
	if !validModelName(req.Model, false) {
		return jsonError(http.StatusBadRequest, "请选择不含推理强度后缀的模型")
	}
	if req.Concurrency == 0 {
		req.Concurrency = fingerprint.ChallengeCount
	}
	if req.Concurrency < 1 || req.Concurrency > fingerprint.ChallengeCount {
		return jsonError(http.StatusBadRequest, fmt.Sprintf("每凭证并发须为 1–%d", fingerprint.ChallengeCount))
	}
	if msg := validateRunRequest(&req.runRequest); msg != "" {
		return jsonError(http.StatusBadRequest, msg)
	}
	return startRuns("fingerprint", req.runRequest, fingerprint.ChallengeCount,
		func(id string) {
			records.Fingerprints.add(id, fingerprintRecord{record: skippedRecord(req.Model), DetectorRevision: fingerprint.Revision})
		},
		func(ctx context.Context, auth credential, p *progress) { runFingerprint(ctx, auth, req, p) })
}

func runFingerprint(ctx context.Context, auth credential, req fingerprintRunRequest, p *progress) {
	r := evaluateFingerprint(ctx, auth, req.Model, req.Concurrency, func() {
		mu.Lock()
		p.Done++
		mu.Unlock()
	})
	mu.Lock()
	records.Fingerprints.add(auth.ID, r)
	snap, err := snapshotStateLocked()
	mu.Unlock()
	if err == nil {
		_ = persistState(snap)
	}
}

func evaluateFingerprint(ctx context.Context, auth credential, model string, concurrency int, onSampleDone func()) (r fingerprintRecord) {
	started := nowFunc()
	r = fingerprintRecord{record: newRecord(model, started), DetectorRevision: fingerprint.Revision, Concurrency: concurrency}
	defer func() {
		if recovered := recover(); recovered != nil {
			r.Status, r.Error = "failed", fmt.Sprint(recovered)
		}
		r.DurationMS = max(0, nowFunc().Sub(started).Milliseconds())
	}()
	challenges := fingerprint.Challenges()
	jobs := make(chan int, len(challenges))
	for i := range challenges {
		jobs <- i
	}
	close(jobs)
	var collected [fingerprint.ChallengeCount]collectedFingerprint
	var finishedCount atomic.Int32
	var workers sync.WaitGroup
	for range concurrency {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for i := range jobs {
				select {
				case fingerprintSlots <- struct{}{}:
				case <-ctx.Done():
					return
				}
				result := collectFingerprintSample(ctx, auth, model, challenges[i])
				<-fingerprintSlots
				collected[i] = result
				if result.finished {
					finishedCount.Add(1)
					if onSampleDone != nil {
						onSampleDone()
					}
				}
			}
		}()
	}
	workers.Wait()

	var replies []fingerprint.Reply
	for _, result := range collected {
		if result.sample.Attempts > 0 {
			r.Samples = append(r.Samples, result.sample)
			replies = append(replies, result.reply)
			r.usage.add(result.usage)
		}
	}
	if ctx.Err() != nil && int(finishedCount.Load()) < fingerprint.ChallengeCount {
		r.Status = "cancelled"
		r.Error = ""
		return r
	}
	var err error
	r.Attribution, err = fingerprint.Analyze(replies)
	r.compareModel(deepseekFlash)
	switch {
	case err != nil:
		r.Status, r.Error = "failed", "指纹评分失败："+err.Error()
	case r.Attribution == nil:
		r.Status, r.Error = "failed", "未采集到有效数字序列"
		if n := len(r.Samples); n > 0 && r.Samples[n-1].Error != "" {
			r.Error = r.Samples[n-1].Error
		}
	case r.Attribution.Used < fingerprint.ChallengeCount:
		r.Status = "partial"
	default:
		r.Status = "completed"
	}
	return r
}

type collectedFingerprint struct {
	sample   fingerprintSample
	reply    fingerprint.Reply
	usage    usage
	finished bool
}

func collectFingerprintSample(ctx context.Context, auth credential, model string, challenge fingerprint.Challenge) collectedFingerprint {
	empty := fingerprint.Prepare("", challenge.ExpectedCount)
	reply := empty
	out, attempts, err := askCodex(ctx, auth, model, "", challenge.Instructions, challenge.Prompt, challengeTimeout, func(answer string) error {
		if len(answer) > fingerprintMaxText {
			reply = empty
			return errors.New("回答过长")
		}
		reply = fingerprint.Prepare(answer, challenge.ExpectedCount)
		if !reply.Valid() {
			return errors.New("有效数字不足")
		}
		return nil
	})
	sample := fingerprintSample{Challenge: challenge, Attempts: attempts, Text: reply.Text, Parsed: reply.Count(), Valid: reply.Valid()}
	if err != nil {
		sample.Error = truncate(err.Error(), 500)
	}
	return collectedFingerprint{sample: sample, reply: reply, usage: out.usage, finished: !errors.Is(err, context.Canceled)}
}
