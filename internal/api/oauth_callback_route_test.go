package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

// fakeOAuthWaiter stands in for the waiting sign-in's goroutine: like the real
// waiter it takes the callback file the route writes, then records the
// sign-in's outcome. The channel yields the payload it took, or closes empty
// when no file arrived.
func fakeOAuthWaiter(t *testing.T, authDir, provider, state string, outcome func()) <-chan map[string]string {
	t.Helper()
	got := make(chan map[string]string, 1)
	path := oauthCallbackFilePath(authDir, provider, state)
	go func() {
		defer close(got)
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		guard := time.NewTimer(10 * time.Second)
		defer guard.Stop()
		for {
			if data, errRead := os.ReadFile(path); errRead == nil {
				var payload map[string]string
				if errDecode := json.Unmarshal(data, &payload); errDecode != nil {
					return
				}
				if errRemove := os.Remove(path); errRemove != nil {
					return
				}
				outcome()
				got <- payload
				return
			}
			select {
			case <-guard.C:
				return
			case <-ticker.C:
			}
		}
	}()
	return got
}

func oauthCallbackFilePath(authDir, provider, state string) string {
	return filepath.Join(authDir, fmt.Sprintf(".oauth-%s-%s.oauth", provider, state))
}

func captureWarnLogs(t *testing.T) *logtest.Hook {
	t.Helper()
	logger := log.StandardLogger()
	previousHooks := logger.ReplaceHooks(make(log.LevelHooks))
	previousLevel := logger.GetLevel()
	hook := logtest.NewLocal(logger)
	logger.SetLevel(log.InfoLevel)
	t.Cleanup(func() { logger.ReplaceHooks(previousHooks); logger.SetLevel(previousLevel) })
	return hook
}

// A browser sign-in callback shows the success page only for a sign-in that
// was waiting and is now saved. Every other link gets a plain failure page
// with a non-200 status that says the sign-in did NOT complete and why.
func TestOAuthBrowserCallbackRoutesTellTheTruth(t *testing.T) {
	type row struct {
		name string
		// setup registers sessions and returns the query to send and the
		// state of the waiting sign-in it may touch ("" for none).
		setup      func(provider, state, code string) (url.Values, string)
		waiter     func(state string) func()
		wantStatus int
		wantText   string
		wantFailed bool
		// wantPending: the waiting sign-in is left untouched.
		wantPending bool
		// wantPayload: the field the waiter must have received, as today.
		wantPayload map[string]string
	}
	register := func(provider, state string) {
		management.RegisterOAuthSession(state, provider)
		t.Cleanup(func() { management.CompleteOAuthSession(state) })
	}
	rows := []row{
		{
			name: "unknown state",
			setup: func(provider, state, code string) (url.Values, string) {
				return url.Values{"state": {state}, "code": {code}}, ""
			},
			wantStatus: http.StatusNotFound,
			wantText:   "No sign-in is waiting for this link",
			wantFailed: true,
		},
		{
			name: "used state",
			setup: func(provider, state, code string) (url.Values, string) {
				register(provider, state)
				management.CompleteOAuthSession(state)
				return url.Values{"state": {state}, "code": {code}}, ""
			},
			wantStatus: http.StatusConflict,
			wantText:   "already used or has expired",
			wantFailed: true,
		},
		{
			name: "timed out state",
			setup: func(provider, state, code string) (url.Values, string) {
				register(provider, state)
				management.SetOAuthSessionError(state, "Timeout waiting for OAuth callback")
				return url.Values{"state": {state}, "code": {code}}, ""
			},
			wantStatus: http.StatusConflict,
			wantText:   "already used or has expired",
			wantFailed: true,
		},
		{
			name: "failed state",
			setup: func(provider, state, code string) (url.Values, string) {
				register(provider, state)
				management.SetOAuthSessionError(state, "Failed to exchange authorization code for tokens")
				return url.Values{"state": {state}, "code": {code}}, ""
			},
			wantStatus: http.StatusConflict,
			wantText:   "already used or has expired",
			wantFailed: true,
		},
		{
			name: "missing state",
			setup: func(provider, state, code string) (url.Values, string) {
				register(provider, state)
				return url.Values{"code": {code}}, state
			},
			wantStatus:  http.StatusBadRequest,
			wantText:    "carries no sign-in state",
			wantFailed:  true,
			wantPending: true,
		},
		{
			name: "state with stray suffix",
			setup: func(provider, state, code string) (url.Values, string) {
				register(provider, state)
				return url.Values{"state": {state + "|Open"}, "code": {code}}, state
			},
			wantStatus:  http.StatusBadRequest,
			wantText:    "sign-in state is not valid",
			wantFailed:  true,
			wantPending: true,
		},
		{
			name: "provider refused",
			setup: func(provider, state, code string) (url.Values, string) {
				register(provider, state)
				return url.Values{"state": {state}, "error": {"access_denied"}}, ""
			},
			waiter: func(state string) func() {
				return func() { management.SetOAuthSessionError(state, "Bad request") }
			},
			wantStatus:  http.StatusBadRequest,
			wantText:    "access was denied",
			wantFailed:  true,
			wantPayload: map[string]string{"error": "access_denied"},
		},
		{
			name: "waiting sign-in with a code",
			setup: func(provider, state, code string) (url.Values, string) {
				register(provider, state)
				return url.Values{"state": {state}, "code": {code}}, ""
			},
			waiter: func(state string) func() {
				return func() { management.CompleteOAuthSession(state) }
			},
			wantStatus:  http.StatusOK,
			wantText:    "Authentication successful!",
			wantPayload: map[string]string{"code": "fixture-code"},
		},
	}
	server := newTestServer(t)
	hook := captureWarnLogs(t)
	for _, provider := range []string{"anthropic", "codex", "antigravity"} {
		for _, tc := range rows {
			t.Run(provider+"/"+tc.name, func(t *testing.T) {
				hook.Reset()
				state := "route-" + provider + "-" + strings.ReplaceAll(tc.name, " ", "-")
				const code = "fixture-code"
				query, waiting := tc.setup(provider, state, code)
				var got <-chan map[string]string
				if tc.waiter != nil {
					got = fakeOAuthWaiter(t, server.cfg.AuthDir, provider, state, tc.waiter(state))
				}
				rec := httptest.NewRecorder()
				server.engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+provider+"/callback?"+query.Encode(), nil))
				body := rec.Body.String()
				if rec.Code != tc.wantStatus {
					t.Fatalf("status=%d want=%d body=%s", rec.Code, tc.wantStatus, body)
				}
				if contentType := rec.Header().Get("Content-Type"); !strings.HasPrefix(contentType, "text/html") {
					t.Fatalf("content type %q", contentType)
				}
				if rec.Header().Get("Cache-Control") != "no-store" {
					t.Fatal("callback page is cacheable")
				}
				if !strings.Contains(body, tc.wantText) {
					t.Fatalf("body lacks %q: %s", tc.wantText, body)
				}
				if tc.wantFailed {
					for _, want := range []string{"did NOT complete", "seats page", "ask your mayor"} {
						if !strings.Contains(body, want) {
							t.Fatalf("failure page lacks %q: %s", want, body)
						}
					}
					if strings.Contains(strings.ToLower(body), "successful") {
						t.Fatalf("failure page says successful: %s", body)
					}
					if strings.Contains(body, "window.close") {
						t.Fatalf("failure page closes itself: %s", body)
					}
					for _, value := range []string{state, code, "access_denied"} {
						if strings.Contains(body, value) {
							t.Fatalf("failure page echoes a query value %q: %s", value, body)
						}
					}
					warned := false
					for _, entry := range hook.AllEntries() {
						if entry.Level == log.WarnLevel && entry.Data["provider"] == provider && entry.Data["reason"] != nil {
							warned = true
						}
						line, errLine := entry.String()
						if errLine != nil {
							t.Fatal(errLine)
						}
						if strings.Contains(line, state) || strings.Contains(line, code) {
							t.Fatalf("log line carries the state or the code: %s", line)
						}
					}
					if !warned {
						t.Fatalf("refusal not logged at warn with provider and reason: %+v", hook.AllEntries())
					}
				}
				if waiting != "" {
					if !management.IsOAuthSessionPending(waiting, provider) {
						t.Fatal("waiting sign-in was touched")
					}
					if _, errStat := os.Stat(oauthCallbackFilePath(server.cfg.AuthDir, provider, waiting)); !os.IsNotExist(errStat) {
						t.Fatalf("callback file written for the waiting sign-in: %v", errStat)
					}
				}
				if tc.wantPayload != nil {
					payload, ok := <-got
					if !ok {
						t.Fatal("the waiting sign-in received nothing")
					}
					for key, want := range tc.wantPayload {
						if payload[key] != want {
							t.Fatalf("waiter payload %s=%q want %q (%v)", key, payload[key], want, payload)
						}
					}
				} else if _, errStat := os.Stat(oauthCallbackFilePath(server.cfg.AuthDir, provider, state)); !os.IsNotExist(errStat) {
					t.Fatalf("callback file written for a refused link: %v", errStat)
				}
			})
		}
	}
}

// The route hands the code over before the exchange, so it waits a bounded
// time for the waiting sign-in's outcome: a failure after the hand-over gets
// the failure page, and a sign-in still finishing when the wait ends gets a
// plain "still finishing" page. Neither says "successful".
func TestOAuthBrowserCallbackWaitsForTheSeat(t *testing.T) {
	server := newTestServer(t)
	captureWarnLogs(t)
	previousWait := oauthCallbackOutcomeWait
	t.Cleanup(func() { oauthCallbackOutcomeWait = previousWait })
	for _, provider := range []string{"anthropic", "codex", "antigravity"} {
		for _, tc := range []struct {
			name       string
			wait       time.Duration
			outcome    func(state string)
			wantStatus int
			wantText   string
			wantFailed bool
		}{
			{
				name: "exchange failed",
				wait: time.Minute,
				outcome: func(state string) {
					management.SetOAuthSessionError(state, "Failed to exchange authorization code for tokens")
				},
				wantStatus: http.StatusConflict,
				wantText:   "could not finish it",
				wantFailed: true,
			},
			{
				name:       "cancelled",
				wait:       time.Minute,
				outcome:    func(state string) { management.CancelOAuthSession(state) },
				wantStatus: http.StatusConflict,
				wantText:   "cancelled or expired",
				wantFailed: true,
			},
			{
				name:       "still finishing",
				wait:       50 * time.Millisecond,
				outcome:    func(string) {},
				wantStatus: http.StatusAccepted,
				wantText:   "The seats page shows when the seat is in.",
			},
		} {
			t.Run(provider+"/"+tc.name, func(t *testing.T) {
				oauthCallbackOutcomeWait = tc.wait
				state := "wait-" + provider + "-" + strings.ReplaceAll(tc.name, " ", "-")
				management.RegisterOAuthSession(state, provider)
				t.Cleanup(func() { management.CompleteOAuthSession(state) })
				got := fakeOAuthWaiter(t, server.cfg.AuthDir, provider, state, func() { tc.outcome(state) })
				query := url.Values{"state": {state}, "code": {"fixture-code"}}
				rec := httptest.NewRecorder()
				server.engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+provider+"/callback?"+query.Encode(), nil))
				body := rec.Body.String()
				if rec.Code != tc.wantStatus {
					t.Fatalf("status=%d want=%d body=%s", rec.Code, tc.wantStatus, body)
				}
				if !strings.Contains(body, tc.wantText) {
					t.Fatalf("body lacks %q: %s", tc.wantText, body)
				}
				if strings.Contains(strings.ToLower(body), "successful") {
					t.Fatalf("page says successful for a sign-in that is not saved: %s", body)
				}
				if tc.wantFailed != strings.Contains(body, "did NOT complete") {
					t.Fatalf("failure page=%v: %s", tc.wantFailed, body)
				}
				if payload, ok := <-got; !ok || payload["code"] != "fixture-code" {
					t.Fatalf("the code did not reach the waiting sign-in: %v", payload)
				}
			})
		}
	}
}

// A browser that leaves while the route waits ends the wait at once.
func TestOAuthBrowserCallbackStopsWaitingWhenTheBrowserLeaves(t *testing.T) {
	server := newTestServer(t)
	previousWait := oauthCallbackOutcomeWait
	oauthCallbackOutcomeWait = time.Hour
	t.Cleanup(func() { oauthCallbackOutcomeWait = previousWait })
	const state = "wait-anthropic-browser-left"
	management.RegisterOAuthSession(state, "anthropic")
	t.Cleanup(func() { management.CompleteOAuthSession(state) })
	ctx, cancel := context.WithCancel(context.Background())
	got := fakeOAuthWaiter(t, server.cfg.AuthDir, "anthropic", state, cancel)
	req := httptest.NewRequest(http.MethodGet, "/anthropic/callback?state="+state+"&code=fixture-code", nil).WithContext(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		server.engine.ServeHTTP(httptest.NewRecorder(), req)
	}()
	guard := time.NewTimer(10 * time.Second)
	defer guard.Stop()
	select {
	case <-done:
	case <-guard.C:
		t.Fatal("the route kept waiting after the browser left")
	}
	if payload, ok := <-got; !ok || payload["code"] != "fixture-code" {
		t.Fatalf("the code did not reach the waiting sign-in: %v", payload)
	}
}
