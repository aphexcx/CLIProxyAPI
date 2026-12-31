package auth

import (
	"context"
	"time"
)

// SwitchedOn states when a credential was last switched from off to on, and by which
// management call. It lives in memory only, so a restart ends it.
type SwitchedOn struct {
	At time.Time `json:"at"`
	// Call is the method and path of the call. It is empty when no call did it: another
	// program wrote the file, or the hub itself switched the credential back on.
	Call string `json:"call"`
}

type managementCallContextKey struct{}

type managementCall struct {
	name    string
	started time.Time
}

// WithManagementCall returns a derived context for the Manager updates of one management
// call that starts now. The name is the method and path of the call.
func WithManagementCall(ctx context.Context, name string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, managementCallContextKey{}, managementCall{name: name, started: time.Now()})
}

// SwitchedOn returns the last switch-on of the credential, or nil when none is known.
func (a *Auth) SwitchedOn() *SwitchedOn {
	if a == nil || a.switchedOn == nil {
		return nil
	}
	last := *a.switchedOn
	return &last
}

// noteSwitchedOn sets the last switch-on of updated, which replaces existing.
func noteSwitchedOn(ctx context.Context, existing, updated *Auth, now time.Time) {
	last := existing.switchedOn
	updated.switchedOn = last
	if updated.Disabled || updated.Status == StatusDisabled {
		return
	}
	var call managementCall
	if ctx != nil {
		call, _ = ctx.Value(managementCallContextKey{}).(managementCall)
	}
	switch {
	case existing.Disabled || existing.Status == StatusDisabled:
		updated.switchedOn = &SwitchedOn{At: now.UTC(), Call: call.name}
	case last != nil && last.Call == "" && call.name != "" && !last.At.Before(call.started):
		// An upload writes the file first, so the watcher can take the switch-on in
		// before the upload does.
		updated.switchedOn = &SwitchedOn{At: last.At, Call: call.name}
	}
}
