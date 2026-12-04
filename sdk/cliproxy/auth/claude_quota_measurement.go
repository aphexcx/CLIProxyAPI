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
	epoch       uint64
	week, fable QuotaWindow
	// Headers may report just one window after a reset. Keep the last peer
	// observation from before each boundary until its own rollover is observed.
	fableBeforeWeek, weekBeforeFable QuotaWindow
	counts                           ClaudeWeekRequests
	previous                         ClaudeWeekRequests
	countedReset                     time.Time
}

func latestBeforeReset(reset time.Time, previous, next QuotaWindow) QuotaWindow {
	if !previous.ObservedAt.Before(reset) {
		previous = QuotaWindow{}
	}
	if next.ResetsAt.After(next.ObservedAt) && next.ObservedAt.Before(reset) && !next.ObservedAt.Before(previous.ObservedAt) {
		return next
	}
	return previous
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
		if sameCanonicalModelKey(mapped, model) {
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
	s.fableBeforeWeek = latestBeforeReset(s.week.ResetsAt, s.fableBeforeWeek, fable)
	s.weekBeforeFable = latestBeforeReset(s.fable.ResetsAt, s.weekBeforeFable, week)
	together := weekRolled && fableRolled && s.week.ResetsAt.Equal(s.fable.ResetsAt)
	if weekRolled {
		s.logRollover(index, true, together, s.week, s.fableBeforeWeek)
	}
	if fableRolled && !together {
		s.logRollover(index, false, true, s.weekBeforeFable, s.fable)
	}
	if week.ResetsAt.After(week.ObservedAt) {
		s.week = week
	}
	if fable.ResetsAt.After(fable.ObservedAt) {
		s.fable = fable
	}
	s.fableBeforeWeek = latestBeforeReset(s.week.ResetsAt, s.fableBeforeWeek, s.fable)
	s.weekBeforeFable = latestBeforeReset(s.fable.ResetsAt, s.weekBeforeFable, s.week)
}

func (s *claudeWeekMeasurement) logRollover(index string, weekRolled, fableRolled bool, week, fable QuotaWindow) {
	fields := log.Fields{"auth_index": index, "week_rolled": weekRolled, "fable_rolled": fableRolled}
	if !week.ResetsAt.IsZero() {
		fields["week_utilization"], fields["week_reset"] = week.Utilization, week.ResetsAt.UTC().Format(time.RFC3339Nano)
	}
	if !fable.ResetsAt.IsZero() {
		fields["fable_utilization"], fields["fable_reset"] = fable.Utilization, fable.ResetsAt.UTC().Format(time.RFC3339Nano)
		fields["fable_left_percent"] = max(0, 100-fable.Utilization)
	}
	if weekRolled {
		fields["fable_requests"], fields["non_fable_requests"] = s.previous.Fable, s.previous.NonFable
	}
	log.WithFields(fields).Info("claude quota: observed window rollover")
}
