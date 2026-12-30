package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// outsideUpstreamError stands in for the failure of a credential whose group
// is marked outside: an endpoint run by someone else, whose address, headers
// and text must never reach a caller, a log line or a credential record. It
// keeps only what routing needs: the status (0, a failure before any answer,
// becomes 502) and the upstream's retry hint. It wraps nothing, so no
// errors.As can reach the original.
type outsideUpstreamError struct {
	status     int
	retryAfter *time.Duration
	// message is chosen here from a fixed set, never taken from the upstream.
	message string
}

func (e *outsideUpstreamError) Error() string { return e.message }

func (e *outsideUpstreamError) StatusCode() int { return e.status }

func (e *outsideUpstreamError) RetryAfter() *time.Duration {
	if e.retryAfter == nil {
		return nil
	}
	value := *e.retryAfter
	return &value
}

// normalizeAttemptError runs on an error as soon as an executor returns it.
// A credential group's own timeout becomes the bare timeout error for every
// credential, so the caller reads "upstream sent no first byte within 30s"
// rather than a transport error naming the upstream's URL. An outside
// credential's other errors are replaced whole (outsideUpstreamError); a
// cancellation stays a bare context error. Other errors pass unchanged.
func normalizeAttemptError(auth *Auth, err error) error {
	if err == nil {
		return nil
	}
	if timeout, ok := cliproxyexecutor.AsUpstreamTimeoutError(err); ok {
		return timeout
	}
	if !IsOutsideCredential(auth) {
		return err
	}
	if _, already := err.(*outsideUpstreamError); already {
		return err
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	status := statusCodeFromError(err)
	if status <= 0 {
		status = http.StatusBadGateway
	}
	replaced := &outsideUpstreamError{status: status, retryAfter: retryAfterFromError(err),
		message: fmt.Sprintf("upstream request failed (status %d)", status)}
	// Three facts a 400 can carry decide what happens next, so each keeps a
	// fixed text and a status the conductor reads the same way: an over-long
	// prompt stays the caller's (a client compacts on it); a spent credit
	// balance and an unsupported model stay the credential's, so the request
	// still moves to another credential.
	switch {
	case status == http.StatusBadRequest && strings.Contains(strings.ToLower(err.Error()), "prompt is too long"):
		replaced.message = "prompt is too long"
	case clienterror.IsCreditBalanceTooLow(status, err):
		replaced.status = http.StatusPaymentRequired
		replaced.message = "upstream credit balance is too low"
	case isModelSupportError(err):
		replaced.status = http.StatusNotFound
		replaced.message = "model not supported by this upstream"
	}
	if cliproxyexecutor.IsConnectRefusalSpent(err) {
		// The mark says only that the tries on this credential are spent.
		return cliproxyexecutor.NewConnectRefusalSpentError(replaced)
	}
	return replaced
}

// outsideResponseHeaders drops an outside credential's response headers:
// none of them may reach a caller, on a served turn or with a failure.
func outsideResponseHeaders(auth *Auth, headers http.Header) http.Header {
	if IsOutsideCredential(auth) {
		return nil
	}
	return headers
}

// outsideStreamResult drops an outside credential's stream headers before the
// stream, or its bootstrap failure, is handed to a caller.
func outsideStreamResult(auth *Auth, result *cliproxyexecutor.StreamResult) *cliproxyexecutor.StreamResult {
	if result != nil && IsOutsideCredential(auth) {
		result.Headers = nil
	}
	return result
}
