package management

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	log "github.com/sirupsen/logrus"
)

// Every test plants these and proves they surface only in the start's own answer.
const (
	codexDevicePlantedCode   = "PL4N-T3DQX"
	codexDevicePlantedSecret = "planted-device-auth"
	codexDeviceOpenAIText    = "OPENAI-OWN-WORDS"
	codexDeviceUserCodeURL   = "https://auth.openai.com/api/accounts/deviceauth/usercode"
	codexDeviceTokenURL      = "https://auth.openai.com/api/accounts/deviceauth/token"
)

// codexDeviceStub plays OpenAI. Each start is issued the next code ("" for the
// first, then "2", "3"...), and each code's poll answers come from answer.
type codexDeviceStub struct {
	mu      sync.Mutex
	issued  int
	polls   map[string]int
	start   func(req *http.Request) (*http.Response, error)
	answer  func(code string, poll int) (int, string)
	tokens  func(req *http.Request) (*http.Response, error)
	planted []string
}

func newCodexDeviceStub(t *testing.T) *codexDeviceStub {
	t.Helper()
	stub := &codexDeviceStub{polls: make(map[string]int)}
	stub.answer = func(string, int) (int, string) { return http.StatusForbidden, `{"error":"pending"}` }
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = roundTripFunc(stub.roundTrip)
	return stub
}

func codexDeviceReply(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func (s *codexDeviceStub) code(n int) string {
	if n <= 1 {
		return codexDevicePlantedCode
	}
	return codexDevicePlantedCode + string(rune('0'+n))
}

func (s *codexDeviceStub) roundTrip(req *http.Request) (*http.Response, error) {
	switch req.URL.String() {
	case codexDeviceUserCodeURL:
		if s.start != nil {
			return s.start(req)
		}
		s.mu.Lock()
		s.issued++
		code := s.code(s.issued)
		secret := codexDevicePlantedSecret + code
		s.planted = append(s.planted, code, secret)
		s.mu.Unlock()
		return codexDeviceReply(http.StatusOK, `{"device_auth_id":"`+secret+`","user_code":"`+code+`","interval":"5"}`), nil
	case codexDeviceTokenURL:
		var body struct {
			DeviceAuthID string `json:"device_auth_id"`
			UserCode     string `json:"user_code"`
		}
		raw, _ := io.ReadAll(req.Body)
		_ = json.Unmarshal(raw, &body)
		if body.DeviceAuthID != codexDevicePlantedSecret+body.UserCode {
			return codexDeviceReply(http.StatusBadRequest, `{"error":"wrong pair"}`), nil
		}
		s.mu.Lock()
		s.polls[body.UserCode]++
		poll := s.polls[body.UserCode]
		s.mu.Unlock()
		status, payload := s.answer(body.UserCode, poll)
		return codexDeviceReply(status, payload), nil
	case codex.TokenURL:
		if s.tokens != nil {
			return s.tokens(req)
		}
		payload, _ := json.Marshal(map[string]any{
			"access_token": "access-fixture", "refresh_token": "refresh-fixture",
			"id_token": makeOAuthTestJWT("plus"), "token_type": "Bearer", "expires_in": 3600,
		})
		return codexDeviceReply(http.StatusOK, string(payload)), nil
	}
	return nil, io.ErrUnexpectedEOF
}

func (s *codexDeviceStub) pollCount(code string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.polls[code]
}

const codexDeviceGrant = `{"authorization_code":"auth-code-fixture","code_verifier":"verifier-fixture","code_challenge":"challenge-fixture"}`

// codexDeviceOutput captures everything the hub could print or log during a test.
type codexDeviceOutput struct {
	logs           bytes.Buffer
	stdout, stderr *os.File
}

func captureCodexDeviceOutput(t *testing.T) *codexDeviceOutput {
	t.Helper()
	out := &codexDeviceOutput{}
	logger := log.StandardLogger()
	oldOut, oldLevel := logger.Out, logger.GetLevel()
	logger.SetOutput(&out.logs)
	logger.SetLevel(log.TraceLevel)
	oldStdout, oldStderr := os.Stdout, os.Stderr
	var errCreate error
	if out.stdout, errCreate = os.CreateTemp(t.TempDir(), "stdout"); errCreate != nil {
		t.Fatal(errCreate)
	}
	if out.stderr, errCreate = os.CreateTemp(t.TempDir(), "stderr"); errCreate != nil {
		t.Fatal(errCreate)
	}
	os.Stdout, os.Stderr = out.stdout, out.stderr
	t.Cleanup(func() {
		os.Stdout, os.Stderr = oldStdout, oldStderr
		logger.SetOutput(oldOut)
		logger.SetLevel(oldLevel)
		_ = out.stdout.Close()
		_ = out.stderr.Close()
	})
	return out
}

// assertNoPlanted fails when a planted code, its secret or OpenAI's own words
// reached a log line, stdout, stderr, or any of the extra texts given.
func (o *codexDeviceOutput) assertNoPlanted(t *testing.T, stub *codexDeviceStub, extra ...string) {
	t.Helper()
	stdout, _ := os.ReadFile(o.stdout.Name())
	stderr, _ := os.ReadFile(o.stderr.Name())
	texts := map[string]string{"log": o.logs.String(), "stdout": string(stdout), "stderr": string(stderr)}
	for i, text := range extra {
		texts["answer "+string(rune('a'+i))] = text
	}
	stub.mu.Lock()
	planted := append([]string{codexDevicePlantedCode, codexDevicePlantedSecret, codexDeviceOpenAIText}, stub.planted...)
	stub.mu.Unlock()
	for where, text := range texts {
		for _, secret := range planted {
			if strings.Contains(text, secret) {
				t.Fatalf("%s carries planted %q:\n%s", where, secret, text)
			}
		}
	}
}

type codexDeviceRig struct {
	router  *gin.Engine
	authDir string
}

func newCodexDeviceRig(t *testing.T) *codexDeviceRig {
	t.Helper()
	authDir := t.TempDir()
	h := &Handler{cfg: &config.Config{AuthDir: authDir}, tokenStore: sdkAuth.NewFileTokenStore()}
	router := gin.New()
	router.GET("/codex-device", h.RequestCodexDeviceToken)
	router.GET("/status", h.GetAuthStatus)
	return &codexDeviceRig{router: router, authDir: authDir}
}

type codexDeviceStart struct {
	Status    string `json:"status"`
	State     string `json:"state"`
	Flow      string `json:"flow"`
	URL       string `json:"url"`
	UserCode  string `json:"user_code"`
	ExpiresIn int    `json:"expires_in"`
	Error     string `json:"error"`
}

func (r *codexDeviceRig) start(t *testing.T) (codexDeviceStart, *httptest.ResponseRecorder) {
	t.Helper()
	rec := httptest.NewRecorder()
	r.router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/codex-device", nil))
	var answer codexDeviceStart
	if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
		t.Fatalf("start answer is not JSON (%d): %s", rec.Code, rec.Body)
	}
	return answer, rec
}

func (r *codexDeviceRig) status(t *testing.T, state string) (map[string]any, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	r.router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status?state="+state, nil))
	var status map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("status answer (%d): %s", rec.Code, rec.Body)
	}
	return status, rec.Body.String()
}

// endOpen cancels a sign-in still waiting so its goroutines leave the bubble.
func (r *codexDeviceRig) endOpen(state string) {
	CancelOAuthSession(state)
	advanceCodexDeviceClock(3 * time.Second)
}

// advanceCodexDeviceClock moves synctest's fake clock forward by d and lets the
// bubble settle. Inside the bubble the timer fires at once: no wall-clock wait.
func advanceCodexDeviceClock(d time.Duration) {
	<-time.After(d)
	synctest.Wait()
}

func codexDeviceSavedName() string {
	digest := sha256.Sum256([]byte("acc-oauth-test"))
	return codex.CredentialFileName("oauth-user@example.test", "plus", hex.EncodeToString(digest[:])[:8], true)
}

func TestCodexDeviceLoginWaitsThenSavesSeat(t *testing.T) {
	stub := newCodexDeviceStub(t)
	stub.answer = func(_ string, poll int) (int, string) {
		if poll < 3 {
			return http.StatusForbidden, `{"error":"pending"}`
		}
		return http.StatusOK, codexDeviceGrant
	}
	out := captureCodexDeviceOutput(t)
	rig := newCodexDeviceRig(t)
	var answers []string
	synctest.Test(t, func(t *testing.T) {
		login, rec := rig.start(t)
		if rec.Code != http.StatusOK || login.Status != "ok" || login.State == "" || login.Flow != "device" ||
			login.URL != "https://auth.openai.com/codex/device" || login.UserCode != codexDevicePlantedCode || login.ExpiresIn != 900 {
			t.Fatalf("unexpected start answer (%d): %s", rec.Code, rec.Body)
		}
		synctest.Wait()
		for range 2 {
			status, raw := rig.status(t, login.State)
			answers = append(answers, raw)
			if status["status"] != "wait" {
				t.Fatalf("status while the code waits: %s", raw)
			}
			advanceCodexDeviceClock(5 * time.Second)
		}
		status, raw := rig.status(t, login.State)
		answers = append(answers, raw)
		if status["status"] != "ok" || status["auth_id"] != codexDeviceSavedName() || status["saved"] != true {
			t.Fatalf("status after the code was entered: %s", raw)
		}
		if got := stub.pollCount(codexDevicePlantedCode); got != 3 {
			t.Fatalf("polls = %d, want 3", got)
		}
	})

	data, errRead := os.ReadFile(filepath.Join(rig.authDir, codexDeviceSavedName()))
	if errRead != nil {
		t.Fatalf("seat not saved: %v", errRead)
	}
	var seat map[string]any
	if err := json.Unmarshal(data, &seat); err != nil || seat["type"] != "codex" || seat["email"] != "oauth-user@example.test" ||
		seat["account_id"] != "acc-oauth-test" || seat["access_token"] != "access-fixture" || seat["refresh_token"] != "refresh-fixture" {
		t.Fatalf("saved seat: %s", data)
	}
	out.assertNoPlanted(t, stub, append(answers, string(data))...)
}

func TestCodexDeviceLoginRecordsFixedWords(t *testing.T) {
	openAIWords := `{"error":"` + codexDeviceOpenAIText + ` ` + codexDevicePlantedCode + `"}`
	tests := []struct {
		name   string
		setup  func(*codexDeviceStub)
		wait   time.Duration
		word   string
		status int
	}{
		{name: "OpenAI refuses to issue a code", status: http.StatusBadGateway, word: "failed to start device authorization flow",
			setup: func(s *codexDeviceStub) {
				s.start = func(*http.Request) (*http.Response, error) {
					return codexDeviceReply(http.StatusTooManyRequests, openAIWords), nil
				}
			}},
		{name: "OpenAI answers a code without its pair", status: http.StatusBadGateway, word: "failed to start device authorization flow",
			setup: func(s *codexDeviceStub) {
				s.start = func(*http.Request) (*http.Response, error) {
					return codexDeviceReply(http.StatusOK, `{"user_code":"`+codexDevicePlantedCode+`"}`), nil
				}
			}},
		{name: "an unexpected poll answer", status: http.StatusOK, wait: time.Second, word: "Authentication failed",
			setup: func(s *codexDeviceStub) {
				s.answer = func(string, int) (int, string) { return http.StatusInternalServerError, openAIWords }
			}},
		{name: "a grant missing its fields", status: http.StatusOK, wait: time.Second, word: "Authentication failed",
			setup: func(s *codexDeviceStub) {
				s.answer = func(string, int) (int, string) { return http.StatusOK, `{"authorization_code":"auth-code-fixture"}` }
			}},
		{name: "the exchange refused", status: http.StatusOK, wait: time.Second, word: "Authentication failed",
			setup: func(s *codexDeviceStub) {
				s.answer = func(string, int) (int, string) { return http.StatusOK, codexDeviceGrant }
				s.tokens = func(*http.Request) (*http.Response, error) {
					return codexDeviceReply(http.StatusBadRequest, openAIWords), nil
				}
			}},
		{name: "the 15 minutes run out", status: http.StatusOK, wait: 15*time.Minute + 5*time.Second, word: "Code expired",
			setup: func(*codexDeviceStub) {}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stub := newCodexDeviceStub(t)
			tt.setup(stub)
			out := captureCodexDeviceOutput(t)
			rig := newCodexDeviceRig(t)
			var answers []string
			synctest.Test(t, func(t *testing.T) {
				login, rec := rig.start(t)
				answers = append(answers, rec.Body.String())
				if rec.Code != tt.status {
					t.Fatalf("start answered %d: %s", rec.Code, rec.Body)
				}
				if tt.status != http.StatusOK {
					if login.Error != tt.word || login.UserCode != "" || login.State != "" {
						t.Fatalf("start failure answer: %s", rec.Body)
					}
					return
				}
				answers = answers[:0] // the start's own answer carries the code by design
				advanceCodexDeviceClock(tt.wait)
				status, raw := rig.status(t, login.State)
				answers = append(answers, raw)
				if status["status"] != "error" || status["error"] != tt.word {
					t.Fatalf("status = %s, want the fixed word %q", raw, tt.word)
				}
			})
			if entries, _ := os.ReadDir(rig.authDir); len(entries) != 0 {
				t.Fatalf("a failed sign-in saved %d files", len(entries))
			}
			out.assertNoPlanted(t, stub, answers...)
		})
	}
}

func TestCodexDeviceLoginNewStartEndsTheOlder(t *testing.T) {
	stub := newCodexDeviceStub(t)
	second := stub.code(2)
	stub.answer = func(code string, poll int) (int, string) {
		if code == second && poll >= 2 {
			return http.StatusOK, codexDeviceGrant
		}
		return http.StatusForbidden, `{"error":"pending"}`
	}
	out := captureCodexDeviceOutput(t)
	rig := newCodexDeviceRig(t)
	var answers []string
	synctest.Test(t, func(t *testing.T) {
		first, _ := rig.start(t)
		synctest.Wait()
		if status, raw := rig.status(t, first.State); status["status"] != "wait" {
			t.Fatalf("first sign-in before the second start: %s", raw)
		}
		newer, rec := rig.start(t)
		if rec.Code != http.StatusOK || newer.UserCode != second || newer.State == first.State {
			t.Fatalf("second start answer (%d): %s", rec.Code, rec.Body)
		}
		synctest.Wait()
		status, raw := rig.status(t, first.State)
		answers = append(answers, raw)
		if status["status"] != "error" || status["error"] != "Replaced by a newer sign-in" {
			t.Fatalf("first sign-in after the second start: %s", raw)
		}
		firstPolls := stub.pollCount(first.UserCode)
		advanceCodexDeviceClock(5 * time.Second)
		if got := stub.pollCount(first.UserCode); got != firstPolls {
			t.Fatalf("the ended sign-in kept polling: %d polls, then %d", firstPolls, got)
		}
		status, raw = rig.status(t, newer.State)
		answers = append(answers, raw)
		if status["status"] != "ok" || status["auth_id"] != codexDeviceSavedName() {
			t.Fatalf("second sign-in: %s", raw)
		}
		status, raw = rig.status(t, first.State)
		answers = append(answers, raw)
		if status["error"] != "Replaced by a newer sign-in" {
			t.Fatalf("first sign-in after the second saved: %s", raw)
		}
	})
	out.assertNoPlanted(t, stub, answers...)
}

func TestCodexDeviceLoginLimitsEachCallToThirtySeconds(t *testing.T) {
	hang := func(req *http.Request) (*http.Response, error) {
		<-req.Context().Done()
		return nil, req.Context().Err()
	}
	t.Run("the code request", func(t *testing.T) {
		stub := newCodexDeviceStub(t)
		stub.start = hang
		out := captureCodexDeviceOutput(t)
		rig := newCodexDeviceRig(t)
		synctest.Test(t, func(t *testing.T) {
			began := time.Now()
			login, rec := rig.start(t)
			if rec.Code != http.StatusBadGateway || login.Error != "failed to start device authorization flow" {
				t.Fatalf("start answer (%d): %s", rec.Code, rec.Body)
			}
			if waited := time.Since(began); waited != 30*time.Second {
				t.Fatalf("the code request gave up after %s, want 30s", waited)
			}
		})
		out.assertNoPlanted(t, stub)
	})
	t.Run("the exchange", func(t *testing.T) {
		stub := newCodexDeviceStub(t)
		stub.answer = func(string, int) (int, string) { return http.StatusOK, codexDeviceGrant }
		exchangeBegan := make(chan time.Time, 1)
		stub.tokens = func(req *http.Request) (*http.Response, error) {
			exchangeBegan <- time.Now()
			return hang(req)
		}
		out := captureCodexDeviceOutput(t)
		rig := newCodexDeviceRig(t)
		var answers []string
		synctest.Test(t, func(t *testing.T) {
			login, _ := rig.start(t)
			synctest.Wait()
			began := <-exchangeBegan
			advanceCodexDeviceClock(30 * time.Second)
			status, raw := rig.status(t, login.State)
			answers = append(answers, raw)
			if status["status"] != "error" || status["error"] != "Authentication failed" {
				t.Fatalf("status after the exchange hung: %s", raw)
			}
			if waited := time.Since(began); waited != 30*time.Second {
				t.Fatalf("the exchange gave up after %s, want 30s", waited)
			}
		})
		out.assertNoPlanted(t, stub, answers...)
	})
}

func TestCodexDeviceLoginCancelStopsPolling(t *testing.T) {
	stub := newCodexDeviceStub(t)
	out := captureCodexDeviceOutput(t)
	rig := newCodexDeviceRig(t)
	synctest.Test(t, func(t *testing.T) {
		login, _ := rig.start(t)
		synctest.Wait()
		rig.endOpen(login.State)
		polls := stub.pollCount(login.UserCode)
		advanceCodexDeviceClock(time.Minute)
		if got := stub.pollCount(login.UserCode); got != polls {
			t.Fatalf("a cancelled sign-in kept polling: %d polls, then %d", polls, got)
		}
	})
	if entries, _ := os.ReadDir(rig.authDir); len(entries) != 0 {
		t.Fatalf("a cancelled sign-in saved %d files", len(entries))
	}
	out.assertNoPlanted(t, stub)
}

// The seat matches what the browser route's tail builds from the same tokens.
func TestCodexDeviceAuthRecordMatchesBrowserRoute(t *testing.T) {
	authSvc := codex.NewCodexAuth(nil)
	bundle := &codex.CodexAuthBundle{TokenData: codex.CodexTokenData{
		IDToken: makeOAuthTestJWT("plus"), AccessToken: "access-fixture", RefreshToken: "refresh-fixture",
		AccountID: "acc-oauth-test", Email: "oauth-user@example.test", PlanType: "plus",
	}}
	record := codexDeviceAuthRecord(authSvc, bundle)
	if record.ID != codexDeviceSavedName() || record.FileName != record.ID || record.Provider != "codex" ||
		record.Metadata["email"] != "oauth-user@example.test" || record.Metadata["account_id"] != "acc-oauth-test" ||
		record.Metadata["plan_type"] != "plus" || record.Attributes["plan_type"] != "plus" || len(record.Metadata) != 3 {
		t.Fatalf("unexpected record: %+v", record)
	}
	storage, ok := record.Storage.(*codex.CodexTokenStorage)
	if !ok || storage.PlanType != "plus" || storage.AccessToken != "access-fixture" {
		t.Fatalf("unexpected storage: %#v", record.Storage)
	}

	bundle.TokenData.IDToken, bundle.TokenData.PlanType = "", ""
	record = codexDeviceAuthRecord(authSvc, bundle)
	if want := codex.CredentialFileName("oauth-user@example.test", codex.DefaultPlanType, "", true); record.ID != want || record.Metadata["plan_type"] != codex.DefaultPlanType {
		t.Fatalf("record without claims: %+v, want id %s", record, want)
	}
}
