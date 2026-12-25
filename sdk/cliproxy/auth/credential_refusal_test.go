package auth

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const (
	refusalModel      = "claude-opus-5-6"
	refusalOtherModel = "claude-haiku-5-5"
)

var refusalStart = time.Date(2026, 12, 25, 7, 0, 0, 0, time.UTC)

func refusalError(status int) *Error {
	return &Error{HTTPStatus: status, Message: "private provider text"}
}

func requireRefusal(t *testing.T, auth *Auth, reason string, status int, since time.Time, models ...string) {
	t.Helper()
	got := auth.Refusal()
	if got == nil {
		t.Fatalf("refusal = nil, want %s", reason)
	}
	if got.Reason != reason || got.HTTPStatus != status || !got.Since.Equal(since) || !slices.Equal(got.Models, models) {
		t.Fatalf("refusal = %+v, want %s %d since %v on %v", *got, reason, status, since, models)
	}
}

func requireNoRefusal(t *testing.T, auth *Auth) {
	t.Helper()
	if got := auth.Refusal(); got != nil {
		t.Fatalf("refusal = %+v, want nil", *got)
	}
}

func newRefusalManager(t *testing.T, auth *Auth) *Manager {
	t.Helper()
	manager := NewManager(nil, nil, nil)
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatal(errRegister)
	}
	return manager
}

func refusalSeat() *Auth {
	return &Auth{ID: "seat", Provider: "claude", Status: StatusActive, Metadata: map[string]any{
		"access_token": "access-1", "refresh_token": "grant-1",
	}}
}

func refusalSeatState(t *testing.T, manager *Manager) *Auth {
	t.Helper()
	auth, ok := manager.GetByID("seat")
	if !ok {
		t.Fatal("seat is gone")
	}
	return auth
}

// refuseSeat records a refusal of a request dispatched just now.
func refuseSeat(t *testing.T, manager *Manager, model string, status int) *CredentialRefusal {
	t.Helper()
	manager.MarkResult(context.Background(), Result{AuthID: "seat", Provider: "claude", Model: model, ExecutionSeq: manager.NextExecutionSeq(), Error: refusalError(status)})
	return refusalSeatState(t, manager).Refusal()
}

func TestCredentialRefusalSetByFirstRefusedRequest(t *testing.T) {
	for _, tc := range []struct {
		provider, model string
		status          int
		reason          string
	}{
		{"claude", refusalModel, http.StatusForbidden, "forbidden"},
		{"claude", refusalModel, http.StatusPaymentRequired, "payment_required"},
		{"claude", refusalModel, http.StatusUnauthorized, "unauthorized"},
		{"codex", "gpt-6-astra", http.StatusPaymentRequired, "payment_required"},
	} {
		t.Run(tc.provider+" "+tc.reason, func(t *testing.T) {
			auth := &Auth{ID: "seat", Provider: tc.provider, Status: StatusActive}
			ApplyCredentialResult(auth, Result{Model: tc.model, Error: refusalError(tc.status)}, refusalStart, CredentialResultPolicy{})
			requireRefusal(t, auth, tc.reason, tc.status, refusalStart, tc.model)
		})
	}
}

func TestCredentialRefusalShape(t *testing.T) {
	auth := &Auth{ID: "seat", Provider: "claude", Status: StatusActive}
	ApplyCredentialResult(auth, Result{Model: refusalModel, Error: refusalError(403)}, refusalStart.Add(123*time.Millisecond), CredentialResultPolicy{})
	raw, errMarshal := json.Marshal(auth.Refusal())
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	want := `{"reason":"forbidden","http_status":403,"since":"2026-12-25T07:00:00Z","models":["claude-opus-5-6"]}`
	if string(raw) != want {
		t.Fatalf("refusal = %s, want %s", raw, want)
	}
	// A refused request that named no model still states an empty list.
	noModel := &Auth{ID: "seat", Provider: "claude", Status: StatusActive}
	ApplyCredentialResult(noModel, Result{Error: refusalError(403)}, refusalStart, CredentialResultPolicy{})
	raw, _ = json.Marshal(noModel.Refusal())
	if want = `{"reason":"forbidden","http_status":403,"since":"2026-12-25T07:00:00Z","models":[]}`; string(raw) != want {
		t.Fatalf("refusal without a model = %s, want %s", raw, want)
	}
}

func TestCredentialRefusalOutlivesCooldownTimer(t *testing.T) {
	for _, disableCooling := range []bool{false, true} {
		auth := &Auth{ID: "seat", Provider: "claude", Status: StatusActive}
		ApplyCredentialResult(auth, Result{Model: refusalModel, Error: refusalError(403)}, refusalStart, CredentialResultPolicy{DisableCooling: disableCooling})
		if running := CooldownSnapshotForAuth(auth, refusalStart.Add(time.Minute)); (len(running) == 0) != disableCooling {
			t.Fatalf("cooldowns while the timer runs = %+v, cooling disabled %t", running, disableCooling)
		}
		if ended := CooldownSnapshotForAuth(auth, refusalStart.Add(31*time.Minute)); len(ended) != 0 {
			t.Fatalf("cooldowns after the timer = %+v", ended)
		}
		requireRefusal(t, auth, "forbidden", 403, refusalStart, refusalModel)
	}
}

func TestCredentialRefusalKeepsItsStart(t *testing.T) {
	auth := &Auth{ID: "seat", Provider: "claude", Status: StatusActive}
	refuse := func(model string, status int, after time.Duration) {
		ApplyCredentialResult(auth, Result{Model: model, Error: refusalError(status)}, refusalStart.Add(after), CredentialResultPolicy{})
	}
	refuse(refusalModel, 403, 0)
	first := auth.Refusal()
	refuse(refusalOtherModel, 403, 40*time.Minute)
	refuse(refusalModel+"(high)", 403, 80*time.Minute)
	requireRefusal(t, auth, "forbidden", 403, refusalStart, refusalOtherModel, refusalModel)
	listed := CooldownSnapshotForAuth(auth, refusalStart.Add(81*time.Minute))
	if len(listed) != 1 || listed[0].ModelKey != refusalModel {
		t.Fatalf("cooldowns name the model %+v, the refusal names it %s", listed, refusalModel)
	}
	refuse(refusalModel, 402, 2*time.Hour)
	requireRefusal(t, auth, "payment_required", 402, refusalStart, refusalOtherModel, refusalModel)
	if first.Reason != "forbidden" || !slices.Equal(first.Models, []string{refusalModel}) {
		t.Fatalf("an earlier reading changed: %+v", *first)
	}
}

func TestCredentialRefusalExclusions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result Result
	}{
		{"cloudflare challenge", Result{Error: &Error{HTTPStatus: 403, Message: "<title>Just a moment...</title> /cdn-cgi/challenge-platform cloudflare"}}},
		{"model the account cannot use", Result{Error: &Error{HTTPStatus: 403, Code: "model_not_found", Message: "no such model"}}},
		{"request-scoped error", Result{Error: &Error{HTTPStatus: 403, Code: ErrorCodeRequestScoped, Message: "request refused"}}},
		{"transport error", Result{Error: &Error{HTTPStatus: 403, Code: ErrorCodeTransientTransport, Message: "connection reset"}}},
		{"connection lifecycle", Result{Error: &Error{HTTPStatus: 403, Code: ErrorCodeConnectionLifecycle, Message: "closed"}}},
		{"alternate token 401", Result{Error: &Error{HTTPStatus: 401, Code: ErrorCodeAlternateTokenUnauthorized, Message: "unauthorized"}}},
		{"unclassified 401", Result{Error: &Error{HTTPStatus: 401, Code: ErrorCodeUnclassifiedUnauthorized, Message: "unauthorized"}}},
		{"refusal the hub makes before sending", Result{Error: &Error{HTTPStatus: 403, Code: ErrorCodeAntigravityAICodeScopeMissing, Message: "scope missing"}}},
		{"failure before the request was sent", Result{unsent: true, Error: refusalError(401)}},
		{"credit balance as a 400", Result{Error: &Error{HTTPStatus: 400, Message: `{"type":"error","error":{"type":"invalid_request_error","message":"Your credit balance is too low to access the Anthropic API."}}`}}},
		{"400", Result{Error: refusalError(400)}},
		{"404", Result{Error: refusalError(404)}},
		{"429", Result{Error: refusalError(429)}},
		{"500", Result{Error: refusalError(500)}},
		{"no status", Result{Error: &Error{Message: "failed"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.result.Model = refusalOtherModel
			auth := &Auth{ID: "seat", Provider: "claude", Status: StatusActive}
			ApplyCredentialResult(auth, tc.result, refusalStart, CredentialResultPolicy{})
			requireNoRefusal(t, auth)

			refused := &Auth{ID: "seat", Provider: "claude", Status: StatusActive}
			ApplyCredentialResult(refused, Result{Model: refusalModel, Error: refusalError(402)}, refusalStart, CredentialResultPolicy{})
			ApplyCredentialResult(refused, tc.result, refusalStart.Add(time.Minute), CredentialResultPolicy{})
			requireRefusal(t, refused, "payment_required", 402, refusalStart, refusalModel)
		})
	}
}

func TestCredentialRefusalIgnoresStaleResult(t *testing.T) {
	manager := newRefusalManager(t, refusalSeat())
	renewed := refusalSeat()
	renewed.Metadata["access_token"] = "access-2"
	if _, errUpdate := manager.Update(context.Background(), renewed); errUpdate != nil {
		t.Fatal(errUpdate)
	}
	refuse := func(token string, version uint64) {
		manager.MarkResult(context.Background(), Result{AuthID: "seat", Provider: "claude", Model: refusalModel, AccessToken: token, CredentialVersion: version, Error: refusalError(403)})
	}
	refuse("access-1", 1)
	requireNoRefusal(t, refusalSeatState(t, manager))
	refuse("access-2", 2)
	if refusalSeatState(t, manager).Refusal() == nil {
		t.Fatal("the same failure on the current version was dropped too")
	}
}

func TestCredentialRefusalIgnoresFailedPreparation(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(*Manager, string, string) error
	}{
		{"execute", func(m *Manager, _, model string) error {
			_, err := m.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
			return err
		}},
		{"count tokens", func(m *Manager, _, model string) error {
			_, err := m.ExecuteCount(context.Background(), []string{"claude"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
			return err
		}},
		{"stream", func(m *Manager, _, model string) error {
			_, err := m.ExecuteStream(context.Background(), []string{"claude"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
			return err
		}},
		{"verify", func(m *Manager, id, model string) error {
			_, err := m.VerifyInference(context.Background(), id, model)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executor := &claudeCancellationTestExecutor{
				prepareFn: func(context.Context, *Auth) (*Auth, error) { return nil, refusalError(403) },
			}
			manager, auth, model := newClaudeCancellationTestManager(t, executor, nil)
			if errRun := tc.run(manager, auth.ID, model); errRun == nil {
				t.Fatal("fixture preparation must fail")
			}
			current, _ := manager.GetByID(auth.ID)
			if executor.prepareCalls.Load() == 0 || current.Failed == 0 {
				t.Fatalf("fixture did not record the failed preparation: %d failures", current.Failed)
			}
			requireNoRefusal(t, current)
		})
	}
}

func TestCredentialRefusalIgnoresFailedRenewalAndPoll(t *testing.T) {
	t.Run("renewal", func(t *testing.T) {
		manager := newRefusalManager(t, refusalSeat())
		executor := &mockOAuthErrorExecutor{id: "claude", errToReturn: refusalError(403)}
		manager.RegisterExecutor(executor)
		if _, errRefresh := manager.refreshAuthForRequest(context.Background(), "seat", ""); errRefresh == nil || executor.refreshCalls.Load() == 0 {
			t.Fatalf("fixture renewal must fail: %v", errRefresh)
		}
		requireNoRefusal(t, refusalSeatState(t, manager))
	})
	t.Run("usage poll", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			manager, id, other := newClaudeQuotaManager(t)
			manager.Remove(context.Background(), other)
			polls := make(chan struct{}, 1)
			manager.RegisterExecutor(&claudeQuotaTestPoller{poll: func(context.Context, *Auth) (map[string]QuotaWindow, error) {
				polls <- struct{}{}
				return nil, refusalError(403)
			}})
			manager.StartQuotaPolling(context.Background())
			t.Cleanup(manager.StopQuotaPolling)
			synctest.Wait()
			if len(polls) != 1 {
				t.Fatal("fixture did not poll")
			}
			auth, _ := manager.GetByID(id)
			requireNoRefusal(t, auth)
		})
	})
}

func TestCredentialRefusalEndsOnlyWithAnAnswer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer Result
		ends   bool
	}{
		{"answer on another model", Result{CompletedResponse: true}, true},
		{"token count", Result{CompletedResponse: true, SkipQuotaObservation: true}, false},
		{"answer that did not complete", Result{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager := newRefusalManager(t, refusalSeat())
			if refuseSeat(t, manager, refusalModel, 403) == nil {
				t.Fatal("no refusal recorded")
			}
			tc.answer.AuthID, tc.answer.Provider, tc.answer.Model, tc.answer.Success = "seat", "claude", refusalOtherModel, true
			tc.answer.ExecutionSeq = manager.NextExecutionSeq()
			manager.MarkResult(context.Background(), tc.answer)
			if got := refusalSeatState(t, manager).Refusal(); (got == nil) != tc.ends {
				t.Fatalf("refusal after the answer = %+v, want ended %t", got, tc.ends)
			}
		})
	}
}

func TestCredentialRefusalSurvivesAnswerSentBefore(t *testing.T) {
	manager := newRefusalManager(t, refusalSeat())
	answer := func(seq uint64) {
		manager.MarkResult(context.Background(), Result{AuthID: "seat", Provider: "claude", Model: refusalOtherModel, Success: true, CompletedResponse: true, ExecutionSeq: seq})
	}
	inFlight := manager.NextExecutionSeq()
	if refuseSeat(t, manager, refusalModel, 403) == nil {
		t.Fatal("no refusal recorded")
	}
	answer(inFlight)
	if refusalSeatState(t, manager).Refusal() == nil {
		t.Fatal("an answer sent before the refusal ended it")
	}
	answer(manager.NextExecutionSeq())
	requireNoRefusal(t, refusalSeatState(t, manager))
}

// The answer ends the refusal even when another limit keeps the hub from calling
// the seat verified: that part of the condition speaks of the seat, not of the answer.
func TestCredentialRefusalEndsUnderAnotherLimit(t *testing.T) {
	auth := &Auth{ID: "seat", Provider: "claude", Status: StatusActive}
	ApplyCredentialResult(auth, Result{Model: refusalModel, Error: refusalError(403)}, refusalStart, CredentialResultPolicy{})
	hour := time.Hour
	ApplyCredentialResult(auth, Result{Model: refusalModel, CredentialScope: true, RetryAfter: &hour, Error: refusalError(429)}, refusalStart.Add(time.Minute), CredentialResultPolicy{})
	requireRefusal(t, auth, "forbidden", 403, refusalStart, refusalModel)
	ApplyCredentialResult(auth, Result{Model: refusalOtherModel, Success: true, CompletedResponse: true}, refusalStart.Add(2*time.Minute), CredentialResultPolicy{})
	if auth.InferenceVerified {
		t.Fatal("fixture must hold the seat's quota limit")
	}
	requireNoRefusal(t, auth)
}

func TestCredentialRefusalAcrossRecordChanges(t *testing.T) {
	update := func(change func(*Auth)) func(*testing.T, *Manager) {
		return func(t *testing.T, manager *Manager) {
			t.Helper()
			auth := refusalSeat()
			change(auth)
			if _, errUpdate := manager.Update(context.Background(), auth); errUpdate != nil {
				t.Fatal(errUpdate)
			}
		}
	}
	for _, tc := range []struct {
		name   string
		change func(*testing.T, *Manager)
		ends   bool
	}{
		{"new sign-in", update(func(auth *Auth) {
			auth.Metadata["access_token"], auth.Metadata["refresh_token"] = "access-2", "grant-2"
		}), true},
		{"new API key", update(func(auth *Auth) {
			auth.Metadata = nil
			auth.Attributes = map[string]string{AttributeAPIKey: "key-2", AttributeAuthKind: AuthKindAPIKey}
		}), true},
		{"same grant, another setting", update(func(auth *Auth) { auth.Metadata["note"] = "changed" }), false},
		{"disabled and enabled", func(t *testing.T, manager *Manager) {
			update(func(auth *Auth) { auth.Disabled, auth.Status = true, StatusDisabled })(t, manager)
			if refusalSeatState(t, manager).Refusal() == nil {
				t.Fatal("disabling the seat ended the refusal")
			}
			update(func(*Auth) {})(t, manager)
		}, false},
		{"automatic renewal", func(t *testing.T, manager *Manager) {
			manager.RegisterExecutor(&claudeCancellationTestExecutor{refreshFn: func(_ context.Context, auth *Auth) (*Auth, error) {
				renewed := auth.Clone()
				renewed.Metadata["access_token"], renewed.Metadata["refresh_token"] = "access-2", "grant-2"
				return renewed, nil
			}})
			renewed, errRefresh := manager.refreshAuthForRequest(context.Background(), "seat", "")
			if errRefresh != nil || renewed.Metadata["access_token"] != "access-2" {
				t.Fatalf("fixture renewal: %+v, %v", renewed, errRefresh)
			}
		}, false},
		{"operator's reset", func(t *testing.T, manager *Manager) {
			refuseSeat(t, manager, refusalOtherModel, 429)
			if held := CooldownSnapshotForAuth(refusalSeatState(t, manager), time.Now()); len(held) != 2 {
				t.Fatalf("fixture cooldowns = %+v", held)
			}
			if _, _, errReset := manager.ResetQuota(context.Background(), "seat"); errReset != nil {
				t.Fatal(errReset)
			}
			if left := CooldownSnapshotForAuth(refusalSeatState(t, manager), time.Now()); len(left) != 1 {
				t.Fatalf("fixture reset left %+v", left)
			}
		}, false},
		{"metadata write", func(t *testing.T, manager *Manager) {
			if saved, _ := manager.PersistMetadataEntry(context.Background(), "seat", 0, "note", "changed", nil); !saved {
				t.Fatal("fixture metadata write failed")
			}
		}, false},
		{"cooling switched off", func(_ *testing.T, manager *Manager) {
			manager.SetConfig(&config.Config{DisableCooling: true})
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager := newRefusalManager(t, refusalSeat())
			before := refuseSeat(t, manager, refusalModel, 403)
			if before == nil {
				t.Fatal("no refusal recorded")
			}
			tc.change(t, manager)
			after := refusalSeatState(t, manager)
			if tc.ends {
				requireNoRefusal(t, after)
				return
			}
			requireRefusal(t, after, "forbidden", 403, before.Since, refusalModel)
		})
	}
}

func TestCredentialRefusalThroughExecute(t *testing.T) {
	var answer error
	executor := &claudeCancellationTestExecutor{executeFn: func(context.Context, *Auth) (cliproxyexecutor.Response, error) {
		return cliproxyexecutor.Response{Payload: []byte(`{"type":"message","stop_reason":"end_turn","content":[]}`)}, answer
	}}
	manager, auth, model := newClaudeCancellationTestManager(t, executor, nil)
	// Without timers the refused seat stays selectable for the second request.
	manager.SetConfig(&config.Config{DisableCooling: true})
	run := func() error {
		_, errExecute := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
		return errExecute
	}
	answer = refusalError(403)
	if errExecute := run(); errExecute == nil {
		t.Fatal("fixture request must be refused")
	}
	current, _ := manager.GetByID(auth.ID)
	if got := current.Refusal(); got == nil || got.Reason != "forbidden" || !slices.Equal(got.Models, []string{model}) {
		t.Fatalf("refusal = %+v", got)
	}
	answer = nil
	if errExecute := run(); errExecute != nil {
		t.Fatal(errExecute)
	}
	current, _ = manager.GetByID(auth.ID)
	if !current.InferenceVerified {
		t.Fatal("fixture answer did not complete")
	}
	requireNoRefusal(t, current)
}

func newStoredRefusalManager(t *testing.T, store CooldownStateStore, auth *Auth) *Manager {
	t.Helper()
	manager := NewManager(nil, nil, nil)
	manager.SetCooldownStateStore(store)
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatal(errRegister)
	}
	if errRestore := manager.RestoreCooldownStates(context.Background()); errRestore != nil {
		t.Fatal(errRestore)
	}
	return manager
}

// dropRefusalTimers leaves the seat without a running cooldown, as after 30
// minutes, and saves that state.
func dropRefusalTimers(t *testing.T, manager *Manager) {
	t.Helper()
	manager.SetConfig(&config.Config{DisableCooling: true})
	manager.PersistCooldownStates(context.Background())
	if left := CooldownSnapshotForAuth(refusalSeatState(t, manager), time.Now()); len(left) != 0 {
		t.Fatalf("fixture left %+v", left)
	}
}

func TestCredentialRefusalSavedWithCooldowns(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(*testing.T, *Manager)
	}{
		{"timer running", func(*testing.T, *Manager) {}},
		{"no timer left", func(t *testing.T, manager *Manager) {
			dropRefusalTimers(t, manager)
		}},
		{"seat disabled", func(t *testing.T, manager *Manager) {
			disabled := refusalSeat()
			disabled.Disabled, disabled.Status = true, StatusDisabled
			if _, errUpdate := manager.Update(context.Background(), disabled); errUpdate != nil {
				t.Fatal(errUpdate)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := NewFileCooldownStateStore(filepath.Join(t.TempDir(), "state"))
			manager := newStoredRefusalManager(t, store, refusalSeat())
			before := refuseSeat(t, manager, refusalModel, 403)
			if before == nil {
				t.Fatal("no refusal recorded")
			}
			tc.prepare(t, manager)
			stored := refusalSeatState(t, manager)
			seat := refusalSeat()
			seat.Disabled, seat.Status = stored.Disabled, stored.Status
			if seat.Status == StatusError {
				seat.Status = StatusActive
			}

			restarted := newStoredRefusalManager(t, store, seat)
			requireRefusal(t, refusalSeatState(t, restarted), "forbidden", 403, before.Since, refusalModel)
			restarted.MarkResult(context.Background(), Result{AuthID: "seat", Provider: "claude", Model: refusalOtherModel, Success: true, CompletedResponse: true, ExecutionSeq: restarted.NextExecutionSeq()})
			requireNoRefusal(t, refusalSeatState(t, restarted))
			requireNoRefusal(t, refusalSeatState(t, newStoredRefusalManager(t, store, refusalSeat())))
		})
	}
}

// A refusal has no end time, so results that leave it alone must not save it again.
func TestCredentialRefusalIsSavedOnlyWhenItChanges(t *testing.T) {
	store := &recordingCooldownStateStore{}
	manager := newStoredRefusalManager(t, store, refusalSeat())
	manager.SetConfig(&config.Config{DisableCooling: true})
	refuseSeat(t, manager, refusalModel, 403)
	saved := store.saveCount.Load()
	if saved == 0 {
		t.Fatal("the refusal was not saved")
	}
	for range 3 {
		manager.MarkResult(context.Background(), Result{AuthID: "seat", Provider: "claude", Model: refusalModel, Success: true, SkipQuotaObservation: true, ExecutionSeq: manager.NextExecutionSeq()})
	}
	if got := store.saveCount.Load(); got != saved {
		t.Fatalf("token counts saved the unchanged refusal %d more times", got-saved)
	}
	refuseSeat(t, manager, refusalOtherModel, 403)
	if got := store.saveCount.Load(); got != saved+1 {
		t.Fatalf("a second refused model saved %d times, want 1", got-saved)
	}
}

func TestCredentialRefusalNewSignInClearsTheSavedOne(t *testing.T) {
	store := &recordingCooldownStateStore{}
	manager := newStoredRefusalManager(t, store, refusalSeat())
	savedRefusal := func() bool {
		return slices.ContainsFunc(store.savedRecords(), func(record CooldownStateRecord) bool { return record.Refusal != nil })
	}
	refuseSeat(t, manager, refusalModel, 403)
	dropRefusalTimers(t, manager)
	if !savedRefusal() {
		t.Fatal("the refusal was not saved")
	}
	signedIn := refusalSeat()
	signedIn.Metadata["access_token"], signedIn.Metadata["refresh_token"] = "access-2", "grant-2"
	if _, errUpdate := manager.Update(context.Background(), signedIn); errUpdate != nil {
		t.Fatal(errUpdate)
	}
	if savedRefusal() {
		t.Fatal("the saved refusal outlived the new sign-in")
	}
}

// A config reload restores the saved state onto a running hub. What the hub has
// seen on the seat since its start is newer than any file.
func TestCredentialRefusalRestoreYieldsToTheRunningHub(t *testing.T) {
	store := &recordingCooldownStateStore{load: []CooldownStateRecord{{
		Provider: "claude", AuthID: "seat", UpdatedAt: refusalStart,
		Refusal: &CredentialRefusal{Reason: "forbidden", HTTPStatus: 403, Since: refusalStart, Models: []string{refusalModel}},
	}}}
	manager := newRefusalManager(t, refusalSeat())
	manager.MarkResult(context.Background(), Result{AuthID: "seat", Provider: "claude", Model: refusalModel, Success: true, CompletedResponse: true})
	manager.SetCooldownStateStore(store)
	if errRestore := manager.RestoreCooldownStates(context.Background()); errRestore != nil {
		t.Fatal(errRestore)
	}
	requireNoRefusal(t, refusalSeatState(t, manager))

	fresh := newStoredRefusalManager(t, store, refusalSeat())
	requireRefusal(t, refusalSeatState(t, fresh), "forbidden", 403, refusalStart, refusalModel)
	store.load[0].Refusal = &CredentialRefusal{Reason: "made up", HTTPStatus: 418, Since: refusalStart}
	requireNoRefusal(t, refusalSeatState(t, newStoredRefusalManager(t, store, refusalSeat())))
}

func TestCredentialRefusalLeavesSDKCooldownRecordsAlone(t *testing.T) {
	auth := &Auth{ID: "seat", Provider: "claude", Status: StatusActive}
	ApplyCredentialResult(auth, Result{Model: refusalModel, Error: refusalError(403)}, refusalStart, CredentialResultPolicy{})
	if auth.Refusal() == nil {
		t.Fatal("no refusal recorded")
	}
	if records := CredentialCooldowns(auth, refusalStart.Add(31*time.Minute), false); len(records) != 0 {
		t.Fatalf("a refusal alone became a cooldown: %+v", records)
	}
}

type unsentTestError struct{ error }

func (e unsentTestError) Unwrap() error { return e.error }
func (unsentTestError) IsUnsent() bool  { return true }

// An executor may report through the stream that it never sent the request.
func TestCredentialRefusalIgnoresUnsentStream(t *testing.T) {
	for _, unsent := range []bool{true, false} {
		failure := error(refusalError(403))
		if unsent {
			failure = unsentTestError{failure}
		}
		executor := &claudeCancellationTestExecutor{streamFn: func(context.Context, *Auth) (*cliproxyexecutor.StreamResult, error) {
			chunks := make(chan cliproxyexecutor.StreamChunk, 1)
			chunks <- cliproxyexecutor.StreamChunk{Err: failure}
			close(chunks)
			return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
		}}
		manager, auth, model := newClaudeCancellationTestManager(t, executor, nil)
		result, errStream := manager.ExecuteStream(context.Background(), []string{"claude"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
		if errStream == nil {
			// The failure of the first chunk is delivered through the stream.
			for range result.Chunks {
			}
		}
		current, _ := manager.GetByID(auth.ID)
		if got := current.Refusal(); current.Failed != 1 || (got == nil) != unsent {
			t.Fatalf("unsent %t: %d failures, refusal %+v", unsent, current.Failed, got)
		}
	}
}

// Binding a new SIWC sign-in is a sign-in as well, and the saved refusal ends with it.
func TestCredentialRefusalAcrossSIWCBind(t *testing.T) {
	const model = "gpt-6-astra"
	for _, tc := range []struct {
		name, account string
		timer, ends   bool
	}{
		{"timer running", "account", true, true},
		{"restarted with no timer left", "account", false, true},
		{"failed bind", "another account", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, seat, path, _ := setupSIWCBinding(t, "auth.json")
			store := NewFileCooldownStateStore(filepath.Join(t.TempDir(), "state"))
			manager.SetCooldownStateStore(store)
			restart := func() (*Manager, *Auth) {
				t.Helper()
				restarted := newStoredRefusalManager(t, store, &Auth{ID: seat.ID, Provider: "codex", FileName: seat.FileName, Attributes: map[string]string{"path": path}, Metadata: readBindingDisk(t, path), Status: StatusActive})
				restarted.SetConfig(&config.Config{AuthDir: filepath.Dir(path)})
				restored, _ := restarted.GetByID(seat.ID)
				return restarted, restored
			}
			manager.MarkResult(context.Background(), Result{AuthID: seat.ID, Provider: "codex", Model: model, ExecutionSeq: manager.NextExecutionSeq(), Error: refusalError(401)})
			seat, _ = manager.GetByID(seat.ID)
			before := seat.Refusal()
			if before == nil {
				t.Fatal("no refusal recorded")
			}
			if !tc.timer {
				// Only the refusal is left, so nothing but its end makes the bind save.
				manager.SetConfig(&config.Config{DisableCooling: true})
				manager.PersistCooldownStates(context.Background())
				manager, seat = restart()
				if len(seat.ModelStates) != 0 || seat.LastError != nil {
					t.Fatalf("fixture restored %+v, %v", seat.ModelStates, seat.LastError)
				}
			}
			requireRefusal(t, seat, "unauthorized", 401, before.Since, model)

			if _, errBind := manager.BindCodexSIWC(context.Background(), seat.ID, seat.RegistrationEpoch, tc.account, bindingTokens("bound")); (errBind == nil) != tc.ends {
				t.Fatalf("fixture bind: %v", errBind)
			}
			live, _ := manager.GetByID(seat.ID)
			_, restored := restart()
			for _, after := range []*Auth{live, restored} {
				if tc.ends {
					requireNoRefusal(t, after)
				} else {
					requireRefusal(t, after, "unauthorized", 401, before.Since, model)
				}
			}
		})
	}
}

// A token that changes while a request is prepared is no sign-in. The same change
// by an ordinary update is one.
func TestCredentialRefusalAcrossPreparedTokenChange(t *testing.T) {
	newToken := func(auth *Auth) { auth.Metadata["access_token"] = "access-2" }
	for _, tc := range []struct {
		name         string
		seat, change func(*Auth)
	}{
		{"new token", func(*Auth) {}, newToken},
		{"new token beside a rejected renewal token", func(auth *Auth) {
			auth.RequiresSignIn, auth.RejectedRefreshToken = true, "grant-1"
		}, newToken},
		{"new API key", func(auth *Auth) {
			auth.Metadata = nil
			auth.Attributes = map[string]string{AttributeAPIKey: "key-1", AttributeAuthKind: AuthKindAPIKey}
		}, func(auth *Auth) { auth.Attributes[AttributeAPIKey] = "key-2" }},
	} {
		for _, prepared := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, prepared %t", tc.name, prepared), func(t *testing.T) {
				seat := refusalSeat()
				tc.seat(seat)
				manager := newRefusalManager(t, seat)
				before := refuseSeat(t, manager, refusalModel, 403)
				if before == nil {
					t.Fatal("no refusal recorded")
				}
				base := refusalSeatState(t, manager)
				next := base.Clone()
				tc.change(next)
				var errUpdate error
				if prepared {
					_, errUpdate = manager.UpdatePreparedAuth(context.Background(), base, next)
				} else {
					_, errUpdate = manager.Update(context.Background(), next)
				}
				if errUpdate != nil {
					t.Fatal(errUpdate)
				}
				after := refusalSeatState(t, manager)
				if !secretGrantChanged(base, after) || after.RequiresSignIn != seat.RequiresSignIn {
					t.Fatal("fixture change did not take the branch under test")
				}
				if prepared {
					requireRefusal(t, after, "forbidden", 403, before.Since, refusalModel)
				} else {
					requireNoRefusal(t, after)
				}
			})
		}
	}
}

func TestCredentialRefusalThroughPreparation(t *testing.T) {
	executor := &claudeCancellationTestExecutor{
		prepareFn: func(_ context.Context, auth *Auth) (*Auth, error) {
			auth.Metadata["access_token"] = "access-token-2"
			return auth, nil
		},
		executeFn: func(context.Context, *Auth) (cliproxyexecutor.Response, error) {
			return cliproxyexecutor.Response{}, &Error{HTTPStatus: 500, Message: "server error"}
		},
	}
	manager, auth, model := newClaudeCancellationTestManager(t, executor, nil)
	// Without timers the refused seat stays selectable.
	manager.SetConfig(&config.Config{DisableCooling: true})
	manager.MarkResult(context.Background(), Result{AuthID: auth.ID, Provider: "claude", Model: model, ExecutionSeq: manager.NextExecutionSeq(), Error: refusalError(403)})
	refused, _ := manager.GetByID(auth.ID)
	before := refused.Refusal()
	if before == nil {
		t.Fatal("no refusal recorded")
	}
	_, errExecute := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
	after, _ := manager.GetByID(auth.ID)
	if errExecute == nil || executor.executeCalls.Load() == 0 || after.Metadata["access_token"] != "access-token-2" {
		t.Fatalf("fixture request: %v, %d sent, token %v", errExecute, executor.executeCalls.Load(), after.Metadata["access_token"])
	}
	requireRefusal(t, after, "forbidden", 403, before.Since, model)
}
