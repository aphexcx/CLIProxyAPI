package auth

import (
	"context"
	"testing"
	"time"
)

// An upload writes the file and then updates the manager. The watcher can take the file in
// between the two; the switch-on then still belongs to the upload, and to no other call.
func TestSwitchOnSeenFirstByTheWatcherBelongsToTheRunningCall(t *testing.T) {
	setDisabled := func(disabled bool) func(*Auth) error {
		return func(auth *Auth) error {
			auth.Disabled = disabled
			auth.Status = StatusActive
			if disabled {
				auth.Status = StatusDisabled
			}
			return nil
		}
	}
	for name, tc := range map[string]struct {
		callStarts func(call, watcher func())
		want       string
	}{
		"a call that was running": {func(call, watcher func()) { call(); watcher() }, "POST /upload"},
		"a call that came later":  {func(call, watcher func()) { watcher(); call() }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			m := NewManager(nil, nil, nil)
			if _, errRegister := m.Register(context.Background(), &Auth{ID: "seat", Provider: "claude", Status: StatusDisabled, Disabled: true}); errRegister != nil {
				t.Fatal(errRegister)
			}
			modify := func(ctx context.Context) {
				t.Helper()
				if _, committed, errModify := m.Modify(ctx, "seat", 0, setDisabled(false)); errModify != nil || !committed {
					t.Fatalf("committed = %v, err = %v", committed, errModify)
				}
			}
			var callCtx context.Context
			tc.callStarts(
				func() { callCtx = WithManagementCall(context.Background(), "POST /upload") },
				func() { modify(context.Background()) },
			)
			auth, _ := m.GetByID("seat")
			seen := auth.SwitchedOn()
			if seen == nil || seen.Call != "" {
				t.Fatalf("after the watcher: switched on = %+v, want one without a call", seen)
			}
			modify(callCtx)
			auth, _ = m.GetByID("seat")
			got := auth.SwitchedOn()
			if got == nil || got.Call != tc.want || !got.At.Equal(seen.At) {
				t.Fatalf("switched on = %+v, want the call %q at %v", got, tc.want, seen.At)
			}
			if time.Since(got.At) < 0 {
				t.Fatalf("switched on in the future: %v", got.At)
			}
		})
	}
}
