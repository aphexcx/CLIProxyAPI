package auth

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// seatReadPoller answers each seat's routine and reset reads and records
// every usage request by seat, kind and time.
type seatReadPoller struct {
	ProviderExecutor
	mu     sync.Mutex
	bodies map[string]string
	fail   map[string]error
	reads  []seatRead
	// gate, while set, holds each reset read after it starts.
	gate chan struct{}
}

type seatRead struct {
	seat  string
	reset bool
	at    time.Time
}

func (*seatReadPoller) Identifier() string { return "claude" }

func (p *seatReadPoller) PollQuota(_ context.Context, auth *Auth) (map[string]QuotaWindow, error) {
	p.mu.Lock()
	p.reads = append(p.reads, seatRead{seat: auth.ID, at: time.Now()})
	p.mu.Unlock()
	return map[string]QuotaWindow{"five_hour": {Utilization: 10, ResetsAt: time.Now().Add(time.Hour), ObservedAt: time.Now()}}, nil
}

func (p *seatReadPoller) PollLimitResets(_ context.Context, auth *Auth) (json.RawMessage, error) {
	p.mu.Lock()
	p.reads = append(p.reads, seatRead{seat: auth.ID, reset: true, at: time.Now()})
	gate := p.gate
	p.mu.Unlock()
	if gate != nil {
		<-gate
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if errRead := p.fail[auth.ID]; errRead != nil {
		delete(p.fail, auth.ID)
		return nil, errRead
	}
	return json.RawMessage(p.bodies[auth.ID]), nil
}

func (p *seatReadPoller) set(seat, body string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.bodies[seat] = body
}

// since returns the reads made at or after at.
func (p *seatReadPoller) since(at time.Time) []seatRead {
	p.mu.Lock()
	defer p.mu.Unlock()
	var reads []seatRead
	for _, read := range p.reads {
		if !read.at.Before(at) {
			reads = append(reads, read)
		}
	}
	return reads
}

// newDueTestManager polls the named seats every interval with p.
func newDueTestManager(t *testing.T, interval time.Duration, p *seatReadPoller, seats ...string) *Manager {
	t.Helper()
	m := NewManager(nil, nil, nil)
	cfg := &config.Config{RequestRetry: 1}
	cfg.Claude.Quota.Enabled = true
	cfg.Claude.Quota.PollInterval = interval.String()
	m.SetConfig(cfg)
	for _, seat := range seats {
		if _, err := m.Register(context.Background(), &Auth{ID: seat, Provider: "claude", Status: StatusActive, Metadata: map[string]any{"access_token": "fixture-" + seat}}); err != nil {
			t.Fatal(err)
		}
	}
	m.RegisterExecutor(p)
	return m
}

// grantsBody is a reset status listing the named grants, each with left resets.
func grantsBody(left map[string]int) string {
	var grants []string
	for _, id := range []string{"launch", "bonus", "other"} {
		if count, listed := left[id]; listed {
			grants = append(grants, `{"id":"`+id+`","label":"Fixture","resets_left":`+strconv.Itoa(count)+`,"ends_at":"2027-03-08T00:00:00Z","type":"weekly","clears":["seven_day_overage_included"],"usable_now":true,"gives_back_weekly":true}`)
		}
	}
	return `{"five_hour":{"utilization":10},"cedar_ember":{"eligible":true,"ineligible_reason":null,"at_limit":true,"weekly_resets_at":"2027-03-01T00:00:00Z","cooldown_until":null,"grants":[` + strings.Join(grants, ",") + `]}}`
}

// grantLeft is what the reset cache shows left on grantID, or -1 when the
// seat's read does not list it.
func grantLeft(m *Manager, seat, grantID string) int {
	got := m.ClaudeLimitResetsCached(seat)
	if got.CedarEmber == nil {
		return -1
	}
	for _, grant := range got.CedarEmber.Grants {
		if grant.ID == grantID {
			return grant.ResetsLeft
		}
	}
	return -1
}

// A claim on a grant several seats list keeps each of them on screen: every
// other seat that lists it keeps its read, loses exactly the claimed grant's
// spent reset, stays fresh and provisional, and is read again at once, once,
// without waiting for its routine slot. A seat that does not list the grant
// is not read. The reads after the claim keep each seat's minute and the
// fleet's spacing.
func TestClaudeResetClaimReadsEverySeatSharingTheGrantOnceAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		seats := []string{"alpha", "bravo", "charlie", "delta"}
		p := &seatReadPoller{bodies: map[string]string{
			"alpha":   grantsBody(map[string]int{"launch": 2}),
			"bravo":   grantsBody(map[string]int{"launch": 2, "bonus": 1}),
			"charlie": grantsBody(map[string]int{"launch": 2}),
			"delta":   grantsBody(map[string]int{"other": 1}),
		}}
		m := newDueTestManager(t, 30*time.Minute, p, seats...)
		m.StartQuotaPolling(context.Background())
		defer m.StopQuotaPolling()
		// The first reset reads take each seat's second routine slot.
		<-time.After(32 * time.Minute)
		synctest.Wait()
		for _, seat := range seats {
			if got := m.ClaudeLimitResetsCached(seat); got.CedarEmber == nil || got.Stale || got.Provisional {
				t.Fatalf("precondition %s: %+v", seat, got)
			}
		}

		// The provider answers every read after the claim with what it left;
		// those reads wait at the gate until the cache has been checked.
		afterRead := grantsBody(map[string]int{"launch": 1})
		p.set("alpha", afterRead)
		p.set("bravo", grantsBody(map[string]int{"launch": 1, "bonus": 1}))
		p.set("charlie", grantsBody(map[string]int{"launch": 1}))
		gate := make(chan struct{})
		p.mu.Lock()
		p.gate = gate
		p.mu.Unlock()
		alpha, _ := m.GetByID("alpha")
		claimAt := time.Now()
		m.PublishClaudeResetSpendRead(alpha, "launch", true, claimAt, nil, ErrClaudeResetAfterReadPending)
		for _, seat := range []string{"bravo", "charlie"} {
			got := m.ClaudeLimitResetsCached(seat)
			if got.Stale || !got.Provisional || got.ProvisionalReason == "" || len(got.ClaimedElsewhere) != 1 || got.ClaimedElsewhere[0].GrantID != "launch" || grantLeft(m, seat, "launch") != 0 {
				t.Fatalf("%s at the claim's outcome: %+v", seat, got)
			}
		}
		if grantLeft(m, "bravo", "bonus") != 1 {
			t.Fatal("bravo lost a grant the claim did not name")
		}
		m.PublishClaudeResetSpendRead(alpha, "launch", true, time.Now(), json.RawMessage(afterRead), nil)
		for _, seat := range []string{"bravo", "charlie"} {
			if got := m.ClaudeLimitResetsCached(seat); got.Stale || !got.Provisional || grantLeft(m, seat, "launch") != 1 {
				t.Fatalf("%s after the claimer's after-read: %+v", seat, got)
			}
		}
		if got := m.ClaudeLimitResetsCached("delta"); got.Stale || got.Provisional {
			t.Fatalf("a seat without the grant changed: %+v", got)
		}

		// The sharing seats' fresh reads show the claim.
		p.mu.Lock()
		p.gate = nil
		p.mu.Unlock()
		close(gate)
		<-time.After(3 * time.Minute)
		synctest.Wait()
		resets := map[string][]time.Time{}
		for _, read := range p.since(claimAt) {
			if read.reset {
				resets[read.seat] = append(resets[read.seat], read.at)
			}
		}
		if len(resets["bravo"]) != 1 || len(resets["charlie"]) != 1 || len(resets["alpha"]) != 0 || len(resets["delta"]) != 0 {
			t.Fatalf("reset reads after the claim: %v", resets)
		}
		gap := resets["bravo"][0].Sub(resets["charlie"][0]).Abs()
		if gap < claudeQuotaMinimumPollInterval/time.Duration(len(seats)) {
			t.Fatalf("the reads after the claim were only %s apart", gap)
		}
		for _, seat := range []string{"bravo", "charlie"} {
			if wait := resets[seat][0].Sub(claimAt); wait > 2*time.Minute {
				t.Fatalf("%s waited %s for its read after the claim", seat, wait)
			}
			if got := m.ClaudeLimitResetsCached(seat); got.Stale || got.Provisional || grantLeft(m, seat, "launch") != 1 {
				t.Fatalf("%s after its fresh read: %+v", seat, got)
			}
		}
		assertUsageReadsAMinuteApart(t, p.since(time.Time{}))

		// Once each: nothing more until the ordinary round.
		<-time.After(10 * time.Minute)
		synctest.Wait()
		count := 0
		for _, read := range p.since(claimAt) {
			if read.reset {
				count++
			}
		}
		if count != 2 {
			t.Fatalf("%d reset reads after the claim, want 2", count)
		}
	})
}

// assertUsageReadsAMinuteApart checks no seat's usage reads, routine or
// reset, came within a minute of each other.
func assertUsageReadsAMinuteApart(t *testing.T, reads []seatRead) {
	t.Helper()
	last := map[string]time.Time{}
	for _, read := range reads {
		if previous, seen := last[read.seat]; seen && read.at.Sub(previous) < claudeQuotaMinimumPollInterval {
			t.Fatalf("%s read usage only %s apart", read.seat, read.at.Sub(previous))
		}
		last[read.seat] = read.at
	}
}

type retryAfterFixtureError struct{ wait time.Duration }

func (e *retryAfterFixtureError) Error() string   { return "fixture rate limited" }
func (e *retryAfterFixtureError) StatusCode() int { return 429 }
func (e *retryAfterFixtureError) RetryAfter() *time.Duration {
	wait := e.wait
	return &wait
}

func TestClaudeLimitResetRetryWait(t *testing.T) {
	hint := func(wait time.Duration) error { return &retryAfterFixtureError{wait: wait} }
	for _, tc := range []struct {
		rateLimits int
		err        error
		want       time.Duration
	}{
		{1, &Error{HTTPStatus: 429}, 2 * time.Minute},
		{2, &Error{HTTPStatus: 429}, 4 * time.Minute},
		{3, &Error{HTTPStatus: 429}, 8 * time.Minute},
		{4, &Error{HTTPStatus: 429}, 15 * time.Minute},
		{9, &Error{HTTPStatus: 429}, 15 * time.Minute},
		// The provider's Retry-After is honoured when it asks for longer.
		{1, hint(30 * time.Second), 2 * time.Minute},
		{1, hint(10 * time.Minute), 10 * time.Minute},
		{4, hint(time.Hour), time.Hour},
		// The old schedule's longest wait bounds an extreme header.
		{1, hint(5 * time.Hour), 2 * time.Hour},
	} {
		if got := claudeLimitResetRetryWait(tc.rateLimits, tc.err); got != tc.want {
			t.Errorf("rateLimits=%d err=%v: wait %s, want %s", tc.rateLimits, tc.err, got, tc.want)
		}
	}
}

// A Retry-After on the reset read's 429 sets the retry, outside the routine
// slots when it is sooner than a full round.
func TestLimitResetsHonourRetryAfterOnA429(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &seatReadPoller{bodies: map[string]string{"alpha": grantsBody(map[string]int{"launch": 2})}, fail: map[string]error{"alpha": &retryAfterFixtureError{wait: 10 * time.Minute}}}
		m := newDueTestManager(t, 30*time.Minute, p, "alpha")
		m.StartQuotaPolling(context.Background())
		defer m.StopQuotaPolling()
		<-time.After(45 * time.Minute)
		synctest.Wait()
		var resets []time.Time
		for _, read := range p.since(time.Time{}) {
			if read.reset {
				resets = append(resets, read.at)
			}
		}
		if len(resets) != 2 {
			t.Fatalf("reset reads at %v", resets)
		}
		if gap := resets[1].Sub(resets[0]); gap < 10*time.Minute || gap > 12*time.Minute {
			t.Fatalf("retried %s after a 429 asking for 10m", gap)
		}
		if got := m.ClaudeLimitResetsCached("alpha"); got.Stale || got.CedarEmber == nil {
			t.Fatalf("after the retry: %+v", got)
		}
		assertUsageReadsAMinuteApart(t, p.since(time.Time{}))
	})
}

// The first reset read after a credential refresh does not wait for the
// seat's routine slot: it keeps only the minute after the last usage read.
func TestLimitResetsReadARefreshedCredentialAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &seatReadPoller{bodies: map[string]string{"alpha": grantsBody(map[string]int{"launch": 2})}}
		m := newDueTestManager(t, 30*time.Minute, p, "alpha")
		m.StartQuotaPolling(context.Background())
		defer m.StopQuotaPolling()
		<-time.After(32 * time.Minute)
		synctest.Wait()
		before := m.ClaudeLimitResetsCached("alpha")
		if before.CedarEmber == nil || before.Stale {
			t.Fatalf("precondition: %+v", before)
		}
		alpha, _ := m.GetByID("alpha")
		refreshed := alpha.Clone()
		refreshed.Metadata = map[string]any{"access_token": "fixture-refreshed"}
		if _, err := m.Update(context.Background(), refreshed); err != nil {
			t.Fatal(err)
		}
		refreshedAt := time.Now()
		if got := m.ClaudeLimitResetsCached("alpha"); got.CredentialGeneration == before.CredentialGeneration || got.Error != "not polled yet" {
			t.Fatalf("after the refresh: %+v", got)
		}
		<-time.After(2 * time.Minute)
		synctest.Wait()
		var resets []time.Time
		for _, read := range p.since(refreshedAt) {
			if read.reset {
				resets = append(resets, read.at)
			}
		}
		if len(resets) != 1 || resets[0].Sub(refreshedAt) > time.Minute+10*time.Second {
			t.Fatalf("reset reads after the refresh: %v", resets)
		}
		if got := m.ClaudeLimitResetsCached("alpha"); got.Stale || got.CedarEmber == nil {
			t.Fatalf("the refreshed credential's read: %+v", got)
		}
		assertUsageReadsAMinuteApart(t, p.since(time.Time{}))
	})
}
