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
)

// The three connect settings are read and written one by one at their own path,
// and a written zero survives the save.
func TestConfigV8ConnectRetrySettings(t *testing.T) {
	gin.SetMode(gin.TestMode)
	file := filepath.Join(t.TempDir(), "config.yaml")
	if errWrite := os.WriteFile(file, []byte("config-version: 8\nserver: {port: 8317}\n"), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	cfg, errLoad := config.LoadConfig(file)
	if errLoad != nil {
		t.Fatal(errLoad)
	}
	h := &Handler{cfg: cfg, configFilePath: file}
	router := gin.New()
	router.Any("/v8/management/config/*path", h.ConfigV8)
	for path, value := range map[string]string{"connect-tries": "0", "connect-pause-ms": "250", "connect-wait-max-ms": "4000"} {
		for _, method := range []string{http.MethodPut, http.MethodGet} {
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(method, "/v8/management/config/routing/retry/"+path, strings.NewReader(value)))
			if w.Code != http.StatusOK || method == http.MethodGet && strings.TrimSpace(w.Body.String()) != value {
				t.Fatalf("%s %s = %d %s, want %s", method, path, w.Code, w.Body, value)
			}
		}
	}
	saved, errSaved := config.LoadConfig(file)
	if errSaved != nil {
		t.Fatal(errSaved)
	}
	if *saved.ConnectTries != 0 || *saved.ConnectPauseMS != 250 || *saved.ConnectWaitMaxMS != 4000 {
		t.Fatalf("saved settings = %d, %d, %d", *saved.ConnectTries, *saved.ConnectPauseMS, *saved.ConnectWaitMaxMS)
	}
}
