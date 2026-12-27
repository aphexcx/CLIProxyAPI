package auth

import (
	"net/http"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
)

// claudeGrantConfirmAfter is how long a renewal that Claude refused as "not found or
// invalid" stays an open question. A renewal lost to a second renewer of the same
// sign-in gets the same words. That renewer has its new tokens within
// claudeRefreshTimeout (30 seconds), and the watcher then brings them in.
const claudeGrantConfirmAfter = 2 * time.Minute

// claudeGrantCheck is the open question whether Claude still knows a stored sign-in.
// It belongs to one refresh token, so a new sign-in or a renewal makes it void.
// It lives in memory only and is never part of a stored credential.
type claudeGrantCheck struct {
	refreshToken string
	// refusedAt is the first refusal; zero when a usage check asked for the renewal.
	refusedAt time.Time
	// next is the earliest next try.
	next time.Time
}

// openGrantCheck returns the check when it is about the current sign-in and still
// open. A paused account has none: its first refused renewal ends its renewals.
func (a *Auth) openGrantCheck() (claudeGrantCheck, bool) {
	if a == nil || a.grantCheck.refreshToken == "" || a.grantCheck.refreshToken != authRefreshToken(a) ||
		a.RequiresSignIn || a.Disabled || a.Status == StatusDisabled {
		return claudeGrantCheck{}, false
	}
	return a.grantCheck, true
}

// grantCheckAt returns when the background loop should renew to settle the check.
func (a *Auth) grantCheckAt() (time.Time, bool) {
	check, open := a.openGrantCheck()
	if !open {
		return time.Time{}, false
	}
	return laterTime(check.next, a.NextRefreshAfter), true
}

func (a *Auth) grantCheckDue(now time.Time) bool {
	at, open := a.grantCheckAt()
	return open && !at.After(now)
}

func isClaudeGrantNotFoundError(auth *Auth, err error) bool {
	return auth != nil && strings.EqualFold(strings.TrimSpace(auth.Provider), "claude") && isInvalidGrantError(err) &&
		strings.Contains(strings.ToLower(err.Error()), "refresh token not found or invalid")
}

// settleGrantRefusal returns the error to record for a refused renewal. The words of a
// sign-out become final once Claude repeats them claudeGrantConfirmAfter after the
// first time; from there the account is treated like one whose sign-in expired.
func (a *Auth) settleGrantRefusal(err error, now time.Time) error {
	check, open := a.openGrantCheck()
	if !open || check.refusedAt.IsZero() || now.Sub(check.refusedAt) < claudeGrantConfirmAfter || !isClaudeGrantNotFoundError(a, err) {
		return err
	}
	return &Error{Code: "refresh_token_invalidated", Message: err.Error(), HTTPStatus: http.StatusBadRequest}
}

// updateGrantCheck follows a failed renewal, after its failure was recorded.
func (a *Auth) updateGrantCheck(err error, now time.Time) {
	check, open := a.openGrantCheck()
	switch {
	case a.RequiresSignIn || a.Disabled || a.Status == StatusDisabled:
		a.grantCheck = claudeGrantCheck{}
		return
	case isClaudeGrantNotFoundError(a, err):
		if !open || check.refusedAt.IsZero() {
			check = claudeGrantCheck{refreshToken: authRefreshToken(a), refusedAt: now}
		}
	case !open || check.refusedAt.IsZero():
		// The one renewal that a usage check may ask for has been made.
		a.grantCheck = claudeGrantCheck{}
		return
	}
	check.next = a.NextRefreshAfter
	if check.next.IsZero() {
		// Claude refuses the account altogether, so no backoff was recorded.
		check.next = check.refusedAt.Add(claudeGrantConfirmAfter)
		if !check.next.After(now) {
			check.next = now.Add(refreshFailureBackoff)
		}
	}
	a.grantCheck = check
}

// observeUsageAnswer counts usage checks that Claude refuses with 401 and reports when
// a renewal should find out why. One refusal is not enough: right after a sign-in Claude
// can refuse a good token for a minute. Each sign-in gets one such renewal, until Claude
// answers a check again. AdoptedAt tells a new sign-in from a token that the hub renewed
// itself. Callers hold m.mu.
func (s *claudeQuotaPollSeat) observeUsageAnswer(auth *Auth, status int) bool {
	accessToken := quotaPollToken(auth)
	switch {
	case status == http.StatusOK:
		s.refusedAt, s.renewedAt = time.Time{}, time.Time{}
	case status != http.StatusUnauthorized:
		s.refusedAt = time.Time{}
	case s.refusedAt.IsZero() || s.refusedToken != accessToken:
		s.refusedAt, s.refusedToken = s.lastAttempt, accessToken
	case s.lastAttempt.Sub(s.refusedAt) >= claudeQuotaMinimumPollInterval && (s.renewedAt.IsZero() || s.renewedAt.Before(auth.AdoptedAt)):
		s.renewedAt = s.lastAttempt
		return true
	}
	return false
}

// askForGrantCheck makes the account due for one renewal by the background loop.
// Callers hold the manager's lock and reschedule the account after releasing it.
func (a *Auth) askForGrantCheck() bool {
	refreshToken := authRefreshToken(a)
	if _, open := a.openGrantCheck(); open || refreshToken == "" || a.RequiresSignIn {
		return false
	}
	a.grantCheck = claudeGrantCheck{refreshToken: refreshToken}
	log.WithField("auth_file", claudeQuotaName(a)).Info("claude quota: usage check refused twice in a row; renewing the sign-in to learn whether it still stands")
	return true
}
