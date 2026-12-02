package auth

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

const (
	codexDeviceTestCode     = "QX7R-4KD2M"
	codexDeviceTestDeviceID = "device-auth-fixture"
)

type codexDeviceTestTransport func(*http.Request) (*http.Response, error)

func (f codexDeviceTestTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func codexDeviceTestResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

// stubCodexDeviceOpenAI answers OpenAI's three sign-in-by-code endpoints. The
// token endpoint answers "waiting" (403) pendingPolls times before it grants.
func stubCodexDeviceOpenAI(t *testing.T, pendingPolls int32) *atomic.Int32 {
	t.Helper()
	var polls atomic.Int32
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = codexDeviceTestTransport(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case codexDeviceUserCodeURL:
			return codexDeviceTestResponse(http.StatusOK, `{"device_auth_id":"`+codexDeviceTestDeviceID+`","user_code":"`+codexDeviceTestCode+`","interval":"5"}`), nil
		case codexDeviceTokenURL:
			if polls.Add(1) <= pendingPolls {
				return codexDeviceTestResponse(http.StatusForbidden, `{"error":"authorization_pending"}`), nil
			}
			return codexDeviceTestResponse(http.StatusOK, `{"authorization_code":"auth-code-fixture","code_verifier":"verifier-fixture","code_challenge":"challenge-fixture"}`), nil
		case codex.TokenURL:
			payload, _ := json.Marshal(map[string]any{
				"access_token": "access-fixture", "refresh_token": "refresh-fixture",
				"id_token": makeTestCodexJWT("plus", "acc-device"), "token_type": "Bearer", "expires_in": 3600,
			})
			return codexDeviceTestResponse(http.StatusOK, string(payload)), nil
		default:
			return nil, errors.New("unexpected request to " + req.URL.String())
		}
	})
	return &polls
}

// The command line prints exactly the lines it printed before the sign-in by
// code gained a non-printing core. Time is synctest's fake clock, so the
// five-second wait between polls passes at once.
func TestCodexDeviceCommandLineOutputUnchanged(t *testing.T) {
	polls := stubCodexDeviceOpenAI(t, 1)
	var record any
	output := captureStdout(t, func() {
		synctest.Test(t, func(t *testing.T) {
			auth, errLogin := NewCodexAuthenticator().loginWithDeviceFlow(context.Background(), &config.Config{}, &LoginOptions{NoBrowser: true})
			if errLogin != nil {
				t.Errorf("loginWithDeviceFlow: %v", errLogin)
				return
			}
			record = auth
		})
	})
	want := "Starting Codex device authentication...\n" +
		"Codex device URL: https://auth.openai.com/codex/device\n" +
		"Codex device code: " + codexDeviceTestCode + "\n" +
		"Codex authentication successful\n"
	if output != want {
		t.Fatalf("command-line output changed:\n got: %q\nwant: %q", output, want)
	}
	if record == nil {
		t.Fatal("no credential record")
	}
	if got := polls.Load(); got != 2 {
		t.Fatalf("token polls = %d, want 2 (one wait, one grant)", got)
	}
}

func TestCodexDeviceCoreRequestsPollsAndExchangesWithoutPrinting(t *testing.T) {
	stubCodexDeviceOpenAI(t, 2)
	output := captureStdout(t, func() {
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			device, errRequest := RequestCodexDeviceCode(ctx, &http.Client{})
			if errRequest != nil {
				t.Errorf("RequestCodexDeviceCode: %v", errRequest)
				return
			}
			if device.UserCode != codexDeviceTestCode || device.DeviceAuthID != codexDeviceTestDeviceID ||
				device.VerificationURL != "https://auth.openai.com/codex/device" ||
				device.Interval != 5*time.Second || device.ExpiresIn != 15*time.Minute {
				t.Errorf("unexpected device code: %+v", device)
				return
			}
			start := time.Now()
			grant, errPoll := PollCodexDeviceGrant(ctx, &http.Client{}, device)
			if errPoll != nil {
				t.Errorf("PollCodexDeviceGrant: %v", errPoll)
				return
			}
			if waited := time.Since(start); waited != 10*time.Second {
				t.Errorf("poll waited %s, want two five-second intervals", waited)
			}
			bundle, errExchange := ExchangeCodexDeviceGrant(ctx, codex.NewCodexAuth(nil), grant)
			if errExchange != nil {
				t.Errorf("ExchangeCodexDeviceGrant: %v", errExchange)
				return
			}
			if bundle.TokenData.AccessToken != "access-fixture" || bundle.TokenData.Email != "user@example.com" {
				t.Errorf("unexpected bundle: %+v", bundle.TokenData)
			}
		})
	})
	if output != "" {
		t.Fatalf("the non-printing core printed: %q", output)
	}
}

func TestCodexDevicePollExpiresAfterFifteenMinutes(t *testing.T) {
	stubCodexDeviceOpenAI(t, 1<<30)
	synctest.Test(t, func(t *testing.T) {
		device := &CodexDeviceCode{DeviceAuthID: codexDeviceTestDeviceID, UserCode: codexDeviceTestCode, Interval: 5 * time.Second}
		start := time.Now()
		_, errPoll := PollCodexDeviceGrant(context.Background(), &http.Client{}, device)
		if !errors.Is(errPoll, ErrCodexDeviceCodeExpired) {
			t.Fatalf("poll error = %v, want ErrCodexDeviceCodeExpired", errPoll)
		}
		if errPoll.Error() != "codex device authentication timed out after 15 minutes" {
			t.Fatalf("poll error text changed: %q", errPoll.Error())
		}
		if waited := time.Since(start); waited < 15*time.Minute || waited > 15*time.Minute+5*time.Second {
			t.Fatalf("poll gave up after %s, want 15 minutes", waited)
		}
	})
}
