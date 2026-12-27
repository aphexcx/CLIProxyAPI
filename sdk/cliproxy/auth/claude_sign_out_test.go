package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	baseauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const (
	signOutAuthID = "claude-a.json"
	signOutModel  = "claude-haiku-5-5"
	signOutOther  = "claude-opus-5-6"
)

var (
	errGrantNotFound = errors.New(`token refresh failed with status 400: {"error": "invalid_grant", "error_description": "Refresh token not found or invalid"}`)
	errGrantExpired  = errors.New(`token refresh failed with status 400: {"error": "invalid_grant", "error_description": "Refresh token expired"}`)
	errUsageRefused  = &Error{HTTPStatus: http.StatusUnauthorized, Message: "OAuth access token has been revoked."}
)

// signOutClaude stands in for Claude. A nil answer accepts the token it is asked about.
type signOutClaude struct {
	*unauthorizedRefreshExecutor
	usageAnswer func(accessToken string) error
	renewAnswer func(refreshToken string) error
	usageReads  int
	renewals    int
	renewalTime time.Duration // how long Claude takes to answer a renewal
}

func (c *signOutClaude) PollQuota(_ context.Context, auth *Auth) (map[string]QuotaWindow, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.usageReads++
	if c.usageAnswer != nil {
		if errUsage := c.usageAnswer(authAccessToken(auth)); errUsage != nil {
			return nil, errUsage
		}
	}
	return map[string]QuotaWindow{}, nil
}

func (c *signOutClaude) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	c.mu.Lock()
	wait := c.renewalTime
	c.mu.Unlock()
	time.Sleep(wait)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.renewals++
	if c.renewAnswer != nil {
		if errRenew := c.renewAnswer(authRefreshToken(auth)); errRenew != nil {
			return nil, errRenew
		}
	}
	auth.Metadata["access_token"] = fmt.Sprintf("renewed-%d-at", c.renewals)
	auth.Metadata["refresh_token"] = fmt.Sprintf("renewed-%d-rt", c.renewals)
	auth.Metadata["expired"] = time.Now().Add(8 * time.Hour).Format(time.RFC3339)
	return auth, nil
}

// signOut makes Claude refuse everything that belongs to one sign-in.
func (c *signOutClaude) signOut(token string, renewal error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tokenInvalid = map[string]struct{}{token + "-at": {}}
	c.usageAnswer = func(accessToken string) error {
		if accessToken == token+"-at" {
			return errUsageRefused
		}
		return nil
	}
	c.renewAnswer = func(refreshToken string) error {
		if refreshToken == token+"-rt" {
			return renewal
		}
		return nil
	}
}

func (c *signOutClaude) counts() (usageReads, renewals int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.usageReads, c.renewals
}

type signOutHub struct {
	*Manager
	t      *testing.T
	claude *signOutClaude
	path   string
}

// newSignOutHub runs a hub as a box does: one account signed in for eight hours,
// a usage check every five minutes and the background renewal loop.
func newSignOutHub(t *testing.T) *signOutHub {
	t.Helper()
	m := NewManager(nil, nil, nil)
	cfg := &config.Config{}
	cfg.Claude.Quota.Enabled = true
	cfg.Claude.Quota.PollInterval = "5m"
	m.SetConfig(cfg)
	hub := &signOutHub{Manager: m, t: t, claude: &signOutClaude{unauthorizedRefreshExecutor: &unauthorizedRefreshExecutor{id: "claude"}}, path: filepath.Join(t.TempDir(), signOutAuthID)}
	m.RegisterExecutor(hub.claude)
	if _, errRegister := m.Register(WithSkipPersist(context.Background()), reloginSnapshot(t, hub.path, "first", time.Now().Add(8*time.Hour))); errRegister != nil {
		t.Fatal(errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(signOutAuthID, "claude", []*registry.ModelInfo{{ID: signOutModel}, {ID: signOutOther}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(signOutAuthID) })
	m.StartAutoRefresh(context.Background(), 0)
	t.Cleanup(m.StopAutoRefresh)
	m.StartQuotaPolling(context.Background())
	t.Cleanup(m.StopQuotaPolling)
	hub.pass(time.Second)
	return hub
}

func (h *signOutHub) pass(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

func (h *signOutHub) account() *Auth {
	h.t.Helper()
	account, ok := h.GetByID(signOutAuthID)
	if !ok {
		h.t.Fatal("the account is gone")
	}
	return account
}

func (h *signOutHub) signInAgain(token string) {
	h.t.Helper()
	if _, errUpdate := h.Update(WithSkipPersist(context.Background()), reloginSnapshot(h.t, h.path, token, time.Now().Add(8*time.Hour))); errUpdate != nil {
		h.t.Fatal(errUpdate)
	}
}

func (h *signOutHub) call(model string) error {
	_, errCall := h.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
	return errCall
}

// neverMarked fails when the account asks for a sign-in at any second of d.
func (h *signOutHub) neverMarked(d time.Duration) {
	h.t.Helper()
	for end := time.Now().Add(d); time.Now().Before(end); {
		h.pass(time.Second)
		if h.account().RequiresSignIn {
			h.t.Fatal("the account asks for a sign-in although its sign-in is good")
		}
	}
}

func (h *signOutHub) wantHealthy() {
	h.t.Helper()
	account := h.account()
	if account.RequiresSignIn || account.Unavailable || account.Status != StatusActive || account.RefreshError != nil {
		h.t.Fatalf("account is not healthy: requires_sign_in=%v unavailable=%v status=%s refresh_error=%+v", account.RequiresSignIn, account.Unavailable, account.Status, account.RefreshError)
	}
	if errCall := h.call(signOutModel); errCall != nil {
		h.t.Fatalf("a call on a healthy account failed: %v", errCall)
	}
}

func TestClaudeSignOutIsFoundByTheUsageCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := newSignOutHub(t)
		if reads, renewals := hub.claude.counts(); reads != 1 || renewals != 0 {
			t.Fatalf("after the start: %d usage checks and %d renewals, want 1 and 0", reads, renewals)
		}
		hub.claude.signOut("first", errGrantNotFound)
		signedOut := time.Now()

		hub.pass(5*time.Minute + 10*time.Second)
		if reads, renewals := hub.claude.counts(); reads != 2 || renewals != 0 {
			t.Fatalf("after one refused check: %d usage checks and %d renewals, want 2 and 0", reads, renewals)
		}
		hub.pass(5*time.Minute + 10*time.Second)
		if reads, renewals := hub.claude.counts(); reads != 3 || renewals != 1 {
			t.Fatalf("after the second refused check: %d usage checks and %d renewals, want 3 and 1", reads, renewals)
		}
		if account := hub.account(); account.RequiresSignIn || account.RenewalStateAt(time.Now()) != RenewalStateRetryScheduled {
			t.Fatalf("after one refused renewal: requires_sign_in=%v renewal_state=%s, want false and %s", account.RequiresSignIn, account.RenewalStateAt(time.Now()), RenewalStateRetryScheduled)
		}

		for !hub.account().RequiresSignIn {
			if time.Since(signedOut) > 15*time.Minute {
				t.Fatal("15 minutes after the sign-out the account still does not ask for a sign-in")
			}
			hub.pass(time.Second)
		}
		account := hub.account()
		if account.RenewalStateAt(time.Now()) != RenewalStateSignInRequired || account.Unavailable || account.Status != StatusActive {
			t.Fatalf("marked account: renewal_state=%s unavailable=%v status=%s, want %s on an account that still serves", account.RenewalStateAt(time.Now()), account.Unavailable, account.Status, RenewalStateSignInRequired)
		}
		if authRefreshToken(account) != "first-rt" || authAccessToken(account) != "first-at" {
			t.Fatal("the mark threw the stored sign-in away")
		}

		_, asked := hub.claude.counts()
		hub.pass(2 * time.Hour)
		if _, renewals := hub.claude.counts(); renewals != asked {
			t.Fatalf("a marked account was renewed %d more times", renewals-asked)
		}

		hub.signInAgain("second")
		hub.wantHealthy()
		hub.neverMarked(time.Hour)
	})
}

// The night of 2026-12-27 (UTC): one renewal by hand after the first refused check,
// then one model call ten seconds later.
func TestClaudeSignOutAsMeasured(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := newSignOutHub(t)
		hub.claude.signOut("first", errGrantNotFound)
		hub.pass(5*time.Minute + 10*time.Second)
		if snapshot, _ := hub.ClaudeQuotaCached(signOutAuthID); snapshot.LastStatus != http.StatusUnauthorized {
			t.Fatalf("last_status = %d, want 401", snapshot.LastStatus)
		}

		if _, errRenew := hub.ForceRefreshAuth(context.Background(), signOutAuthID); errRenew == nil {
			t.Fatal("the renewal of a signed-out account succeeded")
		}
		refused := time.Now()
		if account := hub.account(); account.RequiresSignIn || account.RenewalStateAt(time.Now()) != RenewalStateRetryScheduled {
			t.Fatalf("after one refused renewal: requires_sign_in=%v renewal_state=%s", account.RequiresSignIn, account.RenewalStateAt(time.Now()))
		}

		hub.pass(10 * time.Second)
		if errCall := hub.call(signOutModel); errCall == nil {
			t.Fatal("a call with a revoked token succeeded")
		}
		if account := hub.account(); account.Status != StatusError || !account.Unavailable || account.RequiresSignIn {
			t.Fatalf("after the refused call: status=%s unavailable=%v requires_sign_in=%v, want error, true and false", account.Status, account.Unavailable, account.RequiresSignIn)
		}
		served := len(hub.claude.ExecuteCalls())
		hub.claude.mu.Lock()
		hub.claude.renewalTime = 20 * time.Second
		hub.claude.mu.Unlock()

		for !hub.account().RequiresSignIn {
			if time.Since(refused) > 5*time.Minute {
				t.Fatal("5 minutes after the refused renewal the account still does not ask for a sign-in")
			}
			// Nobody may be given the refused account while the hub asks again,
			// also not for a model that Claude has not refused yet.
			if errCall := hub.call(signOutOther); errCall == nil {
				t.Fatal("a call with a revoked token succeeded")
			}
			if !HasUnauthorizedAuthFailure(hub.account()) {
				t.Fatal("the account left its refused state while the hub asks again")
			}
			hub.pass(time.Second)
		}
		if got := len(hub.claude.ExecuteCalls()); got != served {
			t.Fatalf("%d calls went out with a token that Claude had refused", got-served)
		}
		account := hub.account()
		if account.Status != StatusError || !account.Unavailable || account.RenewalStateAt(time.Now()) != RenewalStateExpiredSignInRequired {
			t.Fatalf("marked account: status=%s unavailable=%v renewal_state=%s", account.Status, account.Unavailable, account.RenewalStateAt(time.Now()))
		}
		_, asked := hub.claude.counts()
		hub.pass(12 * time.Hour)
		if _, renewals := hub.claude.counts(); renewals != asked {
			t.Fatalf("a marked account was renewed %d more times", renewals-asked)
		}

		hub.signInAgain("second")
		hub.wantHealthy()
	})
}

// Two hubs renew one sign-in at the same moment. The loser reads the words of a
// sign-out, and the winner's new sign-in reaches the shared file a little later.
func TestClaudeRenewalLostToASecondRenewerIsNoSignOut(t *testing.T) {
	for _, alsoCalled := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			hub := newSignOutHub(t)
			hub.claude.signOut("first", errGrantNotFound)
			if _, errRenew := hub.ForceRefreshAuth(context.Background(), signOutAuthID); errRenew == nil {
				t.Fatal("the lost renewal succeeded")
			}
			if alsoCalled {
				if errCall := hub.call(signOutModel); errCall == nil {
					t.Fatal("a call with the replaced token succeeded")
				}
			}
			hub.neverMarked(30 * time.Second)
			hub.signInAgain("winner")
			hub.wantHealthy()
			_, asked := hub.claude.counts()
			hub.neverMarked(time.Hour)
			if _, renewals := hub.claude.counts(); renewals != asked {
				t.Fatalf("the winner's good sign-in was renewed %d times", renewals-asked)
			}
		})
	}
}

// A hub that lost the renewal and cannot be reached by the winner's file may
// still be taken back by Claude on the second try.
func TestClaudeSecondTryAcceptedRestoresTheAccount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := newSignOutHub(t)
		hub.claude.signOut("first", errGrantNotFound)
		if errCall := hub.call(signOutModel); errCall == nil {
			t.Fatal("a call with a revoked token succeeded")
		}
		hub.claude.signOut("nobody", nil)
		hub.neverMarked(5 * time.Minute)
		hub.wantHealthy()
	})
}

func TestClaudeUsageCheckThatStartsNoRenewal(t *testing.T) {
	limited := &Error{HTTPStatus: http.StatusTooManyRequests}
	broken := &Error{HTTPStatus: http.StatusBadGateway}
	network := errors.New("connection reset by peer")
	for _, tc := range []struct {
		name    string
		answers []error // one for each check, the last one stays
	}{
		{"one 401 beside a good sign-in", []error{errUsageRefused, nil}},
		{"429", []error{limited}},
		{"5xx", []error{broken}},
		{"network fault", []error{network}},
		{"time-out", []error{context.DeadlineExceeded}},
		{"401s that are not in a row", []error{errUsageRefused, limited, errUsageRefused, broken, errUsageRefused, network, errUsageRefused, nil}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				hub := newSignOutHub(t)
				hub.claude.mu.Lock()
				answers := tc.answers
				hub.claude.usageAnswer = func(string) error {
					answer := answers[0]
					if len(answers) > 1 {
						answers = answers[1:]
					}
					return answer
				}
				hub.claude.renewAnswer = func(string) error { return errGrantNotFound }
				hub.claude.mu.Unlock()
				hub.neverMarked(time.Hour)
				if reads, renewals := hub.claude.counts(); reads < 9 || renewals != 0 {
					t.Fatalf("%d usage checks started %d renewals, want none", reads, renewals)
				}
			})
		})
	}
}

// A new sign-in starts the count anew: the measured false 401 came right after one.
func TestClaudeRefusedChecksOfTwoSignInsDoNotAddUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := newSignOutHub(t)
		hub.claude.mu.Lock()
		refusals := 2
		hub.claude.usageAnswer = func(string) error {
			if refusals == 0 {
				return nil
			}
			refusals--
			return errUsageRefused
		}
		hub.claude.mu.Unlock()
		hub.pass(5*time.Minute + 10*time.Second)
		hub.signInAgain("second")
		hub.pass(time.Hour)
		if _, renewals := hub.claude.counts(); renewals != 0 || refusals != 0 {
			t.Fatalf("%d renewals with %d refusals left, want none of both", renewals, refusals)
		}
	})
}

func TestClaudeUsageCheckStartsOneRenewalOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := newSignOutHub(t)
		hub.claude.signOut("first", &Error{HTTPStatus: http.StatusBadGateway, Message: "bad gateway"})
		hub.neverMarked(3 * time.Hour)
		if reads, renewals := hub.claude.counts(); reads < 30 || renewals != 1 {
			t.Fatalf("%d refused usage checks started %d renewals, want 1", reads, renewals)
		}

		// A check that Claude answers again is a change: the next two refusals count.
		hub.claude.signOut("nobody", nil)
		hub.pass(6 * time.Minute)
		hub.claude.signOut("first", &Error{HTTPStatus: http.StatusBadGateway, Message: "bad gateway"})
		hub.pass(20 * time.Minute)
		if _, renewals := hub.claude.counts(); renewals != 2 {
			t.Fatalf("%d renewals after a second sign-out, want 2", renewals)
		}
	})
}

// "Refresh token expired" stays final at the first refusal.
func TestClaudeExpiredGrantStaysFinalAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := newSignOutHub(t)
		hub.claude.signOut("first", errGrantExpired)
		hub.pass(10*time.Minute + 20*time.Second)
		if _, renewals := hub.claude.counts(); renewals != 1 {
			t.Fatalf("%d renewals, want 1", renewals)
		}
		account := hub.account()
		if !account.RequiresSignIn || account.RefreshError == nil || account.RefreshError.Code != "refresh_token_expired" {
			t.Fatalf("requires_sign_in=%v refresh_error=%+v, want the mark at the first refusal", account.RequiresSignIn, account.RefreshError)
		}
	})
}

// A paused account is not asked about: no usage check, one refused renewal at its
// regular hour, no second try and no mark.
func TestClaudePausedAccountIsNotMarked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := newSignOutHub(t)
		paused := hub.account()
		paused.Disabled, paused.Status = true, StatusDisabled
		if _, errUpdate := hub.Update(WithSkipPersist(context.Background()), paused); errUpdate != nil {
			t.Fatal(errUpdate)
		}
		hub.claude.signOut("first", errGrantNotFound)
		hub.neverMarked(9 * time.Hour)
		if reads, renewals := hub.claude.counts(); reads != 1 || renewals != 1 {
			t.Fatalf("a paused account had %d usage checks and %d renewals, want 1 and 1", reads, renewals)
		}
		if account := hub.account(); !account.Disabled || account.StatusMessage != "disabled (invalid grant)" {
			t.Fatalf("disabled=%v status_message=%q", account.Disabled, account.StatusMessage)
		}

		hub.signInAgain("second")
		if account := hub.account(); account.RequiresSignIn {
			t.Fatal("a new sign-in of a paused account asks for a sign-in")
		}
	})
}

// The read after a limit reset asks twice at once. That is one refused check, not two.
func TestClaudeRefusedChecksWithinAMinuteCountOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := newSignOutHub(t)
		hub.claude.signOut("first", errGrantNotFound)
		hub.ReadClaudeResetUsage(hub.account())
		hub.pass(time.Minute)
		if reads, renewals := hub.claude.counts(); reads != 3 || renewals != 0 {
			t.Fatalf("%d usage checks and %d renewals, want 3 and 0", reads, renewals)
		}
		hub.pass(4*time.Minute + 10*time.Second)
		if reads, renewals := hub.claude.counts(); reads != 4 || renewals != 1 {
			t.Fatalf("%d usage checks and %d renewals, want 4 and 1", reads, renewals)
		}
	})
}

// A fault during the second try answers nothing: the hub asks again, at the pace of
// every failed renewal, until Claude answers.
func TestClaudeSecondTryWaitsOutAFault(t *testing.T) {
	for _, alsoCalled := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			hub := newSignOutHub(t)
			hub.claude.signOut("first", errGrantNotFound)
			if _, errRenew := hub.ForceRefreshAuth(context.Background(), signOutAuthID); errRenew == nil {
				t.Fatal("the renewal of a signed-out account succeeded")
			}
			if alsoCalled {
				if errCall := hub.call(signOutModel); errCall == nil {
					t.Fatal("a call with a revoked token succeeded")
				}
			}
			_, before := hub.claude.counts()
			hub.claude.signOut("first", errors.New("connection reset by peer"))
			hub.neverMarked(time.Hour)
			if _, renewals := hub.claude.counts(); renewals-before < 10 || renewals-before > 14 {
				t.Fatalf("called=%v: %d renewals in an hour of faults, want one about every 5 minutes", alsoCalled, renewals-before)
			}
			if account := hub.account(); account.Unavailable != alsoCalled {
				t.Fatalf("called=%v: unavailable=%v", alsoCalled, account.Unavailable)
			}
			hub.claude.signOut("first", errGrantNotFound)
			hub.pass(6 * time.Minute)
			if !hub.account().RequiresSignIn {
				t.Fatalf("called=%v: the account does not ask for a sign-in after Claude refused it again", alsoCalled)
			}
		})
	}
}

// A pause stops the second try, and the end of the pause takes it up again.
func TestClaudePauseHoldsTheSecondTry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := newSignOutHub(t)
		hub.claude.signOut("first", errGrantNotFound)
		if _, errRenew := hub.ForceRefreshAuth(context.Background(), signOutAuthID); errRenew == nil {
			t.Fatal("the renewal of a signed-out account succeeded")
		}
		set := func(disabled bool, status Status) {
			account := hub.account()
			account.Disabled, account.Status = disabled, status
			if _, errUpdate := hub.Update(WithSkipPersist(context.Background()), account); errUpdate != nil {
				t.Fatal(errUpdate)
			}
		}
		set(true, StatusDisabled)
		hub.neverMarked(time.Hour)
		if _, renewals := hub.claude.counts(); renewals != 1 {
			t.Fatalf("a paused account was renewed %d more times", renewals-1)
		}
		if at, scheduled := hub.nextRefreshCheckAt(time.Now(), hub.account(), 0); scheduled {
			t.Fatalf("a paused account waits for a renewal at %s", at)
		}
		set(false, StatusActive)
		hub.pass(time.Minute)
		if !hub.account().RequiresSignIn {
			t.Fatal("the account does not ask for a sign-in after its pause")
		}
	})
}

// Renewals by hand do not shorten the two minutes, also not on an account that
// Claude refuses altogether. "all" renews every account in one press.
func TestClaudeRenewalByHandDoesNotMarkEarly(t *testing.T) {
	for _, calledFirst := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			hub := newSignOutHub(t)
			hub.claude.signOut("first", errGrantNotFound)
			if calledFirst {
				if errCall := hub.call(signOutModel); errCall == nil {
					t.Fatal("a call with a revoked token succeeded")
				}
			}
			for range 3 {
				if _, errRenew := hub.ForceRefreshAuth(context.Background(), signOutAuthID); errRenew == nil {
					t.Fatal("the renewal of a signed-out account succeeded")
				}
				hub.neverMarked(10 * time.Second)
			}
			hub.pass(5 * time.Minute)
			if !hub.account().RequiresSignIn {
				t.Fatalf("called=%v: the account does not ask for a sign-in", calledFirst)
			}
			if _, errRenew := hub.ForceRefreshAuth(context.Background(), signOutAuthID); errRenew == nil || !hub.account().RequiresSignIn {
				t.Fatalf("called=%v: one more refused renewal took the mark away", calledFirst)
			}
		})
	}
}

// Claude accepts the renewal and goes on refusing the usage checks. The hub's own
// renewal is no change: it must not renew a good account again and again.
func TestClaudeAcceptedRenewalIsNotRepeated(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := newSignOutHub(t)
		hub.claude.mu.Lock()
		hub.claude.usageAnswer = func(string) error { return errUsageRefused }
		hub.claude.mu.Unlock()
		hub.neverMarked(3 * time.Hour)
		if reads, renewals := hub.claude.counts(); reads < 30 || renewals != 1 {
			t.Fatalf("%d refused usage checks started %d renewals, want 1", reads, renewals)
		}
		hub.signInAgain("second")
		hub.neverMarked(time.Hour)
		if _, renewals := hub.claude.counts(); renewals != 2 {
			t.Fatalf("%d renewals after a new sign-in, want 2", renewals)
		}
	})
}

// A computer that is about to sleep puts a renewal off. The refused account stays
// refused meanwhile, and the second try follows when the computer is awake.
func TestClaudeSecondTryPutOffKeepsTheAccountRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := newSignOutHub(t)
		hub.claude.signOut("first", errGrantNotFound)
		if errCall := hub.call(signOutModel); errCall == nil {
			t.Fatal("a call with a revoked token succeeded")
		}
		served := len(hub.claude.ExecuteCalls())
		hub.claude.signOut("first", baseauth.ErrRefreshDeferred)
		for range 180 {
			hub.pass(time.Second)
			if !HasUnauthorizedAuthFailure(hub.account()) {
				t.Fatal("the account left its refused state because a renewal was put off")
			}
			if errCall := hub.call(signOutOther); errCall == nil || len(hub.claude.ExecuteCalls()) != served {
				t.Fatal("a call went out with a token that Claude had refused")
			}
		}
		hub.claude.signOut("first", errGrantNotFound)
		hub.pass(10 * time.Second)
		if !hub.account().RequiresSignIn {
			t.Fatal("the account does not ask for a sign-in after the put-off try")
		}
	})
}
