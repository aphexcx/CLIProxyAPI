package management

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// Without a manager nobody has seen a switch-on. The v8 list says null, like for a
// credential that was never switched on, and the v0 list keeps its shape.
func TestListCredentialsFromDiskHasNullSwitchedOn(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")
	cfg := &config.Config{AuthDir: t.TempDir()}
	if errWrite := os.WriteFile(filepath.Join(cfg.AuthDir, "a.json"), []byte(`{"type":"claude"}`), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	h := NewHandlerWithoutConfigFilePath(cfg, nil)
	if got := string(listCredentialFields(t, h, true, "")["a.json"]["switched_on"]); got != "null" {
		t.Fatalf("switched_on = %q, want null", got)
	}
	if _, listed := listCredentialFields(t, h, false, "")["a.json"]["switched_on"]; listed {
		t.Fatal("the v0 list has the field")
	}
}
