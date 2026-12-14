package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// Every selector that picks a credential for a client key meets the key's
// allowed groups, not only Execute, ExecuteCount and ExecuteStream.
func TestDirectSelectorsKeepAClientKeyOutOfAGroupItMayNotUse(t *testing.T) {
	cfg := &config.Config{}
	cfg.APIKeyPolicies = map[string]config.APIKeyPolicy{"box-claude-only": {Label: "box-claude-only", AllowedGroups: []string{"claude-oauth"}}}
	newHub := func(t *testing.T) *Manager {
		t.Helper()
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		m.SetConfig(cfg)
		m.executors["codex"] = schedulerTestExecutor{}
		for _, candidate := range []*Auth{
			{ID: "gate-codex-oauth", Provider: "codex", Metadata: map[string]any{"access_token": "test-token"}},
			{ID: "gate-codex-alpha-key", Provider: "codex", Attributes: map[string]string{AttributeAPIKey: "alpha", AttributeCodexAlphaSearch: "true"}},
		} {
			if _, errRegister := m.Register(context.Background(), candidate); errRegister != nil {
				t.Fatalf("Register(%s): %v", candidate.ID, errRegister)
			}
		}
		return m
	}
	selectors := []struct {
		name   string
		selec  func(m *Manager, ctx context.Context) (*Auth, error)
		reason string
	}{
		{name: "alpha search (SelectAuthWithCredentialPolicy)", selec: func(m *Manager, ctx context.Context) (*Auth, error) {
			return m.SelectAuthWithCredentialPolicy(ctx, "codex", "", CredentialPolicyCodexAlphaSearchV1, cliproxyexecutor.Options{})
		}},
		{name: "codex live (SelectAuthByKind)", selec: func(m *Manager, ctx context.Context) (*Auth, error) {
			return m.SelectAuthByKind(ctx, "codex", "", AuthKindOAuth, cliproxyexecutor.Options{})
		}},
		{name: "relay (SelectAuthExcluding)", selec: func(m *Manager, ctx context.Context) (*Auth, error) {
			return m.SelectAuthExcluding(ctx, "codex", "", cliproxyexecutor.Options{}, nil)
		}},
	}
	for _, selector := range selectors {
		t.Run(selector.name, func(t *testing.T) {
			m := newHub(t)
			selected, errSelect := selector.selec(m, usage.WithAPIKey(context.Background(), "box-claude-only"))
			if selected != nil {
				t.Fatalf("a key allowed only claude-oauth was given %s (group %s)", selected.ID, CredentialGroup(selected))
			}
			var authErr *Error
			if !errors.As(errSelect, &authErr) || authErr.Code != "auth_not_found" {
				t.Fatalf("error = %#v, want auth_not_found", errSelect)
			}
			open, errOpen := selector.selec(m, usage.WithAPIKey(context.Background(), "key-without-policy"))
			if errOpen != nil || open == nil {
				t.Fatalf("a key without a policy: %v, %v; want today's behavior (a codex credential)", open, errOpen)
			}
		})
	}
}

// A group left out for its cap answers "monthly cap reached" only when it
// could otherwise have served the request.
func TestCapOfAGroupThatCannotServeTheModelNeverAnswersMonthlyCapReached(t *testing.T) {
	const modelX, modelY = "claude-gate-model-x", "claude-gate-model-y"
	newHub := func(t *testing.T, key string, policy config.APIKeyPolicy, disableB bool) *Manager {
		t.Helper()
		cfg := &config.Config{}
		cfg.APIKeyPolicies = map[string]config.APIKeyPolicy{key: policy}
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		m.SetConfig(cfg)
		m.RegisterExecutor(&mockCustomErrorExecutor{identifier: "claude"})
		for _, cred := range []struct {
			id, group, model string
			disabled         bool
		}{{"gate-group-a", "group-a", modelX, false}, {"gate-group-b", "group-b", modelY, disableB}} {
			auth := &Auth{ID: cred.id, Provider: "claude", Status: StatusActive, Disabled: cred.disabled,
				Attributes: map[string]string{"api_key": "upstream-key", CredentialGroupAttribute: cred.group}}
			if cred.disabled {
				auth.Status = StatusDisabled
			}
			if _, errRegister := m.Register(context.Background(), auth); errRegister != nil {
				t.Fatal(errRegister)
			}
			registry.GetGlobalRegistry().RegisterClient(cred.id, "claude", []*registry.ModelInfo{{ID: cred.model}})
			id := cred.id
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
		}
		// Group A has spent its month: $2 of a $1 cap.
		m.clientKeys.record(ClientKeyID(key), policy.Label, "group-a", modelX, ClientKeyUsage{Requests: 1, CostUSD: 2, CostReports: 1}, time.Now())
		return m
	}
	capA := map[string]config.MonthlyCap{"group-a": {USD: 1}}
	cases := []struct {
		name     string
		policy   config.APIKeyPolicy
		disableB bool
		model    string
		wantCap  bool
	}{
		{name: "key allowed only the capped group asks a model only the other group serves",
			policy: config.APIKeyPolicy{Label: "only-a", AllowedGroups: []string{"group-a"}, MonthlyCaps: capA}, model: modelY},
		{name: "the group that serves the model is disabled",
			policy: config.APIKeyPolicy{Label: "both", MonthlyCaps: capA}, disableB: true, model: modelY},
		{name: "the capped group is the one that serves the model",
			policy: config.APIKeyPolicy{Label: "capped", MonthlyCaps: capA}, model: modelX, wantCap: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key := "box-key-" + tc.policy.Label
			m := newHub(t, key, tc.policy, tc.disableB)
			_, errExecute := m.Execute(usage.WithAPIKey(context.Background(), key), []string{"claude"},
				cliproxyexecutor.Request{Model: tc.model, Payload: []byte(`{}`)}, cliproxyexecutor.Options{})
			var capErr *ClientKeyCapError
			if gotCap := errors.As(errExecute, &capErr); gotCap != tc.wantCap {
				t.Fatalf("error = %v (monthly cap: %t), want monthly cap: %t", errExecute, gotCap, tc.wantCap)
			}
			if errExecute == nil {
				t.Fatal("the request was served; nothing here can serve it")
			}
		})
	}
}
