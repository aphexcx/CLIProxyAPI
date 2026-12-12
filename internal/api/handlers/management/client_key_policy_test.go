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
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func TestClientKeyPolicyIsAddedAndRemovedWithoutTouchingAnotherKeys(t *testing.T) {
	gin.SetMode(gin.TestMode)
	file := filepath.Join(t.TempDir(), "config.yaml")
	raw := "config-version: 8\naccess:\n  api-keys: [box-key-1, box-key-2]\n  api-key-policies:\n    box-key-1:\n      label: box-one\n      allowed-groups: [outside-a]\n"
	if errWrite := os.WriteFile(file, []byte(raw), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	cfg, errLoad := config.LoadConfig(file)
	if errLoad != nil {
		t.Fatal(errLoad)
	}
	h := &Handler{cfg: cfg, configFilePath: file}
	router := gin.New()
	router.PATCH("/v8/management/config/*path", h.ConfigV8)
	router.DELETE("/v8/management/config/*path", h.ConfigV8)
	send := func(method, path, body string) {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(method, "/v8/management/config/"+path, strings.NewReader(body)))
		if w.Code != http.StatusOK {
			t.Fatalf("%s %s: status %d body %s", method, path, w.Code, w.Body.String())
		}
	}
	send(http.MethodPatch, "access/api-key-policies", `{"box-key-2":{"label":"box-two","monthly-caps":{"outside-a":{"tokens":1000}}}}`)
	reloaded, errReload := config.LoadConfig(file)
	if errReload != nil {
		t.Fatal(errReload)
	}
	one, hasOne := reloaded.APIKeyPolicyFor("box-key-1")
	two, hasTwo := reloaded.APIKeyPolicyFor("box-key-2")
	if !hasOne || one.Label != "box-one" || len(one.AllowedGroups) != 1 || !hasTwo || two.Label != "box-two" {
		t.Fatalf("after adding box-key-2: %+v / %+v", one, two)
	}
	if limit, capped := two.CapFor("outside-a"); !capped || limit.Tokens != 1000 {
		t.Fatalf("box-key-2 cap = %+v", limit)
	}
	send(http.MethodDelete, "access/api-key-policies/box-key-2", "")
	reloaded, errReload = config.LoadConfig(file)
	if errReload != nil {
		t.Fatal(errReload)
	}
	if _, stillThere := reloaded.APIKeyPolicyFor("box-key-2"); stillThere {
		t.Fatal("DELETE left box-key-2's policy")
	}
	if one, hasOne = reloaded.APIKeyPolicyFor("box-key-1"); !hasOne || one.Label != "box-one" {
		t.Fatalf("removing box-key-2 touched box-key-1: %+v", one)
	}
	if len(reloaded.APIKeys) != 2 {
		t.Fatalf("client keys = %v, want both kept", reloaded.APIKeys)
	}
}

func TestClientKeyUsageReadNamesKeysByLabelAndShortHash(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{}
	cfg.APIKeyPolicies = map[string]config.APIKeyPolicy{"box-key-read": {Label: "box-read",
		MonthlyCaps: map[string]config.MonthlyCap{"outside-a": {Tokens: 100}}}}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	if _, errRegister := manager.Register(context.Background(), &coreauth.Auth{ID: "read-outside", Provider: "claude",
		Attributes: map[string]string{"api_key": "upstream", coreauth.CredentialGroupAttribute: "outside-a"}}); errRegister != nil {
		t.Fatal(errRegister)
	}
	manager.ClientKeyMeterPlugin().HandleUsage(context.Background(), usage.Record{APIKey: "box-key-read", AuthID: "read-outside",
		Model: "claude-read-model", RequestedAt: time.Now(), Detail: usage.Detail{InputTokens: 60, OutputTokens: 25}})
	h := NewHandlerWithoutConfigFilePath(cfg, manager)
	rec := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(rec)
	ginCtx.Request = httptest.NewRequest(http.MethodGet, "/v8/management/observability/usage/client-keys", nil)
	h.GetClientKeyUsage(ginCtx)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "box-key-read") {
		t.Fatalf("status %d body %s; want 200 without the key in clear", rec.Code, rec.Body.String())
	}
	var report coreauth.ClientKeyUsageReport
	if errDecode := json.Unmarshal(rec.Body.Bytes(), &report); errDecode != nil {
		t.Fatal(errDecode)
	}
	if len(report.Rows) != 1 {
		t.Fatalf("rows = %+v", report.Rows)
	}
	row := report.Rows[0]
	if row.Label != "box-read" || row.Group != "outside-a" || row.CapTokens != 100 || !row.Warn || row.CapReached || row.ShareUsed != 0.85 {
		t.Fatalf("row = %+v, want box-read at 85 percent of its cap with the warn mark", row)
	}
}
