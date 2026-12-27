package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// Tokens are renewed or exchanged while a request is built. The provider's no to
// that answers no request, unlike its no to the request itself.
func TestAntigravityRefusalComesFromTheRequestNotTheRenewal(t *testing.T) {
	const model = "gemini-2.5-flash"
	accountDisabled := `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"BILLING_DISABLED"}]}}`
	for _, tc := range []struct {
		name          string
		expiring      bool // The token is still valid but due for renewal.
		aicode        bool // The request needs an exchanged AICode token.
		tokenStatus   int
		tokenBody     string
		requestStatus int // 0 when no request may be sent.
	}{
		{"renewal refused, then remembered", true, false, 403, `{"error":"access_denied"}`, 0},
		{"exchange refused", false, true, 403, `{"error":"access_denied"}`, 0},
		{"exchange without the scope", false, true, 400, `{"error":"invalid_scope","error_description":"scope not granted"}`, 0},
		{"request refused", false, false, 0, "", 403},
		{"request refused, then its renewal", false, false, 403, accountDisabled, 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetAntigravityAICodeCaches()
			t.Cleanup(resetAntigravityAICodeCaches)
			t.Setenv("USE_AICODE", "")
			var tokenCalls, requests int
			rt := http.RoundTripper(roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				status, body := tc.requestStatus, `{"error":"private provider text"}`
				if req.URL.Host == "oauth2.googleapis.com" {
					tokenCalls++
					status, body = tc.tokenStatus, tc.tokenBody
				} else {
					requests++
				}
				return &http.Response{StatusCode: max(status, 200), Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
			}))
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", rt)
			cfg := &config.Config{DisableCooling: true, Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto}}
			manager := cliproxyauth.NewManager(nil, nil, nil)
			manager.SetConfig(cfg)
			manager.SetRetryConfig(0, 0, 0)
			manager.RegisterExecutor(NewAntigravityExecutor(cfg))
			auth := newAntigravity401TestAuth("refusal-"+tc.name, "https://ag-refusal.test", "access", "grant-"+tc.name)
			if tc.expiring {
				auth.Metadata["expired"] = time.Now().Add(antigravityRequestTokenSafetyWindow / 2).Format(time.RFC3339)
			}
			registered, errRegister := manager.Register(context.Background(), auth)
			if errRegister != nil {
				t.Fatal(errRegister)
			}
			registerAntigravityTestModels(t, auth.ID, model)
			if !cliproxyauth.StoreAntigravityModelCatalogFull(ctx, registered, map[string]string{model: "MODEL_GEMINI_25_FLASH"}, nil, nil, nil, nil, &cliproxyauth.AntigravityAICodeCatalogMetadata{
				UserTier:         "g1-pro-tier",
				ExperimentFlags:  map[string]bool{cliproxyauth.AntigravityAICodeFlagEnableInferenceTrafficMigration: tc.aicode, cliproxyauth.AntigravityAICodeFlagSignOutMissingAICodeScope: tc.aicode},
				FlagsLoaded:      true,
				RouteFingerprint: cliproxyauth.AntigravitySnapshotRouteFingerprint(registered, cfg),
			}) {
				t.Fatal("fixture catalog was not stored")
			}
			payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
			for run := int64(1); run <= 2; run++ {
				_, errExecute := manager.Execute(ctx, []string{"antigravity"}, cliproxyexecutor.Request{Model: model, Payload: payload}, cliproxyexecutor.Options{
					SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity, OriginalRequest: payload,
				})
				current, _ := manager.GetByID(auth.ID)
				t.Logf("run %d: %v; %d failures, %d token calls, %d requests, refusal %+v", run, errExecute, current.Failed, tokenCalls, requests, current.Refusal())
				if errExecute == nil || current.Failed != run || (requests > 0) != (tc.requestStatus > 0) || (tokenCalls > 0) != (tc.tokenStatus > 0) {
					t.Fatalf("fixture did not take the path it names")
				}
				if got := current.Refusal(); (got != nil) != (tc.requestStatus > 0) {
					t.Fatalf("refusal = %+v, want one only for a refused request", got)
				}
			}
		})
	}
}

// The hub itself turns down a Codex client here, because this seat signs only
// other clients' requests. The seat works, and nobody asked the provider.
func TestCodexRefusalNotSetByTheHubsOwnUnauthorized(t *testing.T) {
	const model = "gpt-6-astra"
	cfg := &config.Config{}
	manager := cliproxyauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	manager.RegisterExecutor(NewCodexExecutor(cfg))
	auth := &cliproxyauth.Auth{ID: "refusal-siwc", Provider: "codex", Status: cliproxyauth.StatusActive, Metadata: map[string]any{
		"type": "codex", "use_siwc": true, "siwc": map[string]any{"access_token": "siwc-access"},
	}}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatal(errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, "codex", []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
	payload := []byte(`{"model":"gpt-6-astra","input":"hi"}`)
	_, errExecute := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: model, Payload: payload}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatOpenAIResponse, ResponseFormat: sdktranslator.FormatOpenAIResponse, OriginalRequest: payload,
		Headers: http.Header{"User-Agent": {"codex_cli_rs/0.166.0"}, "Originator": {"codex_cli_rs"}},
	})
	current, _ := manager.GetByID(auth.ID)
	if errExecute == nil || current.Failed == 0 || !strings.Contains(errExecute.Error(), "original OAuth access_token") {
		t.Fatalf("fixture: %v, %d failures", errExecute, current.Failed)
	}
	if got := current.Refusal(); got != nil {
		t.Fatalf("refusal = %+v, want nil", *got)
	}
}
