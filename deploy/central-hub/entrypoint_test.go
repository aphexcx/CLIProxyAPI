// Package centralhub holds the tests of the central hub's deploy folder. The
// tests run entrypoint.sh in a temporary data directory, as the machine runs it
// at boot, and read what it leaves with the hub's own config loader.
package centralhub

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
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
	if cfg.ErrorLogsMaxFiles <= 0 || cfg.ErrorLogsMaxFiles > 5 {
		t.Fatalf("error-logs-max-files = %d, want a small positive number", cfg.ErrorLogsMaxFiles)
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

func TestOutsideBlockFollowsTheSecrets(t *testing.T) {
	b := newBoot(t)
	b.env["CENTRAL_HUB_OUTSIDE_BASE_URL"] = testOutsideURL
	b.env["CENTRAL_HUB_OUTSIDE_API_KEY"] = testOutsideKey1
	b.mustRun()

	cfg := b.load()
	if len(cfg.ClaudeKey) != 1 {
		t.Fatalf("claude API-key entries = %d, want the outside group only", len(cfg.ClaudeKey))
	}
	got := cfg.ClaudeKey[0]
	if got.BaseURL != testOutsideURL || got.APIKey != testOutsideKey1 || got.Prefix == "" {
		t.Fatalf("outside group = base-url %q, prefix %q; want the secrets' values and a prefix", got.BaseURL, got.Prefix)
	}
	cfg = b.hubStart()
	boxKey := strings.Repeat("cd", 32)
	cfg.APIKeys = append(cfg.APIKeys, boxKey)
	// The hub's own save regroups the block; the next boot must still own it.
	b.hubSave(cfg)

	b.env["CENTRAL_HUB_OUTSIDE_API_KEY"] = testOutsideKey2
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

	delete(b.env, "CENTRAL_HUB_OUTSIDE_BASE_URL")
	delete(b.env, "CENTRAL_HUB_OUTSIDE_API_KEY")
	b.mustRun()
	cfg = b.load()
	if len(cfg.ClaudeKey) != 0 {
		t.Fatalf("after the secrets were removed: %d claude API-key entries, want none", len(cfg.ClaudeKey))
	}
	if text := string(b.read()); strings.Contains(text, "outside.example.invalid") || strings.Contains(text, "test-outside-key") {
		t.Fatalf("the outside group's values remain in the config:\n%s", text)
	}
	if len(cfg.APIKeys) != 2 || cfg.APIKeys[1] != boxKey {
		t.Fatal("removing the outside group changed the client keys")
	}
}

func TestOneOutsideSecretAloneAddsNoBlock(t *testing.T) {
	b := newBoot(t)
	b.env["CENTRAL_HUB_OUTSIDE_BASE_URL"] = testOutsideURL
	b.mustRun()
	if n := len(b.load().ClaudeKey); n != 0 {
		t.Fatalf("claude API-key entries = %d with only one outside secret, want none", n)
	}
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
	b.env["CENTRAL_HUB_OUTSIDE_BASE_URL"] = testOutsideURL
	b.env["CENTRAL_HUB_OUTSIDE_API_KEY"] = testOutsideKey1
	out := b.mustRun()

	if after := b.read(); !bytes.Equal(before, after) {
		t.Fatalf("a candidate that does not parse replaced the config:\n%s", after)
	}
	if !strings.Contains(out, "previous config") {
		t.Fatalf("the log does not say it starts on the previous config:\n%s", out)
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
			b.env["CENTRAL_HUB_OUTSIDE_BASE_URL"] = testOutsideURL
			b.env["CENTRAL_HUB_OUTSIDE_API_KEY"] = testOutsideKey1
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
	b.env["CENTRAL_HUB_OUTSIDE_BASE_URL"] = testOutsideURL
	b.env["CENTRAL_HUB_OUTSIDE_API_KEY"] = testOutsideKey1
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
	b.env["CENTRAL_HUB_OUTSIDE_BASE_URL"] = testOutsideURL
	b.env["CENTRAL_HUB_OUTSIDE_API_KEY"] = testOutsideKey1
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
			b.env["CENTRAL_HUB_OUTSIDE_BASE_URL"] = testOutsideURL
			b.env["CENTRAL_HUB_OUTSIDE_API_KEY"] = testOutsideKey1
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
			b.env["CENTRAL_HUB_OUTSIDE_BASE_URL"] = testOutsideURL
			b.env["CENTRAL_HUB_OUTSIDE_API_KEY"] = testOutsideKey1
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
			b.env["CENTRAL_HUB_OUTSIDE_BASE_URL"] = testOutsideURL
			b.env["CENTRAL_HUB_OUTSIDE_API_KEY"] = testOutsideKey1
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
			b.env["CENTRAL_HUB_OUTSIDE_BASE_URL"] = testOutsideURL
			b.env["CENTRAL_HUB_OUTSIDE_API_KEY"] = testOutsideKey1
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

// adminWithStubCurl runs admin.sh with a curl stand-in on PATH that answers
// every GET with keysJSON and records every mutation instead of sending it.
func adminWithStubCurl(t *testing.T, keysJSON, stdin string, args ...string) (out string, errRun error, mutations string) {
	t.Helper()
	for _, tool := range []string{"sh", "python3"} {
		if _, errLook := exec.LookPath(tool); errLook != nil {
			t.Skipf("admin.sh needs %s, as in the image: %v", tool, errLook)
		}
	}
	dir, errAbs := filepath.Abs(".")
	if errAbs != nil {
		t.Fatalf("abs: %v", errAbs)
	}
	stub := t.TempDir()
	list := filepath.Join(stub, "keys.json")
	record := filepath.Join(stub, "mutations")
	if errWrite := os.WriteFile(list, []byte(keysJSON), 0o600); errWrite != nil {
		t.Fatalf("write keys: %v", errWrite)
	}
	curl := "#!/bin/sh\nfor a in \"$@\"; do\n  if [ \"$a\" = -X ]; then echo mutation >> \"$STUB_RECORD\"; exit 0; fi\ndone\ncat \"$STUB_LIST\"\n"
	if errWrite := os.WriteFile(filepath.Join(stub, "curl"), []byte(curl), 0o700); errWrite != nil {
		t.Fatalf("write curl stand-in: %v", errWrite)
	}
	cmd := exec.Command("sh", append([]string{filepath.Join(dir, "admin.sh")}, args...)...)
	cmd.Env = []string{
		"PATH=" + stub + string(os.PathListSeparator) + os.Getenv("PATH"),
		"CENTRAL_HUB_MANAGEMENT_SECRET=dummy-test-secret",
		"STUB_LIST=" + list,
		"STUB_RECORD=" + record,
	}
	cmd.Stdin = strings.NewReader(stdin)
	combined, errRun := cmd.CombinedOutput()
	recorded, errRead := os.ReadFile(record)
	if errRead != nil && !os.IsNotExist(errRead) {
		t.Fatalf("read mutations: %v", errRead)
	}
	return string(combined), errRun, string(recorded)
}

func TestAdminKeyDeleteRefusesWhenNoOtherKeyWouldRemain(t *testing.T) {
	// The hub deletes every entry equal to the value (after trimming), and a
	// list with no usable key left serves every caller.
	for name, keys := range map[string]string{
		"the same key twice":        `{"api-keys":["K","K"]}`,
		"the key and its padding":   `{"api-keys":[" K ","K"]}`,
		"the key and a blank entry": `{"api-keys":["K","  "]}`,
		"the key alone":             `{"api-keys":["K"]}`,
	} {
		t.Run(name, func(t *testing.T) {
			out, errRun, mutations := adminWithStubCurl(t, keys, "K\n", "key-delete")
			if errRun == nil {
				t.Fatalf("key-delete succeeded on %s:\n%s", keys, out)
			}
			if mutations != "" {
				t.Fatalf("key-delete sent a DELETE on %s", keys)
			}
		})
	}
	out, errRun, mutations := adminWithStubCurl(t, `{"api-keys":["G","K","K"]}`, "K\n", "key-delete")
	if errRun != nil || mutations != "mutation\n" {
		t.Fatalf("key-delete with another key left: err %v, mutations %q\n%s", errRun, mutations, out)
	}
}
