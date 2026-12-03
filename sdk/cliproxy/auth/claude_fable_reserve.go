package auth

import (
	"context"
	"math"
	"net/http"
	"strings"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

// ClaudeFableReserve describes the preference using the same eligibility rule as routing.
type ClaudeFableReserve struct {
	Reserved        bool       `json:"reserved"`
	Since           *time.Time `json:"since"`
	Reason          string     `json:"reason"`
	WeekLeft        *float64   `json:"week_left_percent"`
	FableLeft       *float64   `json:"fable_left_percent"`
	WeekThreshold   float64    `json:"week_left_threshold_percent"`
	MarginThreshold float64    `json:"margin_threshold_percent"`
}

type claudeFableReservePeriod struct {
	since, until time.Time
	epoch        uint64
}

func (m *Manager) fableReserve(ctx context.Context, auth *Auth, quota internalconfig.ClaudeQuotaConfig, now time.Time, headers http.Header) (ClaudeFableReserve, time.Time) {
	r := ClaudeFableReserve{WeekThreshold: *quota.FableReserveWeekLeftPercent, MarginThreshold: *quota.FableReserveMarginPercent}
	if !quota.Enabled || r.WeekThreshold == 0 || r.MarginThreshold == 0 {
		r.Reason = "disabled"
		return r, time.Time{}
	}
	if !claudeQuotaEligible(auth) {
		r.Reason = "seat_unavailable"
		return r, time.Time{}
	}
	week, fable := auth.Quota.Windows["seven_day"], auth.Quota.Windows["Fable"]
	interval, _ := time.ParseDuration(quota.PollInterval)
	maxAge := 2 * max(interval, claudeQuotaMinimumPollInterval)
	fresh := func(w QuotaWindow) bool {
		return !w.ObservedAt.IsZero() && !w.ObservedAt.After(now) && now.Sub(w.ObservedAt) <= maxAge &&
			w.Utilization >= 0 && !math.IsInf(w.Utilization, 0)
	}
	if !fresh(week) || !fresh(fable) {
		r.Reason = "missing_or_stale_usage"
		return r, time.Time{}
	}
	r.WeekLeft, r.FableLeft = new(max(0, 100-week.Utilization)), new(max(0, 100-fable.Utilization))
	if !week.ResetsAt.After(now.Add(time.Hour)) || !fable.ResetsAt.After(now.Add(time.Hour)) {
		r.Reason = "reset_within_hour_or_expired"
		return r, time.Time{}
	}
	if fable.Utilization >= quota.CapFor("Fable") {
		r.Reason = "fable_at_cap"
		return r, time.Time{}
	}
	// Allow two float64 steps at 100% for roundoff in the remaining percentages and their difference.
	const percentRoundoff = 2 * 0x1p-46
	margin := *r.FableLeft - *r.WeekLeft
	if *r.WeekLeft-r.WeekThreshold > percentRoundoff || margin <= 0 || r.MarginThreshold-margin > percentRoundoff {
		r.Reason = "outside_thresholds"
		return r, time.Time{}
	}
	for _, advertised := range registry.GetGlobalRegistry().GetModelsForClient(auth.ID) {
		if advertised == nil {
			continue
		}
		model := m.selectionModelForAuth(auth, advertised.ID)
		if !claudeFableModel(quota, model) {
			continue
		}
		if blocked, _, _ := isAuthBlockedForModelForRequest(ctx, auth, model, now, headers); blocked {
			continue
		}
		r.Reserved, r.Reason = true, "low_week_with_fable_remaining"
		until := week.ObservedAt.Add(maxAge)
		for _, end := range []time.Time{fable.ObservedAt.Add(maxAge), week.ResetsAt.Add(-time.Hour), fable.ResetsAt.Add(-time.Hour)} {
			if end.Before(until) {
				until = end
			}
		}
		return r, until
	}
	r.Reason = "no_ready_fable_model"
	return r, time.Time{}
}

// Track continuous observed eligibility across polls, including freshness gaps.
func (m *Manager) observeFableReserveLocked(auth *Auth, cfg *internalconfig.Config, now time.Time) ClaudeFableReserve {
	view, until := m.fableReserve(context.Background(), auth, cfg.Claude.Quota.WithDefaults(), now, nil)
	seat := m.quotaPollSeats[auth.ID]
	if !view.Reserved {
		if seat != nil {
			seat.fableReserve = claudeFableReservePeriod{}
		}
		return view
	}
	if seat == nil {
		seat = m.claudeQuotaPollSeatLocked(auth.ID)
	}
	period := &seat.fableReserve
	if period.since.IsZero() || now.After(period.until) || period.epoch != auth.RegistrationEpoch {
		period.since = now
	}
	period.until, period.epoch = until, auth.RegistrationEpoch
	view.Since = new(period.since)
	return view
}

// ClaudeFableReserveStatus reads runtime observations without polling the provider.
func (m *Manager) ClaudeFableReserveStatus(id string) (ClaudeFableReserve, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	auth := m.auths[id]
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	if auth == nil || cfg == nil || !strings.EqualFold(auth.Provider, "claude") || auth.AuthKind() != AuthKindOAuth {
		return ClaudeFableReserve{}, false
	}
	return m.observeFableReserveLocked(auth, cfg, time.Now()), true
}
