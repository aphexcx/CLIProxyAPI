package api

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

type codexDeviceRouteTransport func(*http.Request) (*http.Response, error)

func (f codexDeviceRouteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// The Codex sign-in by code is reached through the v8 start, behind the
// management key, and reads on both status routes. OpenAI is stubbed and time
// is synctest's fake clock.
func TestManagementCodexDeviceStartMountedOnV8Start(t *testing.T) {
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = codexDeviceRouteTransport(func(req *http.Request) (*http.Response, error) {
		reply := func(status int, body string) (*http.Response, error) {
			return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		switch req.URL.String() {
		case "https://auth.openai.com/api/accounts/deviceauth/usercode":
			return reply(http.StatusOK, `{"device_auth_id":"device-fixture","user_code":"ABCD-12345","interval":"5"}`)
		case "https://auth.openai.com/api/accounts/deviceauth/token":
			return reply(http.StatusForbidden, `{"error":"pending"}`)
		}
		return nil, errors.New("unexpected request to " + req.URL.String())
	})

	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("port: 8317\nremote-management: {secret-key: test-password}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.AuthDir = t.TempDir()
	h := management.NewHandler(cfg, path, nil)
	h.SetLocalPassword("test-password")
	s := &Server{cfg: cfg, engine: gin.New(), mgmt: h}
	s.managementRoutesEnabled.Store(true)
	s.registerManagementRoutes()

	serve := func(method, url, body string, withKey bool) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, url, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:1234"
		if withKey {
			req.Header.Set("Authorization", "Bearer test-password")
		}
		rec := httptest.NewRecorder()
		s.engine.ServeHTTP(rec, req)
		return rec
	}

	synctest.Test(t, func(t *testing.T) {
		if rec := serve(http.MethodGet, "/v8/management/oauth/auth-url?provider=codex-device", "", false); rec.Code != http.StatusUnauthorized {
			t.Fatalf("start without the management key: %d %s", rec.Code, rec.Body)
		}
		for _, start := range []struct{ method, url, body string }{
			{http.MethodGet, "/v8/management/oauth/auth-url?provider=codex-device", ""},
			{http.MethodPost, "/v8/management/oauth/auth-url", `{"provider":"codex-device"}`},
		} {
			rec := serve(start.method, start.url, start.body, true)
			var login struct {
				Status, State, Flow, URL string
				UserCode                 string `json:"user_code"`
				ExpiresIn                int    `json:"expires_in"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &login); err != nil || rec.Code != http.StatusOK || login.Status != "ok" ||
				login.State == "" || login.Flow != "device" || login.URL != "https://auth.openai.com/codex/device" ||
				login.UserCode != "ABCD-12345" || login.ExpiresIn != 900 {
				t.Fatalf("%s %s: %d %s", start.method, start.url, rec.Code, rec.Body)
			}
			if !management.IsOAuthSessionPending(login.State, "codex") {
				t.Fatalf("%s %s: no pending codex session", start.method, start.url)
			}
			synctest.Wait()
			for _, status := range []string{"/v8/management/oauth/status?state=", "/v0/management/get-auth-status?state="} {
				if rec := serve(http.MethodGet, status+login.State, "", true); rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"status":"wait"}` {
					t.Fatalf("%s: %d %s", status, rec.Code, rec.Body)
				}
			}
			if rec := serve(http.MethodDelete, "/v8/management/oauth/session?state="+login.State, "", true); !strings.Contains(rec.Body.String(), `"cancelled":true`) {
				t.Fatalf("cancel: %d %s", rec.Code, rec.Body)
			}
			<-time.After(3 * time.Second) // fake clock: the cancel watcher ends the poll
			synctest.Wait()
		}

		// A provider the hub does not know still answers 404, which is what a
		// hub without the code flow answers for provider=codex-device.
		if rec := serve(http.MethodGet, "/v8/management/oauth/auth-url?provider=codex-unknown", "", true); rec.Code != http.StatusNotFound ||
			strings.TrimSpace(rec.Body.String()) != `{"error":"provider_not_found"}` {
			t.Fatalf("unknown provider: %d %s", rec.Code, rec.Body)
		}

		// provider=codex still starts the browser sign-in: an address, no code.
		rec := serve(http.MethodGet, "/v8/management/oauth/auth-url?provider=codex", "", true)
		var browser map[string]any
		errBrowser := json.Unmarshal(rec.Body.Bytes(), &browser)
		browserURL, _ := browser["url"].(string)
		if errBrowser != nil || rec.Code != http.StatusOK || !strings.HasPrefix(browserURL, "https://auth.openai.com/oauth/authorize?") ||
			browser["user_code"] != nil || browser["flow"] != nil {
			t.Fatalf("provider=codex: %d %s", rec.Code, rec.Body)
		}
		state, _ := browser["state"].(string)
		if rec := serve(http.MethodDelete, "/v8/management/oauth/session?state="+state, "", true); !strings.Contains(rec.Body.String(), `"cancelled":true`) {
			t.Fatalf("cancel the browser sign-in: %d %s", rec.Code, rec.Body)
		}
		<-time.After(time.Second) // fake clock: the browser route's waiter sees the cancel
		synctest.Wait()
	})
}
