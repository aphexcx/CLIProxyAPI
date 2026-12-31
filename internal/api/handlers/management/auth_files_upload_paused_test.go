package management

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// The older upload road builds a record itself for a file type that only a plugin can
// parse. That record must follow the file's flag too, or its save writes "enabled".
func TestUploadAuthFileFollowsFlagOfPluginOnlyType(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for name, content := range map[string]string{
		"paused seat, no flag": `{"type":"gemini","email":"seat@example.com"}`,
		"says disabled":        `{"type":"gemini","email":"seat@example.com","disabled":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "gemini-seat.json")
			if errWrite := os.WriteFile(path, []byte(`{"type":"gemini","email":"seat@example.com","disabled":true}`), 0o600); errWrite != nil {
				t.Fatal(errWrite)
			}
			store := sdkAuth.NewFileTokenStore()
			store.SetBaseDir(dir)
			manager := coreauth.NewManager(store, nil, nil)
			h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: dir}, manager)
			rec := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(rec)
			ctx.Request = httptest.NewRequest(http.MethodPost, "/v0/management/auth-files?name=gemini-seat.json", strings.NewReader(content))
			h.UploadAuthFile(ctx)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}
			auth, ok := manager.GetByID("gemini-seat.json")
			if !ok || !auth.Disabled || auth.Status != coreauth.StatusDisabled {
				t.Fatal("the seat is on in memory, want it disabled")
			}
			data, errRead := os.ReadFile(path)
			if errRead != nil {
				t.Fatal(errRead)
			}
			var file map[string]any
			if errDecode := json.Unmarshal(data, &file); errDecode != nil {
				t.Fatal(errDecode)
			}
			if file["disabled"] != true {
				t.Fatalf("file = %s, want it disabled", data)
			}
		})
	}
}

// One file can hold several seats of a plugin. An upload carries the pause of the file,
// not that of one seat in it.
func TestKeepPauseOfAFileWithSeveralSeats(t *testing.T) {
	for _, tc := range []struct {
		name         string
		aOff, bOff   bool
		wantDisabled bool
	}{
		{"one seat is off by itself", true, false, false},
		{"the file is paused", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "accounts.json")
			manager := coreauth.NewManager(nil, nil, nil)
			for i, off := range []bool{tc.aOff, tc.bOff} {
				seat := &coreauth.Auth{
					ID: string(rune('a' + i)), Provider: "plugin", Status: coreauth.StatusActive,
					Attributes: map[string]string{coreauth.AttributePath: path},
				}
				coreauth.MarkPluginVirtualAuth(seat, path, i)
				if off {
					sdkAuth.SetCredentialDisabled(seat, true)
				}
				if _, errRegister := manager.Register(context.Background(), seat); errRegister != nil {
					t.Fatal(errRegister)
				}
			}
			h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: dir}, manager)
			kept, errKeep := h.keepPause(path, []byte(`{"type":"plugin"}`))
			if errKeep != nil {
				t.Fatal(errKeep)
			}
			if disabled, _ := coreauth.CredentialDisabledFlag(kept); disabled != tc.wantDisabled {
				t.Fatalf("uploaded JSON = %s, want disabled = %t", kept, tc.wantDisabled)
			}
		})
	}
}
