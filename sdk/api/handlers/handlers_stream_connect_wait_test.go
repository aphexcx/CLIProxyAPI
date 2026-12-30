package handlers

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// connectWaitStreamExecutor asks for a pause of five seconds in every attempt and
// records whether the request's budget still had room for it. Its first stream
// ends in an upstream fault before any payload, so the handler restarts it.
type connectWaitStreamExecutor struct {
	failOnceStreamExecutor
	granted []bool
}

func (e *connectWaitStreamExecutor) ExecuteStream(ctx context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	e.granted = append(e.granted, coreexecutor.SpendConnectWait(ctx, 5*time.Second, 8*time.Second))
	chunks := make(chan coreexecutor.StreamChunk, 1)
	if len(e.granted) == 1 {
		chunks <- coreexecutor.StreamChunk{Err: &coreauth.Error{Message: "upstream fault", HTTPStatus: http.StatusInternalServerError}}
	} else {
		chunks <- coreexecutor.StreamChunk{Payload: []byte("ok")}
	}
	close(chunks)
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}

func TestExecuteStreamWithAuthManager_RestartSharesConnectWaitBudget(t *testing.T) {
	executor := &connectWaitStreamExecutor{}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor)
	auth := &coreauth.Auth{ID: "connect-wait-restart", Provider: "codex", Status: coreauth.StatusActive, Metadata: map[string]any{"disable_cooling": true}}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatal(errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: "test-model"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{Streaming: sdkconfig.StreamingConfig{BootstrapRetries: 1}}, manager)
	dataChan, _, errChan := handler.ExecuteStreamWithAuthManager(context.Background(), "openai", "test-model", []byte(`{"model":"test-model"}`), "")
	for range dataChan {
	}
	for msg := range errChan {
		if msg != nil {
			t.Fatalf("unexpected error: %+v", msg)
		}
	}
	if len(executor.granted) != 2 || !executor.granted[0] || executor.granted[1] {
		t.Fatalf("pauses granted = %v, want the restarted stream to share the first attempt's budget", executor.granted)
	}
}
