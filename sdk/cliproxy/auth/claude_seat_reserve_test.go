package auth

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	reserveOpus  = "claude-opus-5-5"
	reserveHaiku = "claude-haiku-5-5"
	reserveFable = "claude-fable-5-2"
)

var reservePoll = 5 * time.Minute

// reserveSeat is a Claude seat with the given ceilings and figures, all
// observed at observedAt, read by a hub that polls every five minutes.
func reserveSeat(caps map[string]any, figures map[string]float64, observedAt, now time.Time) *Auth {
	auth := &Auth{ID: "reserve-seat.json", FileName: "reserve-seat.json", Provider: "claude", Status: StatusActive,
		Metadata: map[string]any{"access_token": "test-only-token"}}
	if caps != nil {
		auth.Metadata[SeatReserveCapsKey] = caps
	}
	auth.Quota.Windows = map[string]QuotaWindow{}
	for window, used := range figures {
		auth.Quota.Windows[window] = QuotaWindow{Utilization: used, ObservedAt: observedAt, ResetsAt: now.Add(48 * time.Hour)}
	}
	auth.Quota.usagePolicy = &quotaUsagePolicy{modelWindows: map[string][]string{"Fable": {quotaFable, reserveFable}},
		maxAge: 2 * reservePoll, pollInterval: reservePoll}
	return auth
}

func reserveBlocked(t *testing.T, auth *Auth, model string, now time.Time) bool {
	t.Helper()
	blocked, reason, _ := isAuthBlockedForModel(auth, model, now)
	if blocked && reason != blockReasonCooldown {
		t.Fatalf("%s blocked for reason %v, want a cooldown (the 429 refusal)", model, reason)
	}
	return blocked
}

func TestSeatReserveFableCeilingHoldsFableOnly(t *testing.T) {
	now := time.Now()
	caps := map[string]any{"Fable": 80.0}
	auth := reserveSeat(caps, map[string]float64{"Fable": 80, "seven_day": 50}, now, now)
	for _, model := range []string{quotaFable, reserveFable, reserveFable + "(high)"} {
		if !reserveBlocked(t, auth, model, now) {
			t.Errorf("%s served at the Fable ceiling", model)
		}
	}
	for _, model := range []string{reserveOpus, reserveHaiku} {
		if reserveBlocked(t, auth, model, now) {
			t.Errorf("the Fable ceiling holds %s", model)
		}
	}
	_, _, next := isAuthBlockedForModel(auth, reserveFable, now)
	if want := auth.Quota.Windows["Fable"].ResetsAt; !next.Equal(want) {
		t.Errorf("hold opens at %v, want the Fable reset %v", next, want)
	}
	under := reserveSeat(caps, map[string]float64{"Fable": 79, "seven_day": 50}, now, now)
	if reserveBlocked(t, under, reserveFable, now) {
		t.Error("Fable held under its ceiling")
	}
}

func TestSeatReserveWeeklyCeilingHoldsEveryModel(t *testing.T) {
	now := time.Now()
	auth := reserveSeat(map[string]any{"Fable": 80.0, "seven_day": 70.0}, map[string]float64{"Fable": 20, "seven_day": 70}, now, now)
	for _, model := range []string{reserveOpus, reserveHaiku, reserveFable, ""} {
		if !reserveBlocked(t, auth, model, now) {
			t.Errorf("%q served at the weekly ceiling", model)
		}
	}
	open := reserveSeat(map[string]any{"Fable": 80.0, "seven_day": 70.0}, map[string]float64{"Fable": 20, "seven_day": 69}, now, now)
	for _, model := range []string{reserveOpus, reserveHaiku, reserveFable} {
		if reserveBlocked(t, open, model, now) {
			t.Errorf("%s held under both ceilings", model)
		}
	}
}

func TestSeatReserveStaleOrMissingFigureHolds(t *testing.T) {
	now := time.Now()
	both := map[string]any{"Fable": 80.0, "seven_day": 70.0}
	for _, tc := range []struct {
		name        string
		auth        func() *Auth
		held, other bool // held: Fable; other: Opus and Haiku
	}{
		{"no figure since a restart", func() *Auth {
			return reserveSeat(map[string]any{"Fable": 80.0}, nil, now, now)
		}, true, false},
		{"Fable figure older than three polls", func() *Auth {
			auth := reserveSeat(both, map[string]float64{"Fable": 10, "seven_day": 10}, now, now)
			auth.Quota.Windows["Fable"] = QuotaWindow{Utilization: 10, ObservedAt: now.Add(-16 * time.Minute), ResetsAt: now.Add(time.Hour)}
			return auth
		}, true, false},
		{"Fable figure ten minutes old is fresh", func() *Auth {
			return reserveSeat(both, map[string]float64{"Fable": 10, "seven_day": 10}, now.Add(-10*time.Minute), now)
		}, false, false},
		{"7-day figure stale", func() *Auth {
			auth := reserveSeat(both, map[string]float64{"Fable": 10, "seven_day": 10}, now, now)
			auth.Quota.Windows["seven_day"] = QuotaWindow{Utilization: 10, ObservedAt: now.Add(-time.Hour), ResetsAt: now.Add(time.Hour)}
			return auth
		}, true, true},
		{"7-day figure missing", func() *Auth {
			return reserveSeat(both, map[string]float64{"Fable": 10}, now, now)
		}, true, true},
		{"Fable window already reset", func() *Auth {
			auth := reserveSeat(both, map[string]float64{"Fable": 10, "seven_day": 10}, now, now)
			auth.Quota.Windows["Fable"] = QuotaWindow{Utilization: 10, ObservedAt: now, ResetsAt: now.Add(-time.Minute)}
			return auth
		}, true, false},
		{"unreadable ceilings", func() *Auth {
			return reserveSeat(map[string]any{"Fable": "eighty"}, map[string]float64{"Fable": 10, "seven_day": 10}, now, now)
		}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := tc.auth()
			if got := reserveBlocked(t, auth, reserveFable, now); got != tc.held {
				t.Errorf("Fable held = %v, want %v", got, tc.held)
			}
			for _, model := range []string{reserveOpus, reserveHaiku} {
				if got := reserveBlocked(t, auth, model, now); got != tc.other {
					t.Errorf("%s held = %v, want %v", model, got, tc.other)
				}
			}
		})
	}
}

func TestSeatReserveNoCeilingsLeavesSeatAlone(t *testing.T) {
	now := time.Now()
	for _, auth := range []*Auth{
		reserveSeat(nil, nil, now, now),
		reserveSeat(map[string]any{}, nil, now, now),
		func() *Auth {
			auth := reserveSeat(map[string]any{"seven_day": 70.0}, map[string]float64{"seven_day": 90}, now, now)
			auth.Provider = "codex"
			return auth
		}(),
	} {
		if reserveBlocked(t, auth, reserveFable, now) {
			t.Errorf("seat %s/%v held without a Claude reserve", auth.Provider, auth.Metadata[SeatReserveCapsKey])
		}
	}
}

// A capped window that a fresh full usage read does not carry counts as zero,
// as the hub's cap guard reads it, so the seat opens. A partial read, or a
// full read older than the stale bound (the reads since have failed), proves
// nothing about the window and leaves the seat stale.
func TestSeatReserveWindowAbsentFromFullReadCountsAsZero(t *testing.T) {
	m, seat, _ := newAdvisoryQuotaManager(t, "claude")
	m.mu.Lock()
	m.auths[seat.ID].Metadata[SeatReserveCapsKey] = map[string]any{"Fable": 80.0}
	m.mu.Unlock()
	cfg := m.runtimeConfig.Load().(*config.Config)
	fable := func(at time.Time) (SeatReserveWindow, bool) {
		t.Helper()
		current, _ := m.GetByID(seat.ID)
		view, ok := SeatReserveStatus(current, at)
		if !ok || len(view.Windows) != 1 || view.Windows[0].Window != "Fable" {
			t.Fatalf("reserve view = %+v (ok %v), want the Fable ceiling alone", view, ok)
		}
		blocked, _ := seatReserveBlock(current, reserveFable, at)
		return view.Windows[0], blocked
	}

	start := time.Now()
	partial := map[string]QuotaWindow{"seven_day": {Utilization: 10, ResetsAt: start.Add(24 * time.Hour), ObservedAt: start}}
	m.applyClaudeQuotaUsage(context.Background(), cfg, seat, partial, start)
	if window, blocked := fable(start); window.State != SeatReserveStateStale || !blocked {
		t.Fatalf("after a partial read without Fable: %s (blocked %v), want stale and held", window.State, blocked)
	}

	applyAdvisoryQuota(m, seat, advisoryQuotaWindows(start, 85), `{}`, start)
	if window, blocked := fable(start); window.State != SeatReserveStateHeld || !blocked {
		t.Fatalf("after a full read at Fable 85: %s (blocked %v), want held", window.State, blocked)
	}

	// The Fable window resets and the next full read no longer carries it.
	reset := start.Add(time.Minute)
	omitted := advisoryQuotaWindows(reset, 10)
	delete(omitted, "Fable")
	applyAdvisoryQuota(m, seat, omitted, `{}`, reset)
	window, blocked := fable(reset)
	if window.State != SeatReserveStateOpen || blocked {
		t.Errorf("after a full read without Fable: %s (blocked %v), want open", window.State, blocked)
	}
	if window.Utilization == nil || *window.Utilization != 0 || window.ObservedAt == nil || !window.ObservedAt.Equal(reset) {
		t.Errorf("after a full read without Fable: utilization %v at %v, want 0 at the read %v", window.Utilization, window.ObservedAt, reset)
	}

	// No full read since: the omission ages out with the read and proves nothing.
	aged := reset.Add(3*time.Minute + time.Second)
	if window, blocked := fable(aged); window.State != SeatReserveStateStale || !blocked {
		t.Errorf("three polls after the last full read: %s (blocked %v), want stale and held", window.State, blocked)
	}
}

func TestSeatReserveOverrideLiftsBothUntilItsEnd(t *testing.T) {
	now := time.Now()
	auth := reserveSeat(map[string]any{"Fable": 80.0, "seven_day": 70.0}, map[string]float64{"Fable": 90, "seven_day": 90}, now, now)
	until := now.Add(time.Hour)
	auth.Metadata[SeatReserveOverrideKey] = SeatReserveOverride{Until: until, At: now, By: "panel", Reason: "test"}.Metadata()
	for _, model := range []string{reserveFable, reserveOpus, reserveHaiku} {
		if reserveBlocked(t, auth, model, now) {
			t.Errorf("%s held under an override", model)
		}
	}
	view, _ := SeatReserveStatus(auth, now)
	if !view.Lifted || len(view.Held) != 0 || view.Override == nil || view.Override.By != "panel" {
		t.Fatalf("override view = %+v", view)
	}
	for _, window := range view.Windows {
		if window.State != SeatReserveStateLifted {
			t.Errorf("%s state = %s, want lifted", window.Window, window.State)
		}
	}
	after := until.Add(time.Second)
	for _, model := range []string{reserveFable, reserveOpus, reserveHaiku} {
		if !reserveBlocked(t, auth, model, after) {
			t.Errorf("%s still served after the override expired", model)
		}
	}
	expired, _ := SeatReserveStatus(auth, after)
	if expired.Lifted || expired.Override == nil || !expired.Override.Until.Equal(until.UTC().Truncate(time.Second)) {
		t.Errorf("expired override record = %+v", expired.Override)
	}
}

func TestSeatReserveOverrideOfNamedWindowOnly(t *testing.T) {
	now := time.Now()
	auth := reserveSeat(map[string]any{"Fable": 80.0, "seven_day": 70.0}, map[string]float64{"Fable": 90, "seven_day": 50}, now, now)
	auth.Metadata[SeatReserveOverrideKey] = SeatReserveOverride{Until: now.Add(time.Hour), At: now, By: "api", Windows: []string{"Fable"}}.Metadata()
	if reserveBlocked(t, auth, reserveFable, now) {
		t.Error("Fable held under a Fable override")
	}
	auth.Quota.Windows["seven_day"] = QuotaWindow{Utilization: 75, ObservedAt: now, ResetsAt: now.Add(time.Hour)}
	if !reserveBlocked(t, auth, reserveFable, now) || !reserveBlocked(t, auth, reserveOpus, now) {
		t.Error("a Fable-only override lifted the weekly ceiling")
	}
}

func TestSeatReserveOverrideBound(t *testing.T) {
	now := time.Now()
	auth := reserveSeat(map[string]any{"Fable": 80.0, "seven_day": 70.0}, nil, now, now)
	if got := SeatReserveOverrideBound(auth, nil, now); !got.Equal(now.Add(seatReserveUnknownResetBound)) {
		t.Errorf("bound with no reset = %v, want a day", got)
	}
	fableReset, weekReset := now.Add(30*time.Hour), now.Add(10*time.Hour)
	auth.Quota.Windows = map[string]QuotaWindow{
		"Fable":     {Utilization: 90, ObservedAt: now, ResetsAt: fableReset},
		"seven_day": {Utilization: 90, ObservedAt: now, ResetsAt: weekReset},
	}
	if got := SeatReserveOverrideBound(auth, nil, now); !got.Equal(weekReset) {
		t.Errorf("bound = %v, want the first reset %v", got, weekReset)
	}
	if got := SeatReserveOverrideBound(auth, []string{"Fable"}, now); !got.Equal(fableReset) {
		t.Errorf("Fable-only bound = %v, want %v", got, fableReset)
	}
}

func TestParseSeatReserveCaps(t *testing.T) {
	if caps, err := ParseSeatReserveCaps(map[string]any{"Fable": 80.0, "seven_day": "70"}); err != nil || caps["Fable"] != 80 || caps["seven_day"] != 70 {
		t.Fatalf("caps = %v, %v", caps, err)
	}
	for _, bad := range []any{"80", []any{80}, map[string]any{"Fable": 0.0}, map[string]any{"Fable": 101.0},
		map[string]any{" Fable": 80.0}, map[string]any{"": 80.0}, map[string]any{"Fable": true}} {
		if _, err := ParseSeatReserveCaps(bad); err == nil {
			t.Errorf("accepted %#v", bad)
		}
	}
}

// reserveFixtureSeat writes ceilings into a fixture seat and reports its figures.
func reserveFixtureSeat(t *testing.T, f *seatRoutingFixture, id string, caps map[string]any, fable, week float64) {
	t.Helper()
	auth, _ := f.m.GetByID(id)
	if caps != nil {
		auth.Metadata[SeatReserveCapsKey] = caps
	}
	if _, errUpdate := f.m.Update(context.Background(), auth); errUpdate != nil {
		t.Fatal(errUpdate)
	}
	now := time.Now()
	auth, _ = f.m.GetByID(id)
	f.m.applyTestClaudeQuotaUsage(context.Background(), f.m.runtimeConfig.Load().(*config.Config), auth,
		map[string]QuotaWindow{
			"Fable":     {Utilization: fable, ResetsAt: now.Add(24 * time.Hour)},
			"five_hour": {Utilization: 10, ResetsAt: now.Add(time.Hour)},
			"seven_day": {Utilization: week, ResetsAt: now.Add(48 * time.Hour)},
		}, now)
}

func (f *seatRoutingFixture) attempt(client, model string) (string, error) {
	payload := []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"hello"}]}`)
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: payload,
		Headers: http.Header{"X-Session-Id": []string{client}}}
	response, errExecute := f.m.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{Model: model, Payload: payload}, opts)
	return string(response.Payload), errExecute
}

func TestSeatReserveRefusesWhenEveryOtherSeatIsOut(t *testing.T) {
	f := newSeatRoutingFixture(t, &RoundRobinSelector{})
	reserved, other := f.ids[0], f.ids[1]
	reserveFixtureSeat(t, f, reserved, map[string]any{"Fable": 80.0, "seven_day": 70.0}, 80, 50)
	reserveFixtureSeat(t, f, other, nil, 100, 50) // At the hub's own 100 cap: out of Fable.
	_, errFable := f.attempt("fable-client", quotaFable)
	var cooldown *modelCooldownError
	if !errors.As(errFable, &cooldown) || cooldown.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("Fable with every other seat out = %v, want a 429 refusal", errFable)
	}
	for _, attempt := range f.attempts {
		if attempt == reserved {
			t.Fatal("the reserved seat served Fable above its ceiling")
		}
	}
	if got, errOpus := f.attempt("opus-client", seatOpus); errOpus != nil || got == "" {
		t.Fatalf("Opus refused by a Fable ceiling: %q, %v", got, errOpus)
	}
}

func TestSeatReserveWeeklyHeldSeatIsNotAnOpusPlacementTarget(t *testing.T) {
	f := newSeatRoutingFixture(t, &RoundRobinSelector{})
	reserved, other := f.ids[0], f.ids[1]
	caps := map[string]any{"Fable": 80.0, "seven_day": 70.0}
	// The Opus preference stays: a seat held only at its Fable ceiling takes Opus first.
	reserveFixtureSeat(t, f, reserved, caps, 85, 50)
	reserveFixtureSeat(t, f, other, nil, 10, 10)
	if got, errOpus := f.attempt("opus-client-1", seatOpus); errOpus != nil || got != reserved {
		t.Fatalf("Opus placement = %q, %v; want the Fable-held seat %s", got, errOpus, reserved)
	}
	// At its weekly ceiling the same seat is no longer a target for any model.
	reserveFixtureSeat(t, f, reserved, nil, 85, 70)
	for _, client := range []string{"opus-client-2", "opus-client-1"} {
		if got, errOpus := f.attempt(client, seatOpus); errOpus != nil || got != other {
			t.Fatalf("Opus for %s = %q, %v; want %s", client, got, errOpus, other)
		}
	}
}
