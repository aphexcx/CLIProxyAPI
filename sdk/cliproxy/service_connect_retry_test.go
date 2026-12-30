package cliproxy

import (
	"context"
	"net"
	"net/http"
	"syscall"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type connectRetryRoundTripper func(*http.Request) (*http.Response, error)

func (f connectRetryRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// A reloaded config reaches the executor of a running service: the three connect
// settings need no restart.
func TestConnectRetrySettingsFollowAConfigReload(t *testing.T) {
	number := func(n int) *int { return &n }
	service := &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil), pluginHost: pluginhost.New()}
	auth, errRegister := service.coreManager.Register(t.Context(), &coreauth.Auth{
		ID: "connect-retry-reload", Provider: "claude", Status: coreauth.StatusActive,
		Attributes: map[string]string{"api_key": "sk-ant-api-connect-retry"},
	})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	// A config reload publishes the credential's models in the global registry.
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
	for _, tt := range []struct {
		cfg   *config.Config
		sends int
	}{
		{cfg: &config.Config{ConnectPauseMS: number(1)}, sends: 2},
		{cfg: &config.Config{ConnectTries: number(0)}, sends: 1},
		{cfg: &config.Config{ConnectTries: number(3), ConnectPauseMS: number(1)}, sends: 4},
	} {
		if !service.applyConfigUpdateWithAuthSynthesis(t.Context(), tt.cfg, false) {
			t.Fatal("config was not applied")
		}
		executor, ok := service.coreManager.Executor("claude")
		if !ok {
			t.Fatal("no claude executor")
		}
		sends := 0
		ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(connectRetryRoundTripper(func(*http.Request) (*http.Response, error) {
			sends++
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
		})))
		_, errExecute := executor.Execute(ctx, auth, cliproxyexecutor.Request{
			Model: "claude-opus-5", Payload: []byte(`{"model":"claude-opus-5","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, ResponseFormat: sdktranslator.FormatClaude})
		if errExecute == nil || sends != tt.sends {
			t.Fatalf("%+v: %d sends, error %v, want %d", tt.cfg.EffectiveConnectRetry(), sends, errExecute, tt.sends)
		}
	}
}
