package plugin

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestPluginConfigMetadata(t *testing.T) {
	setupTest(t)
	var reg struct {
		OK     bool `json:"ok"`
		Result struct {
			Metadata struct {
				ConfigFields []struct {
					Name        string `json:"Name"`
					Type        string `json:"Type"`
					Default     any    `json:"Default"`
					Description string `json:"Description"`
				} `json:"ConfigFields"`
			} `json:"metadata"`
		} `json:"result"`
	}
	if err := json.Unmarshal(HandleMethod("plugin.register", nil), &reg); err != nil || !reg.OK {
		t.Fatalf("register failed: %v", err)
	}
	fields := reg.Result.Metadata.ConfigFields
	if len(fields) != 2 {
		t.Fatalf("got %d config fields, want 2: %+v", len(fields), fields)
	}
	want := []struct {
		name, typ, def, desc string
	}{
		{"management-key", "string", "", "CPA 管理密钥明文，用于自动调整凭证优先级"},
		{"management-url", "string", "http://127.0.0.1:8317", "CPA 地址，默认 http://127.0.0.1:8317"},
	}
	for i, w := range want {
		f := fields[i]
		if f.Name != w.name || f.Type != w.typ || f.Default != w.def || f.Description != w.desc {
			t.Errorf("field %d = %+v, want %+v", i, f, w)
		}
	}
}

func TestPluginConfigParsing(t *testing.T) {
	setupTest(t)
	encodeReq := func(yamlText string) []byte {
		req, _ := json.Marshal(map[string]any{
			"schema_version": 13,
			"config_yaml":    base64.StdEncoding.EncodeToString([]byte(yamlText)),
		})
		return req
	}

	// Empty register sets defaults and no error.
	HandleMethod("plugin.register", nil)
	if pluginCfg.ManagementKey != "" || pluginCfg.ManagementURL != defaultManagementURL || !pluginCfg.ManagementURLOK || configError != "" {
		t.Fatalf("defaults = %+v, err = %q", pluginCfg, configError)
	}

	// Valid YAML with unknown keys and trailing slash on URL.
	HandleMethod("plugin.register", encodeReq("enabled: true\npriority: 0\nunknown-key: ignored\nmanagement-key: secret-123\nmanagement-url: http://127.0.0.1:9000/\n"))
	if pluginCfg.ManagementKey != "secret-123" || pluginCfg.ManagementURL != "http://127.0.0.1:9000" || !pluginCfg.ManagementURLOK || configError != "" {
		t.Fatalf("parsed = %+v, err = %q", pluginCfg, configError)
	}

	// Management routes never expose management-key.
	hostCall = func(string, any) (json.RawMessage, error) { return json.RawMessage(`{"files":[]}`), nil }
	if state := stateResponse(); state.StatusCode != http.StatusOK || strings.Contains(string(state.Body), "secret-123") {
		t.Fatalf("state leaked management-key or failed: %d %s", state.StatusCode, state.Body)
	}

	// R7: Invalid YAML leaves previous values in place and uses fixed generic message (never leaks YAML/parser details).
	HandleMethod("plugin.reconfigure", encodeReq("management-key: [super-secret-leak]\n"))
	if pluginCfg.ManagementKey != "secret-123" || pluginCfg.ManagementURL != "http://127.0.0.1:9000" || configError != configParseErrMessage {
		t.Fatalf("invalid yaml: cfg = %+v, err = %q", pluginCfg, configError)
	}
	if strings.Contains(configError, "super-secret") || strings.Contains(configError, "unmarshal") {
		t.Fatalf("config_error leaked details: %q", configError)
	}

	// Invalid request JSON also preserves previous values and sets exact generic configError.
	HandleMethod("plugin.reconfigure", []byte(`{"config_yaml": 123}`))
	if pluginCfg.ManagementKey != "secret-123" || pluginCfg.ManagementURL != "http://127.0.0.1:9000" || configError != configParseErrMessage {
		t.Fatalf("invalid json: cfg = %+v, err = %q", pluginCfg, configError)
	}

	// R8: management-key with control characters is rejected (treated as not set) with exact error.
	for _, badKey := range []string{"\"abc\\r\\ndef\"", "\"abc\\x00def\"", "\"abc\\tdef\"", "\"abc\\n\""} {
		HandleMethod("plugin.reconfigure", encodeReq("management-key: "+badKey+"\n"))
		if pluginCfg.ManagementKey != "" || configError != managementKeyErrMsg {
			t.Fatalf("bad key %s: cfg = %+v, err = %q", badKey, pluginCfg, configError)
		}
	}

	// R9: management-url validation rejects malformed schemes, userinfo, queries, fragments, non-root paths, empty hosts.
	for _, badURL := range []string{
		"ftp://127.0.0.1:8317",
		"javascript:alert(1)",
		"http://",
		"http://:8317",
		"http://user:pass@127.0.0.1:8317",
		"http://127.0.0.1:8317?foo=1",
		"http://127.0.0.1:8317?",
		"http://127.0.0.1:8317#frag",
		"http://127.0.0.1:8317#",
		"http://127.0.0.1:8317/sub",
		"http://127.0.0.1:8317/v8",
	} {
		HandleMethod("plugin.reconfigure", encodeReq("management-key: valid-key\nmanagement-url: "+badURL+"\n"))
		if pluginCfg.ManagementURLOK || configError != managementURLErrMsg {
			t.Errorf("bad url %q: cfg = %+v, err = %q", badURL, pluginCfg, configError)
		}
	}

	// Valid https URL with root slash and omitted URL both succeed and clear configError.
	HandleMethod("plugin.reconfigure", encodeReq("management-key: next-key\nmanagement-url: https://cpa.internal:8443/\n"))
	if pluginCfg.ManagementKey != "next-key" || pluginCfg.ManagementURL != "https://cpa.internal:8443" || !pluginCfg.ManagementURLOK || configError != "" {
		t.Fatalf("https url: cfg = %+v, err = %q", pluginCfg, configError)
	}
	HandleMethod("plugin.reconfigure", encodeReq("management-key: next-key\n"))
	if pluginCfg.ManagementKey != "next-key" || pluginCfg.ManagementURL != defaultManagementURL || !pluginCfg.ManagementURLOK || configError != "" {
		t.Fatalf("recovered = %+v, err = %q", pluginCfg, configError)
	}
}
