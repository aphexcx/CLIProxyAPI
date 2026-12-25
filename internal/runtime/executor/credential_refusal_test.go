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

// A token about to expire is renewed while the request is built. The provider's 403 to
// that renewal answers no request, unlike its 403 to the request itself.
func TestAntigravityRefusalComesFromTheRequestNotTheRenewal(t *testing.T) {
	const model = "gemini-4-carbon-high"
	for _, tc := range []struct {
		name     string
		expiring bool
	}{{"renewal", true}, {"request", false}} {
		t.Run(tc.name, func(t *testing.T) {
			var renewals, requests int
			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host == "oauth2.googleapis.com" {
					renewals++
				} else {
					requests++
				}
				return &http.Response{StatusCode: http.StatusForbidden, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":"access_denied"}`))}, nil
			})
			cfg := &config.Config{}
			manager := cliproxyauth.NewManager(nil, nil, nil)
			manager.SetConfig(cfg)
			manager.RegisterExecutor(NewAntigravityExecutor(cfg))
			auth := newAntigravity401TestAuth("refusal-"+tc.name, "https://ag-refusal.test", "access", "grant-"+tc.name)
			if tc.expiring {
				// Still valid, so the credential is selected, but due for renewal.
				auth.Metadata["expired"] = time.Now().Add(antigravityRequestTokenSafetyWindow / 2).Format(time.RFC3339)
			}
			if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
				t.Fatal(errRegister)
			}
			registerAntigravityTestModels(t, auth.ID, model)
			payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
			_, errExecute := manager.Execute(ctx, []string{"antigravity"}, cliproxyexecutor.Request{Model: model, Payload: payload}, cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity, OriginalRequest: payload,
			})
			current, _ := manager.GetByID(auth.ID)
			if errExecute == nil || current.Failed == 0 || (renewals > 0) != tc.expiring || (requests > 0) == tc.expiring {
				t.Fatalf("fixture: %v, %d failures, %d renewals, %d requests", errExecute, current.Failed, renewals, requests)
			}
			if got := current.Refusal(); (got == nil) != tc.expiring {
				t.Fatalf("refusal = %+v, want none after a failed renewal only", got)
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
