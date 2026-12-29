package helps

import (
	"bytes"
	"context"
	gotls "crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const connectRetryTestURL = "https://api.anthropic.com/v1/messages?beta=true"

func refusedDial() error {
	return &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
}

// refusingDialer refuses the first refusals dials and hands the others to dial.
// It records when each dial came, on the test's own clock.
type refusingDialer struct {
	refusals int
	dial     func(context.Context) (net.Conn, error)
	at       []time.Time
}

func (d *refusingDialer) Dial(network, addr string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, addr)
}

func (d *refusingDialer) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	d.at = append(d.at, time.Now())
	if len(d.at) <= d.refusals || d.dial == nil {
		return nil, refusedDial()
	}
	return d.dial(ctx)
}

func (d *refusingDialer) waits() []time.Duration {
	var waits []time.Duration
	for i := 1; i < len(d.at); i++ {
		waits = append(waits, d.at[i].Sub(d.at[i-1]))
	}
	return waits
}

func connectRetryRequest(t *testing.T, ctx context.Context, url string, body []byte) *http.Request {
	t.Helper()
	req, errReq := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if errReq != nil {
		t.Fatal(errReq)
	}
	return req
}

func assertConnectWaits(t *testing.T, waits []time.Duration, nominal ...time.Duration) {
	t.Helper()
	if len(waits) != len(nominal) {
		t.Fatalf("waits between dials = %v, want %d of them", waits, len(nominal))
	}
	for i, wait := range waits {
		if wait < nominal[i]/2 || wait > nominal[i]*3/2 {
			t.Fatalf("wait %d = %v, want between half and one and a half of %v", i+1, wait, nominal[i])
		}
	}
}

// The line refuses the first dials of the real Claude Code transport and the
// next one stands: the call is answered on the same credential, whole body sent.
func TestDoClaudeWithConnectRetryAnswersAfterRefusedDials(t *testing.T) {
	for _, refusals := range []int{0, 1, 2, 3} {
		var got []byte
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got, _ = io.ReadAll(r.Body)
			_, _ = io.WriteString(w, "answered")
		}))
		certificate := newResumptionTestCertificateAt(t, time.Now())
		roots := x509.NewCertPool()
		roots.AddCert(certificate.Leaf)
		server.TLS = &gotls.Config{Certificates: []gotls.Certificate{certificate}}
		server.StartTLS()
		dialer := &refusingDialer{refusals: refusals, dial: func(ctx context.Context) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
		}}
		client := &http.Client{Transport: newClaudeCodeRoundTripperForDialerAndRoots(dialer, roots)}
		one := 1
		body := []byte(`{"model":"claude-opus-5-6"}`)

		resp, errDo := DoClaudeWithConnectRetry(client, connectRetryRequest(t, t.Context(), connectRetryTestURL, body), &config.Config{ConnectPauseMS: &one})
		if errDo != nil {
			t.Fatalf("%d refused dials: %v", refusals, errDo)
		}
		answer, errRead := io.ReadAll(resp.Body)
		if errClose := resp.Body.Close(); errRead != nil || errClose != nil {
			t.Fatalf("read answer: %v, close: %v", errRead, errClose)
		}
		server.Close()
		if string(answer) != "answered" || !bytes.Equal(got, body) || len(dialer.at) != refusals+1 {
			t.Fatalf("%d refused dials: answer %q, upstream got %q, %d dials", refusals, answer, got, len(dialer.at))
		}
	}
}

// Once a hop was answered, here with a redirect, the request has gone out: a dial
// refused after it ends the send, and the request leaves once.
func TestDoClaudeWithConnectRetrySendsOnceWhenARedirectHopIsRefused(t *testing.T) {
	for _, tt := range []struct {
		name  string
		first int // the first dial that stands; from there every other one does
		dials int
	}{
		{name: "the first dial stands", first: 1, dials: 2},
		{name: "a further try stands", first: 2, dials: 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				http.Redirect(w, r, "/v1/messages/moved", http.StatusTemporaryRedirect)
			}))
			certificate := newResumptionTestCertificateAt(t, time.Now())
			roots := x509.NewCertPool()
			roots.AddCert(certificate.Leaf)
			server.TLS = &gotls.Config{Certificates: []gotls.Certificate{certificate}}
			server.StartTLS()
			defer server.Close()
			dialer := &refusingDialer{}
			dialer.dial = func(ctx context.Context) (net.Conn, error) {
				if len(dialer.at)%2 != tt.first%2 {
					return nil, refusedDial()
				}
				return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
			}
			client := &http.Client{Transport: newClaudeCodeRoundTripperForDialerAndRoots(dialer, roots)}
			one := 1

			_, errDo := DoClaudeWithConnectRetry(client, connectRetryRequest(t, t.Context(), connectRetryTestURL, []byte(`{"model":"claude-opus-5-6"}`)), &config.Config{ConnectPauseMS: &one})
			if requests.Load() != 1 || len(dialer.at) != tt.dials {
				t.Errorf("%d requests left over %d dials, want 1 over %d", requests.Load(), len(dialer.at), tt.dials)
			}
			if !errors.Is(errDo, syscall.ECONNREFUSED) || cliproxyexecutor.IsConnectRefusalSpent(errDo) {
				t.Errorf("error = %v (marked as spent: %t), want the refused connect as it came", errDo, cliproxyexecutor.IsConnectRefusalSpent(errDo))
			}
		})
	}
}

func TestDoClaudeWithConnectRetryPausesThenGivesUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dialer := &refusingDialer{}
		client := &http.Client{Transport: newClaudeCodeRoundTripperForDialer(dialer)}
		_, errPlain := client.Do(connectRetryRequest(t, t.Context(), connectRetryTestURL, nil))
		dialer.at = nil

		resp, errDo := DoClaudeWithConnectRetry(client, connectRetryRequest(t, t.Context(), connectRetryTestURL, nil), &config.Config{})
		if resp != nil || !errors.Is(errDo, syscall.ECONNREFUSED) || !cliproxyexecutor.IsConnectRefusalSpent(errDo) {
			t.Fatalf("result = %v, %v, want the refused connect marked as spent", resp, errDo)
		}
		if errDo.Error() != errPlain.Error() {
			t.Fatalf("error text = %q, want the refused connect's own %q", errDo, errPlain)
		}
		assertConnectWaits(t, dialer.waits(), 500*time.Millisecond, time.Second, 2*time.Second)
	})
}

// One call waits at most the configured time over all its credentials, and a
// credential met after that is still asked once.
func TestDoClaudeWithConnectRetrySharesTheLongestWaitOfACall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tries := 100
		cfg := &config.Config{ConnectTries: &tries}
		ctx := cliproxyexecutor.WithConnectWaitBudget(t.Context())
		started := time.Now()
		for credential := 1; credential <= 5; credential++ {
			dialer := &refusingDialer{}
			client := &http.Client{Transport: newClaudeCodeRoundTripperForDialer(dialer)}
			_, errDo := DoClaudeWithConnectRetry(client, connectRetryRequest(t, ctx, connectRetryTestURL, nil), cfg)
			if !cliproxyexecutor.IsConnectRefusalSpent(errDo) || len(dialer.at) == 0 {
				t.Fatalf("credential %d: %d dials, error %v", credential, len(dialer.at), errDo)
			}
		}
		if waited := time.Since(started); waited > 8*time.Second || waited < 4*time.Second {
			t.Fatalf("the call waited %v over all its credentials, want most of 8s and never more", waited)
		}
	})
}

func TestDoClaudeWithConnectRetryStopsWhenTheClientGivesUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dialer := &refusingDialer{}
		client := &http.Client{Transport: newClaudeCodeRoundTripperForDialer(dialer)}
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		started := time.Now()
		_, errDo := DoClaudeWithConnectRetry(client, connectRetryRequest(t, ctx, connectRetryTestURL, nil), &config.Config{})
		if !errors.Is(errDo, context.DeadlineExceeded) || cliproxyexecutor.IsConnectRefusalSpent(errDo) {
			t.Fatalf("error = %v, want the call's own end", errDo)
		}
		if waited := time.Since(started); waited != 100*time.Millisecond || len(dialer.at) != 1 {
			t.Fatalf("ended after %v and %d dials, want 100ms and 1", waited, len(dialer.at))
		}
	})
}

// Only a refused connect to the model's own address is asked again, and a zero
// in the config is the behaviour from before.
func TestDoClaudeWithConnectRetryLeavesTheRestAlone(t *testing.T) {
	zero := 0
	for _, tt := range []struct {
		name string
		url  string
		cfg  *config.Config
		err  error
	}{
		{name: "switched off", url: connectRetryTestURL, cfg: &config.Config{ConnectTries: &zero}, err: refusedDial()},
		{name: "another upstream refuses", url: "https://gateway.example/v1/messages", cfg: &config.Config{}, err: refusedDial()},
		{name: "reset", url: connectRetryTestURL, cfg: &config.Config{}, err: &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}},
		{name: "connect timed out", url: connectRetryTestURL, cfg: &config.Config{}, err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ETIMEDOUT}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			client := &http.Client{Transport: utlsClientRoundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return nil, tt.err
			})}
			_, errDo := DoClaudeWithConnectRetry(client, connectRetryRequest(t, t.Context(), tt.url, nil), tt.cfg)
			if calls != 1 || !errors.Is(errDo, tt.err) || cliproxyexecutor.IsConnectRefusalSpent(errDo) {
				t.Fatalf("%d sends, error %v, want 1 and the error as it came", calls, errDo)
			}
		})
	}
}

// A credential group's own first-byte timeout starts anew with every send, so the
// pauses between them never count as a slow answer.
func TestDoClaudeWithConnectRetryKeepsPausesOutOfTheFirstByteTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dialer := &refusingDialer{}
		client := withCredentialTimeouts(&http.Client{Transport: newClaudeCodeRoundTripperForDialer(dialer)}, timedCredential("1", ""))
		started := time.Now()
		_, errDo := DoClaudeWithConnectRetry(client, connectRetryRequest(t, t.Context(), connectRetryTestURL, nil), &config.Config{})
		if !cliproxyexecutor.IsConnectRefusalSpent(errDo) || len(dialer.at) != 4 {
			t.Fatalf("%d dials, error %v, want 4 and the refused connect", len(dialer.at), errDo)
		}
		if waited := time.Since(started); waited <= time.Second {
			t.Fatalf("waited %v, the test needs more than the first-byte timeout", waited)
		}
	})
}

// A credential's proxy that refuses the connect is that credential's own fault:
// the request goes on to the next one at once.
func TestDoClaudeWithConnectRetryLeavesARefusingProxyAlone(t *testing.T) {
	listener, errListen := net.Listen("tcp", "127.0.0.1:0")
	if errListen != nil {
		t.Fatal(errListen)
	}
	closed := listener.Addr().String()
	if errClose := listener.Close(); errClose != nil {
		t.Fatal(errClose)
	}
	one := 1
	for _, scheme := range []string{"http", "https", "socks5"} {
		client := &http.Client{Transport: newClaudeCodeRoundTripper(scheme + "://" + closed)}
		_, errDo := DoClaudeWithConnectRetry(client, connectRetryRequest(t, t.Context(), connectRetryTestURL, nil), &config.Config{ConnectPauseMS: &one})
		if !errors.Is(errDo, syscall.ECONNREFUSED) || cliproxyexecutor.IsConnectRefusalSpent(errDo) {
			t.Fatalf("%s proxy: error = %v, want its refused connect as it came", scheme, errDo)
		}
	}
}
