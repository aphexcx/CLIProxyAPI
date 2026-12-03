package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// ClaudeLimitResets is an observation, never authorization to spend a reset.
type ClaudeLimitResets struct {
	Eligible         bool               `json:"eligible"`
	IneligibleReason *string            `json:"ineligible_reason"`
	AtLimit          bool               `json:"at_limit"`
	WeeklyResetsAt   *time.Time         `json:"weekly_resets_at"`
	CooldownUntil    *time.Time         `json:"cooldown_until"`
	Grants           []ClaudeResetGrant `json:"grants"`
}

type ClaudeResetGrant struct {
	ID               string     `json:"id"`
	Label            string     `json:"label"`
	ResetsLeft       int        `json:"resets_left"`
	ResetsTotal      *int       `json:"resets_total,omitempty"`
	StartsAt         *time.Time `json:"starts_at,omitempty"`
	EndsAt           *time.Time `json:"ends_at"`
	Type             string     `json:"type"`
	Clears           []string   `json:"clears"`
	UsableNow        bool       `json:"usable_now"`
	Paused           bool       `json:"paused,omitempty"`
	UseRequiresLimit *bool      `json:"use_requires_limit,omitempty"`
	GivesBackWeekly  *bool      `json:"gives_back_weekly,omitempty"`
	// UnavailableReason is the provider's word for why a grant is not usable now.
	UnavailableReason *string `json:"unavailable_reason,omitempty"`
	// Kind is computed by ClaudeResetGrantKind on every parse; a value the
	// provider sends under this name is never decoded, whatever its shape.
	Kind string `json:"kind"`
}

// UnmarshalJSON decodes a grant without its upstream "kind", then derives
// Kind, so an upstream field of that name cannot reject the status.
func (g *ClaudeResetGrant) UnmarshalJSON(data []byte) error {
	type upstream ClaudeResetGrant
	var decoded struct {
		upstream
		Kind json.RawMessage `json:"kind"`
	}
	if errDecode := json.Unmarshal(data, &decoded); errDecode != nil {
		return errDecode
	}
	*g = ClaudeResetGrant(decoded.upstream)
	g.Kind = ClaudeResetGrantKind(*g)
	return nil
}

// ParseClaudeLimitResets accepts the captured cedar_ember shape and ignores
// unrelated usage fields. Errors contain no upstream data or credentials.
func ParseClaudeLimitResets(usage json.RawMessage) (*ClaudeLimitResets, error) {
	var envelope struct {
		CedarEmber json.RawMessage `json:"cedar_ember"`
	}
	if json.Unmarshal(usage, &envelope) != nil || len(envelope.CedarEmber) == 0 || string(envelope.CedarEmber) == "null" {
		return nil, errors.New("cedar_ember status unavailable")
	}
	var required struct {
		Eligible *bool `json:"eligible"`
		Grants   []struct {
			ID         string `json:"id"`
			ResetsLeft *int   `json:"resets_left"`
		} `json:"grants"`
	}
	var status ClaudeLimitResets
	if json.Unmarshal(envelope.CedarEmber, &required) != nil || required.Eligible == nil || json.Unmarshal(envelope.CedarEmber, &status) != nil {
		return nil, errors.New("invalid cedar_ember status")
	}
	if status.Eligible && required.Grants == nil {
		return nil, errors.New("cedar_ember grants unavailable")
	}
	seen := make(map[string]bool)
	for i, grant := range required.Grants {
		if strings.TrimSpace(grant.ID) == "" || seen[grant.ID] || grant.ResetsLeft == nil || *grant.ResetsLeft < 0 {
			return nil, errors.New("invalid cedar_ember grant")
		}
		seen[grant.ID] = true
		g := &status.Grants[i]
		if g.ResetsTotal != nil && (*g.ResetsTotal < 0 || g.ResetsLeft > *g.ResetsTotal) {
			return nil, errors.New("invalid cedar_ember grant count")
		}
		if g.Clears == nil {
			g.Clears = []string{}
		}
		g.Kind = ClaudeResetGrantKind(*g)
	}
	if status.Grants == nil {
		status.Grants = []ClaudeResetGrant{}
	}
	return &status, nil
}

type ClaudeLimitResetsSnapshot struct {
	CredentialGeneration string             `json:"credential_generation"`
	CedarEmber           *ClaudeLimitResets `json:"cedar_ember"`
	Error                string             `json:"error,omitempty"`
	LastGoodAt           *time.Time         `json:"last_good_at"`
	AgeSeconds           *int64             `json:"age_seconds"`
	Stale                bool               `json:"stale"`
	// Provisional marks a last good read that a claim sent from another seat
	// may have changed. Each grant such a claim named shows no more than the
	// claim left, and is listed in ClaimedElsewhere, until this seat's own
	// fresh read, which is due at once. The rest of the read stands as it was.
	Provisional       bool                          `json:"provisional"`
	ProvisionalReason string                        `json:"provisional_reason,omitempty"`
	ClaimedElsewhere  []ClaudeResetClaimedElsewhere `json:"claimed_elsewhere,omitempty"`
}

// ClaudeResetClaimedElsewhere is one grant of a provisional read that a
// claim from another seat named, and what the read now shows left on it.
type ClaudeResetClaimedElsewhere struct {
	GrantID    string    `json:"grant_id"`
	ClaimedAt  time.Time `json:"claimed_at"`
	ResetsLeft int       `json:"resets_left"`
}

const claudeResetProvisionalReason = "a claim sent from another seat may have used a grant this seat also lists; that grant shows no more than the claim left until this seat's fresh read"

// ClaudeLimitResetsCached never schedules or performs I/O. A malformed reset
// block cannot discard its last good observation or advance that observation's age.
func (m *Manager) ClaudeLimitResetsCached(id string) ClaudeLimitResetsSnapshot {
	snapshot := ClaudeLimitResetsSnapshot{Error: "quota polling unavailable", Stale: true}
	if m == nil {
		return snapshot
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	auth, seat := m.auths[id], m.limitResetSeats[id]
	if auth == nil {
		return snapshot
	}
	snapshot.CredentialGeneration = auth.CredentialGeneration()
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	if cfg == nil || !cfg.Claude.Quota.Enabled {
		return snapshot
	}
	if seat == nil || seat.generation != snapshot.CredentialGeneration {
		snapshot.Error = "not polled yet"
		return snapshot
	}
	if seat.status != nil {
		// Reparse the isolated status to copy all slices and pointers.
		_ = json.Unmarshal(seat.status, &snapshot.CedarEmber)
		at := seat.polledAt
		age := max(int64(0), int64(time.Since(at)/time.Second))
		snapshot.LastGoodAt, snapshot.AgeSeconds = &at, &age
		snapshot.ClaimedElsewhere = applyClaudeResetClaims(snapshot.CedarEmber, seat.claims)
		if len(snapshot.ClaimedElsewhere) > 0 {
			snapshot.Provisional, snapshot.ProvisionalReason = true, claudeResetProvisionalReason
		}
	}
	snapshot.Error = seat.err
	freshFor := max(seat.interval, claudeQuotaMinimumPollInterval)
	if routine := m.quotaPollSeats[id]; routine != nil && routine.epoch == auth.RegistrationEpoch {
		// A due reset waits for a shared slot and cannot consume the routine
		// slot following its previous attempt. Bound that extra slot's age.
		freshFor += max(routine.interval, claudeQuotaMinimumPollInterval)
	}
	snapshot.Stale = snapshot.CedarEmber == nil || snapshot.Error != "" || time.Since(seat.polledAt) > freshFor+time.Minute
	if !quotaPollEligible(auth) {
		snapshot.Stale = true
		snapshot.Error = "polling paused"
	} else if snapshot.Stale && snapshot.Error == "" {
		snapshot.Error = "cached reset status is stale"
	}
	return snapshot
}

// CredentialGeneration is public identity, never a hash of secret material.
func (a *Auth) CredentialGeneration() string {
	return fmt.Sprintf("%d:%d", a.RegistrationEpoch, a.CredentialVersion)
}

type LimitResetsPoller interface {
	PollLimitResets(context.Context, *Auth) (json.RawMessage, error)
}

type claudeLimitResetPollSeat struct {
	generation            string
	status                json.RawMessage
	polledAt, attemptedAt time.Time
	interval              time.Duration
	err                   string
	running               bool
	routinePending        bool
	nextAttempt           time.Time
	rateLimits            int
	// observedFrom is when the read behind the cached observation began. One
	// ordering rule serves polls and spends alike: a read that began earlier
	// changes neither the observation nor its error.
	observedFrom time.Time
	// due, when set, is when this seat's next reset read may start without
	// waiting for a routine slot: at once after a claim elsewhere on a grant
	// it lists, and after a short rate-limit backoff. Every usage read of a
	// seat still keeps the minute's spacing, and the fleet its own spacing.
	due time.Time
	// claims holds, by grant id, the last claim another seat sent on a grant
	// this seat may list, until a read of this seat that began after it.
	claims map[string]claudeResetClaimElsewhere
}

// claudeResetClaimElsewhere is a claim another seat sent on a grant.
type claudeResetClaimElsewhere struct {
	// by is the claiming seat's auth ID.
	by string
	// at is when the claim's outcome was known.
	at time.Time
	// left is what the claiming seat's own after-read showed left on the
	// grant: 0 until that read returns, and when it failed or lists none.
	left int
	// settled is set once a read of this seat that began after the claim
	// returned: the claim no longer caps anything, and the claimer's
	// after-read cannot mark the seat again. The seat's next read drops it.
	settled bool
}

const claudeLimitResetInterval = 15 * time.Minute

// A rate-limited reset read retries sooner than a full round: after 2, 4 and
// 8 minutes, then at the ordinary cadence. A longer Retry-After is honoured,
// up to the two hours the hub's old schedule could wait at most.
const (
	claudeLimitResetRetryFirst      = 2 * time.Minute
	claudeLimitResetRetryAfterLimit = 2 * time.Hour
)

// claudeLimitResetRetryWait is the wait after the rateLimits-th 429 in a row.
func claudeLimitResetRetryWait(rateLimits int, errRead error) time.Duration {
	wait := min(claudeLimitResetRetryFirst<<min(max(rateLimits-1, 0), 3), claudeLimitResetInterval)
	var hinted interface{ RetryAfter() *time.Duration }
	if errors.As(errRead, &hinted) {
		if retryAfter := hinted.RetryAfter(); retryAfter != nil && *retryAfter > wait {
			wait = min(*retryAfter, claudeLimitResetRetryAfterLimit)
		}
	}
	return wait
}

// applyClaudeResetClaims caps each grant of status that a claim elsewhere
// named at what that claim left, and returns those grants. A grant capped at
// nothing is not usable now.
func applyClaudeResetClaims(status *ClaudeLimitResets, claims map[string]claudeResetClaimElsewhere) []ClaudeResetClaimedElsewhere {
	if status == nil || len(claims) == 0 {
		return nil
	}
	var applied []ClaudeResetClaimedElsewhere
	for i := range status.Grants {
		grant := &status.Grants[i]
		claim, ok := claims[grant.ID]
		if !ok || claim.settled {
			continue
		}
		grant.ResetsLeft = min(grant.ResetsLeft, claim.left)
		if grant.ResetsLeft <= 0 {
			grant.UsableNow = false
		}
		applied = append(applied, ClaudeResetClaimedElsewhere{GrantID: grant.ID, ClaimedAt: claim.at, ResetsLeft: grant.ResetsLeft})
	}
	return applied
}

// settleClaudeResetClaims settles each claim elsewhere that a read which
// began at began already reflects, drops those an earlier read settled, and
// reports whether a claim the read cannot reflect names a grant it lists.
func settleClaudeResetClaims(seat *claudeLimitResetPollSeat, began time.Time, status *ClaudeLimitResets) bool {
	unsettled := false
	for grantID, claim := range seat.claims {
		switch {
		case claim.settled:
			delete(seat.claims, grantID)
		case !claim.at.After(began):
			claim.settled = true
			seat.claims[grantID] = claim
		default:
			for _, grant := range status.Grants {
				if grant.ID == grantID {
					unsettled = true
				}
			}
		}
	}
	return unsettled
}

// Consume an already-reserved usage slot, at most once per fifteen minutes.
// The first slot always reads routine usage. Both URL variants share the same
// minimum spacing, while a slow reset read cannot hold the next routine slot.
// Require a routine read between reset attempts even when the
// configured interval is longer than the reset cadence.
func (m *Manager) startClaudeLimitResetsPoll(ctx context.Context, cfg *internalconfig.Config, base *Auth, executor QuotaPoller, interval time.Duration) bool {
	poller, ok := executor.(LimitResetsPoller)
	if !ok || !strings.EqualFold(base.Provider, "claude") {
		return false
	}
	m.mu.Lock()
	if ctx.Err() != nil || m.runtimeConfig.Load() != cfg || !sameClaudeQuotaCredential(m.auths[base.ID], base) {
		m.mu.Unlock()
		return false
	}
	seat := m.claudeLimitResetSeatLocked(base)
	if seat.routinePending {
		seat.routinePending = false
		m.mu.Unlock()
		return false
	}
	routine := m.quotaPollSeats[base.ID]
	if routine == nil || routine.polledAt.IsZero() || seat.running || time.Now().Before(seat.nextAttempt) {
		m.mu.Unlock()
		return false
	}
	beginClaudeLimitResetsRead(seat, interval, time.Now())
	m.mu.Unlock()
	m.readClaudeLimitResets(ctx, cfg, base, poller, seat)
	return true
}

// claudeLimitResetSeatLocked returns base's reset entry for its current
// credential, starting a new one when the credential changed. Callers hold m.mu.
func (m *Manager) claudeLimitResetSeatLocked(base *Auth) *claudeLimitResetPollSeat {
	if m.limitResetSeats == nil {
		m.limitResetSeats = make(map[string]*claudeLimitResetPollSeat)
	}
	seat := m.limitResetSeats[base.ID]
	if seat == nil || seat.generation != base.CredentialGeneration() {
		seat = &claudeLimitResetPollSeat{generation: base.CredentialGeneration()}
		m.limitResetSeats[base.ID] = seat
	}
	return seat
}

// beginClaudeLimitResetsRead marks a reset read started at now. The seat's
// next routine slot reads routine usage, and its next ordinary reset read
// waits a full round from this one.
func beginClaudeLimitResetsRead(seat *claudeLimitResetPollSeat, interval time.Duration, now time.Time) {
	seat.running, seat.attemptedAt, seat.interval = true, now, max(interval, claudeLimitResetInterval)
	seat.routinePending = true
	seat.nextAttempt = now.Add(seat.interval)
	seat.due = time.Time{}
}

// claudeLimitResetDueLocked reports whether base wants a reset read outside
// its routine slots at now or later, and the earliest time it may start: the
// first read of a new credential at once, the read after a claim elsewhere or
// a short rate-limit backoff when due. It never comes within a minute of the
// seat's last usage read, and the seat's first usage read is always routine.
// After a reset read the seat owes its routine slot a usage read: a due read
// that would hold that slot back waits until the routine read has started.
// Callers hold m.mu.
func (m *Manager) claudeLimitResetDueLocked(base *Auth, now time.Time) (time.Time, bool) {
	routine := m.quotaPollSeats[base.ID]
	if !strings.EqualFold(base.Provider, "claude") || routine == nil || routine.running || routine.epoch != base.RegistrationEpoch || routine.polledAt.IsZero() {
		return time.Time{}, false
	}
	floor := routine.lastAttempt.Add(claudeQuotaMinimumPollInterval)
	seat := m.limitResetSeats[base.ID]
	due := floor
	switch {
	case seat == nil || seat.generation != base.CredentialGeneration():
		return floor, true
	case seat.running || seat.due.IsZero():
		return time.Time{}, false
	case seat.due.After(floor):
		due = seat.due
	}
	start := due
	if now.After(start) {
		start = now
	}
	if seat.routinePending && routine.nextPoll.Before(start.Add(claudeQuotaMinimumPollInterval)) {
		return time.Time{}, false
	}
	return due, true
}

// startDueClaudeLimitResetsRead starts base's reset read when one is due
// outside the routine slots. It takes the fleet's next spaced start, so the
// reads after a claim go out one at a time, and counts as the seat's latest
// usage read, so its next routine read keeps the minute's spacing.
func (m *Manager) startDueClaudeLimitResetsRead(ctx context.Context, cfg *internalconfig.Config, base *Auth, executor QuotaPoller, interval time.Duration, now time.Time) bool {
	poller, ok := executor.(LimitResetsPoller)
	if !ok || !strings.EqualFold(base.Provider, "claude") {
		return false
	}
	m.mu.Lock()
	if ctx.Err() != nil || m.runtimeConfig.Load() != cfg || !sameClaudeQuotaCredential(m.auths[base.ID], base) {
		m.mu.Unlock()
		return false
	}
	due, wanted := m.claudeLimitResetDueLocked(base, now)
	if !wanted || now.Before(due) || now.Before(m.quotaNextStart) {
		m.mu.Unlock()
		return false
	}
	m.spaceClaudeQuotaReadsLocked(now)
	m.quotaPollSeats[base.ID].lastAttempt = now
	seat := m.claudeLimitResetSeatLocked(base)
	beginClaudeLimitResetsRead(seat, interval, now)
	m.mu.Unlock()
	m.readClaudeLimitResets(ctx, cfg, base, poller, seat)
	return true
}

// readClaudeLimitResets performs a started reset read in the background and
// records its result while base is still the seat's credential.
func (m *Manager) readClaudeLimitResets(ctx context.Context, cfg *internalconfig.Config, base *Auth, poller LimitResetsPoller, seat *claudeLimitResetPollSeat) {
	go func() {
		readCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		changes, stop := m.WatchAuthChanges(base.ID)
		defer stop()
		defer func() {
			m.mu.Lock()
			seat.running = false
			// A retry or a read the result left due needs the loop's next wake.
			m.wakeClaudeQuotaPollLocked()
			m.mu.Unlock()
		}()
		current := func() bool {
			m.mu.RLock()
			defer m.mu.RUnlock()
			return sameClaudeQuotaCredential(m.auths[base.ID], base)
		}
		if readCtx.Err() != nil || !current() {
			return
		}
		type result struct {
			body json.RawMessage
			err  error
		}
		complete := make(chan result, 1)
		go func() { body, err := poller.PollLimitResets(readCtx, base); complete <- result{body, err} }()
		for {
			select {
			case <-readCtx.Done():
				return
			case <-changes:
				if !current() {
					return
				}
			case read := <-complete:
				m.recordClaudeLimitResets(readCtx, cfg, base, read.body, read.err, time.Now())
				return
			}
		}
	}()
}

func (m *Manager) recordClaudeLimitResets(ctx context.Context, cfg *internalconfig.Config, base *Auth, body json.RawMessage, errRead error, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ctx.Err() != nil || m.runtimeConfig.Load() != cfg || !cfg.Claude.Quota.Enabled || !sameClaudeQuotaCredential(m.auths[base.ID], base) {
		return
	}
	seat := m.claudeLimitResetSeatLocked(base)
	// A poll that began before the read the cache holds (a spend's after-read
	// published meanwhile) changes only the read backoff.
	older := seat.attemptedAt.Before(seat.observedFrom)
	if errRead != nil {
		message := "reset status poll failed"
		var statusError interface{ StatusCode() int }
		if errors.As(errRead, &statusError) {
			message = fmt.Sprintf("reset status poll failed (HTTP %d)", statusError.StatusCode())
			if statusError.StatusCode() == 429 {
				seat.rateLimits++
				// Last-good data remains marked stale until a read succeeds. A
				// retry sooner than a full round is due outside the routine
				// slots; a longer wait leaves the retry to the next slot after it.
				wait := claudeLimitResetRetryWait(seat.rateLimits, errRead)
				seat.nextAttempt = now.Add(wait)
				if wait < claudeLimitResetInterval {
					seat.due = seat.nextAttempt
				}
			}
		}
		if !older {
			seat.err, seat.observedFrom = message, seat.attemptedAt
		}
		return
	}
	// A read that succeeded ends the rate-limit backoff, whatever its order.
	seat.rateLimits = 0
	if older {
		return
	}
	seat.observedFrom = seat.attemptedAt
	status, err := ParseClaudeLimitResets(body)
	if err != nil {
		seat.err = err.Error()
		return
	}
	seat.status, _ = json.Marshal(status)
	seat.polledAt, seat.err = now, ""
	// A claim another seat sent while this read was in flight may have spent
	// a grant this read lists: that grant stays capped, and a fresh read is due.
	if settleClaudeResetClaims(seat, seat.attemptedAt, status) {
		seat.due = now
	}
}

// PublishClaudeResetSpendRead keeps the reset cache truthful after a claim of
// grantID on base's credential, by the ordering rule of the poll: startedAt
// is when the spend's after-read began, and a cached observation whose read
// began later is kept. The after-read replaces the seat's observation, and a
// failed after-read marks it stale, so a spent grant is never shown as fresh.
// When the claim spent or may have spent (spent), every other seat whose
// cached read lists the grant, or whose read in flight may list it, keeps its
// read with that grant capped at what the claim left (nothing, until this
// after-read shows otherwise) and has its own fresh read due at once. A
// failed after-read makes the claim's own seat's read due a minute later. A
// replaced credential's own cache is left alone. Pass
// ErrClaudeResetAfterReadPending as errRead from the moment the claim's
// outcome is known until the after-read returns.
func (m *Manager) PublishClaudeResetSpendRead(base *Auth, grantID string, spent bool, startedAt time.Time, body json.RawMessage, errRead error) {
	if m == nil || base == nil {
		return
	}
	pending := errors.Is(errRead, ErrClaudeResetAfterReadPending)
	var after *ClaudeLimitResets
	if errRead == nil {
		after, _ = ParseClaudeLimitResets(body)
	}
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if spent {
		m.markClaudeResetClaimElsewhereLocked(base.ID, grantID, startedAt, after, pending, now)
	}
	if !sameClaudeQuotaCredential(m.auths[base.ID], base) {
		return
	}
	// The verified current credential may have no entry yet: this read starts it.
	seat := m.claudeLimitResetSeatLocked(base)
	if startedAt.Before(seat.observedFrom) {
		// A newer read is cached.
		return
	}
	seat.observedFrom = startedAt
	if after != nil {
		seat.status, _ = json.Marshal(after)
		seat.polledAt, seat.err = now, ""
		if settleClaudeResetClaims(seat, startedAt, after) {
			seat.due = now
			m.wakeClaudeQuotaPollLocked()
		}
		return
	}
	seat.err = "a claim was sent from this seat; the cached reset status awaits a fresh read"
	if !pending {
		// The failed after-read was itself a usage read of this seat.
		seat.due = now.Add(claudeQuotaMinimumPollInterval)
		m.wakeClaudeQuotaPollLocked()
	}
}

// ErrClaudeResetAfterReadPending is what a spend publishes for its seat from
// the moment its claim's outcome is known until the grants read after the
// claim returns.
var ErrClaudeResetAfterReadPending = errors.New("the grants read after the claim has not returned yet")

// markClaudeResetClaimElsewhereLocked records, on every seat but the
// claimer's, a claim on grantID whose outcome was known at startedAt. A seat
// whose cached read began before then and lists the grant, or whose read in
// flight began before then, holds the claim until a read that began after
// it; one whose cached read lists the grant has its fresh read due at once.
// after is the claimer's own after-read, when it returned: what it shows
// left on the grant (nothing, until then) is the most the other seats show,
// and never more than a seat's own read lists. Callers hold m.mu.
func (m *Manager) markClaudeResetClaimElsewhereLocked(claimer, grantID string, startedAt time.Time, after *ClaudeLimitResets, pending bool, now time.Time) {
	left := 0
	if after != nil {
		for _, grant := range after.Grants {
			if grant.ID == grantID {
				left = grant.ResetsLeft
			}
		}
	}
	marked := false
	for id, other := range m.limitResetSeats {
		if id == claimer || other == nil {
			continue
		}
		claim, held := other.claims[grantID]
		if !pending && held && claim.by == claimer && !claim.at.After(startedAt) {
			// The claimer's after-read of a claim already marked here caps
			// the count, unless this seat's own read already reflects it.
			if !claim.settled {
				claim.left = left
				other.claims[grantID] = claim
			}
			continue
		}
		if held && claim.at.After(startedAt) {
			// A later claim's mark stands.
			continue
		}
		lists := !startedAt.Before(other.observedFrom) && claudeResetStatusListsGrant(other.status, grantID)
		if !lists && !(other.running && other.attemptedAt.Before(startedAt)) {
			continue
		}
		if other.claims == nil {
			other.claims = make(map[string]claudeResetClaimElsewhere)
		}
		other.claims[grantID] = claudeResetClaimElsewhere{by: claimer, at: startedAt, left: left}
		if lists {
			other.due, marked = now, true
		}
	}
	if marked {
		m.wakeClaudeQuotaPollLocked()
	}
}

// claudeResetStatusListsGrant reports whether a cached status lists grantID.
func claudeResetStatusListsGrant(status json.RawMessage, grantID string) bool {
	if len(status) == 0 || grantID == "" {
		return false
	}
	var listed struct {
		Grants []struct {
			ID string `json:"id"`
		} `json:"grants"`
	}
	if json.Unmarshal(status, &listed) != nil {
		return false
	}
	for _, grant := range listed.Grants {
		if grant.ID == grantID {
			return true
		}
	}
	return false
}
