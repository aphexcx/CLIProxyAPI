package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// Execute performs a non-streaming execution using the configured selector and executor.
// It supports multiple providers for the same model and round-robins the starting provider per model.
// A client key's policy (access.api-key-policies) limits the credentials it may reach.
func (m *Manager) Execute(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	ctx = m.withClientKeyGate(ctx, providers, authSelectionModelFromOptions(opts, req.Model))
	resp, err := m.executeUngated(ctx, providers, req, opts)
	return resp, clientKeyCapErrorFor(ctx, err)
}

// ExecuteCount performs a token-count execution under the same client-key policy as Execute.
func (m *Manager) ExecuteCount(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	ctx = m.withClientKeyGate(ctx, providers, authSelectionModelFromOptions(opts, req.Model))
	resp, err := m.executeCountUngated(ctx, providers, req, opts)
	return resp, clientKeyCapErrorFor(ctx, err)
}

// ExecuteStream performs a streaming execution under the same client-key policy as Execute.
func (m *Manager) ExecuteStream(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	ctx = m.withClientKeyGate(ctx, providers, authSelectionModelFromOptions(opts, req.Model))
	result, err := m.executeStreamUngated(ctx, providers, req, opts)
	return result, clientKeyCapErrorFor(ctx, err)
}

type clientKeyGateContextKey struct{}

type clientKeyAccountingModelContextKey struct{}

// clientKeyGate applies one request's client-key policy to every candidate
// credential: a group the key may not use is never a candidate, and neither is
// a group on which the key has reached its monthly cap.
type clientKeyGate struct {
	manager *Manager
	keyID   string
	policy  internalconfig.APIKeyPolicy
	// model is the request's accounting model: the one its token caps are
	// checked against and the one the meter charges.
	model string
	// routeModel and providers are what the request asked for, so a cap
	// refusal counts only for a credential that could otherwise serve it.
	routeModel string
	providers  []string
	now        time.Time

	mu      sync.Mutex
	reached map[string]bool
	// capped holds the IDs of credentials left out only for a reached cap.
	capped map[string]struct{}
}

// clientKeyAccountingModel is the name a client key's use of a model is
// counted under: the model the request was admitted for, without its
// thinking suffix, in lower case.
func clientKeyAccountingModel(model string) string {
	return strings.ToLower(canonicalModelKey(model))
}

// withClientKeyGate admits a request's client key: it records the request's
// accounting model for the meter and installs the key's policy, if it has
// one. Every credential selector calls it, so each one meets the policy; the
// first call for a request wins.
func (m *Manager) withClientKeyGate(ctx context.Context, providers []string, model string) context.Context {
	if m == nil || ctx == nil {
		return ctx
	}
	if _, already := ctx.Value(clientKeyGateContextKey{}).(*clientKeyGate); already {
		return ctx
	}
	key := strings.TrimSpace(coreusage.APIKeyFromContext(ctx))
	if key == "" {
		return ctx
	}
	accounting, admitted := ctx.Value(clientKeyAccountingModelContextKey{}).(string)
	if !admitted {
		accounting = clientKeyAccountingModel(model)
		ctx = context.WithValue(ctx, clientKeyAccountingModelContextKey{}, accounting)
	}
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	if cfg == nil {
		return ctx
	}
	policy, ok := cfg.APIKeyPolicyFor(key)
	if !ok || (len(policy.AllowedGroups) == 0 && len(policy.MonthlyCaps) == 0) {
		return ctx
	}
	gate := &clientKeyGate{manager: m, keyID: ClientKeyID(key), policy: policy, model: accounting,
		routeModel: strings.TrimSpace(model), providers: providers, now: m.clientKeys.clock(),
		reached: make(map[string]bool), capped: make(map[string]struct{})}
	return context.WithValue(ctx, clientKeyGateContextKey{}, gate)
}

// clientKeyAccountingModelFromContext returns the accounting model the
// request was admitted for, if it was.
func clientKeyAccountingModelFromContext(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	model, ok := ctx.Value(clientKeyAccountingModelContextKey{}).(string)
	return model, ok
}

func clientKeyGateFromContext(ctx context.Context) *clientKeyGate {
	if ctx == nil {
		return nil
	}
	gate, _ := ctx.Value(clientKeyGateContextKey{}).(*clientKeyGate)
	return gate
}

func (g *clientKeyGate) allows(auth *Auth) bool {
	if g == nil {
		return true
	}
	group := CredentialGroup(auth)
	if !g.policy.AllowsGroup(group) {
		return false
	}
	limit, capped := g.policy.CapFor(group)
	if !capped || !g.capReached(group, limit) {
		return true
	}
	if auth.ID != "" {
		g.mu.Lock()
		g.capped[auth.ID] = struct{}{}
		g.mu.Unlock()
	}
	return false
}

func (g *clientKeyGate) capReached(group string, limit internalconfig.MonthlyCap) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if reached, seen := g.reached[group]; seen {
		return reached
	}
	meter := &g.manager.clientKeys
	reached := false
	if limit.USD > 0 && meter.monthToDate(g.keyID, group, "", g.now).CostUSD >= limit.USD {
		reached = true
	}
	if tokens := limit.TokenCapFor(g.model); g.model != "" && tokens > 0 && meter.monthToDate(g.keyID, group, g.model, g.now).Tokens() >= tokens {
		reached = true
	}
	g.reached[group] = reached
	return reached
}

// clientKeyCapErrorFor answers 429 "monthly cap reached" when nothing could
// serve the request because the key's cap left out the groups that could.
func clientKeyCapErrorFor(ctx context.Context, err error) error {
	gate := clientKeyGateFromContext(ctx)
	if err == nil || gate == nil {
		return err
	}
	var authErr *Error
	if !errors.As(err, &authErr) || authErr == nil {
		return err
	}
	switch authErr.Code {
	case "auth_not_found", "auth_unavailable":
		if gate.cappedCouldServe() {
			return newClientKeyCapError(gate.now)
		}
	}
	return err
}

// cappedCouldServe reports whether a credential left out for its cap could
// otherwise have served the request: it is enabled, its provider was asked
// for and has an executor, and it serves the requested model.
func (g *clientKeyGate) cappedCouldServe() bool {
	g.mu.Lock()
	ids := make([]string, 0, len(g.capped))
	for id := range g.capped {
		ids = append(ids, id)
	}
	g.mu.Unlock()
	if len(ids) == 0 {
		return false
	}
	providerSet := make(map[string]struct{}, len(g.providers))
	for _, provider := range g.providers {
		if key := canonicalSchedulingProvider(provider); key != "" {
			providerSet[key] = struct{}{}
		}
	}
	m := g.manager
	registryRef := registry.GetGlobalRegistry()
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, id := range ids {
		auth := m.auths[id]
		if isAuthDisabled(auth) {
			continue
		}
		providerKey := canonicalSchedulingProvider(executorKeyFromAuth(auth))
		if _, asked := providerSet[providerKey]; len(providerSet) > 0 && !asked {
			continue
		}
		if _, ok := m.executorLocked(providerKey); !ok {
			continue
		}
		if g.routeModel != "" && !m.authSupportsRouteModel(registryRef, auth, g.routeModel) {
			continue
		}
		return true
	}
	return false
}

// ClientKeyCapError answers a client key that has reached its monthly cap.
// Its 429 and Retry-After tell a calling hub to treat it as a credential
// failure until the month turns.
type ClientKeyCapError struct {
	// ResetsAt is the start of the next UTC month.
	ResetsAt time.Time
	now      time.Time
}

func newClientKeyCapError(now time.Time) *ClientKeyCapError {
	now = now.UTC()
	return &ClientKeyCapError{ResetsAt: time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, time.UTC), now: now}
}

func (e *ClientKeyCapError) Error() string {
	return fmt.Sprintf("monthly cap reached; resets at %s", e.ResetsAt.Format(time.RFC3339))
}

// StatusCode answers 429.
func (e *ClientKeyCapError) StatusCode() int { return http.StatusTooManyRequests }

// RetryAfter is the time left until the month turns.
func (e *ClientKeyCapError) RetryAfter() *time.Duration {
	wait := e.ResetsAt.Sub(e.now)
	return &wait
}

// SafeResponseHeaders carries Retry-After to the caller.
func (e *ClientKeyCapError) SafeResponseHeaders() http.Header {
	return safeRetryAfterHeader(e.ResetsAt.Sub(e.now))
}
