package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"syscall"
	"testing"

	"github.com/google/uuid"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// connectRefusalExecutor answers each attempt of a call with the next error of
// answers; nil is a success, and the last entry repeats.
type connectRefusalExecutor struct {
	provider string
	answers  []error
	calls    []string
}

func (e *connectRefusalExecutor) Identifier() string { return e.provider }

func (e *connectRefusalExecutor) next(ctx context.Context, auth *Auth) error {
	cliproxyexecutor.MarkUpstreamAttempt(ctx)
	e.calls = append(e.calls, auth.ID)
	return e.answers[min(len(e.calls), len(e.answers))-1]
}

func (e *connectRefusalExecutor) Execute(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{Payload: []byte("{}")}, e.next(ctx, auth)
}

func (e *connectRefusalExecutor) CountTokens(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{Payload: []byte("{}")}, e.next(ctx, auth)
}

func (e *connectRefusalExecutor) ExecuteStream(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	if errNext := e.next(ctx, auth); errNext != nil {
		return nil, errNext
	}
	chunks := make(chan cliproxyexecutor.StreamChunk, 1)
	chunks <- cliproxyexecutor.StreamChunk{Payload: []byte("{}")}
	close(chunks)
	return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
}

func (*connectRefusalExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (*connectRefusalExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

var connectRefusalCallKinds = map[string]func(*Manager, string, string) error{
	"execute": func(m *Manager, provider, model string) error {
		_, errExecute := m.Execute(context.Background(), []string{provider}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
		return errExecute
	},
	"count": func(m *Manager, provider, model string) error {
		_, errCount := m.ExecuteCount(context.Background(), []string{provider}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
		return errCount
	},
	"stream": func(m *Manager, provider, model string) error {
		result, errStream := m.ExecuteStream(context.Background(), []string{provider}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
		if errStream != nil {
			return errStream
		}
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				return chunk.Err
			}
		}
		return nil
	},
}

func TestSpentConnectRefusalBoundsTheWalk(t *testing.T) {
	spent := cliproxyexecutor.NewConnectRefusalSpentError(dialRefusedError())
	overloaded := &Error{HTTPStatus: http.StatusInternalServerError, Message: "upstream fault"}
	limited := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "limited"}
	for _, tt := range []struct {
		name    string
		seats   int
		rounds  int // further rounds; zero means one
		answers []error
		calls   int
		wantErr error
	}{
		{name: "the line refuses every credential", seats: 6, answers: []error{spent}, calls: 3, wantErr: syscall.ECONNREFUSED},
		{name: "one credential, no further round", seats: 1, answers: []error{spent}, calls: 1, wantErr: syscall.ECONNREFUSED},
		{name: "the third credential answers", seats: 6, answers: []error{spent, spent, nil}, calls: 3},
		{name: "other faults between do not count", seats: 6, answers: []error{limited, spent, overloaded, spent, overloaded, spent}, calls: 6, wantErr: syscall.ECONNREFUSED},
		{name: "another fault last starts a further round", seats: 2, answers: []error{spent, overloaded, nil}, calls: 3},
		{name: "the bound holds over further rounds", seats: 2, rounds: 2, answers: []error{spent, overloaded, spent, overloaded, spent}, calls: 5, wantErr: syscall.ECONNREFUSED},
		{name: "a refused connect that was not paused walks as before", seats: 6, answers: []error{dialRefusedError()}, calls: 12, wantErr: syscall.ECONNREFUSED},
		{name: "another fault walks as before", seats: 6, answers: []error{overloaded}, calls: 12, wantErr: overloaded},
	} {
		for kind, call := range connectRefusalCallKinds {
			t.Run(tt.name+"/"+kind, func(t *testing.T) {
				provider, model := "connect-refusal-"+uuid.NewString(), "model-"+uuid.NewString()
				executor := &connectRefusalExecutor{provider: provider, answers: tt.answers}
				manager := NewManager(nil, nil, nil)
				manager.RegisterExecutor(executor)
				limits := make(map[string]int, tt.seats)
				for i := range tt.seats {
					limits[fmt.Sprintf("%s-%d", provider, i)] = max(tt.rounds, 1)
				}
				registerRetryRoundLocalAuths(t, manager, provider, model, limits)

				errCall := call(manager, provider, model)
				if len(executor.calls) != tt.calls {
					t.Fatalf("%d attempts on %v, want %d", len(executor.calls), executor.calls, tt.calls)
				}
				if tt.wantErr == nil && errCall != nil || tt.wantErr != nil && !errors.Is(errCall, tt.wantErr) {
					t.Fatalf("error = %v, want %v", errCall, tt.wantErr)
				}
				if first := executor.calls[:min(tt.calls, tt.seats)]; len(slices.Compact(slices.Sorted(slices.Values(first)))) != len(first) {
					t.Fatalf("a credential was asked twice in one round: %v", executor.calls)
				}
			})
		}
	}
}

func TestSpentConnectRefusalBoundsTheHomeWalk(t *testing.T) {
	for kind, call := range connectRefusalCallKinds {
		t.Run(kind, func(t *testing.T) {
			retry := 3
			dispatcher := &retryContractHomeDispatcher{authIDs: []string{"home-a", "home-b", "home-c", "home-d", "home-e"}, requestRetry: &retry}
			executor := &retryContractHomeExecutor{failAll: true, failure: cliproxyexecutor.NewConnectRefusalSpentError(dialRefusedError())}
			manager := NewManager(nil, nil, nil)
			manager.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
			manager.SetRetryConfig(3, 0, 0)
			manager.PublishHomeDispatch(dispatcher, executionregistry.New(), 1)
			manager.RegisterExecutor(executor)

			errCall := call(manager, "home-retry-contract", "gpt")
			if !errors.Is(errCall, syscall.ECONNREFUSED) || !slices.Equal(executor.calls, []string{"home-a", "home-b", "home-c"}) {
				t.Fatalf("attempts on %v, error %v, want three credentials and the refused connect", executor.calls, errCall)
			}
		})
	}
}
