package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const centralHubV8Config = `config-version: 8
access:
  api-keys: ["box-key-1", "box-key-2"]
  api-key-policies:
    box-key-1:
      label: box-one
      allowed-groups: [outside-a, claude-oauth]
      monthly-caps:
        outside-a:
          usd: 40
          tokens: 2000000
          model-tokens:
            claude-fable-5-2: 100000
observability:
  logs:
    disable-error-logs: true
api-keys:
  claude:
    - name: central
      base-url: http://127.0.0.1:9
      priority: -10
      first-byte-timeout-seconds: 150
      silence-timeout-seconds: 120
      overflow: true
      keys:
        - api-key: central-key
    - name: outside-a
      base-url: http://127.0.0.1:9
      outside: true
      keys:
        - api-key: outside-key-1
        - api-key: outside-key-2
`

func TestCentralHubSettingsLoadFromTheV8Layout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if errWrite := os.WriteFile(path, []byte(centralHubV8Config), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	cfg, errLoad := LoadConfig(path)
	if errLoad != nil {
		t.Fatal(errLoad)
	}
	if !cfg.DisableErrorLogs {
		t.Fatal("observability.logs.disable-error-logs did not load")
	}
	if len(cfg.ClaudeKey) != 3 {
		t.Fatalf("claude keys = %d, want 3", len(cfg.ClaudeKey))
	}
	central := cfg.ClaudeKey[0]
	if central.Group != "central" || central.FirstByteTimeoutSeconds != 150 || central.SilenceTimeoutSeconds != 120 || !central.Overflow || central.Outside {
		t.Fatalf("central group entry = %+v", central)
	}
	for _, entry := range cfg.ClaudeKey[1:] {
		if entry.Group != "outside-a" || !entry.Outside || entry.Overflow || entry.FirstByteTimeoutSeconds != 0 {
			t.Fatalf("outside group entry = %+v", entry)
		}
	}
	policy, ok := cfg.APIKeyPolicyFor("box-key-1")
	if !ok || policy.Label != "box-one" || !policy.AllowsGroup("outside-a") || policy.AllowsGroup("central") {
		t.Fatalf("policy = %+v", policy)
	}
	limit, capped := policy.CapFor("outside-a")
	if !capped || limit.USD != 40 || limit.TokenCapFor("claude-fable-5-2") != 100000 || limit.TokenCapFor("claude-haiku-5-5") != 2000000 {
		t.Fatalf("cap = %+v", limit)
	}
	if _, has := cfg.APIKeyPolicyFor("box-key-2"); has {
		t.Fatal("a key without an entry got a policy")
	}
	saved, _ := os.ReadFile(path)
	var root yaml.Node
	if errParse := yaml.Unmarshal(saved, &root); errParse != nil {
		t.Fatal(errParse)
	}
	if strings.Contains(string(saved), "#   api-key-policies") || strings.Contains(string(saved), "# api-keys.claude") {
		t.Fatalf("loading archived a new setting as unknown:\n%s", saved)
	}
}

func TestCentralHubSettingsDefaultToTodaysBehavior(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	raw := "config-version: 8\napi-keys:\n  claude:\n    - name: seats-like\n      keys:\n        - api-key: k\n"
	if errWrite := os.WriteFile(path, []byte(raw), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	cfg, errLoad := LoadConfig(path)
	if errLoad != nil {
		t.Fatal(errLoad)
	}
	entry := cfg.ClaudeKey[0]
	if entry.FirstByteTimeoutSeconds != 0 || entry.SilenceTimeoutSeconds != 0 || entry.Overflow || entry.Outside || cfg.DisableErrorLogs || len(cfg.APIKeyPolicies) != 0 {
		t.Fatalf("defaults changed: entry %+v, disable-error-logs %t, policies %d", entry, cfg.DisableErrorLogs, len(cfg.APIKeyPolicies))
	}
}
