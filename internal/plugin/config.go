package plugin

import (
	"bytes"
	"encoding/json"
	"net/url"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"
)

const (
	defaultManagementURL  = "http://127.0.0.1:8317"
	configParseErrMessage = "插件配置解析失败，请检查 config.yaml 中该插件的配置格式"
	managementKeyErrMsg   = "management-key 含有非法字符"
	managementURLErrMsg   = "management-url 无效"
)

type pluginConfig struct {
	ManagementKey   string `yaml:"management-key"`
	ManagementURL   string `yaml:"management-url"`
	ManagementURLOK bool   `yaml:"-"`
}

func defaultPluginConfig() pluginConfig {
	return pluginConfig{ManagementURL: defaultManagementURL, ManagementURLOK: true}
}

var (
	// pluginCfg and configError hold the latest parsed plugin config from CPA, guarded by mu.
	pluginCfg   = defaultPluginConfig()
	configError string
)

var pluginConfigFields = []map[string]any{
	{
		"Name":        "management-key",
		"Type":        "string",
		"Default":     "",
		"Description": "CPA 管理密钥明文，用于自动调整凭证优先级",
	},
	{
		"Name":        "management-url",
		"Type":        "string",
		"Default":     defaultManagementURL,
		"Description": "CPA 地址，默认 http://127.0.0.1:8317",
	},
}

// applyPluginConfig parses the base64-encoded config_yaml from plugin.register or plugin.reconfigure.
// On YAML/JSON parse error, previous config values remain intact and configError uses a fixed generic message.
func applyPluginConfig(request []byte) {
	cfg, cfgErr, parseFailed := parsePluginConfigRequest(request)
	mu.Lock()
	defer mu.Unlock()
	if parseFailed {
		configError = cfgErr
		return
	}
	pluginCfg = cfg
	configError = cfgErr
}

func validateManagementURL(raw string) (*url.URL, bool) {
	if strings.IndexFunc(raw, unicode.IsControl) >= 0 {
		return nil, false
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		trimmed = defaultManagementURL
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, false
	}
	if u.Host == "" || u.Hostname() == "" || u.User != nil || u.Opaque != "" {
		return nil, false
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(trimmed, "#") {
		return nil, false
	}
	if u.Path != "" && u.Path != "/" {
		return nil, false
	}
	u.Path = ""
	u.RawPath = ""
	return u, true
}

func parsePluginConfigRequest(request []byte) (cfg pluginConfig, cfgErr string, parseFailed bool) {
	cfg = defaultPluginConfig()
	if len(bytes.TrimSpace(request)) == 0 {
		return cfg, "", false
	}
	var req struct {
		ConfigYAML []byte `json:"config_yaml"`
	}
	if err := json.Unmarshal(request, &req); err != nil {
		return cfg, configParseErrMessage, true
	}
	if len(bytes.TrimSpace(req.ConfigYAML)) == 0 {
		return cfg, "", false
	}
	var parsed pluginConfig
	if err := yaml.Unmarshal(req.ConfigYAML, &parsed); err != nil {
		return cfg, configParseErrMessage, true
	}
	if strings.IndexFunc(parsed.ManagementKey, unicode.IsControl) >= 0 {
		parsed.ManagementKey = ""
		cfgErr = managementKeyErrMsg
	} else {
		parsed.ManagementKey = strings.TrimSpace(parsed.ManagementKey)
	}
	if u, ok := validateManagementURL(parsed.ManagementURL); ok {
		parsed.ManagementURL = u.String()
		parsed.ManagementURLOK = true
	} else {
		parsed.ManagementURL = ""
		parsed.ManagementURLOK = false
		if cfgErr == "" {
			cfgErr = managementURLErrMsg
		}
	}
	return parsed, cfgErr, false
}

func sanitizeRoundError(text, managementKey string) string {
	if managementKey != "" {
		text = strings.ReplaceAll(text, managementKey, "***")
	}
	return truncate(text, 200)
}
