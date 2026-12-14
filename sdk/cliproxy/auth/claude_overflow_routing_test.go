package auth

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// markOverflow turns one fixture credential into an overflow group at priority.
func (f *seatRoutingFixture) markOverflow(t *testing.T, id, priority string) {
	t.Helper()
	auth, _ := f.m.GetByID(id)
	auth.Attributes[OverflowAttribute] = "true"
	auth.Attributes["priority"] = priority
	if _, errUpdate := f.m.Update(context.Background(), auth); errUpdate != nil {
		t.Fatal(errUpdate)
	}
}

func (f *seatRoutingFixture) setDisabled(t *testing.T, id string, disabled bool) {
	t.Helper()
	auth, _ := f.m.GetByID(id)
	auth.Disabled = disabled
	if _, errUpdate := f.m.Update(context.Background(), auth); errUpdate != nil {
		t.Fatal(errUpdate)
	}
}

// failWith replaces the fixture's executor with one that fails the named
// credentials with the given errors, as an upstream that was reached would.
func (f *seatRoutingFixture) failWith(errs map[string]error) {
	execute := func(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
		f.attempts = append(f.attempts, auth.ID)
		cliproxyexecutor.MarkUpstreamAttempt(ctx)
		if err := errs[auth.ID]; err != nil {
			return cliproxyexecutor.Response{}, err
		}
		return cliproxyexecutor.Response{Payload: []byte(auth.ID)}, nil
	}
	f.m.RegisterExecutor(&customStreamMockExecutor{
		identifier:              "claude",
		mockCustomErrorExecutor: mockCustomErrorExecutor{identifier: "claude", executeFn: execute, countFn: execute},
		streamFn: func(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
			response, errExecute := execute(ctx, auth, req, opts)
			if errExecute != nil {
				return nil, errExecute
			}
			chunks := make(chan cliproxyexecutor.StreamChunk, 1)
			chunks <- cliproxyexecutor.StreamChunk{Payload: response.Payload}
			close(chunks)
			return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
		},
	})
}

// requestError sends one request and returns the error the caller would see.
func (f *seatRoutingFixture) requestError(t *testing.T, client, path string) error {
	t.Helper()
	payload := []byte(`{"model":"` + seatOpus + `","messages":[{"role":"user","content":"hello"}]}`)
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: payload,
		Headers:  http.Header{"X-Session-Id": []string{client}},
		Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "shared-access-key-scope"}}
	req := cliproxyexecutor.Request{Model: seatOpus, Payload: payload}
	if path == "stream" {
		stream, errStream := f.m.ExecuteStream(context.Background(), []string{"claude"}, req, opts)
		if errStream != nil {
			return errStream
		}
		for chunk := range stream.Chunks {
			if chunk.Err != nil {
				return chunk.Err
			}
		}
		return nil
	}
	_, errExecute := f.m.Execute(context.Background(), []string{"claude"}, req, opts)
	return errExecute
}

func TestClaudeOverflowWarmBindingYieldsToAReadySeatAtTheNextRequest(t *testing.T) {
	for _, path := range []string{"execute", "stream"} {
		t.Run(path, func(t *testing.T) {
			f := newSeatRoutingFixture(t, &RoundRobinSelector{})
			seat, overflow := f.ids[0], f.ids[1]
			f.markOverflow(t, overflow, "-10")
			f.setDisabled(t, seat, true)
			if got := f.request(t, "held", seatOpus, "", path); got != overflow {
				t.Fatalf("with no seat ready the request went to %s, want the overflow group", got)
			}
			f.setDisabled(t, seat, false)
			if got := f.request(t, "held", seatOpus, "", path); got != seat {
				t.Fatalf("a warm binding to the overflow group kept the conversation on %s while a seat was ready", got)
			}
			if got := f.request(t, "held", seatOpus, "", path); got != seat {
				t.Fatalf("after the yield the conversation moved again to %s", got)
			}
			moves := f.events("claude routing: client moved")
			if len(moves) != 1 || moves[0].Data["reason"] != "overflow_yield" {
				t.Fatalf("want one overflow_yield move, got %+v", moves)
			}
		})
	}
}

func TestClaudeOverflowWarmBindingStaysWhileNoSeatIsReady(t *testing.T) {
	f := newSeatRoutingFixture(t, &RoundRobinSelector{})
	seat, overflow := f.ids[0], f.ids[1]
	f.markOverflow(t, overflow, "-10")
	f.setDisabled(t, seat, true)
	for i := 0; i < 4; i++ {
		if got := f.request(t, "held", seatOpus, "", "execute"); got != overflow {
			t.Fatalf("request %d went to %s, want the overflow group while no seat is ready", i, got)
		}
	}
	if moves := f.events("claude routing: client moved"); len(moves) != 0 {
		t.Fatalf("the conversation moved with no seat ready: %+v", moves)
	}
}

func TestClaudeOverflowReturnsToTheSeatAtTheNextRequestOnceItsShortFailureCools(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSeatRoutingFixture(t, &RoundRobinSelector{})
		seat, overflow := f.ids[0], f.ids[1]
		f.markOverflow(t, overflow, "-10")
		f.failSeat = seat
		if got := f.request(t, "short-failure", seatOpus, "", "execute"); got != overflow {
			t.Fatalf("the seat's failure failed over to %s, want the overflow group", got)
		}
		f.failSeat = ""
		if got := f.request(t, "short-failure", seatOpus, "", "execute"); got != overflow {
			t.Fatalf("while the seat cools the conversation went to %s, want the overflow group", got)
		}
		// Past the seat's transient cooldown, well inside the five-minute cache.
		time.Sleep(61 * time.Second)
		if got := f.request(t, "short-failure", seatOpus, "", "execute"); got != seat {
			t.Fatalf("with the seat ready again the conversation stayed on %s", got)
		}
	})
}

func TestClaudeScarceModelPreferenceNeverPicksAnOverflowGroupOverASeat(t *testing.T) {
	f := newSeatRoutingFixture(t, &RoundRobinSelector{})
	seat, overflow := f.ids[0], f.ids[1]
	f.markOverflow(t, overflow, "-10")
	f.quota(t, seat, 10)
	// The scarce model is out on the overflow group only: the preference that
	// keeps it for seats that still have it would send new work there.
	f.quota(t, overflow, 100)
	for i := 0; i < 4; i++ {
		client := "new-client-" + string(rune('a'+i))
		if got := f.request(t, client, seatOpus, "", "execute"); got != seat {
			t.Fatalf("new client %d went to %s, want the ready seat", i, got)
		}
	}
}

func TestClaudeOverflowGroupServesOnlyWhenNoOtherCredentialCan(t *testing.T) {
	f := newSeatRoutingFixture(t, &RoundRobinSelector{})
	seat, overflow := f.ids[0], f.ids[1]
	// Even above the seat in priority, the overflow group waits its turn.
	f.markOverflow(t, overflow, "10")
	for i := 0; i < 3; i++ {
		if got := f.request(t, "cold-"+string(rune('a'+i)), seatOpus, "", "execute"); got != seat {
			t.Fatalf("cold pick %d went to %s, want the seat", i, got)
		}
	}
	f.setDisabled(t, seat, true)
	if got := f.request(t, "cold-z", seatOpus, "", "execute"); got != overflow {
		t.Fatalf("with no seat ready the cold pick went to %s, want the overflow group", got)
	}
}

func TestClaudeSeatErrorIsReturnedWhenTheSeatAndTheOverflowGroupBothFail(t *testing.T) {
	for _, path := range []string{"execute", "stream"} {
		t.Run(path, func(t *testing.T) {
			f := newSeatRoutingFixture(t, &RoundRobinSelector{})
			seat, overflow := f.ids[0], f.ids[1]
			f.markOverflow(t, overflow, "-10")
			f.failWith(map[string]error{
				seat:     &Error{HTTPStatus: http.StatusTooManyRequests, Message: "seat weekly limit reached; resets in 3h"},
				overflow: &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "overflow group unavailable"},
			})
			err := f.requestError(t, "both-fail", path)
			if err == nil {
				t.Fatal("both credentials failed but the request succeeded")
			}
			if len(f.attempts) != 2 || f.attempts[0] != seat || f.attempts[1] != overflow {
				t.Fatalf("attempts = %v, want the seat then the overflow group", f.attempts)
			}
			if !strings.Contains(err.Error(), "seat weekly limit reached") {
				t.Fatalf("caller saw %q, want the seat's own error", err.Error())
			}
		})
	}
}

func TestClaudeSeatlessOverflowGroupReturnsItsOwnError(t *testing.T) {
	f := newSeatRoutingFixture(t, &RoundRobinSelector{})
	seat, overflow := f.ids[0], f.ids[1]
	f.markOverflow(t, overflow, "-10")
	f.setDisabled(t, seat, true)
	f.failWith(map[string]error{overflow: &Error{HTTPStatus: http.StatusGatewayTimeout, Message: "overflow group timed out"}})
	err := f.requestError(t, "seatless", "execute")
	if err == nil || !strings.Contains(err.Error(), "overflow group timed out") {
		t.Fatalf("caller saw %v, want the overflow group's error on a box with no seat", err)
	}
}
