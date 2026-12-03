package auth

import (
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	log "github.com/sirupsen/logrus"
)

// ClaudeWeekRequests counts successful generation requests observed by this process.
type ClaudeWeekRequests struct {
	Fable    uint64 `json:"fable"`
	NonFable uint64 `json:"non_fable"`
}

type claudeWeekMeasurement struct {
	epoch        uint64
	week, fable  QuotaWindow
	counts       ClaudeWeekRequests
	previous     ClaudeWeekRequests
	countedReset time.Time
}

func (m *Manager) claudeWeekLocked(auth *Auth) *claudeWeekMeasurement {
	s := &m.claudeQuotaPollSeatLocked(auth.ID).measurement
	if s.epoch != auth.RegistrationEpoch {
		*s = claudeWeekMeasurement{epoch: auth.RegistrationEpoch}
	}
	return s
}

func (s *claudeWeekMeasurement) advanceCounts(now time.Time) {
	if reset := s.week.ResetsAt; reset.After(s.countedReset) && !now.Before(reset) {
		s.previous, s.counts = s.counts, ClaudeWeekRequests{}
		s.countedReset = reset
	}
}

func claudeFableModel(quota internalconfig.ClaudeQuotaConfig, model string) bool {
	for _, mapped := range quota.ModelWindows["Fable"] {
		if canonicalModelKey(mapped) == canonicalModelKey(model) {
			return true
		}
	}
	return false
}

// Polls and generation headers share receipt ordering. The first observation
// of a new period reports the last known utilization, including when a header
// arrived before the first poll after reset.
func (s *claudeWeekMeasurement) observe(index string, fresh map[string]QuotaWindow) {
	week, fable := fresh["seven_day"], fresh["Fable"]
	rolled := func(old, next QuotaWindow) bool {
		return !old.ResetsAt.IsZero() && next.ResetsAt.After(old.ResetsAt) && !next.ObservedAt.Before(old.ResetsAt)
	}
	weekRolled, fableRolled := rolled(s.week, week), rolled(s.fable, fable)
	s.advanceCounts(week.ObservedAt)
	if weekRolled || fableRolled {
		fields := log.Fields{"auth_index": index, "week_rolled": weekRolled, "fable_rolled": fableRolled}
		if !s.week.ResetsAt.IsZero() {
			fields["week_utilization"], fields["week_reset"] = s.week.Utilization, s.week.ResetsAt.UTC().Format(time.RFC3339Nano)
		}
		if !s.fable.ResetsAt.IsZero() {
			fields["fable_utilization"], fields["fable_reset"] = s.fable.Utilization, s.fable.ResetsAt.UTC().Format(time.RFC3339Nano)
			fields["fable_left_percent"] = max(0, 100-s.fable.Utilization)
		}
		if weekRolled {
			fields["fable_requests"], fields["non_fable_requests"] = s.previous.Fable, s.previous.NonFable
		}
		log.WithFields(fields).Info("claude quota: observed window rollover")
	}
	if week.ResetsAt.After(week.ObservedAt) {
		s.week = week
	}
	if fable.ResetsAt.After(fable.ObservedAt) {
		s.fable = fable
	}
}
