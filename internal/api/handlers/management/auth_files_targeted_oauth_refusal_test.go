package management

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

const (
	refusalSeatFile     = "claude-0a1b2c3d-seat@x.test.json"
	refusalMismatchText = "Authenticated account does not match target credential"
	refusalGoneText     = "Target credential no longer exists"
)

// refusalDeleteRoutes are the two routes by which the hub removes a credential.
var refusalDeleteRoutes = map[string]string{
	"v8": "/v8/management/credentials",
	"v0": "/v0/management/auth-files",
}

// refusalFixture is one Claude seat on disk and in the manager, with a stand-in for Claude.
type refusalFixture struct {
	h       *Handler
	manager *coreauth.Manager
	router  *gin.Engine
	authDir string
	path    string
	index   string
	svc     *targetedTestClaudeOAuthService
	logs    *logtest.Hook
}

// newRefusalFixture registers the seat with the given file content. The seat's own
// account is seat@x.test, uuid-a, org-a; the stand-in signs in as that account.
func newRefusalFixture(t *testing.T, meta map[string]any) *refusalFixture {
	t.Helper()
	f := &refusalFixture{
		manager: coreauth.NewManager(nil, nil, nil),
		authDir: t.TempDir(),
		svc: &targetedTestClaudeOAuthService{
			email: "seat@x.test", accountUUID: "uuid-a", orgUUID: "org-a", accessToken: "fresh-access",
		},
	}
	origClaude := newClaudeOAuthService
	newClaudeOAuthService = func(*config.Config, string, ...claude.AuthOption) claudeOAuthService { return f.svc }
	t.Cleanup(func() { newClaudeOAuthService = origClaude })
	previousHooks := log.StandardLogger().ReplaceHooks(make(log.LevelHooks))
	f.logs = logtest.NewGlobal()
	t.Cleanup(func() { log.StandardLogger().ReplaceHooks(previousHooks) })

	if meta == nil {
		meta = refusalSeatMeta()
	}
	raw, errMarshal := json.Marshal(meta)
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	f.path = filepath.Join(f.authDir, refusalSeatFile)
	if errWrite := os.WriteFile(f.path, raw, 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	disabled, _ := meta["disabled"].(bool)
	auth := &coreauth.Auth{
		ID: refusalSeatFile, FileName: refusalSeatFile, Provider: "claude",
		Status: coreauth.StatusActive, Disabled: disabled, Metadata: meta,
		Attributes: map[string]string{coreauth.AttributePath: f.path},
	}
	if disabled {
		auth.Status = coreauth.StatusDisabled
	}
	registered, errRegister := f.manager.Register(context.Background(), auth)
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	f.index = registered.EnsureIndex()

	f.h = NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: f.authDir, Port: 8317}, f.manager)
	f.router = gin.New()
	f.router.POST("/v8/management/oauth/auth-url", f.h.StartOAuthV8)
	f.router.GET("/v8/management/oauth/status", f.h.GetAuthStatus)
	f.router.GET("/v8/management/credentials", f.h.ListAuthFiles)
	f.router.DELETE(refusalDeleteRoutes["v8"], f.h.DeleteAuthFileV8)
	f.router.DELETE(refusalDeleteRoutes["v0"], f.h.DeleteAuthFile)
	return f
}

func refusalSeatMeta() map[string]any {
	return map[string]any{
		"type": "claude", "email": "seat@x.test", "account_uuid": "uuid-a", "organization_uuid": "org-a",
		"access_token": "old-access", "refresh_token": "old-refresh",
	}
}

func (f *refusalFixture) do(method, target, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, httptest.NewRequest(method, target, strings.NewReader(body)))
	return rec
}

// start begins a sign-in for the seat with the body the box's door sends.
func (f *refusalFixture) start(t *testing.T) string {
	t.Helper()
	rec := f.do(http.MethodPost, "/v8/management/oauth/auth-url",
		`{"provider":"claude","auth_index":"`+f.index+`","name":"`+refusalSeatFile+`","redirect":"code"}`)
	var out struct {
		State string `json:"state"`
	}
	if errUnmarshal := json.Unmarshal(rec.Body.Bytes(), &out); errUnmarshal != nil || rec.Code != http.StatusOK || out.State == "" {
		t.Fatalf("start = %d %s (%v)", rec.Code, rec.Body.String(), errUnmarshal)
	}
	t.Cleanup(func() { CancelOAuthSession(out.State) })
	return out.State
}

func (f *refusalFixture) paste(t *testing.T, state string) {
	t.Helper()
	if _, errWrite := WriteOAuthCallbackFileForPendingSession(f.authDir, "anthropic", state, "code-1", ""); errWrite != nil {
		t.Fatalf("paste: %v", errWrite)
	}
}

// signIn runs a whole sign-in as whoever the stand-in says signed in.
func (f *refusalFixture) signIn(t *testing.T) (string, map[string]any) {
	t.Helper()
	f.svc.authDir = f.authDir // The stand-in leaves the paste where the sign-in looks for it.
	state := f.start(t)
	return state, pollOAuthStatusUntilDone(t, f.router, state)
}

func (f *refusalFixture) deleteSeat(route string) *httptest.ResponseRecorder {
	return f.do(http.MethodDelete, refusalDeleteRoutes[route]+"?name="+url.QueryEscape(refusalSeatFile), "")
}

func (f *refusalFixture) listedNames(t *testing.T) []string {
	t.Helper()
	rec := f.do(http.MethodGet, "/v8/management/credentials", "")
	var out struct {
		Files []struct {
			Name string `json:"name"`
		} `json:"files"`
	}
	if errUnmarshal := json.Unmarshal(rec.Body.Bytes(), &out); errUnmarshal != nil || rec.Code != http.StatusOK {
		t.Fatalf("list = %d %s (%v)", rec.Code, rec.Body.String(), errUnmarshal)
	}
	names := make([]string, 0, len(out.Files))
	for _, file := range out.Files {
		names = append(names, file.Name)
	}
	return names
}

func (f *refusalFixture) requireSeatGone(t *testing.T) {
	t.Helper()
	if _, errStat := os.Stat(f.path); !os.IsNotExist(errStat) {
		t.Errorf("the removed seat's file is back on disk (stat error = %v)", errStat)
	}
	if names := f.listedNames(t); len(names) != 0 {
		t.Errorf("the list shows the removed seat: %v", names)
	}
}

// requireLogNamesIndexOnly asserts the refusal's log line: the index, and no address anywhere.
func (f *refusalFixture) requireLogNamesIndexOnly(t *testing.T) {
	t.Helper()
	named := false
	for _, entry := range f.logs.AllEntries() {
		line := entry.Message + fmt.Sprint(entry.Data)
		if strings.Contains(line, "@") {
			t.Errorf("a log line holds an address: %s", line)
		}
		named = named || (strings.Contains(line, "rejected") && strings.Contains(line, f.index))
	}
	if !named {
		t.Errorf("no log line names the seat's index %s", f.index)
	}
}

func requireRefusalStatus(t *testing.T, got map[string]any, wantError, wantMismatch, wantSignedInAs string) {
	t.Helper()
	want := map[string]any{"status": "error", "error": wantError}
	if wantMismatch != "" {
		want["mismatch"] = wantMismatch
	}
	if wantSignedInAs != "" {
		want["signed_in_as"] = wantSignedInAs
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("status = %v, want %v", got, want)
	}
}

// A seat removed between the start and the paste must not come back.
func TestTargetedOAuthSeatRemovedBeforePasteStaysRemoved(t *testing.T) {
	for route := range refusalDeleteRoutes {
		t.Run(route, func(t *testing.T) {
			f := newRefusalFixture(t, nil)
			state := f.start(t)
			if rec := f.deleteSeat(route); rec.Code != http.StatusOK {
				t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
			}
			f.paste(t, state)
			requireRefusalStatus(t, pollOAuthStatusUntilDone(t, f.router, state), refusalGoneText, "", "")
			f.requireSeatGone(t)
			f.requireLogNamesIndexOnly(t)
		})
	}
}

// A removal that arrives between the look and the write must have the last word. The
// hook stands between the two: it lets the write go on only when the removal has ended,
// or after a fixed wait when the removal is held back until the write is done.
func TestTargetedOAuthSeatRemovedDuringSaveStaysRemoved(t *testing.T) {
	for route := range refusalDeleteRoutes {
		t.Run(route, func(t *testing.T) {
			f := newRefusalFixture(t, nil)
			saving := make(chan struct{})
			removed := make(chan struct{})
			f.h.SetPostAuthHook(func(context.Context, *coreauth.Auth) error {
				close(saving)
				select {
				case <-removed:
				case <-time.After(time.Second):
				}
				return nil
			})
			state := f.start(t)
			f.paste(t, state)
			select {
			case <-saving:
			case <-time.After(5 * time.Second):
				t.Fatal("the sign-in never reached the save")
			}
			var deletion *httptest.ResponseRecorder
			go func() {
				defer close(removed)
				deletion = f.deleteSeat(route)
			}()
			status := pollOAuthStatusUntilDone(t, f.router, state)
			<-removed
			if deletion.Code != http.StatusOK {
				t.Errorf("delete = %d %s", deletion.Code, deletion.Body.String())
			}
			if status["status"] != "ok" && status["error"] != refusalGoneText {
				t.Errorf("status = %v, want ok or %q", status, refusalGoneText)
			}
			f.requireSeatGone(t)
		})
	}
}

// Removing every seat at once takes the same lock.
func TestTargetedOAuthAllSeatsRemovedDuringSaveStayRemoved(t *testing.T) {
	for route, path := range refusalDeleteRoutes {
		t.Run(route, func(t *testing.T) {
			f := newRefusalFixture(t, nil)
			saving := make(chan struct{})
			removed := make(chan struct{})
			f.h.SetPostAuthHook(func(context.Context, *coreauth.Auth) error {
				close(saving)
				select {
				case <-removed:
				case <-time.After(time.Second):
				}
				return nil
			})
			state := f.start(t)
			f.paste(t, state)
			select {
			case <-saving:
			case <-time.After(5 * time.Second):
				t.Fatal("the sign-in never reached the save")
			}
			go func() {
				defer close(removed)
				f.do(http.MethodDelete, path+"?all=true", "")
			}()
			pollOAuthStatusUntilDone(t, f.router, state)
			<-removed
			f.requireSeatGone(t)
		})
	}
}

// The manager can still hold a seat whose file is gone; the file decides.
func TestTargetedOAuthSeatFileGoneWhileManagerHoldsIt(t *testing.T) {
	f := newRefusalFixture(t, nil)
	state := f.start(t)
	if errRemove := os.Remove(f.path); errRemove != nil {
		t.Fatal(errRemove)
	}
	before := f.listedNames(t)
	f.paste(t, state)
	requireRefusalStatus(t, pollOAuthStatusUntilDone(t, f.router, state), refusalGoneText, "", "")
	if _, errStat := os.Stat(f.path); !os.IsNotExist(errStat) {
		t.Errorf("the seat's file was written again (stat error = %v)", errStat)
	}
	if after := f.listedNames(t); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("the list changed from %v to %v", before, after)
	}
	f.requireLogNamesIndexOnly(t)
}

// commitTargeted hands the shared commit one finished sign-in and returns its status.
func (f *refusalFixture) commitTargeted(t *testing.T, target oauthRecoveryTarget, record *coreauth.Auth) (bool, map[string]any) {
	t.Helper()
	state := "refusal-" + strings.NewReplacer("/", "-", "#", "-").Replace(t.Name())
	RegisterOAuthSession(state, record.Provider)
	SetOAuthSessionTarget(state, target)
	t.Cleanup(func() { CompleteOAuthSession(state) })
	_, ok := f.h.commitAndCompleteBuiltinOAuthSession(context.Background(), state, record.Provider, "", record, "save failed", false)
	return ok, pollOAuthStatusUntilDone(t, f.router, state)
}

func refusalSeatRecord() *coreauth.Auth {
	meta := refusalSeatMeta()
	meta["access_token"] = "fresh-access"
	return &coreauth.Auth{ID: refusalSeatFile, FileName: refusalSeatFile, Provider: "claude", Metadata: meta}
}

func TestTargetedOAuthRefusedWithoutManager(t *testing.T) {
	f := newRefusalFixture(t, nil)
	f.h = NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: f.authDir, Port: 8317}, nil)
	before, errRead := os.ReadFile(f.path)
	if errRead != nil {
		t.Fatal(errRead)
	}
	ok, status := f.commitTargeted(t, oauthRecoveryTarget{
		AuthID: refusalSeatFile, FileName: refusalSeatFile, Path: f.path, Provider: "claude",
		Email: "seat@x.test", AccountID: "uuid-a", OrganizationID: "org-a",
	}, refusalSeatRecord())
	if ok {
		t.Error("the sign-in was saved with nobody to ask about the seat")
	}
	requireRefusalStatus(t, status, refusalGoneText, "", "")
	if after, errAfter := os.ReadFile(f.path); errAfter != nil || string(after) != string(before) {
		t.Errorf("the seat's file changed: %s (%v)", after, errAfter)
	}
}

// A runtime-only credential has no file, so none is asked for: the list's test decides,
// and it hides one that is disabled.
func TestTargetedOAuthRuntimeOnlyCredentialNeedsNoFile(t *testing.T) {
	for name, disabled := range map[string]bool{"listed": false, "hidden": true} {
		t.Run(name, func(t *testing.T) {
			f := newRefusalFixture(t, nil)
			const id = "claude-runtime.json"
			if _, errRegister := f.manager.Register(context.Background(), &coreauth.Auth{
				ID: id, FileName: id, Provider: "claude", Status: coreauth.StatusActive, Disabled: disabled,
				Metadata: refusalSeatMeta(), Attributes: map[string]string{"runtime_only": "true"},
			}); errRegister != nil {
				t.Fatal(errRegister)
			}
			ok, status := f.commitTargeted(t, oauthRecoveryTarget{
				AuthID: id, FileName: id, Provider: "claude", Email: "seat@x.test", AccountID: "uuid-a", OrganizationID: "org-a",
			}, refusalSeatRecord())
			if disabled {
				if ok {
					t.Error("the sign-in was saved for a credential the list hides")
				}
				requireRefusalStatus(t, status, refusalGoneText, "", "")
			} else if !ok || status["status"] != "ok" {
				t.Errorf("saved = %v, status = %v, want the sign-in accepted", ok, status)
			}
		})
	}
}

func TestTargetedOAuthDisabledSeatIsRenewedStillDisabled(t *testing.T) {
	meta := refusalSeatMeta()
	meta["disabled"] = true
	f := newRefusalFixture(t, meta)
	if _, status := f.signIn(t); status["status"] != "ok" {
		t.Fatalf("status = %v, want ok", status)
	}
	raw, errRead := os.ReadFile(f.path)
	if errRead != nil {
		t.Fatal(errRead)
	}
	var saved map[string]any
	if errUnmarshal := json.Unmarshal(raw, &saved); errUnmarshal != nil {
		t.Fatal(errUnmarshal)
	}
	if saved["access_token"] != "fresh-access" || saved["disabled"] != true {
		t.Errorf("saved access_token = %v, disabled = %v, want the new token and still disabled", saved["access_token"], saved["disabled"])
	}
	if auth, ok := f.manager.GetByID(refusalSeatFile); !ok || !auth.Disabled {
		t.Errorf("the manager's seat is no longer disabled (found = %v)", ok)
	}
}

func TestStartOAuthV8TargetHiddenByTheListIsNotFound(t *testing.T) {
	meta := refusalSeatMeta()
	meta["disabled"] = true
	f := newRefusalFixture(t, meta)
	if errRemove := os.Remove(f.path); errRemove != nil {
		t.Fatal(errRemove)
	}
	if names := f.listedNames(t); len(names) != 0 {
		t.Fatalf("the list shows %v, want the seat hidden", names)
	}
	// The provider checks come first.
	if rec := f.do(http.MethodPost, "/v8/management/oauth/auth-url", `{"provider":"codex","auth_index":"`+f.index+`"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("start with another provider = %d %s, want 400", rec.Code, rec.Body.String())
	}
	for _, body := range []string{`{"auth_index":"` + f.index + `"}`, `{"provider":"claude","name":"` + refusalSeatFile + `"}`} {
		rec := f.do(http.MethodPost, "/v8/management/oauth/auth-url", body)
		if rec.Code != http.StatusNotFound || rec.Body.String() != `{"error":"auth file not found"}` {
			t.Errorf("start %s = %d %s, want 404 auth file not found", body, rec.Code, rec.Body.String())
		}
	}
	for _, provider := range []string{"codex", "antigravity", "kimi", "kimi-ai", "xai", "devin", "copilot", "meta", "google-ultra"} {
		id := provider + "-hidden.json"
		if _, errRegister := f.manager.Register(context.Background(), &coreauth.Auth{
			ID: id, FileName: id, Provider: provider, Status: coreauth.StatusDisabled, Disabled: true,
			Metadata:   map[string]any{"type": provider, "email": "seat@x.test"},
			Attributes: map[string]string{coreauth.AttributePath: filepath.Join(f.authDir, id)},
		}); errRegister != nil {
			t.Fatal(errRegister)
		}
		rec := f.do(http.MethodPost, "/v8/management/oauth/auth-url", `{"name":"`+id+`"}`)
		if rec.Code != http.StatusNotFound || rec.Body.String() != `{"error":"auth file not found"}` {
			t.Errorf("start %s = %d %s, want 404 auth file not found", provider, rec.Code, rec.Body.String())
		}
	}
}

func TestTargetedOAuthMismatchCauseAndMaskedAddress(t *testing.T) {
	without := func(keys ...string) map[string]any {
		meta := refusalSeatMeta()
		for _, key := range keys {
			delete(meta, key)
		}
		return meta
	}
	for name, tc := range map[string]struct {
		seat                map[string]any
		email, account, org string
		mismatch            string
		signedInAs          string
	}{
		"another account":                        {nil, "other@y.test", "uuid-b", "org-b", "account", "ot***@y.test"},
		"another account id, the same address":   {nil, "seat@x.test", "uuid-b", "org-a", "account", "se***@x.test"},
		"same account, another organization":     {nil, "seat@x.test", "uuid-a", "org-b", "organization", "se***@x.test"},
		"same account id alone, another org":     {nil, "", "uuid-a", "org-b", "organization", ""},
		"seat without account id, another org":   {without("account_uuid"), "seat@x.test", "uuid-a", "org-b", "organization", "se***@x.test"},
		"answer without account id":              {nil, "seat@x.test", "", "org-a", "unverified", ""},
		"answer without organization":            {nil, "seat@x.test", "uuid-a", "", "unverified", ""},
		"another address and no organization":    {nil, "other@y.test", "", "", "account", "ot***@y.test"},
		"another organization, nobody named":     {nil, "", "", "org-b", "unverified", ""},
		"mailbox of one":                         {nil, "a@y.test", "uuid-b", "org-b", "account", ""},
		"mailbox of two":                         {nil, "ab@y.test", "uuid-b", "org-b", "account", ""},
		"mailbox of three":                       {nil, "abc@y.test", "uuid-b", "org-b", "account", "ab***@y.test"},
		"mailbox of two-byte letters":            {nil, "éàü@y.test", "uuid-b", "org-b", "account", "éà***@y.test"},
		"mailbox of two two-byte letters":        {nil, "éà@y.test", "uuid-b", "org-b", "account", ""},
		"no @":                                   {nil, "nobody", "uuid-b", "org-b", "account", ""},
		"the last @ ends the mailbox":            {nil, `"a@b"@y.test`, "uuid-b", "org-b", "account", `"a***@y.test`},
		"an @ within the first two":              {nil, "a@bc@y.test", "uuid-b", "org-b", "account", ""},
		"a star within the first two":            {nil, "a*bc@y.test", "uuid-b", "org-b", "account", ""},
		"a space within the first two":           {nil, "a bc@y.test", "uuid-b", "org-b", "account", ""},
		"a domain outside the form":              {nil, "other@ÿ.test", "uuid-b", "org-b", "account", ""},
		"no domain":                              {nil, "other@", "uuid-b", "org-b", "account", ""},
		"a control character within the first":   {nil, "a\x07bc@y.test", "uuid-b", "org-b", "account", ""},
		"a format character within the first":    {nil, "a\u200bbc@y.test", "uuid-b", "org-b", "account", ""},
		"the longest value that fits":            {nil, "other@" + strings.Repeat("a", 248), "uuid-b", "org-b", "account", "ot***@" + strings.Repeat("a", 248)},
		"a domain that makes the value too long": {nil, "other@" + strings.Repeat("a", 249), "uuid-b", "org-b", "account", ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRefusalFixture(t, tc.seat)
			before, errRead := os.ReadFile(f.path)
			if errRead != nil {
				t.Fatal(errRead)
			}
			f.svc.email, f.svc.accountUUID, f.svc.orgUUID = tc.email, tc.account, tc.org
			_, status := f.signIn(t)
			requireRefusalStatus(t, status, refusalMismatchText, tc.mismatch, tc.signedInAs)
			f.requireLogNamesIndexOnly(t)
			if after, errAfter := os.ReadFile(f.path); errAfter != nil || string(after) != string(before) {
				t.Errorf("the seat's file changed: %s (%v)", after, errAfter)
			}
		})
	}
}

// The whole refused address and the refused tokens end with the refusal.
func TestTargetedOAuthRefusalKeepsNoIdentity(t *testing.T) {
	f := newRefusalFixture(t, nil)
	f.svc.email, f.svc.accountUUID, f.svc.orgUUID = "other@y.test", "uuid-b", "org-b"
	state, _ := f.signIn(t)
	session, ok := oauthSessions.Get(state)
	if !ok || session.Target == nil {
		t.Fatalf("session = %+v, %v", session, ok)
	}
	record := fmt.Sprintf("%+v %+v", session, *session.Target)
	for _, secret := range []string{"other@y.test", "uuid-b", "org-b", "fresh-access", "claude-refresh-"} {
		if strings.Contains(record, secret) {
			t.Errorf("the sign-in's record holds %q: %s", secret, record)
		}
	}
	entries, errRead := os.ReadDir(f.authDir)
	if errRead != nil {
		t.Fatal(errRead)
	}
	if len(entries) != 1 || entries[0].Name() != refusalSeatFile {
		t.Errorf("auth dir holds %v, want only the seat's file", entries)
	}
}

// The cause is decided in the shared commit, so every built-in provider answers it.
func TestTargetedOAuthMismatchCauseForOtherProviders(t *testing.T) {
	for name, tc := range map[string]struct {
		target     oauthRecoveryTarget
		provider   string
		meta       map[string]any
		mismatch   string
		signedInAs string
	}{
		"codex": {
			oauthRecoveryTarget{Provider: "codex", Email: "seat@x.test", AccountID: "acc-a"},
			"codex", map[string]any{"email": "other@y.test", "account_id": "acc-b"}, "account", "ot***@y.test",
		},
		"meta": {
			oauthRecoveryTarget{Provider: "meta", Email: "seat@x.test"},
			"meta", map[string]any{"email": "other@y.test"}, "account", "ot***@y.test",
		},
		"xai compares its subject with capitals": {
			oauthRecoveryTarget{Provider: "xai", Email: "seat@x.test", AccountID: "Sub-A"},
			"xai", map[string]any{"email": "seat@x.test", "sub": "sub-a"}, "account", "se***@x.test",
		},
		"another provider": {
			oauthRecoveryTarget{Provider: "kimi"},
			"kimi-ai", map[string]any{"type": "kimi-ai"}, "unverified", "",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRefusalFixture(t, nil)
			tc.target.AuthID, tc.target.FileName, tc.target.AuthIndex = "seat@x.test.json", "seat@x.test.json", f.index
			ok, status := f.commitTargeted(t, tc.target, &coreauth.Auth{
				ID: "fresh.json", FileName: "fresh.json", Provider: tc.provider, Metadata: tc.meta,
			})
			if ok {
				t.Error("the sign-in was accepted")
			}
			requireRefusalStatus(t, status, refusalMismatchText, tc.mismatch, tc.signedInAs)
			f.requireLogNamesIndexOnly(t)
		})
	}
}

// The accepted sign-in's answer, as it was before a refusal had a cause.
func TestTargetedOAuthAcceptedStatusUnchanged(t *testing.T) {
	f := newRefusalFixture(t, nil)
	state, _ := f.signIn(t)
	const want = `{"adopted":true,"auth_id":"` + refusalSeatFile + `","inference_verified":false,"quota_blocked":false,` +
		`"recovery_stage":"loaded","renewal_state":"awaiting_first_renewal","renewal_verified":false,` +
		`"requires_sign_in":false,"saved":true,"status":"ok"}`
	if got := f.do(http.MethodGet, "/v8/management/oauth/status?state="+state, "").Body.String(); got != want {
		t.Errorf("status = %s, want %s", got, want)
	}
}
