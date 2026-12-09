package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	managementHandlers "github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
	log "github.com/sirupsen/logrus"
)

// oauthCallbackOutcomeWait bounds how long a browser callback waits for the
// waiting sign-in to exchange the code and save the seat. The waiting sign-in
// picks the code up within about half a second and then exchanges it upstream.
var oauthCallbackOutcomeWait = 20 * time.Second

const oauthCallbackOutcomePoll = 200 * time.Millisecond

// oauthCallbackSavedHTML is shown only once the waiting sign-in saved the seat.
const oauthCallbackSavedHTML = `<html><head><meta charset="utf-8"><title>Authentication successful</title><script>setTimeout(function(){window.close();},5000);</script></head><body><h1>Authentication successful!</h1><p>The hub saved the seat from this sign-in. You can close this window.</p><p>This window will close automatically in 5 seconds.</p></body></html>`

// oauthCallbackReceivedHTML says only what is known: the code reached the hub.
const oauthCallbackReceivedHTML = `<html><head><meta charset="utf-8"><title>Sign-in still finishing</title></head><body><h1>Sign-in received</h1><p>Your sign-in reached the hub and is still finishing. The seats page shows when the seat is in.</p><p>You can close this window.</p></body></html>`

// oauthCallbackFailureHTML takes one fixed reason; it never carries a query value.
const oauthCallbackFailureHTML = `<html><head><meta charset="utf-8"><title>Sign-in did not complete</title></head><body><h1>Sign-in did NOT complete</h1><p>%s</p><p>No seat was added from this link. Start the sign-in again from the seats page, or ask your mayor.</p></body></html>`

type oauthCallbackOutcome int

const (
	oauthCallbackStillFinishing oauthCallbackOutcome = iota
	oauthCallbackSaved
	oauthCallbackFailed
	oauthCallbackGone
	oauthCallbackBrowserLeft
)

// oauthBrowserCallback answers a provider's browser redirect for a built-in
// sign-in. It hands the code, or the provider's error, to the waiting sign-in
// and shows the success page only once that sign-in has saved the seat.
func (s *Server) oauthBrowserCallback(provider, providerName string) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		state := strings.TrimSpace(c.Query("state"))
		code := strings.TrimSpace(c.Query("code"))
		errStr := strings.TrimSpace(c.Query("error"))
		if errStr == "" {
			errStr = strings.TrimSpace(c.Query("error_description"))
		}
		refuse := func(status int, logReason, pageReason string) {
			log.WithFields(log.Fields{"provider": provider, "reason": logReason, "status": status}).Warn("oauth callback: sign-in did not complete")
			writeOAuthCallbackFailure(c, status, pageReason)
		}

		if state == "" {
			refuse(http.StatusBadRequest, "missing state", "This link carries no sign-in state, so the hub cannot tell which sign-in it belongs to.")
			return
		}
		if managementHandlers.ValidateOAuthState(state) != nil {
			refuse(http.StatusBadRequest, "invalid state", "This link's sign-in state is not valid, so it matches no sign-in. The link may have been cut short or had text added to it.")
			return
		}
		if code == "" && errStr == "" {
			refuse(http.StatusBadRequest, "missing code", "This link carries neither a sign-in code nor an answer from "+providerName+".")
			return
		}
		sessionProvider, sessionStatus, _, _, completed, ok := managementHandlers.GetOAuthSessionDetails(state)
		if !ok || !strings.EqualFold(sessionProvider, provider) {
			refuse(http.StatusNotFound, "unknown state", "No sign-in is waiting for this link.")
			return
		}
		if completed || sessionStatus != "" {
			refuse(http.StatusConflict, "not pending", oauthCallbackNotPendingReason)
			return
		}

		authDir := ""
		if cfg := s.getConfig(); cfg != nil {
			authDir = cfg.AuthDir
		}
		if _, errWrite := managementHandlers.WriteOAuthCallbackFileForPendingSession(authDir, provider, state, code, errStr); errWrite != nil {
			switch {
			case errors.Is(errWrite, managementHandlers.ErrSIWCCallbackRequiresV8):
				c.JSON(http.StatusConflict, gin.H{"error": "SIWC callbacks require /v8/management/oauth/callback"})
			case !managementHandlers.IsOAuthSessionPending(state, provider):
				refuse(http.StatusConflict, "not pending", oauthCallbackNotPendingReason)
			default:
				// The error can name the callback file, which carries the state.
				log.WithField("provider", provider).Errorf("oauth callback: failed to hand the sign-in over: %s", strings.ReplaceAll(errWrite.Error(), state, "<state>"))
				writeOAuthCallbackFailure(c, http.StatusInternalServerError, "The hub could not record this sign-in.")
			}
			return
		}
		if errStr != "" {
			refuse(http.StatusBadRequest, "provider error", oauthCallbackProviderErrorReason(providerName, errStr))
			return
		}

		switch waitOAuthCallbackOutcome(c.Request.Context(), state) {
		case oauthCallbackSaved:
			c.Data(http.StatusOK, "text/html; charset=utf-8", []byte(oauthCallbackSavedHTML))
		case oauthCallbackFailed:
			refuse(http.StatusConflict, "sign-in failed", "The hub received this sign-in but could not finish it: the code exchange or the save failed.")
		case oauthCallbackGone:
			refuse(http.StatusConflict, "sign-in cancelled", "This sign-in was cancelled or expired before the hub could finish it.")
		case oauthCallbackStillFinishing:
			c.Data(http.StatusAccepted, "text/html; charset=utf-8", []byte(oauthCallbackReceivedHTML))
		case oauthCallbackBrowserLeft:
		}
	}
}

const oauthCallbackNotPendingReason = "This link was already used or has expired: its sign-in is no longer waiting."

// oauthCallbackProviderErrorReason names the provider's refusal in plain words
// without echoing the error value it sent.
func oauthCallbackProviderErrorReason(providerName, errStr string) string {
	if strings.EqualFold(errStr, "access_denied") {
		return providerName + " refused the sign-in: access was denied."
	}
	return providerName + " refused the sign-in and sent back an error instead of a sign-in code."
}

func writeOAuthCallbackFailure(c *gin.Context, status int, reason string) {
	c.Data(status, "text/html; charset=utf-8", []byte(fmt.Sprintf(oauthCallbackFailureHTML, reason)))
}

// waitOAuthCallbackOutcome waits, at most oauthCallbackOutcomeWait, for the
// waiting sign-in to finish with the code it was handed.
func waitOAuthCallbackOutcome(ctx context.Context, state string) oauthCallbackOutcome {
	deadline := time.NewTimer(oauthCallbackOutcomeWait)
	defer deadline.Stop()
	poll := time.NewTicker(oauthCallbackOutcomePoll)
	defer poll.Stop()
	for {
		if outcome, done := oauthCallbackSessionOutcome(state); done {
			return outcome
		}
		select {
		case <-ctx.Done():
			return oauthCallbackBrowserLeft
		case <-deadline.C:
			if outcome, done := oauthCallbackSessionOutcome(state); done {
				return outcome
			}
			return oauthCallbackStillFinishing
		case <-poll.C:
		}
	}
}

func oauthCallbackSessionOutcome(state string) (oauthCallbackOutcome, bool) {
	_, status, _, _, completed, ok := managementHandlers.GetOAuthSessionDetails(state)
	switch {
	case !ok:
		return oauthCallbackGone, true
	case completed:
		return oauthCallbackSaved, true
	case status != "":
		return oauthCallbackFailed, true
	default:
		return oauthCallbackStillFinishing, false
	}
}
