package management

import (
	"context"
	"encoding/json"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// A run of presses on one seat: a claim on a grant four made-up seats list,
// from one of them every 30 seconds for ten minutes, at the default
// one-minute interval. Every other seat still makes a routine usage read
// between any two of its reset reads, and at least once in every two
// minutes; its usage never reads stale; and its row keeps a rank throughout.
// No seat reads usage twice within a minute, so the fleet reads no more often
// than its routine cadence.
func TestLimitResetsKeepSharingSeatsRankedThroughARunOfClaims(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := &config.Config{RequestRetry: 1}
		cfg.Claude.Quota.Enabled = true
		m := coreauth.NewManager(nil, nil, nil)
		m.SetConfig(cfg)
		seats := []string{"alpha", "bravo", "charlie", "delta"}
		weekly := map[string]int{"alpha": 120, "bravo": 96, "charlie": 72, "delta": 48}
		left := 40
		p := &sharingSeatsPoller{fable: map[string]float64{}, bodies: map[string]string{}}
		for _, name := range seats {
			if _, err := m.Register(context.Background(), &coreauth.Auth{ID: name, FileName: name + ".json", Provider: "claude", Status: coreauth.StatusActive, Metadata: map[string]any{"access_token": "made-up-" + name}}); err != nil {
				t.Fatal(err)
			}
			p.fable[name] = 100
			p.bodies[name] = sharedGrantStatus(weekly[name], map[string]int{"launch-fable": left})
		}
		m.RegisterExecutor(p)
		h := &Handler{cfg: cfg, authManager: m, logDir: t.TempDir()}
		m.StartQuotaPolling(context.Background())
		defer m.StopQuotaPolling()
		<-time.After(3 * time.Minute)
		synctest.Wait()
		before := readResetRows(t, h)
		for _, name := range seats {
			if row := before[name+".json"]; row.Rank == nil || row.Stale || row.Provisional {
				t.Fatalf("precondition %s: %+v", name, row)
			}
		}

		others := seats[1:]
		alpha, _ := m.GetByID("alpha")
		start := time.Now()
		const tick = 5 * time.Second
		for press := 1; press <= 20; press++ {
			// The provider answers every read after the claim with what it left.
			left--
			p.set(func(p *sharingSeatsPoller) {
				for _, name := range seats {
					p.bodies[name] = sharedGrantStatus(weekly[name], map[string]int{"launch-fable": left})
				}
			})
			afterRead := sharedGrantStatus(weekly["alpha"], map[string]int{"launch-fable": left})
			m.PublishClaudeResetSpendRead(alpha, "launch-fable", true, time.Now(), nil, coreauth.ErrClaudeResetAfterReadPending)
			m.PublishClaudeResetSpendRead(alpha, "launch-fable", true, time.Now(), json.RawMessage(afterRead), nil)
			for step := time.Duration(0); step < 30*time.Second; step += tick {
				synctest.Wait()
				at := time.Since(start)
				rows := readResetRows(t, h)
				for _, name := range others {
					if quota, _ := m.ClaudeQuotaCached(name); quota.Stale {
						age := "never read"
						if quota.AgeSeconds != nil {
							age = (time.Duration(*quota.AgeSeconds) * time.Second).String() + " old"
						}
						t.Fatalf("press %d, t+%s: %s usage reads stale (%s)", press, at, name, age)
					}
					if row := rows[name+".json"]; row.Rank == nil {
						t.Fatalf("press %d, t+%s: %s lost its rank: %+v", press, at, name, row)
					}
				}
				<-time.After(tick)
			}
		}
		end := time.Now()
		synctest.Wait()

		p.mu.Lock()
		reads := append([]sharingSeatRead(nil), p.reads...)
		p.mu.Unlock()
		last := map[string]time.Time{}
		for _, read := range reads {
			if previous, seen := last[read.seat]; seen && read.at.Sub(previous) < time.Minute {
				t.Fatalf("%s read usage only %s apart", read.seat, read.at.Sub(previous))
			}
			last[read.seat] = read.at
		}
		// A seat's read slot is a minute, stretched by the fleet's spacing
		// jitter of up to a tenth (four seats share each minute) and by a
		// routine read's own jitter of up to 5 seconds, which can leave a fleet
		// slot idle. One reset read between two routine reads puts them two
		// slots apart.
		const routineSpan = 2 * (time.Minute + time.Minute/10 + 5*time.Second)
		for _, name := range others {
			var routine []time.Time
			resetsInARow := 0
			previous := start
			for _, read := range reads {
				switch {
				case read.seat != name || read.at.After(end):
				case read.at.Before(start):
					if !read.reset {
						previous = read.at
					}
				case !read.reset:
					routine = append(routine, read.at)
					resetsInARow = 0
				default:
					if resetsInARow++; resetsInARow > 1 {
						t.Fatalf("%s made two reset reads with no routine read between, the second at t+%s", name, read.at.Sub(start))
					}
				}
			}
			longest := time.Duration(0)
			for _, at := range append(routine, end) {
				gap := at.Sub(previous)
				if gap > routineSpan {
					t.Fatalf("%s made no routine usage read from t%+.0fs to t%+.0fs (%d routine reads in the run)", name, previous.Sub(start).Seconds(), at.Sub(start).Seconds(), len(routine))
				}
				longest = max(longest, gap)
				previous = at
			}
			t.Logf("%s: %d routine reads in the run, at most %s apart", name, len(routine), longest.Round(time.Second))
		}
	})
}
