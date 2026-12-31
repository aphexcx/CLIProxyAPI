package cliproxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"golang.org/x/crypto/bcrypt"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/api"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

const (
	seatPassword = "test-password"
	seatModel    = "claude-opus-5-6"
)

// seatJSON is a made-up Claude credential that says nothing about being disabled.
func seatJSON(token string) string {
	return fmt.Sprintf(`{"type":"claude","email":"seat@example.com","access_token":%q,"refresh_token":"refresh-0"}`, token)
}

// seatExecutor answers with the ID of the seat it was given, so no request leaves the test.
type seatExecutor struct{ provider string }

func (e seatExecutor) Identifier() string { return e.provider }

func (e seatExecutor) Execute(_ context.Context, auth *coreauth.Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{Payload: []byte(auth.ID)}, nil
}

func (e seatExecutor) ExecuteStream(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, errors.New("not implemented")
}

func (e seatExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	refreshed := auth.Clone()
	refreshed.Metadata["access_token"] = "refreshed"
	return refreshed, nil
}

func (e seatExecutor) CountTokens(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, errors.New("not implemented")
}

func (e seatExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("not implemented")
}

// seatStore is the file store with a switch that makes every save fail.
type seatStore struct {
	*sdkauth.FileTokenStore
	fail atomic.Bool
}

func (s *seatStore) Save(ctx context.Context, auth *coreauth.Auth) (string, error) {
	if s.fail.Load() {
		return "", errors.New("disk is full")
	}
	return s.FileTokenStore.Save(ctx, auth)
}

// seatHub is a running hub over one auth directory: the real file store, manager,
// management routes and file watcher.
type seatHub struct {
	t       *testing.T
	service *Service
	store   *seatStore
	handler http.Handler
	authDir string
	seat    string
}

// seatMarkers numbers the marker files of all hubs, so that none finds one that is there already.
var seatMarkers atomic.Int64

// startSeatHub starts a hub over authDir, the way a start of the service does.
func startSeatHub(t *testing.T, authDir, seat string) *seatHub {
	t.Helper()
	t.Setenv("MANAGEMENT_PASSWORD", "")
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	if errWrite := os.WriteFile(configPath, []byte("auth-dir: "+authDir+"\n"), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	secret, errHash := bcrypt.GenerateFromPassword([]byte(seatPassword), bcrypt.MinCost)
	if errHash != nil {
		t.Fatal(errHash)
	}
	store := &seatStore{FileTokenStore: sdkauth.NewFileTokenStore()}
	store.SetBaseDir(authDir)
	manager := coreauth.NewManager(store, nil, nil)
	service, errBuild := NewBuilder().
		WithConfig(&config.Config{AuthDir: authDir, RemoteManagement: config.RemoteManagement{SecretKey: string(secret)}}).
		WithConfigPath(configPath).
		WithCoreAuthManager(manager).
		WithExecutorWrapper(func(provider string, _ coreauth.ProviderExecutor) coreauth.ProviderExecutor {
			return seatExecutor{provider: provider}
		}).
		Build()
	if errBuild != nil {
		t.Fatal(errBuild)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if errLoad := manager.Load(ctx); errLoad != nil {
		cancel()
		t.Fatal(errLoad)
	}
	server := api.NewServer(service.cfg, manager, service.accessManager, configPath, service.serverOptions...)
	w, errWatcher := defaultWatcherFactory(configPath, authDir, func(*config.Config) {})
	if errWatcher != nil {
		cancel()
		t.Fatal(errWatcher)
	}
	service.setWatcher(w)
	service.ensureAuthUpdateQueue(ctx)
	w.SetAuthUpdateQueue(service.authUpdates)
	w.SetConfig(service.cfg)
	if errStart := w.Start(ctx); errStart != nil {
		cancel()
		t.Fatal(errStart)
	}
	h := &seatHub{t: t, service: service, store: store, handler: server.Handler(), authDir: authDir, seat: seat}
	t.Cleanup(func() {
		if errStop := w.Stop(); errStop != nil {
			t.Errorf("stop watcher: %v", errStop)
		}
		cancel()
		for _, auth := range manager.List() {
			GlobalModelRegistry().UnregisterClient(auth.ID)
		}
	})
	return h
}

// newSeatHub starts a hub whose auth directory holds the one seat, and waits until it serves.
func newSeatHub(t *testing.T) *seatHub {
	t.Helper()
	authDir := t.TempDir()
	seat := "claude-" + strings.ToLower(strings.NewReplacer("/", "-", "_", "-").Replace(t.Name())) + ".json"
	if errWrite := os.WriteFile(filepath.Join(authDir, seat), []byte(seatJSON("token-0")), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	h := startSeatHub(t, authDir, seat)
	h.eventually("the seat serves", h.picked)
	return h
}

func (h *seatHub) path() string { return filepath.Join(h.authDir, h.seat) }

func (h *seatHub) eventually(what string, ok func() bool) {
	h.t.Helper()
	// Long, because a busy machine can hold up a save's disk sync for many seconds.
	deadline := time.Now().Add(30 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			h.t.Fatalf("gave up waiting until %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// settle waits until the watcher has taken in a file written after everything before it.
func (h *seatHub) settle() {
	h.t.Helper()
	for range 2 {
		name := fmt.Sprintf("codex-marker-%d-%s", seatMarkers.Add(1), h.seat)
		h.place(name, `{"type":"codex","access_token":"marker","disabled":true}`)
		h.eventually("the watcher took the marker in", func() bool {
			_, ok := h.service.coreManager.GetByID(name)
			return ok
		})
	}
}

func (h *seatHub) call(method, target, contentType string, body io.Reader) *httptest.ResponseRecorder {
	h.t.Helper()
	req := httptest.NewRequest(method, target, body)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Authorization", "Bearer "+seatPassword)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

func (h *seatHub) must(rec *httptest.ResponseRecorder) {
	h.t.Helper()
	if rec.Code != http.StatusOK {
		h.t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func (h *seatHub) patchStatus(disabled bool) *httptest.ResponseRecorder {
	h.t.Helper()
	return h.call(http.MethodPatch, "/v0/management/auth-files/status", "application/json",
		strings.NewReader(fmt.Sprintf(`{"name":%q,"disabled":%t}`, h.seat, disabled)))
}

// pause pauses the seat through the management API and lets the watcher see the save.
func (h *seatHub) pause() {
	h.t.Helper()
	h.must(h.patchStatus(true))
	h.settle()
	h.requirePaused("after the pause")
}

// upload posts content under the seat's name, on the v8 or the older road.
func (h *seatHub) upload(v8, asForm bool, name, content string) *httptest.ResponseRecorder {
	h.t.Helper()
	target := "/v0/management/auth-files"
	if v8 {
		target = "/v8/management/credentials"
	}
	if !asForm {
		return h.call(http.MethodPost, target+"?name="+name, "application/json", strings.NewReader(content))
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, errPart := form.CreateFormFile("file", name)
	if errPart != nil {
		h.t.Fatal(errPart)
	}
	if _, errWrite := part.Write([]byte(content)); errWrite != nil {
		h.t.Fatal(errWrite)
	}
	if errClose := form.Close(); errClose != nil {
		h.t.Fatal(errClose)
	}
	return h.call(http.MethodPost, target, form.FormDataContentType(), &body)
}

// place puts a whole file into the auth directory in one step. A new file that is written
// in place can be missed on macOS: the watcher may read it while it is still empty, and
// its content can arrive before the file itself is watched.
func (h *seatHub) place(name, content string) {
	h.t.Helper()
	target := filepath.Join(h.authDir, name)
	if errWrite := os.WriteFile(target+".new", []byte(content), 0o600); errWrite != nil {
		h.t.Fatal(errWrite)
	}
	if errRename := os.Rename(target+".new", target); errRename != nil {
		h.t.Fatal(errRename)
	}
}

// writeFile writes content straight onto the seat's file, past the hub.
func (h *seatHub) writeFile(rename bool, content string) {
	h.t.Helper()
	if rename {
		h.place(h.seat, content)
		return
	}
	// The hub saves by a rename. Let the watcher find that file before writing into it.
	h.settle()
	if errWrite := os.WriteFile(h.path(), []byte(content), 0o600); errWrite != nil {
		h.t.Fatal(errWrite)
	}
}

// awaitToken waits until the hub's memory holds the token, that is, until the write was taken in.
func (h *seatHub) awaitToken(token string) {
	h.t.Helper()
	h.eventually("the hub took in "+token, func() bool {
		auth, ok := h.service.coreManager.GetByID(h.seat)
		return ok && auth.Metadata["access_token"] == token
	})
}

// listed reads the seat's disabled state from both listings.
func (h *seatHub) listed() bool {
	h.t.Helper()
	states := make([]bool, 0, 2)
	for _, target := range []string{"/v0/management/auth-files", "/v8/management/credentials"} {
		rec := h.call(http.MethodGet, target, "", nil)
		h.must(rec)
		var listing struct {
			Files []struct {
				Name     string `json:"name"`
				Disabled bool   `json:"disabled"`
			} `json:"files"`
		}
		if errDecode := json.Unmarshal(rec.Body.Bytes(), &listing); errDecode != nil {
			h.t.Fatal(errDecode)
		}
		for _, file := range listing.Files {
			if file.Name == h.seat {
				states = append(states, file.Disabled)
			}
		}
	}
	if len(states) != 2 || states[0] != states[1] {
		h.t.Fatalf("listings = %v, want the seat once in each, with one state", states)
	}
	return states[0]
}

// picked reports whether a request is given to the seat.
func (h *seatHub) picked() bool {
	resp, errExecute := h.service.coreManager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{Model: seatModel}, cliproxyexecutor.Options{})
	return errExecute == nil && string(resp.Payload) == h.seat
}

func (h *seatHub) file() map[string]any {
	h.t.Helper()
	data, errRead := os.ReadFile(h.path())
	if errRead != nil {
		h.t.Fatal(errRead)
	}
	var content map[string]any
	if errDecode := json.Unmarshal(data, &content); errDecode != nil {
		h.t.Fatal(errDecode)
	}
	return content
}

func (h *seatHub) requirePaused(when string) {
	h.t.Helper()
	if !h.listed() {
		h.t.Errorf("%s: the listing reads enabled, want disabled", when)
	}
	if h.picked() {
		h.t.Errorf("%s: a request was given to the paused seat", when)
	}
	if got := h.file()["disabled"]; got != true {
		h.t.Errorf("%s: the file's disabled = %v, want true", when, got)
	}
	if h.t.Failed() {
		h.t.FailNow()
	}
}

func (h *seatHub) requireServing(when string) {
	h.t.Helper()
	if h.listed() {
		h.t.Fatalf("%s: the listing reads disabled, want enabled", when)
	}
	if !h.picked() {
		h.t.Fatalf("%s: no request was given to the seat", when)
	}
	if got := h.file()["disabled"]; got == true {
		h.t.Fatalf("%s: the file still says disabled", when)
	}
}

// requirePauseLasts checks what comes after the write: a token refresh, then the next start.
func (h *seatHub) requirePauseLasts() {
	h.t.Helper()
	if _, errRefresh := h.service.coreManager.ForceRefreshAuth(context.Background(), h.seat); errRefresh != nil {
		h.t.Fatalf("refresh: %v", errRefresh)
	}
	if got := h.file()["access_token"]; got != "refreshed" {
		h.t.Fatalf("the refresh was not saved: access_token = %v", got)
	}
	h.requirePaused("after a token refresh")
	h.settle()
	h.requirePaused("after the watcher saw the refresh")
	h.requirePausedAtNextStart()
}

func (h *seatHub) requirePausedAtNextStart() {
	h.t.Helper()
	next := startSeatHub(h.t, h.authDir, h.seat)
	next.requirePaused("at the next start")
	next.settle()
	next.requirePaused("at the next start, with the directory scanned")
}

func TestPausedSeatStaysPausedThroughUpload(t *testing.T) {
	for _, tc := range []struct {
		name       string
		v8, asForm bool
	}{
		{"v0 form", false, true},
		{"v0 raw", false, false},
		{"v8 form", true, true},
		{"v8 raw", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newSeatHub(t)
			h.pause()
			h.must(h.upload(tc.v8, tc.asForm, h.seat, seatJSON("token-0")))
			h.requirePaused("after the upload")
			h.settle()
			h.requirePaused("after the watcher saw the upload")
			if got := h.file()["access_token"]; got != "token-0" {
				t.Fatalf("access_token = %v, want the uploaded one", got)
			}
			h.requirePausedAtNextStart()
			h.requirePauseLasts()
		})
	}
}

func TestPausedSeatStaysPausedThroughFileWrite(t *testing.T) {
	for _, rename := range []bool{false, true} {
		t.Run(fmt.Sprintf("rename=%t", rename), func(t *testing.T) {
			h := newSeatHub(t)
			h.pause()
			h.writeFile(rename, seatJSON("token-1"))
			h.awaitToken("token-1")
			if !h.listed() || h.picked() {
				t.Fatalf("after the write was taken in: disabled = %t, picked = %t", h.listed(), h.picked())
			}
			h.eventually("the file carries the flag again", func() bool { return h.file()["disabled"] == true })
			h.settle()
			h.requirePaused("after the watcher saw the flag")
			if got := h.file()["access_token"]; got != "token-1" {
				t.Fatalf("access_token = %v, want the written one", got)
			}
			h.requirePausedAtNextStart()
			h.requirePauseLasts()
		})
	}
}

func TestCredentialWriteThatSaysEnabledResumesSeat(t *testing.T) {
	enabled := strings.Replace(seatJSON("token-1"), "{", `{"disabled":false,`, 1)
	for name, resume := range map[string]func(h *seatHub){
		"status patch": func(h *seatHub) { h.must(h.patchStatus(false)) },
		"fields patch": func(h *seatHub) {
			h.must(h.call(http.MethodPatch, "/v0/management/auth-files/fields", "application/json",
				strings.NewReader(fmt.Sprintf(`{"name":%q,"disabled":false}`, h.seat))))
		},
		"v0 upload": func(h *seatHub) { h.must(h.upload(false, true, h.seat, enabled)) },
		"v8 upload": func(h *seatHub) { h.must(h.upload(true, true, h.seat, enabled)) },
		"file write": func(h *seatHub) {
			h.writeFile(false, enabled)
			h.awaitToken("token-1")
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newSeatHub(t)
			h.pause()
			resume(h)
			h.settle()
			h.requireServing("after the resume")
		})
	}
}

// A file that the hub saved while the seat was on says "disabled": false itself, so a
// copy of it ends a pause that was set after the copy was taken.
func TestCopySavedBeforeThePauseResumesSeat(t *testing.T) {
	h := newSeatHub(t)
	if _, errRefresh := h.service.coreManager.ForceRefreshAuth(context.Background(), h.seat); errRefresh != nil {
		t.Fatal(errRefresh)
	}
	copied, errRead := os.ReadFile(h.path())
	if errRead != nil {
		t.Fatal(errRead)
	}
	if got := h.file()["disabled"]; got != false {
		t.Fatalf("the saved file's disabled = %v, want false", got)
	}
	h.settle()
	h.pause()
	h.must(h.upload(true, true, h.seat, string(copied)))
	h.settle()
	h.requireServing("after the old copy was uploaded")
}

func TestSeatThatWasNeverPausedStaysOn(t *testing.T) {
	h := newSeatHub(t)
	for _, v8 := range []bool{false, true} {
		h.must(h.upload(v8, true, h.seat, seatJSON("token-1")))
		h.settle()
		h.requireServing("after an upload")
	}
	h.writeFile(false, seatJSON("token-2"))
	h.awaitToken("token-2")
	h.settle()
	h.requireServing("after a file write")

	// A resumed seat is not paused either.
	h.pause()
	h.must(h.patchStatus(false))
	h.must(h.upload(true, true, h.seat, seatJSON("token-3")))
	h.settle()
	h.requireServing("after a resume and an upload")
}

func TestNewCredentialStartsEnabledBesideAPausedSeat(t *testing.T) {
	h := newSeatHub(t)
	h.pause()
	paused := h.seat
	h.seat = "new-" + paused
	h.must(h.upload(true, true, h.seat, seatJSON("token-new")))
	h.settle()
	h.requireServing("after the first upload of another credential")
	h.seat = paused
	if !h.listed() {
		t.Fatal("the other credential resumed the paused seat")
	}
}

// A delete ends the credential and its pause with it.
func TestDeleteThenUploadStartsEnabled(t *testing.T) {
	h := newSeatHub(t)
	h.pause()
	h.must(h.call(http.MethodDelete, "/v8/management/credentials?name="+h.seat, "", nil))
	h.must(h.upload(true, true, h.seat, seatJSON("token-1")))
	h.settle()
	h.requireServing("after the delete and the upload")
}

func TestStatusPatchAnswersAFailedSave(t *testing.T) {
	for _, pause := range []bool{true, false} {
		for _, target := range []string{"/v0/management/auth-files/status", "/v8/management/credentials/status"} {
			t.Run(fmt.Sprintf("pause=%t %s", pause, target[1:3]), func(t *testing.T) {
				h := newSeatHub(t)
				if !pause {
					h.pause()
				}
				before, errRead := os.ReadFile(h.path())
				if errRead != nil {
					t.Fatal(errRead)
				}
				body := fmt.Sprintf(`{"name":%q,"disabled":%t}`, h.seat, pause)

				h.store.fail.Store(true)
				rec := h.call(http.MethodPatch, target, "application/json", strings.NewReader(body))
				if rec.Code != http.StatusInternalServerError {
					t.Fatalf("status = %d, want 500, body = %s", rec.Code, rec.Body.String())
				}
				// Nothing changed, in memory or on disk.
				after, errReadAfter := os.ReadFile(h.path())
				if errReadAfter != nil {
					t.Fatal(errReadAfter)
				}
				if !bytes.Equal(before, after) {
					t.Fatalf("the file changed: %s", after)
				}
				h.settle()
				if h.listed() == pause || h.picked() != pause {
					t.Fatalf("after the failed save: disabled = %t, picked = %t", h.listed(), h.picked())
				}

				h.store.fail.Store(false)
				h.must(h.call(http.MethodPatch, target, "application/json", strings.NewReader(body)))
				h.settle()
				if pause {
					h.requirePaused("after the save worked")
				} else {
					h.requireServing("after the save worked")
				}
			})
		}
	}
}

// A refresh whose save fails goes on serving the new token from memory, as before.
func TestRefreshStillSurvivesAFailedSave(t *testing.T) {
	h := newSeatHub(t)
	h.store.fail.Store(true)
	if _, errRefresh := h.service.coreManager.ForceRefreshAuth(context.Background(), h.seat); errRefresh != nil {
		t.Fatalf("refresh: %v", errRefresh)
	}
	h.awaitToken("refreshed")
	h.requireServing("after a refresh that was not saved")
}

// Nothing the hub does by itself ends a pause.
func TestPauseOutlivesTheHubsOwnEvents(t *testing.T) {
	h := newSeatHub(t)
	h.pause()
	manager := h.service.coreManager
	retryAfter := time.Millisecond
	for _, result := range []coreauth.Result{
		{Success: true},
		{Error: &coreauth.Error{HTTPStatus: http.StatusTooManyRequests, Message: "limited"}, RetryAfter: &retryAfter},
		{Success: true},
	} {
		result.AuthID, result.Provider, result.Model, result.RouteModel = h.seat, "claude", seatModel, seatModel
		manager.MarkResult(context.Background(), result)
	}
	h.requirePaused("after a success, a limit and a success")
	auth, _ := manager.GetByID(h.seat)
	h.must(h.call(http.MethodPost, "/v0/management/reset-quota", "application/json", strings.NewReader(fmt.Sprintf(`{"auth_index":%q}`, auth.EnsureIndex()))))
	h.requirePaused("after a limit reset")
	h.requirePauseLasts()
}
