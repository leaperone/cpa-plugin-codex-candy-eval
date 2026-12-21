package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
)

const (
	maxCredentialIDs    = 500
	maxModelCatalogKeys = 500
	maxModelsPerCatalog = 200
)

var allowedEfforts = []string{"none", "low", "medium", "high", "xhigh", "max", "ultra"}

func validEffort(effort string, allowEmpty bool) bool {
	if effort == "" {
		return allowEmpty
	}
	return slices.Contains(allowedEfforts, effort)
}

func normalizeCredentialIDs(ids []string) ([]string, string) {
	if len(ids) > maxCredentialIDs {
		return nil, fmt.Sprintf("凭证数量不能超过 %d 个", maxCredentialIDs)
	}
	if len(ids) == 0 {
		return ids, ""
	}
	seen := make(map[string]struct{}, len(ids))
	dedup := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		dedup = append(dedup, id)
	}
	return dedup, ""
}

func validateRunRequest(req *runRequest) string {
	ids, msg := normalizeCredentialIDs(req.CredentialIDs)
	if msg != "" {
		return msg
	}
	req.CredentialIDs = ids
	if len(req.ModelCatalog) > maxModelCatalogKeys {
		return fmt.Sprintf("模型目录凭证数量不能超过 %d 个", maxModelCatalogKeys)
	}
	for _, models := range req.ModelCatalog {
		if len(models) > maxModelsPerCatalog {
			return fmt.Sprintf("单个凭证的模型列表不能超过 %d 个", maxModelsPerCatalog)
		}
	}
	return ""
}

// progress is the test a credential is running; a credential runs one test at a time.
type progress struct {
	Test       string `json:"test"`
	Model      string `json:"model"`
	Done       int    `json:"done"`
	Total      int    `json:"total"`
	Cancelling bool   `json:"cancelling,omitempty"`
	cancel     context.CancelFunc
}

// running maps credential IDs to the test they run, guarded by mu.
var running = map[string]*progress{}

// runRequest selects the credentials a test runs on and its model. ModelCatalog lists the models of the
// credentials whose model list the page could read.
type runRequest struct {
	CredentialIDs []string            `json:"credential_ids"`
	All           bool                `json:"all"`
	Model         string              `json:"model"`
	ModelCatalog  map[string][]string `json:"model_catalog,omitempty"`
}

type runSummary struct {
	Started   int `json:"started"`
	Busy      int `json:"busy,omitempty"`
	Skipped   int `json:"skipped,omitempty"`
	Unchecked int `json:"unchecked,omitempty"`
}

// startRuns starts test, which takes total steps, on each selected credential that is idle. Credentials
// whose model list lacks the model get skip instead, which runs with mu held. run goes in a goroutine of its
// own, with a context that ends when the run is cancelled or the plugin quiesces.
func startRuns(test string, req runRequest, total int, skip func(id string), run func(ctx context.Context, auth credential, p *progress)) managementResponse {
	auths, err := selectedCredentials(req.CredentialIDs, req.All)
	if err != nil {
		return jsonError(http.StatusBadGateway, err.Error())
	}
	return startCredentialRuns(test, req, auths, total, skip, run)
}

func startCredentialRuns(test string, req runRequest, auths []credential, total int, skip func(string), run func(context.Context, credential, *progress)) managementResponse {
	if len(auths) == 0 {
		return jsonError(http.StatusBadRequest, "没有可测试的已启用凭证")
	}
	mu.Lock()
	gen := activeRuns
	if gen.ctx.Err() != nil {
		mu.Unlock()
		return jsonError(http.StatusServiceUnavailable, "插件正在停止，请稍后重试")
	}
	summary := runSummary{}
	for _, auth := range auths {
		if running[auth.ID] != nil {
			summary.Busy++
			continue
		}
		if known, supported := credentialSupportsModel(req.ModelCatalog, auth.ID, req.Model); known && !supported {
			skip(auth.ID)
			summary.Skipped++
			continue
		} else if !known {
			summary.Unchecked++
		}
		summary.Started++
		ctx, cancel := context.WithCancel(gen.ctx)
		p := &progress{Test: test, Model: req.Model, Total: total, cancel: cancel}
		running[auth.ID] = p
		gen.wg.Add(1)
		go func(auth credential, p *progress) {
			defer gen.wg.Done()
			defer func() {
				cancel()
				mu.Lock()
				if running[auth.ID] == p {
					delete(running, auth.ID)
				}
				mu.Unlock()
			}()
			run(ctx, auth, p)
		}(auth, p)
	}
	var (
		snap    stateSnapshot
		snapErr error
	)
	if summary.Skipped > 0 {
		snap, snapErr = snapshotStateLocked()
	}
	mu.Unlock()
	if summary.Skipped > 0 && snapErr == nil {
		_ = persistState(snap)
	}
	return jsonResponse(http.StatusOK, summary)
}

// cancelResponse stops the tests running on the credentials in body: they send no new requests and abandon
// those in flight.
func cancelResponse(body []byte) managementResponse {
	var req struct {
		CredentialIDs []string `json:"credential_ids"`
	}
	if json.Unmarshal(body, &req) != nil {
		return jsonError(http.StatusBadRequest, "请求格式错误")
	}
	ids, msg := normalizeCredentialIDs(req.CredentialIDs)
	if msg != "" {
		return jsonError(http.StatusBadRequest, msg)
	}
	wanted := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		wanted[id] = struct{}{}
	}
	mu.Lock()
	count := 0
	for id, p := range running {
		if _, ok := wanted[id]; ok {
			p.Cancelling = true
			p.cancel()
			count++
		}
	}
	mu.Unlock()
	return jsonResponse(http.StatusOK, map[string]int{"cancelled": count})
}
