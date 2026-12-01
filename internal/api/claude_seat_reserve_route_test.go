package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// The reserve override lifts a seat's ceilings, so its two routes sit behind
// the management key and exist only in the v8 management group.
func TestClaudeSeatReserveRoutesRequireManagementKey(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{}
	cfg.RemoteManagement.SecretKey = "fixture-management-key"
	h := management.NewHandler(cfg, "", nil)
	h.SetLogDirectory(t.TempDir())
	h.SetLocalPassword("fixture-management-key")
	s := &Server{cfg: cfg, engine: gin.New(), mgmt: h}
	s.managementRoutesEnabled.Store(true)
	s.registerManagementRoutes()
	const route = "/v8/management/claude/reserve-override"
	want := map[string]string{"LiftClaudeSeatReserve": http.MethodPost, "EndClaudeSeatReserve": http.MethodDelete}
	seen := map[string]int{}
	for _, info := range s.engine.Routes() {
		for handler, method := range want {
			if strings.Contains(info.Handler, handler) {
				seen[handler]++
				if info.Method != method || info.Path != route {
					t.Fatalf("%s registered as %s %s", handler, info.Method, info.Path)
				}
			}
		}
	}
	for handler := range want {
		if seen[handler] != 1 {
			t.Fatalf("%s registered %d times", handler, seen[handler])
		}
	}
	send := func(method, path, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(`{"auth_index":"fixture","credential_generation":"1:1","by":"route test"}`))
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("Content-Type", "application/json")
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		rec := httptest.NewRecorder()
		s.engine.ServeHTTP(rec, req)
		return rec
	}
	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		for _, key := range []string{"", "wrong-key"} {
			if rec := send(method, route, key); rec.Code != http.StatusUnauthorized {
				t.Fatalf("%s key %q: status=%d body=%s", method, key, rec.Code, rec.Body)
			}
		}
		// With the key the handler runs; this hub has no seats, so nothing is lifted.
		if rec := send(method, route, "fixture-management-key"); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s authorized: status=%d body=%s", method, rec.Code, rec.Body)
		}
		if rec := send(method, "/v0/management/claude/reserve-override", "fixture-management-key"); rec.Code != http.StatusNotFound {
			t.Fatalf("%s v0: status=%d body=%s", method, rec.Code, rec.Body)
		}
	}
}
