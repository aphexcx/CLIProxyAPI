package management

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

const (
	reserveSeatName = "claude-reserve-fixture.json"
	reserveFable    = "claude-fable-5-2"
	reserveOpus     = "claude-opus-5-5"
)

type reserveFixture struct {
	h       *Handler
	m       *coreauth.Manager
	hook    *logtest.Hook
	fable   time.Time // The Fable window's reset.
	week    time.Time // The 7-day window's reset, the first of the two.
	observe time.Time
}

// newReserveFixture registers one Claude seat at both of its ceilings
// (Fable 85 of 80, 7-day 75 of 70) and one Codex seat.
func newReserveFixture(t *testing.T) *reserveFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	now := time.Now()
	f := &reserveFixture{m: coreauth.NewManager(nil, nil, nil), fable: now.Add(30 * time.Hour), week: now.Add(10 * time.Hour), observe: now}
	previousHooks := log.StandardLogger().ReplaceHooks(make(log.LevelHooks))
	f.hook = logtest.NewGlobal()
	t.Cleanup(func() { log.StandardLogger().ReplaceHooks(previousHooks) })
	seat := &coreauth.Auth{ID: reserveSeatName, FileName: reserveSeatName, Provider: "claude", Status: coreauth.StatusActive,
		Attributes: map[string]string{"runtime_only": "true"},
		Metadata: map[string]any{"access_token": "test-only-token", "email": "reserve@example.test",
			coreauth.SeatReserveCapsKey: map[string]any{"Fable": 80.0, "seven_day": 70.0}},
		Quota: coreauth.QuotaState{Windows: map[string]coreauth.QuotaWindow{
			"Fable":     {Utilization: 85, ResetsAt: f.fable, ObservedAt: now},
			"seven_day": {Utilization: 75, ResetsAt: f.week, ObservedAt: now},
		}}}
	codex := &coreauth.Auth{ID: "codex-reserve-fixture.json", FileName: "codex-reserve-fixture.json", Provider: "codex",
		Status: coreauth.StatusActive, Attributes: map[string]string{"runtime_only": "true"}, Metadata: map[string]any{}}
	for _, auth := range []*coreauth.Auth{seat, codex} {
		if _, errRegister := f.m.Register(context.Background(), auth); errRegister != nil {
			t.Fatal(errRegister)
		}
	}
	f.h = NewHandlerWithoutConfigFilePath(&config.Config{}, f.m)
	return f
}

func (f *reserveFixture) seat(t *testing.T) *coreauth.Auth {
	t.Helper()
	auth, ok := f.m.GetByID(reserveSeatName)
	if !ok {
		t.Fatal("fixture seat missing")
	}
	auth.EnsureIndex()
	return auth
}

func (f *reserveFixture) send(handler gin.HandlerFunc, method, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(method, "/v8/management/claude/reserve-override", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	handler(c)
	return rec
}

func (f *reserveFixture) body(t *testing.T, fields string) string {
	t.Helper()
	seat := f.seat(t)
	body := fmt.Sprintf(`"auth_index":%q,"credential_generation":%q`, seat.Index, seat.CredentialGeneration())
	if fields != "" {
		body += "," + fields
	}
	return "{" + body + "}"
}

func (f *reserveFixture) patch(fields string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPatch, "/v8/management/credentials/fields", strings.NewReader(fields))
	c.Request.Header.Set("Content-Type", "application/json")
	f.h.PatchAuthFileFields(c)
	return rec
}

func (f *reserveFixture) logged(message string) []*log.Entry {
	var entries []*log.Entry
	for _, entry := range f.hook.AllEntries() {
		if entry.Message == message {
			entries = append(entries, entry)
		}
	}
	return entries
}

func TestPatchAuthFileFieldsSeatReserveCaps(t *testing.T) {
	f := newReserveFixture(t)
	if rec := f.patch(`{"name":"` + reserveSeatName + `","quota_window_caps":{"Fable":80,"seven_day":70}}`); rec.Code != http.StatusOK {
		t.Fatalf("valid ceilings: status=%d body=%s", rec.Code, rec.Body)
	}
	if view, ok := coreauth.SeatReserveStatus(f.seat(t), time.Now()); !ok || len(view.Windows) != 2 || view.Error != "" {
		t.Fatalf("stored ceilings read back as %+v", view)
	}
	for _, tc := range []struct{ name, fields, want string }{
		{"zero", `"quota_window_caps":{"Fable":0}`, "greater than 0"},
		{"above 100", `"quota_window_caps":{"Fable":101}`, "at most 100"},
		{"not a number", `"quota_window_caps":{"Fable":"x"}`, "greater than 0"},
		{"not an object", `"quota_window_caps":[80]`, "object"},
		{"unknown window", `"quota_window_caps":{"fable":80}`, "not a known usage window"},
		{"nested", `"quota_window_caps.Fable":80`, "nested"},
		{"override by fields", `"quota_caps_override":{"until":"2099-01-01T00:00:00Z","by":"x"}`, "reserve-override"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := f.patch(`{"name":"` + reserveSeatName + `",` + tc.fields + `}`)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.want) {
				t.Fatalf("status=%d body=%s, want 400 naming %q", rec.Code, rec.Body, tc.want)
			}
		})
	}
	if rec := f.patch(`{"name":"codex-reserve-fixture.json","quota_window_caps":{"seven_day":70}}`); rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "Claude seats only") {
		t.Fatalf("Codex seat: status=%d body=%s", rec.Code, rec.Body)
	}
	if rec := f.patch(`{"name":"` + reserveSeatName + `","quota_window_caps":null}`); rec.Code != http.StatusOK {
		t.Fatalf("clear: status=%d body=%s", rec.Code, rec.Body)
	}
	if _, ok := coreauth.SeatReserveStatus(f.seat(t), time.Now()); ok {
		t.Fatal("a null quota_window_caps left ceilings on the seat")
	}
}

func TestLiftClaudeSeatReserveGuard(t *testing.T) {
	f := newReserveFixture(t)
	seat := f.seat(t)
	past := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	late := f.week.Add(time.Hour).UTC().Format(time.RFC3339)
	for _, tc := range []struct {
		name, body string
		status     int
		want       string
	}{
		{"no by", f.body(t, ""), http.StatusBadRequest, "by is required"},
		{"blank by", f.body(t, `"by":"  "`), http.StatusBadRequest, "by is required"},
		{"no generation", fmt.Sprintf(`{"auth_index":%q,"by":"api"}`, seat.Index), http.StatusBadRequest, "credential_generation is required"},
		{"no auth_index", fmt.Sprintf(`{"credential_generation":%q,"by":"api"}`, seat.CredentialGeneration()), http.StatusBadRequest, "auth_index is required"},
		{"unknown field", f.body(t, `"by":"api","forever":true`), http.StatusBadRequest, "invalid body"},
		{"stale generation", fmt.Sprintf(`{"auth_index":%q,"credential_generation":"0:0","by":"api"}`, seat.Index), http.StatusConflict, "changed"},
		{"unknown seat", `{"auth_index":"no-such-seat","credential_generation":"1:1","by":"api"}`, http.StatusNotFound, "no Claude seat"},
		{"until in the past", f.body(t, `"by":"api","until":"`+past+`"`), http.StatusBadRequest, "after now"},
		{"until past the first reset", f.body(t, `"by":"api","until":"`+late+`"`), http.StatusBadRequest, "no later than"},
		{"until not a time", f.body(t, `"by":"api","until":"tomorrow"`), http.StatusBadRequest, "RFC 3339"},
		{"window without a ceiling", f.body(t, `"by":"api","windows":["five_hour"]`), http.StatusBadRequest, "not a ceiling"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := f.send(f.h.LiftClaudeSeatReserve, http.MethodPost, tc.body)
			if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.want) {
				t.Fatalf("status=%d body=%s, want %d naming %q", rec.Code, rec.Body, tc.status, tc.want)
			}
		})
	}
	if _, exists := f.seat(t).Metadata[coreauth.SeatReserveOverrideKey]; exists {
		t.Fatal("a refused request wrote an override")
	}
	if len(f.logged("claude quota: reserve override on")) != 0 {
		t.Fatal("a refused request was logged as an override")
	}
	// A seat without ceilings has nothing to lift.
	if rec := f.patch(`{"name":"` + reserveSeatName + `","quota_window_caps":null}`); rec.Code != http.StatusOK {
		t.Fatalf("clear: status=%d body=%s", rec.Code, rec.Body)
	}
	if rec := f.send(f.h.LiftClaudeSeatReserve, http.MethodPost, f.body(t, `"by":"api"`)); rec.Code != http.StatusConflict ||
		!strings.Contains(rec.Body.String(), "no ceilings") {
		t.Fatalf("seat without ceilings: status=%d body=%s", rec.Code, rec.Body)
	}
}

func TestLiftClaudeSeatReserveRecordsAndExpires(t *testing.T) {
	f := newReserveFixture(t)
	now := time.Now()
	for _, model := range []string{reserveFable, reserveOpus} {
		if coreauth.IsAuthAvailableForModel(f.seat(t), model, now) {
			t.Fatalf("%s served at both ceilings before the override", model)
		}
	}
	rec := f.send(f.h.LiftClaudeSeatReserve, http.MethodPost, f.body(t, `"by":"mayor on the owner's word","reason":"test lift"`))
	if rec.Code != http.StatusOK {
		t.Fatalf("lift: status=%d body=%s", rec.Code, rec.Body)
	}
	seat := f.seat(t)
	override, ok := coreauth.SeatReserveOverrideOf(seat)
	if !ok || override.By != "mayor on the owner's word" || override.Reason != "test lift" || override.At.IsZero() {
		t.Fatalf("stored override = %+v (%v)", override, ok)
	}
	// Both ceilings are lifted by default, until the first of their resets.
	if want := f.week.UTC().Truncate(time.Second); !override.Until.Equal(want) || len(override.Windows) != 0 {
		t.Fatalf("override until %v windows %v, want %v and every ceiling", override.Until, override.Windows, want)
	}
	for _, model := range []string{reserveFable, reserveOpus} {
		if !coreauth.IsAuthAvailableForModel(seat, model, now) {
			t.Errorf("%s still held under the override", model)
		}
	}
	after := override.Until.Add(time.Second)
	for _, model := range []string{reserveFable, reserveOpus} {
		if coreauth.IsAuthAvailableForModel(seat, model, after) {
			t.Errorf("%s served after the override's end", model)
		}
	}
	entries := f.logged("claude quota: reserve override on")
	if len(entries) != 1 || entries[0].Data["by"] != "mayor on the owner's word" || entries[0].Data["until"] != override.Until.Format(time.RFC3339) {
		t.Fatalf("override log = %+v", entries)
	}
	var payload struct {
		Reserve coreauth.SeatReserveView `json:"quota_reserve"`
	}
	if errDecode := json.Unmarshal(rec.Body.Bytes(), &payload); errDecode != nil || !payload.Reserve.Lifted || len(payload.Reserve.Held) != 0 {
		t.Fatalf("answer reserve = %+v (%v)", payload.Reserve, errDecode)
	}
}

func TestLiftClaudeSeatReserveOneWindowAndEnd(t *testing.T) {
	f := newReserveFixture(t)
	until := f.fable.Add(-time.Hour).UTC().Format(time.RFC3339)
	// A Fable-only override may run to the Fable reset, past the 7-day one.
	if rec := f.send(f.h.LiftClaudeSeatReserve, http.MethodPost, f.body(t, `"by":"panel","windows":["Fable"],"until":"`+until+`"`)); rec.Code != http.StatusOK {
		t.Fatalf("Fable lift: status=%d body=%s", rec.Code, rec.Body)
	}
	now := time.Now()
	if coreauth.IsAuthAvailableForModel(f.seat(t), reserveFable, now) {
		t.Fatal("the 7-day ceiling stopped holding under a Fable-only override")
	}
	rec := f.send(f.h.EndClaudeSeatReserve, http.MethodDelete, f.body(t, `"by":"panel"`))
	if rec.Code != http.StatusOK {
		t.Fatalf("end: status=%d body=%s", rec.Code, rec.Body)
	}
	if _, exists := f.seat(t).Metadata[coreauth.SeatReserveOverrideKey]; exists {
		t.Fatal("the ended override is still stored")
	}
	entries := f.logged("claude quota: reserve override off")
	if len(entries) != 1 || entries[0].Data["by"] != "panel" || entries[0].Data["lifted_by"] != "panel" || entries[0].Data["lifted_until"] != until {
		t.Fatalf("end log = %+v", entries)
	}
	if rec := f.send(f.h.EndClaudeSeatReserve, http.MethodDelete, f.body(t, `"by":"panel"`)); rec.Code != http.StatusConflict {
		t.Fatalf("second end: status=%d body=%s", rec.Code, rec.Body)
	}
	if rec := f.send(f.h.EndClaudeSeatReserve, http.MethodDelete, f.body(t, `"by":"panel","until":"`+until+`"`)); rec.Code != http.StatusBadRequest {
		t.Fatalf("end with until: status=%d body=%s", rec.Code, rec.Body)
	}
}

func TestListAuthFilesShowsSeatReserve(t *testing.T) {
	f := newReserveFixture(t)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v8/management/credentials", nil)
	c.Set(ConfigV8ContextKey, true)
	f.h.ListAuthFiles(c)
	var payload struct {
		Files []struct {
			Name    string                    `json:"name"`
			Reserve *coreauth.SeatReserveView `json:"quota_reserve"`
		} `json:"files"`
	}
	if errDecode := json.Unmarshal(rec.Body.Bytes(), &payload); errDecode != nil {
		t.Fatal(errDecode)
	}
	found := false
	for _, file := range payload.Files {
		if file.Name != reserveSeatName {
			if file.Reserve != nil {
				t.Errorf("%s lists a reserve it does not have", file.Name)
			}
			continue
		}
		found = true
		if file.Reserve == nil || len(file.Reserve.Windows) != 2 || strings.Join(file.Reserve.Held, ",") != "Fable,seven_day" {
			t.Fatalf("listed reserve = %+v", file.Reserve)
		}
		for _, window := range file.Reserve.Windows {
			if window.State != coreauth.SeatReserveStateHeld || window.Utilization == nil || window.ResetsAt == nil {
				t.Errorf("window %+v", window)
			}
			if window.Window == "seven_day" && !window.AllModels || window.Window == "Fable" && window.AllModels {
				t.Errorf("window %s all_models=%v", window.Window, window.AllModels)
			}
		}
	}
	if !found {
		t.Fatalf("seat missing from %s", rec.Body)
	}
}
