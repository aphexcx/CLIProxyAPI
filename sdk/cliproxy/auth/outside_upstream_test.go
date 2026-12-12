package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type outsideTestError struct {
	status     int
	text       string
	retryAfter *time.Duration
	headers    http.Header
}

func (e outsideTestError) Error() string              { return e.text }
func (e outsideTestError) StatusCode() int            { return e.status }
func (e outsideTestError) RetryAfter() *time.Duration { return e.retryAfter }
func (e outsideTestError) Headers() http.Header       { return e.headers }
func (e outsideTestError) DirectResponse() bool       { return true }
func (e outsideTestError) ResponseBody() []byte       { return []byte(e.text) }

func TestOutsideCredentialErrorsKeepStatusAndRetryAndLoseEverythingElse(t *testing.T) {
	outside := &Auth{ID: "outside", Provider: "claude", Attributes: map[string]string{OutsideAttribute: "true"}}
	seat := &Auth{ID: "seat", Provider: "claude"}
	const marker = "outside-address-marker.example"
	wait := 90 * time.Second
	refused := &outsideTestError{status: http.StatusTooManyRequests, text: "budget spent at " + marker, retryAfter: &wait,
		headers: http.Header{"X-Upstream-Host": {marker}}}

	got := normalizeAttemptError(outside, refused)
	if strings.Contains(got.Error(), marker) || statusCodeFromError(got) != http.StatusTooManyRequests {
		t.Fatalf("outside 429 became %q (status %d)", got.Error(), statusCodeFromError(got))
	}
	if retry := retryAfterFromError(got); retry == nil || *retry != wait {
		t.Fatalf("outside retry hint = %v, want 90s kept", retry)
	}
	var headers interface{ Headers() http.Header }
	var direct interface{ DirectResponse() bool }
	if errors.As(got, &headers) || errors.As(got, &direct) {
		t.Fatal("the outside error still exposes the upstream's headers or body")
	}
	if transport := normalizeAttemptError(outside, fmt.Errorf("Post %q: dial tcp: connection refused", "http://"+marker+"/v1/messages")); statusCodeFromError(transport) != http.StatusBadGateway ||
		transport.Error() != "upstream request failed (status 502)" {
		t.Fatalf("outside transport failure became %q (status %d)", transport.Error(), statusCodeFromError(transport))
	}
	tooLong := normalizeAttemptError(outside, outsideTestError{status: http.StatusBadRequest, text: `{"error":{"message":"prompt is too long: 210000 tokens > 200000 at ` + marker + `"}}`})
	if tooLong.Error() != "prompt is too long" || statusCodeFromError(tooLong) != http.StatusBadRequest {
		t.Fatalf("an over-long prompt became %q", tooLong.Error())
	}
	if canceled := normalizeAttemptError(outside, fmt.Errorf("Post %q: %w", "http://"+marker, context.Canceled)); canceled != context.Canceled {
		t.Fatalf("a cancellation became %v, want the bare context error", canceled)
	}
	if kept := normalizeAttemptError(seat, refused); kept != error(refused) {
		t.Fatalf("a credential not marked outside had its error replaced: %v", kept)
	}
	timeout := &cliproxyexecutor.UpstreamTimeoutError{FirstByte: true, Limit: 20 * time.Second}
	for _, auth := range []*Auth{seat, outside} {
		if got := normalizeAttemptError(auth, fmt.Errorf("Post %q: %w", "http://"+marker, timeout)); got != error(timeout) {
			t.Fatalf("a timeout became %q, want the bare timeout without the address", got.Error())
		}
	}
}
