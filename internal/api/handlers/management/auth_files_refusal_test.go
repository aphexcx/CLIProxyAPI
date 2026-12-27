package management

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// listCredentialFields returns the raw fields of each listed entry by name, so
// that null and an absent field stay apart.
func listCredentialFields(t *testing.T, h *Handler, v8 bool, query string) map[string]map[string]json.RawMessage {
	t.Helper()
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	path := "/v0/management/auth-files"
	if v8 {
		path = "/v8/management/credentials"
		ctx.Set(ConfigV8ContextKey, true)
	}
	ctx.Request = httptest.NewRequest(http.MethodGet, path+query, nil)
	h.ListAuthFiles(ctx)
	var payload struct {
		Files []map[string]json.RawMessage `json:"files"`
	}
	if errDecode := json.Unmarshal(rec.Body.Bytes(), &payload); errDecode != nil || rec.Code != http.StatusOK {
		t.Fatalf("status %d, %v: %s", rec.Code, errDecode, rec.Body.String())
	}
	entries := make(map[string]map[string]json.RawMessage, len(payload.Files))
	for _, file := range payload.Files {
		var name string
		if errName := json.Unmarshal(file["name"], &name); errName != nil {
			t.Fatal(errName)
		}
		entries[name] = file
	}
	return entries
}

func TestListCredentialsStatesRefusal(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")
	refusedAt := time.Date(2026, 12, 25, 7, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name               string
		home               bool
		refusal, cooldowns string
	}{
		{"own hub", false, `{"reason":"forbidden","http_status":403,"since":"2026-12-25T07:00:00Z","models":["claude-opus-5-6"]}`, "[]"},
		{"under a parent hub", true, "null", "null"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{AuthDir: t.TempDir()}
			cfg.Home.Enabled = tc.home
			manager := coreauth.NewManager(nil, nil, nil)
			manager.SetConfig(cfg)
			refused := &coreauth.Auth{ID: "refused", Provider: "claude", Status: coreauth.StatusActive, Attributes: map[string]string{"runtime_only": "true"}}
			// No timer runs, as after the 30 minutes of a refusal's cooldown.
			failure := coreauth.Result{Model: "claude-opus-5-6", Error: &coreauth.Error{HTTPStatus: 403, Message: "private provider text"}}
			coreauth.ApplyCredentialResult(refused, failure, refusedAt, coreauth.CredentialResultPolicy{DisableCooling: true})
			registerAuthForLookupTest(t, manager, refused)
			registerAuthForLookupTest(t, manager, &coreauth.Auth{ID: "healthy", Provider: "claude", Status: coreauth.StatusActive, Attributes: map[string]string{"runtime_only": "true"}})
			h := NewHandlerWithoutConfigFilePath(cfg, manager)
			for _, query := range []string{"", "?page=1&page_size=10"} {
				entries := listCredentialFields(t, h, true, query)
				if got := string(entries["refused"]["refusal"]); got != tc.refusal {
					t.Fatalf("query %q: refusal = %q, want %s", query, got, tc.refusal)
				}
				if got := string(entries["refused"]["cooldowns"]); got != tc.cooldowns {
					t.Fatalf("query %q: cooldowns = %q, want %s", query, got, tc.cooldowns)
				}
				if got := string(entries["healthy"]["refusal"]); got != "null" {
					t.Fatalf("query %q: refusal of a healthy seat = %q, want null", query, got)
				}
				legacy := listCredentialFields(t, h, false, query)
				if len(legacy) != 2 {
					t.Fatalf("v0 entries = %d, want 2", len(legacy))
				}
				for name, entry := range legacy {
					if raw, listed := entry["refusal"]; listed {
						t.Fatalf("the v0 list states a refusal for %s: %s", name, raw)
					}
				}
			}
		})
	}
}

func TestListCredentialsFromDiskHasNullRefusal(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")
	cfg := &config.Config{AuthDir: t.TempDir()}
	if errWrite := os.WriteFile(filepath.Join(cfg.AuthDir, "a.json"), []byte(`{"type":"claude"}`), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	h := NewHandlerWithoutConfigFilePath(cfg, nil)
	if got := string(listCredentialFields(t, h, true, "")["a.json"]["refusal"]); got != "null" {
		t.Fatalf("refusal = %q, want null", got)
	}
	if _, listed := listCredentialFields(t, h, false, "")["a.json"]["refusal"]; listed {
		t.Fatal("the v0 list states a refusal")
	}
}
