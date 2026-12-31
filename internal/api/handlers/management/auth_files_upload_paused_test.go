package management

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/synthesizer"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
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

// The whole v8 road, with a relative auth directory: the upload names the file by its
// absolute path, the loader by the relative one, and both mean the same file.
func TestUploadV8OfAFileWithOneSeatOffLeavesTheOtherOn(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	const authDir, name, content = "auths", "accounts.json", `{"type":"vendor"}`
	path := filepath.Join(authDir, name)
	if errMkdir := os.Mkdir(authDir, 0o700); errMkdir != nil {
		t.Fatal(errMkdir)
	}
	if errWrite := os.WriteFile(path, []byte(content), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	host := pluginhost.New()
	host.RegisterPluginForTest("vendor-plugin", pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
		AuthProvider: &v8UploadTestAuthProvider{
			testAuthProvider: testAuthProvider{identifier: "vendor", identifiers: []string{"vendor"}},
			parseFn: func(_ context.Context, req pluginapi.AuthParseRequest) (pluginapi.AuthParseResponse, error) {
				return pluginapi.AuthParseResponse{Handled: true, Auths: []pluginapi.AuthData{
					{Provider: "vendor", ID: "seat-a", StorageJSON: req.RawJSON, Disabled: true, Metadata: map[string]any{"disabled": true}},
					{Provider: "vendor", ID: "seat-b", StorageJSON: req.RawJSON},
				}}, nil
			},
		},
	}})
	manager := coreauth.NewManager(nil, nil, nil)
	cfg := &config.Config{AuthDir: authDir}
	loaded, errLoad := synthesizer.NewFileSynthesizer().Synthesize(&synthesizer.SynthesisContext{
		Config: cfg, AuthDir: authDir, Now: time.Now(), IDGenerator: synthesizer.NewStableIDGenerator(), PluginAuthParser: host,
	})
	if errLoad != nil || len(loaded) != 2 {
		t.Fatalf("loaded %d seats: %v", len(loaded), errLoad)
	}
	for _, seat := range loaded {
		if _, errRegister := manager.Register(context.Background(), seat); errRegister != nil {
			t.Fatal(errRegister)
		}
	}
	h := NewHandlerWithoutConfigFilePath(cfg, manager)
	h.tokenStore = &memoryAuthStore{}
	h.SetPluginHost(host)
	rec := performUploadRequest(t, newV8AndV0AuthRouter(h), "/v8/management/credentials", false, map[string]string{name: content}, []string{name})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	data, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatal(errRead)
	}
	if string(data) != content {
		t.Fatalf("file = %s, want it as uploaded", data)
	}
	if other, ok := manager.GetByID("seat-b"); !ok || other.Disabled {
		t.Fatal("the other seat of the file went off")
	}
}
