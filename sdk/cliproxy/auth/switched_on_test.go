package auth

import (
	"context"
	"testing"
	"time"
)

// An upload writes the file and then updates the manager. The watcher can take the file in
// between the two; the switch-on then still belongs to the upload, and to no other call.
func TestSwitchOnSeenFirstByTheWatcherBelongsToTheRunningCall(t *testing.T) {
	for name, tc := range map[string]struct {
		started time.Duration // when the call started, counted from the switch-on
		want    string
	}{
		"a call that was running": {-time.Second, "POST /upload"},
		"a call that came later":  {time.Second, ""},
	} {
		t.Run(name, func(t *testing.T) {
			m := NewManager(nil, nil, nil)
			if _, errRegister := m.Register(context.Background(), &Auth{ID: "seat", Provider: "claude", Status: StatusDisabled, Disabled: true}); errRegister != nil {
				t.Fatal(errRegister)
			}
			switchOn := func(ctx context.Context) *SwitchedOn {
				t.Helper()
				auth, committed, errModify := m.Modify(ctx, "seat", 0, func(auth *Auth) error {
					auth.Disabled, auth.Status = false, StatusActive
					return nil
				})
				if errModify != nil || !committed || auth.SwitchedOn() == nil {
					t.Fatalf("committed = %v, err = %v, switched on = %v", committed, errModify, auth.SwitchedOn())
				}
				return auth.SwitchedOn()
			}
			seen := switchOn(context.Background())
			if seen.Call != "" {
				t.Fatalf("after the watcher: call = %q, want none", seen.Call)
			}
			call := managementCall{name: "POST /upload", started: seen.At.Add(tc.started)}
			got := switchOn(context.WithValue(context.Background(), managementCallContextKey{}, call))
			if got.Call != tc.want || !got.At.Equal(seen.At) {
				t.Fatalf("switched on = %+v, want the call %q at %v", got, tc.want, seen.At)
			}
		})
	}
}
