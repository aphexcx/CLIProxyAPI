// Package centralhub holds the tests of the central hub's deploy folder. The
// tests run entrypoint.sh in a temporary data directory, as the machine runs it
// at boot, and read what it leaves with the hub's own config loader.
package centralhub

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/middleware"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"gopkg.in/yaml.v3"
)

const testManagementSecret = "test-management-secret"

// Dummy outside values: never a real endpoint or key.
const (
	testOutsideURL  = "https://outside.example.invalid"
	testOutsideKey1 = "test-outside-key-1"
	testOutsideKey2 = "test-outside-key-2"
)

var hexKey = regexp.MustCompile(`^[0-9a-f]{64}$`)

// pythonForTests returns the interpreter the entrypoint runs its config tool
// with: CENTRAL_HUB_PYTHON or python3, which must import yaml (PyYAML), as the
// image's python3-yaml does.
func pythonForTests(t *testing.T) string {
	t.Helper()
	python := os.Getenv("CENTRAL_HUB_PYTHON")
	if python == "" {
		python = "python3"
	}
	if errProbe := exec.Command(python, "-I", "-c", "import yaml").Run(); errProbe != nil {
		t.Skipf("these tests need %s with PyYAML, as in the image (set CENTRAL_HUB_PYTHON): %v", python, errProbe)
	}
	return python
}

type boot struct {
	t       *testing.T
	dir     string
	dataDir string
	python  string
	env     map[string]string
}

func newBoot(t *testing.T) *boot {
	t.Helper()
	dir, errAbs := filepath.Abs(".")
	if errAbs != nil {
		t.Fatalf("abs: %v", errAbs)
	}
	return &boot{
		t:       t,
		dir:     dir,
		dataDir: filepath.Join(t.TempDir(), "data"),
		python:  pythonForTests(t),
		env: map[string]string{
			"CENTRAL_HUB_MANAGEMENT_SECRET": testManagementSecret,
		},
	}
}

func (b *boot) configPath() string { return filepath.Join(b.dataDir, "config.yaml") }

// enroll writes the outside endpoint's enrollment on the volume, as the
// door's enrollment page saves it: outside.json, mode 0600.
func (b *boot) enroll(shape, key string) {
	b.t.Helper()
	if errMkdir := os.MkdirAll(b.dataDir, 0o700); errMkdir != nil {
		b.t.Fatalf("mkdir: %v", errMkdir)
	}
	record := `{"shape":"` + shape + `","base-url":"` + testOutsideURL + `","api-key":"` + key + `"}`
	path := filepath.Join(b.dataDir, "outside.json")
	if errWrite := os.WriteFile(path, []byte(record), 0o600); errWrite != nil {
		b.t.Fatalf("write enrollment: %v", errWrite)
	}
	if errChmod := os.Chmod(path, 0o600); errChmod != nil {
		b.t.Fatalf("chmod enrollment: %v", errChmod)
	}
}

// unenroll removes the enrollment from the volume.
func (b *boot) unenroll() {
	b.t.Helper()
	if errRemove := os.Remove(filepath.Join(b.dataDir, "outside.json")); errRemove != nil {
		b.t.Fatalf("remove enrollment: %v", errRemove)
	}
}

// run runs the entrypoint once in prepare-only mode and returns its output.
func (b *boot) run() (string, error) {
	b.t.Helper()
	cmd := exec.Command("sh", filepath.Join(b.dir, "entrypoint.sh"))
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"CENTRAL_HUB_DATA_DIR=" + b.dataDir,
		"CENTRAL_HUB_TEMPLATE_DIR=" + b.dir,
		"CENTRAL_HUB_PYTHON=" + b.python,
		"CENTRAL_HUB_PREPARE_ONLY=1",
	}
	for key, value := range b.env {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	out, errRun := cmd.CombinedOutput()
	return string(out), errRun
}

func (b *boot) mustRun() string {
	b.t.Helper()
	out, errRun := b.run()
	if errRun != nil {
		b.t.Fatalf("entrypoint failed: %v\n%s", errRun, out)
	}
	return out
}

func (b *boot) read() []byte {
	b.t.Helper()
	data, errRead := os.ReadFile(b.configPath())
	if errRead != nil {
		b.t.Fatalf("read config: %v", errRead)
	}
	return data
}

// load reads a copy of the rendered config with the hub's own loader, so the
// loader's startup rewrites never touch the file under test.
func (b *boot) load() *config.Config {
	b.t.Helper()
	copyPath := filepath.Join(b.t.TempDir(), "config.yaml")
	if errWrite := os.WriteFile(copyPath, b.read(), 0o600); errWrite != nil {
		b.t.Fatalf("copy config: %v", errWrite)
	}
	cfg, errLoad := config.LoadConfig(copyPath)
	if errLoad != nil {
		b.t.Fatalf("the hub's loader refused the rendered config: %v\n%s", errLoad, b.read())
	}
	return cfg
}

// hubStart loads the real file the way the hub does when it starts: the
// loader hashes the management secret in place and saves a server id.
func (b *boot) hubStart() *config.Config {
	b.t.Helper()
	cfg, errLoad := config.LoadConfig(b.configPath())
	if errLoad != nil {
		b.t.Fatalf("the hub's loader refused the config at start: %v", errLoad)
	}
	return cfg
}

// hubSave saves cfg the way the management API does after a change.
func (b *boot) hubSave(cfg *config.Config) {
	b.t.Helper()
	if errSave := config.SaveConfigPreserveComments(b.configPath(), cfg); errSave != nil {
		b.t.Fatalf("hub save: %v\n%s", errSave, b.read())
	}
}

func TestFirstBootRendersConfigWithMode0600(t *testing.T) {
	b := newBoot(t)
	b.mustRun()

	info, errStat := os.Stat(b.configPath())
	if errStat != nil {
		t.Fatalf("no config rendered: %v", errStat)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("config mode = %o, want 600", mode)
	}
	if bytes.Contains(b.read(), []byte("@")) {
		t.Fatalf("a placeholder survived the render:\n%s", b.read())
	}

	cfg := b.load()
	if cfg.RemoteManagement.AllowRemote {
		t.Fatal("allow-remote is true")
	}
	if cfg.Host != "127.0.0.1" {
		t.Fatalf("server.host = %q, want loopback only (the door is the public listener)", cfg.Host)
	}
	if !cfg.RemoteManagement.DisableControlPanel {
		t.Fatal("the control panel is enabled")
	}
	if cfg.RemoteManagement.SecretKey == "" {
		t.Fatal("no management secret rendered")
	}
	if cfg.RequestLog {
		t.Fatal("request-log is true")
	}
	if cfg.PassthroughHeaders {
		t.Fatal("passthrough-headers is true")
	}
	if !cfg.Routing.SessionAffinity {
		t.Fatal("session affinity is off")
	}
	if !cfg.ForceModelPrefix {
		t.Fatal("force-model-prefix is off")
	}
	if !cfg.DisableErrorLogs {
		t.Fatal("error logs are on: the hub would write the prompt and the upstream address to the volume on an API error")
	}
	if !cfg.UsageStatisticsEnabled {
		t.Fatal("usage statistics are off")
	}
	if cfg.TLSHandshakeTimeoutSeconds <= 0 {
		t.Fatalf("tls-handshake-timeout-seconds = %d, want > 0", cfg.TLSHandshakeTimeoutSeconds)
	}
	if len(cfg.TrustedProxies) != 0 {
		t.Fatalf("trusted-proxies = %v, want none", cfg.TrustedProxies)
	}
	if len(cfg.APIKeys) != 1 || !hexKey.MatchString(cfg.APIKeys[0]) {
		t.Fatalf("client keys = %d, want exactly one 64-hex guard key", len(cfg.APIKeys))
	}
	if len(cfg.ClaudeKey) != 0 {
		t.Fatalf("claude API-key entries = %d, want none without outside secrets", len(cfg.ClaudeKey))
	}
	if want := filepath.Join(b.dataDir, "auths"); cfg.AuthDir != want {
		t.Fatalf("auth-dir = %q, want %q", cfg.AuthDir, want)
	}
}

func TestSecretsAppearOnlyWhereTheyBelong(t *testing.T) {
	b := newBoot(t)
	b.mustRun()
	text := string(b.read())
	if n := strings.Count(text, testManagementSecret); n != 1 {
		t.Fatalf("the management secret appears %d times in the rendered config, want once (secret-key)", n)
	}
	guard := b.load().APIKeys[0]
	if n := strings.Count(text, guard); n != 1 {
		t.Fatalf("the guard key appears %d times in the rendered config, want once (the key list)", n)
	}

	cfg := b.hubStart()
	if strings.Contains(string(b.read()), testManagementSecret) {
		t.Fatal("the management secret is still in plaintext after the hub's start")
	}
	if !strings.HasPrefix(cfg.RemoteManagement.SecretKey, "$2") {
		t.Fatal("the hub did not hash the management secret at its start")
	}
}

func TestFirstBootGuardKeyDiffersPerMachine(t *testing.T) {
	first, second := newBoot(t), newBoot(t)
	first.mustRun()
	second.mustRun()
	if first.load().APIKeys[0] == second.load().APIKeys[0] {
		t.Fatal("two first boots rendered the same guard key")
	}
}

func TestFirstBootWithoutManagementSecretWritesNothing(t *testing.T) {
	b := newBoot(t)
	delete(b.env, "CENTRAL_HUB_MANAGEMENT_SECRET")
	if out, errRun := b.run(); errRun == nil {
		t.Fatalf("entrypoint succeeded without the management secret:\n%s", out)
	}
	if _, errStat := os.Stat(b.configPath()); !os.IsNotExist(errStat) {
		t.Fatalf("a config was written without the management secret: %v", errStat)
	}
}

func TestSecondBootKeepsAddedClientKeyAndSeatByteForByte(t *testing.T) {
	b := newBoot(t)
	b.mustRun()

	// A box key added through the management API, saved by the hub itself.
	cfg := b.hubStart()
	boxKey := strings.Repeat("ab", 32)
	cfg.APIKeys = append(cfg.APIKeys, boxKey)
	b.hubSave(cfg)
	seat := filepath.Join(b.dataDir, "auths", "claude-seat.json")
	seatBytes := []byte(`{"type":"claude","email":"seat@example.invalid","refresh_token":"test"}` + "\n")
	if errWrite := os.WriteFile(seat, seatBytes, 0o600); errWrite != nil {
		t.Fatalf("write seat: %v", errWrite)
	}
	before := b.read()

	b.env["CENTRAL_HUB_MANAGEMENT_SECRET"] = "a-rotated-secret-that-boot-must-ignore"
	b.mustRun()

	if after := b.read(); !bytes.Equal(before, after) {
		t.Fatalf("second boot changed the saved config:\n--- before\n%s\n--- after\n%s", before, after)
	}
	gotSeat, errRead := os.ReadFile(seat)
	if errRead != nil || !bytes.Equal(gotSeat, seatBytes) {
		t.Fatalf("second boot changed the seat file: %v", errRead)
	}
	keys := b.load().APIKeys
	if len(keys) != 2 || keys[1] != boxKey {
		t.Fatalf("client keys after second boot = %d, want the guard key and the box key", len(keys))
	}
}

func TestOutsideBlockFollowsTheEnrollment(t *testing.T) {
	b := newBoot(t)
	b.enroll("messages", testOutsideKey1)
	b.mustRun()

	cfg := b.load()
	if len(cfg.ClaudeKey) != 1 {
		t.Fatalf("claude API-key entries = %d, want the outside group only", len(cfg.ClaudeKey))
	}
	got := cfg.ClaudeKey[0]
	if got.BaseURL != testOutsideURL || got.APIKey != testOutsideKey1 || got.Prefix == "" {
		t.Fatalf("outside group = base-url %q, prefix %q; want the enrollment's values and a prefix", got.BaseURL, got.Prefix)
	}
	if got.Outside {
		t.Fatal("the messages group is marked outside: the hub would drop its error events before the door reads them")
	}
	cfg = b.hubStart()
	boxKey := strings.Repeat("cd", 32)
	cfg.APIKeys = append(cfg.APIKeys, boxKey)
	// The hub's own save regroups the block; the next boot must still own it.
	b.hubSave(cfg)

	b.enroll("messages", testOutsideKey2)
	b.mustRun()
	cfg = b.load()
	if len(cfg.ClaudeKey) != 1 || cfg.ClaudeKey[0].APIKey != testOutsideKey2 {
		t.Fatalf("after a key change: %d entries, want one with the new key", len(cfg.ClaudeKey))
	}
	if len(cfg.APIKeys) != 2 || cfg.APIKeys[1] != boxKey {
		t.Fatal("changing the outside group changed the client keys")
	}
	if _, errStat := os.Stat(b.configPath() + ".prev"); errStat != nil {
		t.Fatalf("no previous config kept beside the new one: %v", errStat)
	}

	b.unenroll()
	b.mustRun()
	cfg = b.load()
	if len(cfg.ClaudeKey) != 0 {
		t.Fatalf("after the enrollment was removed: %d claude API-key entries, want none", len(cfg.ClaudeKey))
	}
	if text := string(b.read()); strings.Contains(text, "outside.example.invalid") || strings.Contains(text, "test-outside-key") {
		t.Fatalf("the outside group's values remain in the config:\n%s", text)
	}
	if len(cfg.APIKeys) != 2 || cfg.APIKeys[1] != boxKey {
		t.Fatal("removing the outside group changed the client keys")
	}
}

func TestRetiredOutsideSecretsRefuseTheStart(t *testing.T) {
	// The outside group has one source, the enrollment on the volume: the two
	// secrets that carried it before would put the key through an operator's
	// hands and could disagree with it.
	for _, name := range []string{"CENTRAL_HUB_OUTSIDE_BASE_URL", "CENTRAL_HUB_OUTSIDE_API_KEY"} {
		t.Run(name, func(t *testing.T) {
			b := newBoot(t)
			b.env[name] = "x"
			out, errRun := b.run()
			if errRun == nil {
				t.Fatalf("entrypoint succeeded with %s set:\n%s", name, out)
			}
			if !strings.Contains(out, "enrollment on the volume") {
				t.Fatalf("the refusal does not name the one source:\n%s", out)
			}
			if _, errStat := os.Stat(b.configPath()); !os.IsNotExist(errStat) {
				t.Fatalf("a config was written with %s set: %v", name, errStat)
			}
		})
	}
}

func TestEachOutsideShapeIsItsOwnGroup(t *testing.T) {
	b := newBoot(t)
	b.env["CENTRAL_HUB_OUTSIDE_MODELS"] = "test-model-a,test-model-b"
	b.env["CENTRAL_HUB_OUTSIDE_THINKING_LEVELS"] = "low,high"
	b.enroll("responses", testOutsideKey1)
	b.mustRun()
	cfg := b.load()
	if len(cfg.ClaudeKey) != 0 || len(cfg.OpenAICompatibility) != 0 || len(cfg.CodexKey) != 1 {
		t.Fatalf("responses: claude %d, codex %d, openai-compatibility %d; want the one codex group",
			len(cfg.ClaudeKey), len(cfg.CodexKey), len(cfg.OpenAICompatibility))
	}
	codex := cfg.CodexKey[0]
	if codex.BaseURL != testOutsideURL || codex.APIKey != testOutsideKey1 || codex.Prefix != "outside" {
		t.Fatalf("responses group = base-url %q, prefix %q", codex.BaseURL, codex.Prefix)
	}
	if len(codex.Models) != 2 || codex.Models[0].Name != "test-model-a" || codex.Models[0].Alias != "test-model-a" ||
		codex.Models[0].Thinking == nil || len(codex.Models[0].Thinking.Levels) != 2 {
		t.Fatalf("responses models = %+v, want the two names with their thinking levels", codex.Models)
	}
	if codex.RequestRetry == nil || *codex.RequestRetry != 0 {
		t.Fatal("the responses group may be retried by the hub on its own")
	}
	cfg = b.hubStart()
	b.hubSave(cfg)

	// A later boot with another format replaces the group whole.
	b.enroll("chat", testOutsideKey2)
	b.mustRun()
	cfg = b.load()
	if len(cfg.ClaudeKey) != 0 || len(cfg.CodexKey) != 0 || len(cfg.OpenAICompatibility) != 1 {
		t.Fatalf("chat: claude %d, codex %d, openai-compatibility %d; want the one compatible group",
			len(cfg.ClaudeKey), len(cfg.CodexKey), len(cfg.OpenAICompatibility))
	}
	compat := cfg.OpenAICompatibility[0]
	if compat.Name != "outside" || compat.BaseURL != testOutsideURL || compat.Prefix != "outside" ||
		len(compat.APIKeyEntries) != 1 || compat.APIKeyEntries[0].APIKey != testOutsideKey2 || len(compat.Models) != 2 {
		t.Fatalf("chat group = name %q, base-url %q, prefix %q, %d keys, %d models", compat.Name, compat.BaseURL,
			compat.Prefix, len(compat.APIKeyEntries), len(compat.Models))
	}
	if strings.Contains(string(b.read()), testOutsideKey1) {
		t.Fatal("the responses group's key remains after the format changed")
	}

	b.enroll("messages", testOutsideKey1)
	b.mustRun()
	cfg = b.load()
	if len(cfg.ClaudeKey) != 1 || len(cfg.CodexKey) != 0 || len(cfg.OpenAICompatibility) != 0 {
		t.Fatalf("messages: claude %d, codex %d, openai-compatibility %d; want the one claude group",
			len(cfg.ClaudeKey), len(cfg.CodexKey), len(cfg.OpenAICompatibility))
	}
}

func TestResponsesAndChatNeedTheirModels(t *testing.T) {
	for _, shape := range []string{"responses", "chat"} {
		t.Run(shape, func(t *testing.T) {
			b := newBoot(t)
			b.enroll(shape, testOutsideKey1)
			out := b.mustRun()
			cfg := b.load()
			if len(cfg.CodexKey)+len(cfg.OpenAICompatibility)+len(cfg.ClaudeKey) != 0 {
				t.Fatalf("%s with no models: an outside group was written", shape)
			}
			if !strings.Contains(out, "outside group not applied") || !strings.Contains(out, "CENTRAL_HUB_OUTSIDE_MODELS") {
				t.Fatalf("%s with no models: the log does not say why:\n%s", shape, out)
			}
		})
	}
}

func TestOutsideModelsTheHubCannotPublishAddNoGroup(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"model auto":                {"CENTRAL_HUB_OUTSIDE_MODELS": "auto"},
		"a model with a slash":      {"CENTRAL_HUB_OUTSIDE_MODELS": "team/model"},
		"a suffix":                  {"CENTRAL_HUB_OUTSIDE_MODELS": "model(high)"},
		"the prefix equals a model": {"CENTRAL_HUB_OUTSIDE_MODELS": "test-model", "CENTRAL_HUB_OUTSIDE_PREFIX": "test-model"},
		"a model twice":             {"CENTRAL_HUB_OUTSIDE_MODELS": "test-model,TEST-MODEL"},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBoot(t)
			for key, value := range env {
				b.env[key] = value
			}
			b.enroll("responses", testOutsideKey1)
			out := b.mustRun()
			if n := len(b.load().CodexKey); n != 0 {
				t.Fatalf("%s: codex entries = %d, want none", name, n)
			}
			if !strings.Contains(out, "outside group not applied") {
				t.Fatalf("%s: the log does not say the outside group was not applied:\n%s", name, out)
			}
		})
	}
}

func TestEnrollmentMustBeAPrivateFile(t *testing.T) {
	// Exactly 0600: readable by others, read-only or executable is not the file the door writes.
	for _, mode := range []os.FileMode{0o644, 0o400, 0o700} {
		t.Run(mode.String(), func(t *testing.T) {
			b := newBoot(t)
			b.enroll("messages", testOutsideKey1)
			if errChmod := os.Chmod(filepath.Join(b.dataDir, "outside.json"), mode); errChmod != nil {
				t.Fatalf("chmod: %v", errChmod)
			}
			out := b.mustRun()
			if n := len(b.load().ClaudeKey); n != 0 {
				t.Fatalf("an enrollment of mode %v was applied (%d entries)", mode, n)
			}
			if !strings.Contains(out, "outside group not applied") {
				t.Fatalf("the log does not say the outside group was not applied:\n%s", out)
			}
		})
	}
}

func TestBootNeverRemovesAGroupItDidNotWrite(t *testing.T) {
	b := newBoot(t)
	b.env["CENTRAL_HUB_OUTSIDE_MODELS"] = "test-model"
	b.enroll("responses", testOutsideKey1)
	b.mustRun()
	cfg := b.hubStart()
	// A second Codex API-key group, added by hand: it would share the outside
	// group's credential group (codex-api-key).
	cfg.CodexKey = append(cfg.CodexKey, config.CodexKey{APIKey: "test-other-key", BaseURL: "https://other.example.invalid"})
	b.hubSave(cfg)
	before := b.read()
	b.unenroll()
	// Boot can neither remove the group nor start on it: it refuses to start.
	out, errRun := b.run()
	if errRun == nil {
		t.Fatalf("boot started a hub whose api-keys holds a group it did not write:\n%s", out)
	}
	if after := b.read(); !bytes.Equal(before, after) {
		t.Fatalf("boot changed a config whose api-keys holds a group it did not write:\n%s", after)
	}
	if !strings.Contains(out, "without the outside prefix") {
		t.Fatalf("the log does not name the group it does not own:\n%s", out)
	}
}

func TestBootRefusesAHubListeningBeyondLoopback(t *testing.T) {
	b := newBoot(t)
	b.mustRun()
	cfg := b.hubStart()
	cfg.Host = ""
	b.hubSave(cfg)
	if out, errRun := b.run(); errRun == nil {
		t.Fatalf("entrypoint succeeded on a config whose hub listens on every address:\n%s", out)
	}
}

func TestBootRefusesDoorRoutesItCannotPass(t *testing.T) {
	for name, routes := range map[string]string{
		"not JSON":              `{`,
		"a route it cannot end": `{"/v1/completions":{"models":{"m":"m"}}}`,
		"a management path":     `{"/v0/management/config":{"models":{"m":"m"}}}`,
		"model auto":            `{"/v1/responses":{"models":{"auto":"outside/m"}}}`,
		"auto behind a prefix":  `{"/v1/responses":{"models":{"m":"outside/auto"}}}`,
		"no models":             `{"/v1/responses":{"models":{}}}`,
		"the authorization":     `{"/v1/messages":{"models":{"m":"m"},"headers":["authorization"]}}`,
		"a forwarded header":    `{"/v1/messages":{"models":{"m":"m"},"headers":["x-forwarded-for"]}}`,
		"another field":         `{"/v1/responses":{"models":{"m":"m"},"path":"/v0/management"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			b := newBoot(t)
			b.env["CENTRAL_HUB_DOOR_ROUTES"] = routes
			if out, errRun := b.run(); errRun == nil {
				t.Fatalf("entrypoint succeeded with door routes %s:\n%s", routes, out)
			}
		})
	}
	b := newBoot(t)
	b.env["CENTRAL_HUB_DOOR_ROUTES"] = `{"/v1/responses":{"models":{"test-model":"outside/test-model"}},` +
		`"/v1/messages":{"models":{"claude-test":"claude-test"},"headers":["anthropic-version","anthropic-beta"]}}`
	b.mustRun()
}

func TestUnparsableTemplateLeavesThePreviousFile(t *testing.T) {
	b := newBoot(t)
	b.mustRun()
	before := b.read()

	broken := t.TempDir()
	for _, name := range []string{"config.template.yaml", "hubconfig.py"} {
		data, errRead := os.ReadFile(filepath.Join(b.dir, name))
		if errRead != nil {
			t.Fatalf("read %s: %v", name, errRead)
		}
		if errWrite := os.WriteFile(filepath.Join(broken, name), data, 0o600); errWrite != nil {
			t.Fatalf("write %s: %v", name, errWrite)
		}
	}
	bad := []byte("api-keys:\n  claude: [ {unclosed\n")
	if errWrite := os.WriteFile(filepath.Join(broken, "outside-group.template.yaml"), bad, 0o600); errWrite != nil {
		t.Fatalf("write broken template: %v", errWrite)
	}
	b.env["CENTRAL_HUB_TEMPLATE_DIR"] = broken
	b.enroll("messages", testOutsideKey1)
	out := b.mustRun()

	if after := b.read(); !bytes.Equal(before, after) {
		t.Fatalf("a candidate that does not parse replaced the config:\n%s", after)
	}
	if !strings.Contains(out, "outside group not applied") || !strings.Contains(out, "without an outside group") {
		t.Fatalf("the log does not say the hub starts without an outside group:\n%s", out)
	}
}

func TestUnparsableFirstBootTemplateWritesNothing(t *testing.T) {
	b := newBoot(t)
	broken := t.TempDir()
	for _, name := range []string{"outside-group.template.yaml", "hubconfig.py"} {
		data, errRead := os.ReadFile(filepath.Join(b.dir, name))
		if errRead != nil {
			t.Fatalf("read %s: %v", name, errRead)
		}
		if errWrite := os.WriteFile(filepath.Join(broken, name), data, 0o600); errWrite != nil {
			t.Fatalf("write %s: %v", name, errWrite)
		}
	}
	if errWrite := os.WriteFile(filepath.Join(broken, "config.template.yaml"), []byte("server: [\n"), 0o600); errWrite != nil {
		t.Fatalf("write broken template: %v", errWrite)
	}
	b.env["CENTRAL_HUB_TEMPLATE_DIR"] = broken
	if out, errRun := b.run(); errRun == nil {
		t.Fatalf("entrypoint succeeded on a template that does not parse:\n%s", out)
	}
	if _, errStat := os.Stat(b.configPath()); !os.IsNotExist(errStat) {
		t.Fatalf("a config was written from a template that does not parse: %v", errStat)
	}
}

func TestRenderedConfigNeverOpensManagement(t *testing.T) {
	for _, withOutside := range []bool{false, true} {
		b := newBoot(t)
		if withOutside {
			b.enroll("messages", testOutsideKey1)
		}
		b.mustRun()
		for i, line := range strings.Split(string(b.read()), "\n") {
			if strings.Contains(line, "MANAGEMENT_PASSWORD") {
				t.Fatalf("line %d holds MANAGEMENT_PASSWORD: %q", i+1, line)
			}
			if regexp.MustCompile(`allow-remote:\s*true`).MatchString(line) {
				t.Fatalf("line %d turns remote management on: %q", i+1, line)
			}
		}
	}
}

func TestBootRefusesManagementPasswordInTheEnvironment(t *testing.T) {
	b := newBoot(t)
	b.env["MANAGEMENT_PASSWORD"] = "x"
	if out, errRun := b.run(); errRun == nil {
		t.Fatalf("entrypoint succeeded with MANAGEMENT_PASSWORD set:\n%s", out)
	}
}

func TestBootRefusesAnEmptyClientKeyList(t *testing.T) {
	b := newBoot(t)
	b.mustRun()
	cfg := b.hubStart()
	cfg.APIKeys = nil
	b.hubSave(cfg)
	if out, errRun := b.run(); errRun == nil {
		t.Fatalf("entrypoint succeeded on a config with no client key (the hub would serve every caller):\n%s", out)
	}
}

func TestBootRefusesRemoteManagementTurnedOn(t *testing.T) {
	b := newBoot(t)
	b.mustRun()
	cfg := b.hubStart()
	cfg.RemoteManagement.AllowRemote = true
	b.hubSave(cfg)
	if out, errRun := b.run(); errRun == nil {
		t.Fatalf("entrypoint succeeded on a config with allow-remote on:\n%s", out)
	}
}

// filesHolding lists the files under dir whose bytes contain needle.
func filesHolding(t *testing.T, dir, needle string) []string {
	t.Helper()
	var found []string
	errWalk := filepath.Walk(dir, func(path string, info os.FileInfo, errInfo error) error {
		if errInfo != nil {
			return errInfo
		}
		if info.IsDir() {
			return nil
		}
		data, errRead := os.ReadFile(path)
		if errRead != nil {
			return errRead
		}
		if bytes.Contains(data, []byte(needle)) {
			found = append(found, path)
		}
		return nil
	})
	if errWalk != nil {
		t.Fatalf("walk %s: %v", dir, errWalk)
	}
	return found
}

func TestFirstBootWithOutsideGroupLeavesNoPlaintextSecret(t *testing.T) {
	b := newBoot(t)
	b.enroll("messages", testOutsideKey1)
	b.mustRun()

	if _, errStat := os.Lstat(b.configPath() + ".prev"); !os.IsNotExist(errStat) {
		t.Fatalf("first boot kept a previous config beside the first one: %v", errStat)
	}
	if n := len(b.load().ClaudeKey); n != 1 {
		t.Fatalf("claude API-key entries after first boot = %d, want the outside group", n)
	}
	b.hubStart()
	if found := filesHolding(t, b.dataDir, testManagementSecret); len(found) != 0 {
		t.Fatalf("the plaintext management secret is left on the volume after the hub's start: %v", found)
	}
}

func TestPreviousConfigNeverKeepsAnUnhashedSecret(t *testing.T) {
	b := newBoot(t)
	b.mustRun()
	// The hub never started (so never hashed the secret); the next boot adds
	// the outside group.
	b.enroll("messages", testOutsideKey1)
	b.mustRun()
	if n := len(b.load().ClaudeKey); n != 1 {
		t.Fatalf("claude API-key entries = %d, want the outside group", n)
	}
	b.hubStart()
	if found := filesHolding(t, b.dataDir, testManagementSecret); len(found) != 0 {
		t.Fatalf("the plaintext management secret is left on the volume after the hub's start: %v", found)
	}
}

func TestOutsidePrefixMustBeOneSafeSegment(t *testing.T) {
	for _, prefix := range []string{"team/outside", "///", "/outside", "out side", "out:side", "claude-sonnet-5-5", "Claude"} {
		t.Run(prefix, func(t *testing.T) {
			b := newBoot(t)
			b.enroll("messages", testOutsideKey1)
			b.env["CENTRAL_HUB_OUTSIDE_PREFIX"] = prefix
			out := b.mustRun()
			if n := len(b.load().ClaudeKey); n != 0 {
				t.Fatalf("prefix %q: claude API-key entries = %d, want none", prefix, n)
			}
			if !strings.Contains(out, "outside group not applied") {
				t.Fatalf("prefix %q: the log does not say the outside group was not applied:\n%s", prefix, out)
			}
			if strings.Contains(string(b.read()), "test-outside-key") {
				t.Fatalf("prefix %q: the outside key is in the config", prefix)
			}
		})
	}
	for _, prefix := range []string{"outside", "outside.v2_b-1"} {
		t.Run(prefix, func(t *testing.T) {
			b := newBoot(t)
			b.enroll("messages", testOutsideKey1)
			b.env["CENTRAL_HUB_OUTSIDE_PREFIX"] = prefix
			b.mustRun()
			cfg := b.load()
			if len(cfg.ClaudeKey) != 1 || cfg.ClaudeKey[0].Prefix != prefix {
				t.Fatalf("prefix %q: the hub's loader read %d entries, want one with that prefix", prefix, len(cfg.ClaudeKey))
			}
		})
	}
}

func TestFirstBootRefusesASecretTheHubCannotHash(t *testing.T) {
	b := newBoot(t)
	b.env["CENTRAL_HUB_MANAGEMENT_SECRET"] = strings.Repeat("s", 73)
	if out, errRun := b.run(); errRun == nil {
		t.Fatalf("entrypoint succeeded with a 73-byte management secret:\n%s", out)
	}
	if _, errStat := os.Stat(b.configPath()); !os.IsNotExist(errStat) {
		t.Fatalf("a config was written with a 73-byte management secret: %v", errStat)
	}

	b.env["CENTRAL_HUB_MANAGEMENT_SECRET"] = strings.Repeat("s", 72)
	b.mustRun()
	b.hubStart()
}

func TestOutsidePriorityTheHubCannotReadAddsNoGroup(t *testing.T) {
	for _, priority := range []string{"9223372036854775808", "-9223372036854775809", "99999999999999999999999", "1.5", "+1"} {
		t.Run(priority, func(t *testing.T) {
			b := newBoot(t)
			b.enroll("messages", testOutsideKey1)
			b.env["CENTRAL_HUB_OUTSIDE_PRIORITY"] = priority
			out := b.mustRun()
			if n := len(b.load().ClaudeKey); n != 0 {
				t.Fatalf("priority %q: claude API-key entries = %d, want none", priority, n)
			}
			if !strings.Contains(out, "outside group not applied") {
				t.Fatalf("priority %q: the log does not say the outside group was not applied:\n%s", priority, out)
			}
		})
	}
	for priority, want := range map[string]int{"-9223372036854775808": -9223372036854775808, "9223372036854775807": 9223372036854775807, "08": 8, "-3": -3} {
		t.Run(priority, func(t *testing.T) {
			b := newBoot(t)
			b.enroll("messages", testOutsideKey1)
			b.env["CENTRAL_HUB_OUTSIDE_PRIORITY"] = priority
			b.mustRun()
			cfg := b.load()
			if len(cfg.ClaudeKey) != 1 || cfg.ClaudeKey[0].Priority != want {
				t.Fatalf("priority %q: the hub's loader read %d entries, want one with priority %d", priority, len(cfg.ClaudeKey), want)
			}
		})
	}
}

func TestBootRefusesADotEnvOnTheVolume(t *testing.T) {
	// The hub runs from the data dir and loads ./.env ahead of everything,
	// so a MANAGEMENT_PASSWORD there would get past the environment check.
	first := newBoot(t)
	if errMkdir := os.MkdirAll(first.dataDir, 0o700); errMkdir != nil {
		t.Fatalf("mkdir: %v", errMkdir)
	}
	if errWrite := os.WriteFile(filepath.Join(first.dataDir, ".env"), []byte("MANAGEMENT_PASSWORD=x\n"), 0o600); errWrite != nil {
		t.Fatalf("write .env: %v", errWrite)
	}
	if out, errRun := first.run(); errRun == nil {
		t.Fatalf("first boot succeeded with a .env on the volume:\n%s", out)
	}
	if _, errStat := os.Stat(first.configPath()); !os.IsNotExist(errStat) {
		t.Fatalf("a config was written with a .env on the volume: %v", errStat)
	}

	later := newBoot(t)
	later.mustRun()
	if errWrite := os.WriteFile(filepath.Join(later.dataDir, ".env"), []byte("MANAGEMENT_PASSWORD=x\n"), 0o600); errWrite != nil {
		t.Fatalf("write .env: %v", errWrite)
	}
	if out, errRun := later.run(); errRun == nil {
		t.Fatalf("a later boot succeeded with a .env on the volume:\n%s", out)
	}
}

func TestBootRefusesAnotherConfigSourceInTheEnvironment(t *testing.T) {
	// Each of these makes the hub load its config from somewhere other than
	// the file this entrypoint checked.
	for _, name := range []string{"HOME_JWT", "home_jwt", "PGSTORE_DSN", "pgstore_dsn", "GITSTORE_GIT_URL", "OBJECTSTORE_ENDPOINT"} {
		t.Run(name, func(t *testing.T) {
			b := newBoot(t)
			b.env[name] = "x"
			if out, errRun := b.run(); errRun == nil {
				t.Fatalf("entrypoint succeeded with %s set:\n%s", name, out)
			}
		})
	}
}

// TestAdminScriptNeverPutsTheSecretOnACommandLine: every admin command runs
// in hubadmin.py, which sends the management secret from its own memory; a
// curl argument would show it in the machine's process list. (key-delete's
// refusals are in testtools/test_door.py, against a fake management API.)
func TestAdminScriptNeverPutsTheSecretOnACommandLine(t *testing.T) {
	script, errRead := os.ReadFile("admin.sh")
	if errRead != nil {
		t.Fatalf("read admin.sh: %v", errRead)
	}
	for _, line := range strings.Split(string(script), "\n") {
		code := strings.TrimSpace(line)
		if strings.HasPrefix(code, "#") {
			continue
		}
		if strings.Contains(code, "curl") || strings.Contains(code, "Authorization") ||
			(strings.Contains(code, "CENTRAL_HUB_MANAGEMENT_SECRET") && !strings.HasPrefix(code, ": \"${CENTRAL_HUB_MANAGEMENT_SECRET:?")) {
			t.Fatalf("admin.sh puts the management secret on a command line:\n%s", line)
		}
	}
}

// errorLogsAfterOneUpstreamError sends one call through the hub's
// request-logging middleware, set up as the hub's server sets it up from these
// three settings, and answers it as a failed upstream call (the body names the
// outside address and key, the request holds a prompt). It returns the error
// log files left behind.
func errorLogsAfterOneUpstreamError(t *testing.T, requestLog bool, maxFiles int, disabled bool) []string {
	t.Helper()
	gin.SetMode(gin.TestMode)
	logsDir := t.TempDir()
	requestLogger := logging.NewFileRequestLogger(requestLog, logsDir, "", maxFiles)
	requestLogger.SetErrorLogsDisabled(disabled)
	router := gin.New()
	router.Use(middleware.RequestLoggingMiddleware(requestLogger))
	router.POST("/v1/messages", func(c *gin.Context) {
		c.JSON(http.StatusBadGateway, gin.H{"error": gin.H{"message": "upstream " + testOutsideURL + " refused " + testOutsideKey1}})
	})
	body := `{"model":"outside/test-model","stream":true,"messages":[{"role":"user","content":"a private prompt"}]}`
	request := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(httptest.NewRecorder(), request)
	found, errGlob := filepath.Glob(filepath.Join(logsDir, "error-*.log"))
	if errGlob != nil {
		t.Fatalf("glob: %v", errGlob)
	}
	return found
}

func TestRenderedConfigWritesNoErrorLog(t *testing.T) {
	b := newBoot(t)
	b.mustRun()
	cfg := b.load()
	// The control: with error logs on, the hub forces one on an API error even
	// with request-log off, prompt and address included.
	if n := len(errorLogsAfterOneUpstreamError(t, cfg.RequestLog, cfg.ErrorLogsMaxFiles, false)); n == 0 {
		t.Fatal("control: with error logs on, the middleware wrote no error log (this test would prove nothing)")
	}
	if found := errorLogsAfterOneUpstreamError(t, cfg.RequestLog, cfg.ErrorLogsMaxFiles, cfg.DisableErrorLogs); len(found) != 0 {
		t.Fatalf("the rendered config lets the hub write error logs: %v", found)
	}
}

func TestBootRefusesErrorLogsTurnedOn(t *testing.T) {
	b := newBoot(t)
	b.mustRun()
	b.hubSave(b.hubStart())
	// The hub's own save keeps the switch; a hand edit turns it off.
	on := bytes.Replace(b.read(), []byte("disable-error-logs: true"), []byte("disable-error-logs: false"), 1)
	if bytes.Equal(on, b.read()) {
		t.Fatalf("the saved config does not hold the switch:\n%s", b.read())
	}
	if errWrite := os.WriteFile(b.configPath(), on, 0o600); errWrite != nil {
		t.Fatalf("write config: %v", errWrite)
	}
	if b.load().DisableErrorLogs {
		t.Fatal("the hand edit did not turn error logs on")
	}
	out, errRun := b.run()
	if errRun == nil {
		t.Fatalf("entrypoint succeeded on a config with error logs on:\n%s", out)
	}
	if !strings.Contains(out, "error logs") {
		t.Fatalf("the refusal does not name the error logs:\n%s", out)
	}
}

func TestNoFileOnTheVolumeKeepsAReplacedOrRemovedOutsideValue(t *testing.T) {
	b := newBoot(t)
	b.enroll("messages", testOutsideKey1)
	b.mustRun()
	// The hub has started (its secret is hashed), so later boots keep a previous config.
	b.hubSave(b.hubStart())

	b.enroll("messages", testOutsideKey2)
	b.mustRun()
	if _, errStat := os.Stat(b.configPath() + ".prev"); errStat != nil {
		t.Fatalf("no previous config kept beside the new one: %v", errStat)
	}
	if found := filesHolding(t, b.dataDir, testOutsideKey1); len(found) != 0 {
		t.Fatalf("the replaced outside key is left on the volume: %v", found)
	}

	b.unenroll()
	b.mustRun()
	for _, value := range []string{testOutsideKey2, strings.TrimPrefix(testOutsideURL, "https://")} {
		if found := filesHolding(t, b.dataDir, value); len(found) != 0 {
			t.Fatalf("the removed outside group's %q is left on the volume: %v", value, found)
		}
	}
}

func TestLaterBootNeverStartsOnAStaleOutsideGroup(t *testing.T) {
	for _, tc := range []struct {
		name string
		// unowned: the saved group is one boot cannot prove it wrote, so it
		// must neither remove it nor start on it.
		unowned bool
		change  func(b *boot)
	}{
		{name: "the enrollment removed and the prefix changed", unowned: true, change: func(b *boot) {
			b.unenroll()
			b.env["CENTRAL_HUB_OUTSIDE_PREFIX"] = "partner"
		}},
		{name: "the enrollment readable by others", change: func(b *boot) {
			if errChmod := os.Chmod(filepath.Join(b.dataDir, "outside.json"), 0o644); errChmod != nil {
				b.t.Fatalf("chmod: %v", errChmod)
			}
		}},
		{name: "the model list unset", change: func(b *boot) {
			delete(b.env, "CENTRAL_HUB_OUTSIDE_MODELS")
		}},
		{name: "a group without the outside prefix", unowned: true, change: func(b *boot) {
			cfg := b.hubStart()
			cfg.CodexKey[0].Prefix = "partner"
			b.hubSave(cfg)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBoot(t)
			b.env["CENTRAL_HUB_OUTSIDE_MODELS"] = "test-model"
			b.enroll("responses", testOutsideKey1)
			b.mustRun()
			b.hubSave(b.hubStart())
			tc.change(b)
			before := b.read()
			out, errRun := b.run()
			if tc.unowned {
				if errRun == nil {
					t.Fatalf("boot started a hub on a group it cannot prove it wrote:\n%s", out)
				}
				if after := b.read(); !bytes.Equal(before, after) {
					t.Fatalf("boot changed a config whose group it cannot prove it wrote:\n%s", after)
				}
				return
			}
			if errRun != nil {
				t.Fatalf("boot refused to start where it can remove the group it wrote: %v\n%s", errRun, out)
			}
			if n := len(b.load().CodexKey); n != 0 || bytes.Contains(b.read(), []byte(testOutsideKey1)) {
				t.Fatalf("the hub would start on the previous outside group (%d codex entries):\n%s", n, out)
			}
			if !strings.Contains(out, "outside group not applied") {
				t.Fatalf("the log does not say the outside group was not applied:\n%s", out)
			}
		})
	}
}

// The one line boot prints when it refuses capped keys a ledger it cannot trust.
const ledgerRefusal = "a client key carries a monthly cap and the usage ledger (config.yaml.client-key-usage) " +
	"is missing, unreadable or of an unknown version"

func (b *boot) ledgerPath() string { return b.configPath() + ".client-key-usage" }

// capKey adds a box key with a one-token monthly cap through the hub's own
// save, as admin.sh key-issue does through management.
func (b *boot) capKey() {
	b.t.Helper()
	cfg := b.hubStart()
	key := strings.Repeat("ab", 24)
	cfg.APIKeys = append(cfg.APIKeys, key)
	cfg.APIKeyPolicies = map[string]config.APIKeyPolicy{key: {Label: "box-one", AllowedGroups: []string{"claude-oauth"},
		MonthlyCaps: map[string]config.MonthlyCap{"claude-oauth": {Tokens: 1}}}}
	b.hubSave(cfg)
}

// hubSetsLedgerAside starts and stops the hub's own meter on a copy of the
// ledger at path and reports whether the meter could not read it (it moves an
// unreadable ledger aside and counts from zero).
func hubSetsLedgerAside(t *testing.T, path string) bool {
	t.Helper()
	dir := t.TempDir()
	copyPath := filepath.Join(dir, "config.yaml.client-key-usage")
	if info, errStat := os.Stat(path); errStat == nil && info.IsDir() {
		if errMkdir := os.Mkdir(copyPath, 0o700); errMkdir != nil {
			t.Fatalf("mkdir: %v", errMkdir)
		}
	} else if data, errRead := os.ReadFile(path); errRead == nil {
		if errWrite := os.WriteFile(copyPath, data, 0o600); errWrite != nil {
			t.Fatalf("copy ledger: %v", errWrite)
		}
	}
	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	manager.StartClientKeyMeter(context.Background(), copyPath)
	manager.StopClientKeyMeter()
	aside, errGlob := filepath.Glob(copyPath + ".unreadable-*")
	if errGlob != nil {
		t.Fatalf("glob: %v", errGlob)
	}
	return len(aside) > 0
}

func TestCappedKeysNeverStartOnALedgerTheHubCannotRead(t *testing.T) {
	for name, damage := range map[string]func(path string) error{
		"missing": os.Remove,
		"not JSON": func(path string) error {
			return os.WriteFile(path, []byte(`{"version":1,"rows":[`), 0o600)
		},
		"an unknown version": func(path string) error {
			return os.WriteFile(path, []byte(`{"version":2,"rows":[]}`), 0o600)
		},
		"a row the hub cannot decode": func(path string) error {
			return os.WriteFile(path, []byte(`{"version":1,"rows":[{"key":"k","requests":"many"}]}`), 0o600)
		},
		"not a file": func(path string) error {
			if errRemove := os.Remove(path); errRemove != nil {
				return errRemove
			}
			return os.Mkdir(path, 0o700)
		},
		// The cases where Python's reading and Go's decoder part ways (G10): each one the hub's meter sets aside.
		"a cost that overflows a float": func(path string) error {
			return os.WriteFile(path, []byte(`{"version":1,"rows":[{"key":"k","requests":1,"cost_usd":1e309}]}`), 0o600)
		},
		"an integer cost beyond a float": func(path string) error {
			return os.WriteFile(path, []byte(`{"version":1,"rows":[{"key":"k","cost_usd":1`+strings.Repeat("0", 400)+`}]}`), 0o600)
		},
		"a NaN": func(path string) error {
			return os.WriteFile(path, []byte(`{"version":1,"rows":[{"key":"k","cost_usd":NaN}]}`), 0o600)
		},
		"a field in another case": func(path string) error {
			return os.WriteFile(path, []byte(`{"version":1,"rows":[{"key":"k","Requests":"many"}]}`), 0o600)
		},
		"a field spelled with the Kelvin sign": func(path string) error {
			return os.WriteFile(path, []byte(`{"version":1,"rows":[{"\u212aey":5}]}`), 0o600)
		},
		"a field twice, its first value bad": func(path string) error {
			return os.WriteFile(path, []byte(`{"version":1,"rows":[{"key":"k","requests":"many","requests":1}]}`), 0o600)
		},
		"the version twice, in two cases, its first value bad": func(path string) error {
			return os.WriteFile(path, []byte(`{"Version":"one","version":1,"rows":[]}`), 0o600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBoot(t)
			b.mustRun()
			b.capKey()
			ledger := `{"version":1,"rows":[{"key":"k","label":"box-one","group":"claude-oauth","model":"m",` +
				`"day":"2026-12-20","requests":1,"input_tokens":1}]}`
			if errWrite := os.WriteFile(b.ledgerPath(), []byte(ledger), 0o600); errWrite != nil {
				t.Fatalf("write ledger: %v", errWrite)
			}
			if hubSetsLedgerAside(t, b.ledgerPath()) {
				t.Fatal("control: the hub's meter could not read the good ledger")
			}
			b.mustRun()
			if errDamage := damage(b.ledgerPath()); errDamage != nil {
				t.Fatalf("damage the ledger: %v", errDamage)
			}
			if name != "missing" && !hubSetsLedgerAside(t, b.ledgerPath()) {
				t.Fatal("control: the hub's meter reads this ledger (the fixture is not damaged for the hub)")
			}
			out, errRun := b.run()
			if errRun == nil {
				t.Fatalf("boot started a hub whose capped key has a ledger it cannot read (%s): the cap would reopen\n%s",
					name, out)
			}
			if !strings.Contains(out, ledgerRefusal) || strings.Count(out, "\n") != 1 {
				t.Fatalf("the refusal is not the one fixed line:\n%s", out)
			}
		})
	}
}

func TestACappedKeyNeverUsedStartsOnTheLedgerBootStarted(t *testing.T) {
	b := newBoot(t)
	b.mustRun()
	// No key carries a cap yet: the first boot starts an empty ledger, which
	// the hub's own meter reads.
	if _, errStat := os.Stat(b.ledgerPath()); errStat != nil {
		t.Fatalf("first boot started no usage ledger: %v", errStat)
	}
	if info, _ := os.Stat(b.ledgerPath()); info.Mode().Perm() != 0o600 {
		t.Fatalf("ledger mode = %o, want 600", info.Mode().Perm())
	}
	if hubSetsLedgerAside(t, b.ledgerPath()) {
		t.Fatal("the hub's meter cannot read the ledger boot started")
	}
	// A key issued with a cap and never used: the hub has saved nothing yet,
	// and the next boot still starts.
	b.capKey()
	b.mustRun()
}

func TestBootStartsOnALedgerTheHubReads(t *testing.T) {
	// The other side of the ledger check: what the hub's meter reads (field names in any case, a
	// fractional cost, a null row), boot reads too, so a good ledger never stops a start.
	b := newBoot(t)
	b.mustRun()
	b.capKey()
	ledger := `{"VERSION":1,"rows":[null,{"KEY":"k","Label":"box-one","group":"claude-oauth","model":"m",` +
		`"day":"2026-12-20","Requests":2,"input_tokens":3,"cost_usd":0.5,"cost_reports":null}]}`
	if errWrite := os.WriteFile(b.ledgerPath(), []byte(ledger), 0o600); errWrite != nil {
		t.Fatalf("write ledger: %v", errWrite)
	}
	if hubSetsLedgerAside(t, b.ledgerPath()) {
		t.Fatal("control: the hub's meter cannot read this ledger")
	}
	b.mustRun()
}

// runWithin runs the entrypoint once and kills its whole process group if it
// has not ended within limit: a boot that hangs is a failure, not a stuck test.
func (b *boot) runWithin(limit time.Duration) (string, error, bool) {
	b.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", filepath.Join(b.dir, "entrypoint.sh"))
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"CENTRAL_HUB_DATA_DIR=" + b.dataDir,
		"CENTRAL_HUB_TEMPLATE_DIR=" + b.dir,
		"CENTRAL_HUB_PYTHON=" + b.python,
		"CENTRAL_HUB_PREPARE_ONLY=1",
	}
	for key, value := range b.env {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	out, errRun := cmd.CombinedOutput()
	return string(out), errRun, ctx.Err() != nil
}

func TestBootNeverHangsOnAFifo(t *testing.T) {
	// G11: a FIFO with no writer in place of the ledger or the enrollment; a blocking open would wait forever.
	t.Run("the ledger", func(t *testing.T) {
		b := newBoot(t)
		b.mustRun()
		b.capKey()
		if errRemove := os.Remove(b.ledgerPath()); errRemove != nil {
			t.Fatalf("remove ledger: %v", errRemove)
		}
		if errFifo := syscall.Mkfifo(b.ledgerPath(), 0o600); errFifo != nil {
			t.Fatalf("mkfifo: %v", errFifo)
		}
		out, errRun, hung := b.runWithin(20 * time.Second)
		if hung {
			t.Fatalf("boot hung on a FIFO in place of the ledger:\n%s", out)
		}
		if errRun == nil || !strings.Contains(out, ledgerRefusal) {
			t.Fatalf("boot did not refuse a FIFO in place of the ledger: %v\n%s", errRun, out)
		}
	})
	t.Run("the enrollment", func(t *testing.T) {
		b := newBoot(t)
		if errMkdir := os.MkdirAll(b.dataDir, 0o700); errMkdir != nil {
			t.Fatalf("mkdir: %v", errMkdir)
		}
		if errFifo := syscall.Mkfifo(filepath.Join(b.dataDir, "outside.json"), 0o600); errFifo != nil {
			t.Fatalf("mkfifo: %v", errFifo)
		}
		out, errRun, hung := b.runWithin(20 * time.Second)
		if hung {
			t.Fatalf("boot hung on a FIFO in place of the enrollment:\n%s", out)
		}
		if errRun != nil || !strings.Contains(out, "outside group not applied") {
			t.Fatalf("boot did not start without the outside group: %v\n%s", errRun, out)
		}
	})
}

// prevBytes reads config.yaml.prev, nil when there is none.
func (b *boot) prevBytes() []byte {
	b.t.Helper()
	data, errRead := os.ReadFile(b.configPath() + ".prev")
	if os.IsNotExist(errRead) {
		return nil
	}
	if errRead != nil {
		b.t.Fatalf("read prev: %v", errRead)
	}
	return data
}

// writeConfig replaces the saved config with text, as a hand edit or a management write would.
func (b *boot) writeConfig(text []byte) {
	b.t.Helper()
	if errWrite := os.WriteFile(b.configPath(), text, 0o600); errWrite != nil {
		b.t.Fatalf("write config: %v", errWrite)
	}
}

func TestBootRefusesAGroupBesideTheOneItWrote(t *testing.T) {
	// G6 and C5: the outside prefix alone proves nothing. Beside the group boot wrote, a second group or a
	// second key under the same prefix is something boot cannot prove it wrote: boot refuses to start and
	// rewrites neither the config nor its previous copy (the second credential is never lost).
	for name, tc := range map[string]struct {
		edit      func(b *boot)
		unenrolls bool
	}{
		"a second Codex group under the outside prefix": {edit: func(b *boot) {
			cfg := b.hubStart()
			cfg.CodexKey = append(cfg.CodexKey, config.CodexKey{APIKey: "test-other-key", BaseURL: "https://other.example.invalid", Prefix: "outside"})
			b.hubSave(cfg)
		}},
		"a second Codex group, the enrollment removed": {unenrolls: true, edit: func(b *boot) {
			cfg := b.hubStart()
			cfg.CodexKey = append(cfg.CodexKey, config.CodexKey{APIKey: "test-other-key", BaseURL: "https://other.example.invalid", Prefix: "outside"})
			b.hubSave(cfg)
		}},
		"a Claude group under the outside prefix": {edit: func(b *boot) {
			cfg := b.hubStart()
			cfg.ClaudeKey = append(cfg.ClaudeKey, config.ClaudeKey{APIKey: "test-other-key", BaseURL: "https://other.example.invalid", Prefix: "outside"})
			b.hubSave(cfg)
		}},
		"a second key in the outside group": {edit: func(b *boot) {
			var out []string
			for _, line := range strings.Split(string(b.read()), "\n") {
				out = append(out, line)
				if strings.Contains(line, testOutsideKey1) && strings.Contains(line, "api-key") {
					out = append(out, strings.Replace(line, testOutsideKey1, "test-other-key", 1))
				}
			}
			b.writeConfig([]byte(strings.Join(out, "\n")))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBoot(t)
			b.env["CENTRAL_HUB_OUTSIDE_MODELS"] = "test-model"
			b.enroll("responses", testOutsideKey1)
			b.mustRun()
			b.hubSave(b.hubStart())
			tc.edit(b)
			if !bytes.Contains(b.read(), []byte("test-other-key")) {
				t.Fatalf("the edit left no second credential:\n%s", b.read())
			}
			if tc.unenrolls {
				b.unenroll()
			}
			before, prev := b.read(), b.prevBytes()
			out, errRun := b.run()
			if errRun == nil {
				t.Fatalf("boot started on an api-keys block it cannot prove it wrote:\n%s", out)
			}
			if !bytes.Equal(b.read(), before) || !bytes.Equal(b.prevBytes(), prev) {
				t.Fatalf("boot rewrote the config or its previous copy before refusing:\n%s", out)
			}
			if found := filesHolding(t, b.dataDir, "test-other-key"); len(found) == 0 {
				t.Fatal("the second credential is gone from the volume")
			}
		})
	}
}

func TestLaterBootNeverServesAGroupItCannotTakeOut(t *testing.T) {
	// G7: the saved config written as one JSON object (valid YAML): the block cannot be cut out by its lines,
	// and a removal that leaves the group in place must never pass for one.
	b := newBoot(t)
	b.env["CENTRAL_HUB_OUTSIDE_MODELS"] = "test-model"
	b.enroll("responses", testOutsideKey1)
	b.mustRun()
	b.hubSave(b.hubStart())
	var doc map[string]any
	if errParse := yaml.Unmarshal(b.read(), &doc); errParse != nil {
		t.Fatalf("parse saved config: %v", errParse)
	}
	flow, errJSON := json.Marshal(doc)
	if errJSON != nil {
		t.Fatalf("json: %v", errJSON)
	}
	b.writeConfig(flow)
	if n := len(b.load().CodexKey); n != 1 {
		t.Fatalf("control: the hub reads %d outside groups from the JSON config, want 1", n)
	}
	delete(b.env, "CENTRAL_HUB_OUTSIDE_MODELS")
	out, errRun := b.run()
	if errRun == nil && len(b.load().CodexKey) != 0 {
		t.Fatalf("boot started the hub on the outside group it was to remove:\n%s", out)
	}
}

func TestBootRefusesALegacyUpstreamField(t *testing.T) {
	// G7: the hub's loader still reads the pre-v8 top-level provider fields (codex-api-key, ...) in a v8 file.
	// Boot owns api-keys only, so such a field is a group it cannot see: it refuses to start.
	b := newBoot(t)
	b.mustRun()
	b.hubSave(b.hubStart())
	legacy := append(append([]byte(nil), b.read()...),
		[]byte("\ncodex-api-key:\n  - api-key: \"test-other-key\"\n    base-url: \"https://other.example.invalid\"\n")...)
	b.writeConfig(legacy)
	if n := len(b.load().CodexKey); n != 1 {
		t.Fatalf("control: the hub reads %d Codex groups from the legacy field, want 1", n)
	}
	if errValidate := config.ValidateV8Config(legacy); errValidate == nil {
		t.Fatal("control: the hub's own v8 check accepts the legacy field")
	}
	out, errRun := b.run()
	if errRun == nil {
		t.Fatalf("boot started a hub with a legacy upstream field:\n%s", out)
	}
}

func TestBootRefusesRequestLoggingTurnedOn(t *testing.T) {
	// G1: the error-log switch is one of two ways the hub keeps prompts and the upstream address on the volume;
	// full request logging is the other.
	b := newBoot(t)
	b.mustRun()
	if found := logsKeepingTheAddressAfterOneUpstreamError(t, true, true); len(found) == 0 {
		t.Fatal("control: with request logging on and error logs off, the middleware kept no file (this test would prove nothing)")
	}
	cfg := b.hubStart()
	cfg.RequestLog = true
	b.hubSave(cfg)
	if !b.load().RequestLog {
		t.Fatal("the save did not turn request logging on")
	}
	out, errRun := b.run()
	if errRun == nil {
		t.Fatalf("entrypoint succeeded on a config with request logging on:\n%s", out)
	}
	if !strings.Contains(out, "request-log") {
		t.Fatalf("the refusal does not name request logging:\n%s", out)
	}
}

// logsKeepingTheAddressAfterOneUpstreamError is errorLogsAfterOneUpstreamError
// for every file the middleware writes: it returns the files that hold the
// upstream address the failed call's answer named.
func logsKeepingTheAddressAfterOneUpstreamError(t *testing.T, requestLog bool, disabled bool) []string {
	t.Helper()
	gin.SetMode(gin.TestMode)
	logsDir := t.TempDir()
	requestLogger := logging.NewFileRequestLogger(requestLog, logsDir, "", 3)
	requestLogger.SetErrorLogsDisabled(disabled)
	router := gin.New()
	router.Use(middleware.RequestLoggingMiddleware(requestLogger))
	router.POST("/v1/messages", func(c *gin.Context) {
		c.JSON(http.StatusBadGateway, gin.H{"error": gin.H{"message": "upstream " + testOutsideURL + " refused"}})
	})
	body := `{"model":"outside/test-model","stream":true,"messages":[{"role":"user","content":"a private prompt"}]}`
	request := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(httptest.NewRecorder(), request)
	return filesHolding(t, logsDir, strings.TrimPrefix(testOutsideURL, "https://"))
}

func TestBootTakesTheOutsideGroupOutOfAnInheritedPreviousCopy(t *testing.T) {
	// G2: a config.yaml.prev an earlier build left with the outside group in it. A boot that changes nothing
	// in config.yaml still takes the group out of the copy.
	b := newBoot(t)
	b.enroll("messages", testOutsideKey1)
	b.mustRun()
	b.hubSave(b.hubStart())
	if errWrite := os.WriteFile(b.configPath()+".prev", b.read(), 0o600); errWrite != nil {
		t.Fatalf("write prev: %v", errWrite)
	}
	b.unenroll()
	b.enroll("messages", testOutsideKey2)
	b.mustRun()
	b.mustRun()
	if prev := b.prevBytes(); bytes.Contains(prev, []byte(testOutsideKey1)) || bytes.Contains(prev, []byte(testOutsideKey2)) {
		t.Fatalf("the previous copy keeps an outside key:\n%s", prev)
	}
	// And the first case exactly: nothing to change, an old copy still holding the group.
	if errWrite := os.WriteFile(b.configPath()+".prev", b.read(), 0o600); errWrite != nil {
		t.Fatalf("write prev: %v", errWrite)
	}
	before := b.read()
	b.mustRun()
	if !bytes.Equal(b.read(), before) {
		t.Fatal("control: the boot changed config.yaml")
	}
	if prev := b.prevBytes(); bytes.Contains(prev, []byte(testOutsideKey2)) {
		t.Fatalf("an unchanged boot left the outside key in the previous copy:\n%s", prev)
	}
}

func TestBootWritesNeverTouchAPlantedTemporaryName(t *testing.T) {
	// N12 and C18: each write goes through a temporary file of its own, created exclusively; a fixed name
	// would be one the volume's user can plant.
	b := newBoot(t)
	if errMkdir := os.MkdirAll(filepath.Join(b.dataDir, "config.yaml.tmp"), 0o700); errMkdir != nil {
		t.Fatalf("mkdir: %v", errMkdir)
	}
	b.mustRun()
	if info, errStat := os.Stat(filepath.Join(b.dataDir, "config.yaml.tmp")); errStat != nil || !info.IsDir() {
		t.Fatalf("boot removed or replaced a planted temporary name: %v", errStat)
	}
	if _, errStat := os.Stat(b.configPath()); errStat != nil {
		t.Fatalf("no config written: %v", errStat)
	}
}

func TestBootRemovesWhatAnInterruptedWriteOfTheIssueRecordLeft(t *testing.T) {
	// F6: the issue record (box-keys.json) is written through a temporary file of its own like every other volume
	// file, and may hold a key while a revoke waits for the running hub: boot sweeps what an interrupted write left
	// of it, as it does for the config's.
	b := newBoot(t)
	if errMkdir := os.MkdirAll(b.dataDir, 0o700); errMkdir != nil {
		t.Fatalf("mkdir: %v", errMkdir)
	}
	left := []string{"box-keys.json.a1b2c3d4.tmp", "config.yaml.e5f6g7h8.tmp"}
	for _, name := range left {
		if errWrite := os.WriteFile(filepath.Join(b.dataDir, name), []byte(`{"box-one":{"key":"x"}}`), 0o600); errWrite != nil {
			t.Fatalf("write %s: %v", name, errWrite)
		}
	}
	b.mustRun()
	for _, name := range left {
		if _, errStat := os.Lstat(filepath.Join(b.dataDir, name)); !os.IsNotExist(errStat) {
			t.Fatalf("boot left %s on the volume: %v", name, errStat)
		}
	}
}

func TestAnEnrollmentKeyIsWrittenExactlyAsSaved(t *testing.T) {
	// C20: a key may hold "@...@"; the render fills the template's own markers once and never the values.
	for _, key := range []string{"sk-@OUTSIDE_PREFIX@-abcdefgh", "sk-@NOT_A_MARKER@-abcdefgh", "sk-@OUTSIDE_API_KEY@@x"} {
		t.Run(key, func(t *testing.T) {
			b := newBoot(t)
			b.env["CENTRAL_HUB_OUTSIDE_MODELS"] = "test-model"
			b.enroll("responses", key)
			out := b.mustRun()
			cfg := b.load()
			if len(cfg.CodexKey) != 1 || cfg.CodexKey[0].APIKey != key || cfg.CodexKey[0].Prefix != "outside" {
				t.Fatalf("the outside group does not hold the saved key exactly (%d groups):\n%s", len(cfg.CodexKey), out)
			}
		})
	}
}

// egressURL is where the outside group's calls go first: the door's egress guard on loopback.
const egressURL = "http://127.0.0.1:8318"

func TestTheOutsideGroupCallsOutThroughTheEgressGuard(t *testing.T) {
	// C12: the enrollment's public-address check is done again on every connection the hub makes for the
	// outside group (every redirect, every new DNS answer), by the door's egress guard.
	for _, shape := range []string{"messages", "responses", "chat"} {
		t.Run(shape, func(t *testing.T) {
			b := newBoot(t)
			b.env["CENTRAL_HUB_OUTSIDE_MODELS"] = "test-model"
			b.enroll(shape, testOutsideKey1)
			b.mustRun()
			cfg := b.load()
			var proxies []string
			for _, key := range cfg.ClaudeKey {
				proxies = append(proxies, key.ProxyURL)
			}
			for _, key := range cfg.CodexKey {
				proxies = append(proxies, key.ProxyURL)
			}
			for _, group := range cfg.OpenAICompatibility {
				for _, entry := range group.APIKeyEntries {
					proxies = append(proxies, entry.ProxyURL)
				}
			}
			if len(proxies) != 1 || proxies[0] != egressURL {
				t.Fatalf("%s: the outside group's proxies = %q, want [%s]", shape, proxies, egressURL)
			}
		})
	}
	for _, port := range []string{"8080", "8317", "0", "x"} {
		b := newBoot(t)
		b.env["CENTRAL_HUB_EGRESS_PORT"] = port
		if out, errRun := b.run(); errRun == nil {
			t.Fatalf("entrypoint succeeded with the egress port %s:\n%s", port, out)
		}
	}
}

func TestAChangedEgressPortMovesTheOutsideGroupsProxy(t *testing.T) {
	// X3: the group boot wrote with the guard on one loopback port is still boot's own after the port changes. The
	// next boot starts and rewrites the group's proxy address to the guard's new port, and says so in one line.
	for _, shape := range []string{"messages", "responses", "chat"} {
		t.Run(shape, func(t *testing.T) {
			b := newBoot(t)
			b.env["CENTRAL_HUB_OUTSIDE_MODELS"] = "test-model"
			b.enroll(shape, testOutsideKey1)
			b.mustRun()
			b.hubStart()
			b.env["CENTRAL_HUB_EGRESS_PORT"] = "8319"
			out := b.mustRun()
			if strings.Count(out, "http://127.0.0.1:8319") != 1 {
				t.Fatalf("boot does not say, in one line, that the proxy moved to the new port:\n%s", out)
			}
			cfg := b.load()
			var proxies []string
			for _, key := range cfg.ClaudeKey {
				proxies = append(proxies, key.ProxyURL)
			}
			for _, key := range cfg.CodexKey {
				proxies = append(proxies, key.ProxyURL)
			}
			for _, group := range cfg.OpenAICompatibility {
				for _, entry := range group.APIKeyEntries {
					proxies = append(proxies, entry.ProxyURL)
				}
			}
			if len(proxies) != 1 || proxies[0] != "http://127.0.0.1:8319" {
				t.Fatalf("the outside group's proxies after the port change = %q, want [http://127.0.0.1:8319]", proxies)
			}
			if bytes.Contains(b.read(), []byte(egressURL)) {
				t.Fatalf("the saved config still names the old port:\n%s", b.read())
			}
			if again := b.mustRun(); strings.Contains(again, "8319") {
				t.Fatalf("a boot on the port the group already names says it moved:\n%s", again)
			}
		})
	}
}

func TestBootAsRootHandsOverOnlyTheVolumeItself(t *testing.T) {
	// N11: root changes the owner of the volume's own directory, never recursively through what the hub's
	// user has written there.
	stub := t.TempDir()
	record := filepath.Join(stub, "chown-calls")
	for name, body := range map[string]string{
		"id":      "#!/bin/sh\nif [ \"$1\" = -u ] && [ -z \"${STUB_DROPPED:-}\" ]; then echo 0; else exec /usr/bin/id \"$@\"; fi\n",
		"chown":   "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$STUB_RECORD\"\n",
		"setpriv": "#!/bin/sh\nwhile [ \"$1\" != -- ]; do shift; done\nshift\nSTUB_DROPPED=1 exec \"$@\"\n",
	} {
		if errWrite := os.WriteFile(filepath.Join(stub, name), []byte(body), 0o700); errWrite != nil {
			t.Fatalf("write %s: %v", name, errWrite)
		}
	}
	b := newBoot(t)
	b.env["CENTRAL_HUB_USER"] = "hub"
	b.env["STUB_RECORD"] = record
	cmd := exec.Command("sh", filepath.Join(b.dir, "entrypoint.sh"))
	cmd.Env = []string{
		"PATH=" + stub + string(os.PathListSeparator) + os.Getenv("PATH"),
		"CENTRAL_HUB_DATA_DIR=" + b.dataDir,
		"CENTRAL_HUB_TEMPLATE_DIR=" + b.dir,
		"CENTRAL_HUB_PYTHON=" + b.python,
		"CENTRAL_HUB_PREPARE_ONLY=1",
	}
	for key, value := range b.env {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	out, errRun := cmd.CombinedOutput()
	if errRun != nil {
		t.Fatalf("entrypoint as root failed: %v\n%s", errRun, out)
	}
	calls, errRead := os.ReadFile(record)
	if errRead != nil {
		t.Fatalf("no chown recorded: %v", errRead)
	}
	for _, call := range strings.Split(strings.TrimSpace(string(calls)), "\n") {
		if strings.Contains(" "+call+" ", " -R ") || !strings.HasSuffix(call, " "+b.dataDir) {
			t.Fatalf("root's chown is %q: it must name only the volume's directory, without -R", call)
		}
	}
}
