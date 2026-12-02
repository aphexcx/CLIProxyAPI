package auth

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	log "github.com/sirupsen/logrus"
)

// A Claude seat can keep part of its own quota back from the pool: the seat
// file names a ceiling per usage window, and the pool stops using the seat for
// that window's models once the seat's reported usage reaches the ceiling. The
// account-wide windows (five_hour, seven_day) cover every model; a named model
// window (such as Fable) covers only the models mapped to it in
// upstream.claude.quota.model-windows. The hold is evaluated at every pick, so
// it needs no hold record of its own and survives a restart through the file.
//
// The hold is never silently open: a window with no usage figure, a figure
// older than seatReserveStaleAfterPolls poll intervals, or a figure from a
// window that has already reset holds the seat until a fresh read arrives.
// A window that a fresh full usage read omits counts as zero, as the cap
// guard reads it; a partial read or a failed one proves nothing.
// An override, written only by the guarded management route, lifts the
// ceilings until a time no later than the first reset among them.
const (
	// SeatReserveCapsKey holds the seat's ceilings: {"<window>": <percent>}.
	SeatReserveCapsKey = "quota_window_caps"
	// SeatReserveOverrideKey holds the seat's override record.
	SeatReserveOverrideKey = "quota_caps_override"

	// SeatReserveStateOpen means the pool may use the seat for the window.
	SeatReserveStateOpen = "open"
	// SeatReserveStateHeld means the seat's figure is at or above its ceiling.
	SeatReserveStateHeld = "held"
	// SeatReserveStateStale means the seat is held because no fresh figure exists.
	SeatReserveStateStale = "stale"
	// SeatReserveStateLifted means an override lifts the ceiling until its end.
	SeatReserveStateLifted = "lifted"
	// SeatReserveStateInvalid means the seat file's ceilings cannot be read; every model is held.
	SeatReserveStateInvalid = "invalid"

	seatReserveStaleAfterPolls = 3
	// seatReserveUnknownResetBound bounds an override when no window reports a reset time.
	seatReserveUnknownResetBound = 24 * time.Hour
)

// SeatReserveOverride lifts a seat's ceilings until Until. Windows names the
// lifted windows; an empty list lifts every ceiling of the seat.
type SeatReserveOverride struct {
	Until   time.Time `json:"until"`
	At      time.Time `json:"at"`
	By      string    `json:"by"`
	Reason  string    `json:"reason,omitempty"`
	Windows []string  `json:"windows,omitempty"`
}

// Active reports whether the override is in force at now.
func (o SeatReserveOverride) Active(now time.Time) bool {
	return o.Until.After(now)
}

// Lifts reports whether the override covers window.
func (o SeatReserveOverride) Lifts(window string) bool {
	if len(o.Windows) == 0 {
		return true
	}
	for _, lifted := range o.Windows {
		if lifted == window {
			return true
		}
	}
	return false
}

// Metadata is the override as it is stored in the seat file.
func (o SeatReserveOverride) Metadata() map[string]any {
	record := map[string]any{
		"until": o.Until.UTC().Format(time.RFC3339),
		"at":    o.At.UTC().Format(time.RFC3339),
		"by":    o.By,
	}
	if o.Reason != "" {
		record["reason"] = o.Reason
	}
	if len(o.Windows) > 0 {
		windows := make([]any, 0, len(o.Windows))
		for _, window := range o.Windows {
			windows = append(windows, window)
		}
		record["windows"] = windows
	}
	return record
}

// SeatReserveWindow is one ceiling of a seat and how it stands at a moment.
type SeatReserveWindow struct {
	Window      string     `json:"window"`
	Cap         float64    `json:"cap"`
	Utilization *float64   `json:"utilization,omitempty"`
	ObservedAt  *time.Time `json:"observed_at,omitempty"`
	ResetsAt    *time.Time `json:"resets_at,omitempty"`
	State       string     `json:"state"`
	// AllModels is true for an account-wide window, which holds every model.
	AllModels bool      `json:"all_models"`
	Models    []string  `json:"models,omitempty"`
	next      time.Time // When a held window may next open, for the 429's reset.
}

// SeatReserveView is a seat's reserve as the management listing shows it.
type SeatReserveView struct {
	Windows  []SeatReserveWindow  `json:"windows"`
	Override *SeatReserveOverride `json:"override,omitempty"`
	// Lifted is true while the override is in force.
	Lifted bool `json:"lifted"`
	// Held names the windows that hold the seat now (held, stale or invalid).
	Held  []string `json:"held"`
	Error string   `json:"error,omitempty"`
}

// ParseSeatReserveCaps reads the seat file's ceilings. Every ceiling must be a
// number greater than 0 and at most 100, keyed by a non-empty window name.
func ParseSeatReserveCaps(value any) (map[string]float64, error) {
	entries, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s must be an object of window to percent", SeatReserveCapsKey)
	}
	caps := make(map[string]float64, len(entries))
	for window, raw := range entries {
		if strings.TrimSpace(window) == "" || window != strings.TrimSpace(window) {
			return nil, fmt.Errorf("%s contains an invalid window name", SeatReserveCapsKey)
		}
		percent, okNumber := seatReserveNumber(raw)
		if !okNumber || math.IsNaN(percent) || math.IsInf(percent, 0) || percent <= 0 || percent > 100 {
			return nil, fmt.Errorf("%s.%s must be a number greater than 0 and at most 100", SeatReserveCapsKey, window)
		}
		caps[window] = percent
	}
	return caps, nil
}

func seatReserveNumber(value any) (float64, bool) {
	switch typed := value.(type) {
	case float64:
		return typed, true
	case float32:
		return float64(typed), true
	case int:
		return float64(typed), true
	case int64:
		return float64(typed), true
	case json.Number:
		parsed, errParse := typed.Float64()
		return parsed, errParse == nil
	case string:
		parsed, errParse := strconv.ParseFloat(strings.TrimSpace(typed), 64)
		return parsed, errParse == nil
	}
	return 0, false
}

// seatReserveCaps reports the seat's ceilings; present is false when the seat
// has none. Only Claude seats carry a reserve.
func seatReserveCaps(auth *Auth) (caps map[string]float64, present bool, err error) {
	if auth == nil || !strings.EqualFold(auth.Provider, "claude") || auth.Metadata == nil {
		return nil, false, nil
	}
	raw, ok := auth.Metadata[SeatReserveCapsKey]
	if !ok || raw == nil {
		return nil, false, nil
	}
	caps, err = ParseSeatReserveCaps(raw)
	if err == nil && len(caps) == 0 {
		return nil, false, nil
	}
	return caps, true, err
}

// SeatReserveOverrideOf reads the seat file's override record. A record that
// cannot be read lifts nothing.
func SeatReserveOverrideOf(auth *Auth) (SeatReserveOverride, bool) {
	if auth == nil || auth.Metadata == nil {
		return SeatReserveOverride{}, false
	}
	record, ok := auth.Metadata[SeatReserveOverrideKey].(map[string]any)
	if !ok {
		return SeatReserveOverride{}, false
	}
	parseTime := func(key string) time.Time {
		text, _ := record[key].(string)
		parsed, errParse := time.Parse(time.RFC3339, strings.TrimSpace(text))
		if errParse != nil {
			return time.Time{}
		}
		return parsed
	}
	override := SeatReserveOverride{Until: parseTime("until"), At: parseTime("at")}
	override.By, _ = record["by"].(string)
	override.Reason, _ = record["reason"].(string)
	if override.Until.IsZero() || strings.TrimSpace(override.By) == "" {
		return SeatReserveOverride{}, false
	}
	if windows, okWindows := record["windows"].([]any); okWindows {
		for _, window := range windows {
			name, okName := window.(string)
			if !okName || strings.TrimSpace(name) == "" {
				return SeatReserveOverride{}, false
			}
			override.Windows = append(override.Windows, name)
		}
	}
	return override, true
}

func seatReservePolicy(auth *Auth) (modelWindows map[string][]string, pollInterval time.Duration) {
	if policy := auth.Quota.usagePolicy; policy != nil {
		modelWindows, pollInterval = policy.modelWindows, policy.pollInterval
	}
	if modelWindows == nil {
		modelWindows = (internalconfig.ClaudeQuotaConfig{}).WithDefaults().ModelWindows
	}
	if pollInterval < claudeQuotaMinimumPollInterval {
		pollInterval = claudeQuotaMinimumPollInterval
	}
	return modelWindows, pollInterval
}

func seatReserveAccountWide(window string) bool {
	return window == "five_hour" || window == "seven_day"
}

// SeatReserveStatus evaluates every ceiling of the seat at now. ok is false
// when the seat has no ceilings.
func SeatReserveStatus(auth *Auth, now time.Time) (view SeatReserveView, ok bool) {
	caps, present, errCaps := seatReserveCaps(auth)
	if !present {
		return SeatReserveView{}, false
	}
	view.Held = []string{}
	view.Windows = []SeatReserveWindow{}
	modelWindows, pollInterval := seatReservePolicy(auth)
	if errCaps != nil {
		view.Error = errCaps.Error()
		view.Held = append(view.Held, SeatReserveStateInvalid)
		seatReserveLogTransition(auth, "", SeatReserveStateInvalid, 0, nil)
		return view, true
	}
	override, hasOverride := SeatReserveOverrideOf(auth)
	if hasOverride {
		recorded := override
		view.Override = &recorded
		view.Lifted = override.Active(now)
		if !view.Lifted {
			seatReserveLogOverrideExpired(auth, override)
		}
	}
	windows := make([]string, 0, len(caps))
	for window := range caps {
		windows = append(windows, window)
	}
	sort.Strings(windows)
	for _, window := range windows {
		state := SeatReserveWindow{Window: window, Cap: caps[window], AllModels: seatReserveAccountWide(window)}
		if !state.AllModels {
			state.Models = append([]string(nil), modelWindows[window]...)
		}
		figure, observed := auth.Quota.Windows[window]
		if !observed && !auth.Quota.usageObservedAt.IsZero() {
			// A full usage read omitted the window: no active usage, as the cap
			// guard reads it. The read's own age bounds it below.
			figure, observed = QuotaWindow{ObservedAt: auth.Quota.usageObservedAt}, true
		}
		if observed {
			utilization, observedAt := figure.Utilization, figure.ObservedAt
			state.Utilization, state.ObservedAt = &utilization, &observedAt
			if !figure.ResetsAt.IsZero() {
				resetsAt := figure.ResetsAt
				state.ResetsAt = &resetsAt
			}
		}
		fresh := observed && !figure.ObservedAt.IsZero() && !math.IsNaN(figure.Utilization) && !math.IsInf(figure.Utilization, 0) &&
			figure.Utilization >= 0 && now.Sub(figure.ObservedAt) <= seatReserveStaleAfterPolls*pollInterval &&
			(figure.ResetsAt.IsZero() || figure.ResetsAt.After(now))
		switch {
		case view.Lifted && override.Lifts(window):
			state.State = SeatReserveStateLifted
		case !fresh:
			state.State, state.next = SeatReserveStateStale, now.Add(pollInterval)
		case figure.Utilization >= state.Cap:
			state.State, state.next = SeatReserveStateHeld, figure.ResetsAt
			if !state.next.After(now) {
				state.next = now.Add(pollInterval)
			}
		default:
			state.State = SeatReserveStateOpen
		}
		if state.State == SeatReserveStateHeld || state.State == SeatReserveStateStale {
			view.Held = append(view.Held, window)
		}
		seatReserveLogTransition(auth, window, state.State, state.Cap, state.Utilization)
		view.Windows = append(view.Windows, state)
	}
	return view, true
}

// seatReserveBlock reports whether the seat's reserve holds it for model, and
// when the hold may next open. A seat with unreadable ceilings holds every model.
func seatReserveBlock(auth *Auth, model string, now time.Time) (bool, time.Time) {
	view, ok := SeatReserveStatus(auth, now)
	if !ok || len(view.Held) == 0 {
		return false, time.Time{}
	}
	if view.Error != "" {
		_, pollInterval := seatReservePolicy(auth)
		return true, now.Add(pollInterval)
	}
	modelKey := canonicalModelKey(model)
	blocked, next := false, time.Time{}
	for _, window := range view.Windows {
		if window.State != SeatReserveStateHeld && window.State != SeatReserveStateStale {
			continue
		}
		applies := window.AllModels
		for _, mapped := range window.Models {
			if modelKey != "" && canonicalModelKey(mapped) == modelKey {
				applies = true
			}
		}
		if !applies {
			continue
		}
		blocked = true
		// The seat opens only when every window holding it has opened.
		if window.next.After(next) {
			next = window.next
		}
	}
	return blocked, next
}

// SeatReserveOverrideBound is the latest end an override of windows may have:
// the first reset among the lifted ceilings, or a day when none reports one.
func SeatReserveOverrideBound(auth *Auth, windows []string, now time.Time) time.Time {
	caps, present, errCaps := seatReserveCaps(auth)
	bound := now.Add(seatReserveUnknownResetBound)
	if !present || errCaps != nil {
		return bound
	}
	lifted := SeatReserveOverride{Windows: windows}
	var first time.Time
	for window := range caps {
		if !lifted.Lifts(window) {
			continue
		}
		if figure, ok := auth.Quota.Windows[window]; ok && figure.ResetsAt.After(now) && (first.IsZero() || figure.ResetsAt.Before(first)) {
			first = figure.ResetsAt
		}
	}
	if first.IsZero() {
		return bound
	}
	return first
}

// The log records each change of a seat's reserve once, not every pick.
var seatReserveLogged sync.Map

func seatReserveLogTransition(auth *Auth, window, state string, capPercent float64, utilization *float64) {
	key := auth.ID + "\x00" + window
	if previous, loaded := seatReserveLogged.Swap(key, state); loaded && previous == state {
		return
	}
	fields := log.Fields{"auth_file": claudeQuotaName(auth), "window": window, "state": state, "cap": capPercent}
	if utilization != nil {
		fields["utilization"] = *utilization
	}
	log.WithFields(fields).Info("claude quota: reserve " + state)
}

func seatReserveLogOverrideExpired(auth *Auth, override SeatReserveOverride) {
	key := auth.ID + "\x00override\x00" + override.Until.UTC().Format(time.RFC3339)
	if _, loaded := seatReserveLogged.LoadOrStore(key, true); loaded {
		return
	}
	log.WithFields(log.Fields{"auth_file": claudeQuotaName(auth), "until": override.Until.UTC().Format(time.RFC3339),
		"by": override.By}).Info("claude quota: reserve override expired")
}
