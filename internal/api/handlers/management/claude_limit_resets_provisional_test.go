package management

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// sharingSeatsPoller answers made-up seats' routine and reset reads from
// recorded bodies, and logs each read as it starts. Reset reads wait at gate
// while it is set.
type sharingSeatsPoller struct {
	coreauth.ProviderExecutor
	mu     sync.Mutex
	fable  map[string]float64
	bodies map[string]string
	gate   chan struct{}
	reads  []sharingSeatRead
}

// sharingSeatRead is one usage request: a seat's routine read, or its reset read.
type sharingSeatRead struct {
	seat  string
	reset bool
	at    time.Time
}

func (*sharingSeatsPoller) Identifier() string { return "claude" }

func (p *sharingSeatsPoller) PollQuota(_ context.Context, auth *coreauth.Auth) (map[string]coreauth.QuotaWindow, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reads = append(p.reads, sharingSeatRead{seat: auth.ID, at: time.Now()})
	return map[string]coreauth.QuotaWindow{"Fable": {Utilization: p.fable[auth.ID], ResetsAt: time.Now().Add(time.Hour), ObservedAt: time.Now()}}, nil
}

func (p *sharingSeatsPoller) PollLimitResets(_ context.Context, auth *coreauth.Auth) (json.RawMessage, error) {
	p.mu.Lock()
	p.reads = append(p.reads, sharingSeatRead{seat: auth.ID, reset: true, at: time.Now()})
	gate := p.gate
	p.mu.Unlock()
	if gate != nil {
		<-gate
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return json.RawMessage(p.bodies[auth.ID]), nil
}

func (p *sharingSeatsPoller) set(update func(*sharingSeatsPoller)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	update(p)
}

// sharedGrantStatus is a recorded reset read: Fable grants with the resets
// left on each, and the seat's weekly reset weeklyHours from now.
func sharedGrantStatus(weeklyHours int, left map[string]int) string {
	weekly := time.Now().Add(time.Duration(weeklyHours) * time.Hour)
	expiry := time.Now().Add(30 * 24 * time.Hour)
	grants := make([]coreauth.ClaudeResetGrant, 0, len(left))
	for _, id := range []string{"launch-fable", "bonus-fable"} {
		if count, listed := left[id]; listed {
			yes := true
			grants = append(grants, coreauth.ClaudeResetGrant{ID: id, Label: "Fixture " + id, ResetsLeft: count, EndsAt: &expiry, Type: "weekly", GivesBackWeekly: &yes, Clears: []string{"seven_day_overage_included"}, UsableNow: true})
		}
	}
	body, _ := json.Marshal(gin.H{"five_hour": gin.H{"utilization": 100}, "cedar_ember": coreauth.ClaudeLimitResets{Eligible: true, AtLimit: true, WeeklyResetsAt: &weekly, Grants: grants}})
	return string(body)
}

// resetRow is the part of a limit-resets row the panel draws a seat from.
type resetRow struct {
	Name             string                                 `json:"name"`
	Rank             *int                                   `json:"best_click_rank"`
	RankReason       string                                 `json:"rank_reason"`
	Stale            bool                                   `json:"stale"`
	Provisional      bool                                   `json:"provisional"`
	Error            string                                 `json:"error,omitempty"`
	Grants           map[string]int                         `json:"grants_left"`
	ClaimedElsewhere []coreauth.ClaudeResetClaimedElsewhere `json:"claimed_elsewhere,omitempty"`
}

// readResetRows answers GET limit-resets and keeps each row's drawn part.
func readResetRows(t *testing.T, h *Handler) map[string]resetRow {
	t.Helper()
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	h.GetClaudeLimitResets(ctx)
	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP %d: %s", rec.Code, rec.Body)
	}
	var response struct {
		Seats []claudeLimitResetSeat `json:"seats"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	rows := make(map[string]resetRow, len(response.Seats))
	for _, seat := range response.Seats {
		row := resetRow{Name: seat.Name, Rank: seat.BestClickRank, RankReason: seat.RankReason, Stale: seat.Stale, Provisional: seat.Provisional, Error: seat.Error, Grants: map[string]int{}, ClaimedElsewhere: seat.ClaimedElsewhere}
		if seat.CedarEmber != nil {
			for _, grant := range seat.CedarEmber.Grants {
				row.Grants[grant.ID] = grant.ResetsLeft
			}
		}
		for i := range row.ClaimedElsewhere {
			// The claim's clock is the test's fake clock; keep the log stable.
			row.ClaimedElsewhere[i].ClaimedAt = time.Time{}
		}
		rows[seat.Name] = row
	}
	return rows
}

func logResetRows(t *testing.T, stage string, rows map[string]resetRow) {
	t.Helper()
	ordered := make([]resetRow, 0, len(rows))
	for _, name := range []string{"alpha.json", "bravo.json", "charlie.json"} {
		ordered = append(ordered, rows[name])
	}
	encoded, _ := json.MarshalIndent(ordered, "", "  ")
	t.Logf("limit-resets %s:\n%s", stage, encoded)
}

func rankOf(row resetRow) int {
	if row.Rank == nil {
		return 0
	}
	return *row.Rank
}

// The answer the panel draws, through a spend on a grant three made-up seats
// list: before the claim, the moment its outcome is known, after the
// claimer's after-read and usage read, and after the other seats' own reads.
// A seat that shares the grant never loses its rank because another seat was
// pressed while the hub can still show a reset on it, and never shows more of
// the claimed grant than the claim left.
func TestLimitResetsAnswerThroughASharedGrantClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := &config.Config{RequestRetry: 1}
		cfg.Claude.Quota.Enabled = true
		m := coreauth.NewManager(nil, nil, nil)
		m.SetConfig(cfg)
		for _, name := range []string{"alpha", "bravo", "charlie"} {
			if _, err := m.Register(context.Background(), &coreauth.Auth{ID: name, FileName: name + ".json", Provider: "claude", Status: coreauth.StatusActive, Metadata: map[string]any{"access_token": "made-up-" + name}}); err != nil {
				t.Fatal(err)
			}
		}
		p := &sharingSeatsPoller{
			fable: map[string]float64{"alpha": 100, "bravo": 100, "charlie": 100},
			bodies: map[string]string{
				"alpha":   sharedGrantStatus(96, map[string]int{"launch-fable": 2}),
				"bravo":   sharedGrantStatus(72, map[string]int{"launch-fable": 2, "bonus-fable": 1}),
				"charlie": sharedGrantStatus(48, map[string]int{"launch-fable": 2}),
			},
		}
		m.RegisterExecutor(p)
		h := &Handler{cfg: cfg, authManager: m, logDir: t.TempDir()}
		m.StartQuotaPolling(context.Background())
		defer m.StopQuotaPolling()
		<-time.After(3 * time.Minute)
		synctest.Wait()

		before := readResetRows(t, h)
		logResetRows(t, "before the claim", before)
		if rankOf(before["alpha.json"]) != 1 || rankOf(before["bravo.json"]) != 2 || rankOf(before["charlie.json"]) != 3 {
			t.Fatalf("precondition ranks: %+v", before)
		}

		// alpha's claim on launch-fable answers reset. The provider then
		// answers every read with what the claim left, and alpha's Fable usage
		// is back to nothing; the other seats' reads wait at the gate.
		gate := make(chan struct{})
		p.set(func(p *sharingSeatsPoller) {
			p.gate = gate
			p.fable["alpha"] = 0
			p.bodies["alpha"] = sharedGrantStatus(96, map[string]int{"launch-fable": 1})
			p.bodies["bravo"] = sharedGrantStatus(72, map[string]int{"launch-fable": 1, "bonus-fable": 1})
			p.bodies["charlie"] = sharedGrantStatus(48, map[string]int{"launch-fable": 1})
		})
		alpha, _ := m.GetByID("alpha")
		m.PublishClaudeResetSpendRead(alpha, "launch-fable", true, time.Now(), nil, coreauth.ErrClaudeResetAfterReadPending)
		atOutcome := readResetRows(t, h)
		logResetRows(t, "the moment the claim's outcome is known", atOutcome)
		if row := atOutcome["bravo.json"]; rankOf(row) != 1 || !row.Provisional || row.Stale || row.Grants["launch-fable"] != 0 || row.Grants["bonus-fable"] != 1 {
			t.Fatalf("bravo at the outcome: %+v", row)
		}
		if row := atOutcome["charlie.json"]; row.Rank != nil || !row.Provisional || row.Stale || row.Grants["launch-fable"] != 0 {
			t.Fatalf("charlie showed a reset the claim may have spent: %+v", row)
		}

		afterRead := sharedGrantStatus(96, map[string]int{"launch-fable": 1})
		m.PublishClaudeResetSpendRead(alpha, "launch-fable", true, time.Now(), json.RawMessage(afterRead), nil)
		if current, _ := m.ReadClaudeResetUsage(alpha); current == nil {
			t.Fatal("the spend's usage read failed")
		}
		afterSpend := readResetRows(t, h)
		logResetRows(t, "after the claimer's after-read and usage read", afterSpend)
		if row := afterSpend["alpha.json"]; row.Rank != nil || row.Stale || row.Grants["launch-fable"] != 1 {
			t.Fatalf("alpha after its spend: %+v", row)
		}
		for name, rank := range map[string]int{"bravo.json": 1, "charlie.json": 2} {
			if row := afterSpend[name]; rankOf(row) != rank || !row.Provisional || row.Stale || row.Grants["launch-fable"] != 1 {
				t.Fatalf("%s after the after-read: %+v", name, row)
			}
		}

		p.set(func(p *sharingSeatsPoller) { p.gate = nil })
		close(gate)
		<-time.After(3 * time.Minute)
		synctest.Wait()
		fresh := readResetRows(t, h)
		logResetRows(t, "after the other seats' own fresh reads", fresh)
		for name, rank := range map[string]int{"bravo.json": 1, "charlie.json": 2} {
			if row := fresh[name]; rankOf(row) != rank || row.Provisional || row.Stale || row.Grants["launch-fable"] != 1 {
				t.Fatalf("%s after its fresh read: %+v", name, row)
			}
		}
	})
}

// A press on a provisional row is judged on the seat's fresh read, never on
// what the row believes: a grant the fresh read shows spent is refused with
// nothing spent, and a grant the row shows capped but the fresh read shows
// usable is spent.
func TestClaudeResetSpendOnAProvisionalRowReadsTheSeatFirst(t *testing.T) {
	f := newResetSpendFixture(t, resetFixtureGrants()...)
	f.h.cfg.Claude.Quota.Enabled = true
	f.h.authManager.SetConfig(f.h.cfg)
	seat := func(id string) *coreauth.Auth {
		auth, _ := f.h.authManager.GetByID(id)
		return auth
	}
	body, _ := json.Marshal(gin.H{"five_hour": gin.H{"utilization": 100}, "cedar_ember": gin.H{"eligible": true, "at_limit": true, "grants": resetFixtureGrants()}})
	now := time.Now()
	f.h.authManager.PublishClaudeResetSpendRead(seat("fixture"), "fable-soon", false, now, body, nil)
	f.h.authManager.PublishClaudeResetSpendRead(seat("twin"), "fable-soon", true, now.Add(time.Second), nil, coreauth.ErrClaudeResetAfterReadPending)
	row := f.h.authManager.ClaudeLimitResetsCached("fixture")
	if !row.Provisional || row.Stale || len(row.ClaimedElsewhere) != 1 || row.ClaimedElsewhere[0].GrantID != "fable-soon" || row.ClaimedElsewhere[0].ResetsLeft != 0 {
		t.Fatalf("precondition: the row is not provisional: %+v", row)
	}

	setLeft := func(left int) {
		f.provider.set(func(p *fakeResetProvider) {
			for i := range p.grants {
				if p.grants[i].ID == "fable-soon" {
					p.grants[i].ResetsLeft = left
				}
			}
		})
	}
	press := spendBody(map[string]any{"auth_index": f.index, "kind": "fable", "grant_id": "fable-soon"})

	setLeft(0)
	_, readsBefore, _ := f.provider.counts()
	code, answer := f.spend(t, press)
	_, readsAfter, claims := f.provider.counts()
	if code != http.StatusConflict || readsAfter != readsBefore+1 || len(claims) != 0 || !strings.Contains(fmt.Sprint(answer["error"]), "nothing spent") {
		t.Fatalf("a press on a grant the fresh read shows spent: HTTP %d reads %d->%d claims %d answer %v", code, readsBefore, readsAfter, len(claims), answer)
	}

	setLeft(1)
	readsAtClaim := -1
	f.provider.set(func(p *fakeResetProvider) {
		p.onClaim = func(fakeResetClaim) { _, readsAtClaim, _ = f.provider.counts() }
	})
	_, readsBefore, _ = f.provider.counts()
	code, answer = f.spend(t, press)
	_, _, claims = f.provider.counts()
	if code != http.StatusOK || answer["result"] != "reset" || len(claims) != 1 || claims[0].GrantID != "fable-soon" || readsAtClaim != readsBefore+1 {
		t.Fatalf("a press the fresh read authorizes: HTTP %d reads at claim %d (before %d) claims %+v answer %v", code, readsAtClaim, readsBefore, claims, answer)
	}
}
