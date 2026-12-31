package management

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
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

// A plugin can expand one file into several credentials. The status PATCH of the file
// switches all of them, and each one names the call.
func TestSwitchOnOfAPluginFileNamesItsCall(t *testing.T) {
	const name, call = "accounts.json", "PATCH /v8/management/credentials/status"
	authDir := t.TempDir()
	if errWrite := os.WriteFile(filepath.Join(authDir, name), []byte(`{"type":"vendor"}`), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	manager := coreauth.NewManager(nil, nil, nil)
	ids := []string{name, "project-a", "project-b"}
	for _, id := range ids {
		registerAuthForLookupTest(t, manager, pluginVirtualAuthForTest(authDir, name, id))
	}
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, manager)
	for _, body := range []string{`{"name":"accounts.json","disabled":true}`, `{"name":"accounts.json","disabled":false}`} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPatch, "/v8/management/credentials/status", strings.NewReader(body))
		c.Request = c.Request.WithContext(coreauth.WithManagementCall(c.Request.Context(), call))
		h.PatchAuthFileStatus(c)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, body = %s", body, rec.Code, rec.Body.String())
		}
	}
	for _, id := range ids {
		auth, _ := manager.GetByID(id)
		if got := auth.SwitchedOn(); got == nil || got.Call != call {
			t.Errorf("%s: switched on = %+v, want the call %q", id, got, call)
		}
	}
}
