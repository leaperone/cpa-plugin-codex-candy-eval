package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

func TestHasStandalone21(t *testing.T) {
	for text, want := range map[string]bool{
		"21": true, "最少取出**21**个": true, "答案：21。": true,
		"121": false, "210": false, "2 1": false,
	} {
		if got := hasStandalone21(text); got != want {
			t.Errorf("hasStandalone21(%q) = %v, want %v", text, got, want)
		}
	}
}

func TestEvaluateCandy(t *testing.T) {
	setupTest(t)
	var body map[string]any
	var prompt string
	hostCall = streamHost(func(_ string, payload any) (json.RawMessage, error) {
		body, prompt = sentTurn(payload)
		return mockModelResponse("答案是 21"), nil
	})
	r := evaluateCandy(context.Background(), credential{ID: "a", Provider: "claude"}, "m", "xhigh")
	if r.Status != "correct" || r.Answer != "答案是 21" || r.InputTokens != 12 || r.OutputTokens != 3 || r.ReasoningTokens != 1 ||
		prompt != candyPrompt || body["reasoning"].(map[string]any)["effort"] != "xhigh" {
		t.Fatalf("result = %+v, body = %v", r, body)
	}
	// Unsupported efforts stay as sent and fail the request, which is neither retried nor graded.
	hostCall = func(string, any) (json.RawMessage, error) {
		return nil, &EnvelopeError{Code: "unsupported_effort", Message: "21", HTTPStatus: 400}
	}
	if r := evaluateCandy(context.Background(), credential{ID: "a", Provider: "claude"}, "m", "xhigh"); r.Status != "failed" || r.Error == "" || r.Attempts != 1 {
		t.Fatalf("failed request result = %+v", r)
	}
}

func TestCandyRunScope(t *testing.T) {
	setupTest(t)
	configuredCredentials["config"] = credential{ID: "config", Provider: "openai-compatible-demo", Source: "ai_providers"}
	hostCall = streamHost(func(method string, payload any) (json.RawMessage, error) {
		if method == "host.auth.list" {
			return json.RawMessage(`{"files":[{"id":"skip","provider":"claude"},{"id":"unknown","provider":"gemini"},{"id":"off","provider":"codex","disabled":true}]}`), nil
		}
		if method != "host.model.execute_stream" {
			return nil, fmt.Errorf("unexpected %s", method)
		}
		var req struct {
			ID       string `json:"auth_id"`
			Provider string `json:"forced_provider"`
		}
		raw, _ := json.Marshal(payload)
		_ = json.Unmarshal(raw, &req)
		if (req.ID != "config" || req.Provider != "openai-compatible-demo") && (req.ID != "unknown" || req.Provider != "gemini") {
			t.Errorf("unpinned or skipped request: %+v", req)
		}
		if body, _ := sentTurn(payload); body["reasoning"].(map[string]any)["effort"] != nil {
			t.Error("none sent a reasoning effort")
		}
		return mockModelResponse("21"), nil
	})
	response := candyRunResponse([]byte(`{"all":true,"model":"alias","effort":"none","runs":99,"model_catalog":{"skip":[],"config":["alias"]}}`))
	if string(response.Body) != `{"started":2,"skipped":1,"unchecked":1}` {
		t.Fatalf("run: %s", response.Body)
	}
	waitActiveRuns()
	if len(records.Candies["skip"]) != 1 || records.Candies["skip"][0].Status != "skipped" || records.Candies["skip"][0].DurationMS != 0 {
		t.Fatal("skip was executed or not recorded")
	}
	if len(records.Candies["config"]) != candyMaxRuns || len(records.Candies["unknown"]) != candyMaxRuns || len(records.Candies["off"]) != 0 {
		t.Fatal("incorrect run scope")
	}
	records, loaded = emptyState(), false
	loadState()
	if records.Candies["skip"][0].Status != "skipped" || records.Candies["config"][0].Status != "correct" {
		t.Fatal("new credential history was not restored")
	}
}

func TestRunInputValidation(t *testing.T) {
	setupTest(t)
	hostCall = func(string, any) (json.RawMessage, error) {
		t.Fatal("invalid request must not reach host")
		return nil, nil
	}

	// Invalid efforts rejected on candy and pelican.
	for _, effort := range []string{"extreme", "HIGH", "low\nfoo", "super"} {
		body, _ := json.Marshal(map[string]any{"model": "m", "effort": effort, "variant": "original", "all": true})
		if r := candyRunResponse(body); r.StatusCode != http.StatusBadRequest {
			t.Errorf("candy accepted invalid effort %q: %d %s", effort, r.StatusCode, r.Body)
		}
		if r := pelicanRunResponse(body); r.StatusCode != http.StatusBadRequest {
			t.Errorf("pelican accepted invalid effort %q: %d %s", effort, r.StatusCode, r.Body)
		}
	}

	// credential_ids > 500 rejected on every run route and /cancel.
	tooManyIDs := make([]string, maxCredentialIDs+1)
	for i := range tooManyIDs {
		tooManyIDs[i] = fmt.Sprintf("id-%d", i)
	}
	bodyIDs, _ := json.Marshal(map[string]any{"model": "m", "effort": "low", "variant": "original", "credential_ids": tooManyIDs})
	for name, fn := range map[string]func([]byte) managementResponse{
		"candy":       candyRunResponse,
		"fingerprint": fingerprintRunResponse,
		"pelican":     pelicanRunResponse,
		"siwc":        siwcRunResponse,
		"cancel":      cancelResponse,
	} {
		if r := fn(bodyIDs); r.StatusCode != http.StatusBadRequest {
			t.Errorf("%s accepted %d credential_ids: %d %s", name, len(tooManyIDs), r.StatusCode, r.Body)
		}
	}

	// model_catalog > 500 keys rejected.
	tooManyKeys := make(map[string][]string, maxModelCatalogKeys+1)
	for i := range maxModelCatalogKeys + 1 {
		tooManyKeys[fmt.Sprintf("k-%d", i)] = []string{"m"}
	}
	bodyKeys, _ := json.Marshal(map[string]any{"model": "m", "effort": "low", "variant": "original", "all": true, "model_catalog": tooManyKeys})
	for name, fn := range map[string]func([]byte) managementResponse{
		"candy":       candyRunResponse,
		"fingerprint": fingerprintRunResponse,
		"pelican":     pelicanRunResponse,
		"siwc":        siwcRunResponse,
	} {
		if r := fn(bodyKeys); r.StatusCode != http.StatusBadRequest {
			t.Errorf("%s accepted %d model_catalog keys: %d %s", name, len(tooManyKeys), r.StatusCode, r.Body)
		}
	}

	// model_catalog with > 200 models per key rejected.
	tooManyModels := make([]string, maxModelsPerCatalog+1)
	for i := range tooManyModels {
		tooManyModels[i] = fmt.Sprintf("model-%d", i)
	}
	bodyModels, _ := json.Marshal(map[string]any{"model": "m", "effort": "low", "variant": "original", "all": true, "model_catalog": map[string][]string{"a": tooManyModels}})
	for name, fn := range map[string]func([]byte) managementResponse{
		"candy":       candyRunResponse,
		"fingerprint": fingerprintRunResponse,
		"pelican":     pelicanRunResponse,
		"siwc":        siwcRunResponse,
	} {
		if r := fn(bodyModels); r.StatusCode != http.StatusBadRequest {
			t.Errorf("%s accepted %d models per key: %d %s", name, len(tooManyModels), r.StatusCode, r.Body)
		}
	}

	// Allowed efforts (including "ultra") and duplicate credential_ids are accepted and deduplicated.
	ids, msg := normalizeCredentialIDs([]string{"a", "b", "a", "c", "b"})
	if msg != "" || len(ids) != 3 || ids[0] != "a" || ids[1] != "b" || ids[2] != "c" {
		t.Fatalf("dedup failed: ids=%v msg=%q", ids, msg)
	}
	for _, effort := range append([]string{""}, allowedEfforts...) {
		if !validEffort(effort, true) {
			t.Errorf("validEffort(%q, true) = false", effort)
		}
	}
}
