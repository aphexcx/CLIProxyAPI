package helps

import (
	"context"
	gotls "crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

const (
	seatStreamHead = "event: message_start\ndata: {\"type\":\"message_start\"}\n\n"
	seatStreamTail = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	seatStream     = seatStreamHead + seatStreamTail

	// seatFailSafe only bounds how long a broken implementation may hang; it
	// never orders events in a passing run.
	seatFailSafe = 10 * time.Second
)

// largeSeatCall does not fit in net/http's write buffer, as most calls of a seat do
// not: it goes out in several writes.
var largeSeatCall = strings.Repeat("large ", 4<<10)

func claudeOAuthSeat(id string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID:       id,
		Provider: "claude",
		Metadata: map[string]any{"type": "claude", "access_token": "sk-ant-oat-made-up-" + id, "refresh_token": "made-up-" + id},
	}
}

func seatPoolConfig(pool *config.ProxyConnectionPoolConfig) *config.Config {
	cfg := testConfig()
	cfg.Claude.OAuthConnectionPool = pool
	return cfg
}

func anthropicRoundTripperFor(t *testing.T, cfg *config.Config, auth *cliproxyauth.Auth) http.RoundTripper {
	t.Helper()
	client := NewUtlsHTTPClient(context.Background(), cfg, auth, 0)
	fallback, ok := client.Transport.(*fallbackRoundTripper)
	if !ok {
		t.Fatalf("client transport = %T, want *fallbackRoundTripper", client.Transport)
	}
	return fallback.anthropicRoundTripper()
}

func seatPoolFor(t *testing.T, cfg *config.Config, auth *cliproxyauth.Auth) *http.Transport {
	t.Helper()
	seat, ok := anthropicRoundTripperFor(t, cfg, auth).(*claudeSeatRoundTripper)
	if !ok {
		t.Fatalf("anthropic transport = %T, want *claudeSeatRoundTripper", anthropicRoundTripperFor(t, cfg, auth))
	}
	return seat.pool
}

func TestClaudeSeatKeepsConnectionsByDefault(t *testing.T) {
	ResetProxyTransports()
	t.Cleanup(ResetProxyTransports)

	first := seatPoolFor(t, testConfig(), claudeOAuthSeat("seat-a"))
	if first.IdleConnTimeout != 60*time.Second || first.MaxIdleConnsPerHost != 8 || first.MaxIdleConns != 8 {
		t.Fatalf("seat pool = idle %s, %d per host, %d in all; want 1m0s, 8, 8", first.IdleConnTimeout, first.MaxIdleConnsPerHost, first.MaxIdleConns)
	}
	if first.DisableKeepAlives {
		t.Fatal("a seat's pool must not send Connection: close")
	}
	if again := seatPoolFor(t, testConfig(), claudeOAuthSeat("seat-a")); again != first {
		t.Fatal("the next call of a seat did not get the seat's own pool")
	}
	if other := seatPoolFor(t, testConfig(), claudeOAuthSeat("seat-b")); other == first {
		t.Fatal("two seats share one pool")
	}

	four := 4
	custom := seatPoolFor(t, seatPoolConfig(&config.ProxyConnectionPoolConfig{IdleConnTimeout: "90s", MaxIdleConnsPerHost: &four}), claudeOAuthSeat("seat-a"))
	if custom.IdleConnTimeout != 90*time.Second || custom.MaxIdleConnsPerHost != 4 {
		t.Fatalf("configured seat pool = idle %s, %d per host; want 1m30s, 4", custom.IdleConnTimeout, custom.MaxIdleConnsPerHost)
	}
	unreadable := seatPoolFor(t, seatPoolConfig(&config.ProxyConnectionPoolConfig{IdleConnTimeout: "sixty"}), claudeOAuthSeat("seat-a"))
	if unreadable.IdleConnTimeout != 60*time.Second {
		t.Fatalf("an unreadable idle-conn-timeout gave %s, want the seat default 1m0s", unreadable.IdleConnTimeout)
	}
}

// With the pool off, and for every credential that is no Claude OAuth seat, the
// request goes out on the shared short-lived transport, exactly as before.
func TestClaudeSeatPoolOffIsTheSharedTransport(t *testing.T) {
	ResetProxyTransports()
	t.Cleanup(ResetProxyTransports)

	shared := anthropicRoundTripperFor(t, testConfig(), &cliproxyauth.Auth{ID: "plain"})
	zero, off := 0, false
	apiKey := &cliproxyauth.Auth{ID: "key", Provider: "claude", Attributes: map[string]string{cliproxyauth.AttributeAPIKey: "sk-ant-api03-made-up"}}
	otherProvider := claudeOAuthSeat("other")
	otherProvider.Provider = "kimi"

	stale := testConfig()
	publisher := RegisterProxyPoolPublisher()
	t.Cleanup(func() { RetireProxyPoolPublisher(publisher) })
	AdvanceProxyPoolGeneration(publisher, stale)
	AdvanceProxyPoolGeneration(publisher, testConfig())

	for name, tc := range map[string]struct {
		cfg  *config.Config
		auth *cliproxyauth.Auth
	}{
		"idle time zero":            {seatPoolConfig(&config.ProxyConnectionPoolConfig{IdleConnTimeout: "0"}), claudeOAuthSeat("s")},
		"idle connections zero":     {seatPoolConfig(&config.ProxyConnectionPoolConfig{MaxIdleConnsPerHost: &zero}), claudeOAuthSeat("s")},
		"enabled false":             {seatPoolConfig(&config.ProxyConnectionPoolConfig{Enabled: &off}), claudeOAuthSeat("s")},
		"retired config generation": {stale, claudeOAuthSeat("s")},
		"api key":                   {testConfig(), apiKey},
		"another provider":          {testConfig(), otherProvider},
		"no credential":             {testConfig(), nil},
	} {
		if got := anthropicRoundTripperFor(t, tc.cfg, tc.auth); got != shared {
			t.Errorf("%s: transport = %T, want the shared short-lived transport", name, got)
		}
	}
}

// A credential that carries its own connection-pool block keeps that block's
// behavior: the seat default does not reach it.
func TestClaudeSeatOwnPoolBlockWins(t *testing.T) {
	ResetProxyTransports()
	t.Cleanup(ResetProxyTransports)
	seat := claudeOAuthSeat("own-block")
	seat.ProxyConnectionPool = poolBlock()
	own, ok := anthropicRoundTripperFor(t, testConfig(), seat).(*http.Transport)
	if !ok || own.IdleConnTimeout != proxyPoolDefaultIdleConnTimeout {
		t.Fatalf("transport = %T, want the block's own pool", anthropicRoundTripperFor(t, testConfig(), seat))
	}
	off := false
	seat.ProxyConnectionPool = &cliproxyauth.ProxyConnectionPoolOverride{Enabled: &off}
	if got := anthropicRoundTripperFor(t, testConfig(), seat); got != anthropicRoundTripperFor(t, testConfig(), nil) {
		t.Fatalf("transport = %T, want the shared transport for a seat that opted out", got)
	}
}

// seatUpstream is a TLS stand-in for api.anthropic.com. It counts the dials and
// the requests that came in whole, and tells when a connection was given back or
// closed.
type seatUpstream struct {
	t       *testing.T
	rt      *claudeSeatRoundTripper
	settled chan string

	mu     sync.Mutex
	dials  int
	bodies []string
	reused []bool
	conns  []*seatConn
}

// newSeatUpstream serves every request with answer, which gets the number of the
// request, counted from 1.
func newSeatUpstream(t *testing.T, answer func(n int, w http.ResponseWriter, r *http.Request)) *seatUpstream {
	t.Helper()
	certificate := newResumptionTestCertificate(t)
	roots := x509.NewCertPool()
	roots.AddCert(certificate.Leaf)

	u := &seatUpstream{t: t, settled: make(chan string, 16)}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errBody := io.ReadAll(r.Body)
		if errBody != nil {
			return // cut off on the way: no model can work on it
		}
		u.mu.Lock()
		u.bodies = append(u.bodies, string(body))
		n := len(u.bodies)
		u.mu.Unlock()
		answer(n, w, r)
	}))
	server.TLS = &gotls.Config{Certificates: []gotls.Certificate{certificate}, MinVersion: gotls.VersionTLS13, NextProtos: []string{"http/1.1"}}
	server.StartTLS()
	t.Cleanup(server.Close)

	address := server.Listener.Addr().String()
	transport := newClaudeCodeRoundTripperForDialerAndRoots(contextDialerFunc(func(ctx context.Context, network, _ string) (net.Conn, error) {
		u.mu.Lock()
		u.dials++
		u.mu.Unlock()
		var d net.Dialer
		conn, errDial := d.DialContext(ctx, network, address)
		if errDial != nil {
			return nil, errDial
		}
		kept := &seatConn{Conn: conn, closed: func() { u.settled <- "closed" }}
		u.mu.Lock()
		u.conns = append(u.conns, kept)
		u.mu.Unlock()
		return kept, nil
	}), roots)
	transport.IdleConnTimeout = claudeSeatIdleConnTimeout
	transport.MaxIdleConnsPerHost = claudeSeatMaxIdleConns
	t.Cleanup(transport.CloseIdleConnections)
	u.rt = newClaudeSeatRoundTripper(transport)
	return u
}

type seatConn struct {
	net.Conn
	once   sync.Once
	closed func()

	mu   sync.Mutex
	cut  bool
	left int    // writes that still go through once cut
	onto func() // called by the first write that does not
}

func (c *seatConn) Close() error {
	c.once.Do(c.closed)
	return c.Conn.Close()
}

func (c *seatConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.cut {
		return c.Conn.Write(p)
	}
	if c.left > 0 {
		c.left--
		return c.Conn.Write(p)
	}
	if c.onto != nil {
		c.onto()
		c.onto = nil
	}
	return 0, &net.OpError{Op: "write", Net: "tcp", Err: os.NewSyscallError("write", syscall.EPIPE)}
}

// cutAfter breaks every connection open now once it has written so many times
// more. The call that goes out on it next is not out whole.
func (u *seatUpstream) cutAfter(writes int, onto func()) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, c := range u.conns {
		c.mu.Lock()
		c.cut, c.left, c.onto = true, writes, onto
		c.mu.Unlock()
	}
}

func (u *seatUpstream) send(ctx context.Context, body string) (*http.Response, error) {
	u.t.Helper()
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			u.mu.Lock()
			u.reused = append(u.reused, info.Reused)
			u.mu.Unlock()
		},
		PutIdleConn: func(err error) {
			if err == nil {
				u.settled <- "kept"
			}
		},
	})
	req, errReq := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.anthropic.com/v1/messages?beta=true", strings.NewReader(body))
	if errReq != nil {
		u.t.Fatal(errReq)
	}
	return u.rt.RoundTrip(req)
}

// stream sends one call, reads up to the last event as the stream loop does, and
// closes the body without reading on.
func (u *seatUpstream) stream(ctx context.Context, body string) {
	u.t.Helper()
	resp, errSend := u.send(ctx, body)
	if errSend != nil {
		u.t.Fatalf("call %q: %v", body, errSend)
	}
	got := make([]byte, len(seatStream))
	if _, errRead := io.ReadFull(resp.Body, got); errRead != nil || string(got) != seatStream {
		u.t.Fatalf("call %q: read %q, %v", body, got, errRead)
	}
	if errClose := resp.Body.Close(); errClose != nil {
		u.t.Fatalf("call %q: close: %v", body, errClose)
	}
}

func (u *seatUpstream) wantSettled(want string) {
	u.t.Helper()
	select {
	case got := <-u.settled:
		if got != want {
			u.t.Fatalf("connection was %s, want %s", got, want)
		}
	case <-time.After(seatFailSafe):
		u.t.Fatalf("connection was neither kept nor closed, want %s", want)
	}
}

func (u *seatUpstream) wantCounts(dials int, bodies ...string) {
	u.t.Helper()
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.dials != dials || strings.Join(u.bodies, "|") != strings.Join(bodies, "|") {
		u.t.Fatalf("dials = %d, requests = %.12q (reused %v); want %d, %.12q", u.dials, u.bodies, u.reused, dials, bodies)
	}
}

func writeSeatStream(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = io.WriteString(w, seatStream)
	w.(http.Flusher).Flush()
}

// awaitHangUp holds the answer open until the client's side ends the connection. It
// then aborts: a handler that returns would end the answer properly, and the client
// could still read that end before its own close.
func awaitHangUp(r *http.Request) {
	<-r.Context().Done()
	panic(http.ErrAbortHandler)
}

func hangUp(w http.ResponseWriter) {
	conn, _, errHijack := w.(http.Hijacker).Hijack()
	if errHijack == nil {
		_ = conn.Close()
	}
}

// The client is let go before the rest of the answer is read, and it may cancel
// at once: the end of the answer arrives only after both, and the connection is
// still kept for the next call.
func TestClaudeSeatStreamedAnswerKeepsItsConnection(t *testing.T) {
	letGo := make(chan struct{}, 2)
	u := newSeatUpstream(t, func(_ int, w http.ResponseWriter, r *http.Request) {
		writeSeatStream(w)
		select {
		case <-letGo:
		case <-r.Context().Done():
		}
	})
	for _, body := range []string{"one", "two"} {
		ctx, cancel := context.WithCancel(context.Background())
		u.stream(ctx, body)
		cancel()
		letGo <- struct{}{}
		u.wantSettled("kept")
	}
	u.wantCounts(1, "one", "two")
}

func TestClaudeSeatAnswerReadToItsEndKeepsItsConnection(t *testing.T) {
	u := newSeatUpstream(t, func(_ int, w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"ok":true}`) })
	for _, body := range []string{"one", "two"} {
		resp, errSend := u.send(context.Background(), body)
		if errSend != nil {
			t.Fatal(errSend)
		}
		if _, errRead := io.ReadAll(resp.Body); errRead != nil {
			t.Fatal(errRead)
		}
		if errClose := resp.Body.Close(); errClose != nil {
			t.Fatal(errClose)
		}
		u.wantSettled("kept")
	}
	u.wantCounts(1, "one", "two")
}

// Reading on after the last event is bounded in time and in bytes, and Close
// never waits for it.
func TestClaudeSeatReadingOnIsBounded(t *testing.T) {
	t.Run("time", func(t *testing.T) {
		u := newSeatUpstream(t, func(_ int, w http.ResponseWriter, r *http.Request) {
			writeSeatStream(w)
			awaitHangUp(r)
		})
		u.rt.drainTimeout = 20 * time.Millisecond
		u.stream(context.Background(), "one")
		u.wantSettled("closed")
	})
	t.Run("bytes", func(t *testing.T) {
		u := newSeatUpstream(t, func(_ int, w http.ResponseWriter, r *http.Request) {
			writeSeatStream(w)
			_, _ = w.Write(make([]byte, claudeSeatDrainBytes+1))
			w.(http.Flusher).Flush()
			awaitHangUp(r)
		})
		u.rt.drainTimeout = seatFailSafe
		u.stream(context.Background(), "one")
		u.wantSettled("closed")
	})
}

// A client that went away before the answer ended ends the call upstream too:
// nothing is read on for it.
func TestClaudeSeatCancelledAnswerIsClosedAtOnce(t *testing.T) {
	u := newSeatUpstream(t, func(_ int, w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, seatStreamHead)
		w.(http.Flusher).Flush()
		awaitHangUp(r)
	})
	u.rt.drainTimeout = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	resp, errSend := u.send(ctx, "one")
	if errSend != nil {
		t.Fatal(errSend)
	}
	cancel()
	if _, errRead := io.ReadAll(resp.Body); !errors.Is(errRead, context.Canceled) {
		t.Fatalf("read after cancel = %v, want context.Canceled", errRead)
	}
	if errClose := resp.Body.Close(); errClose != nil {
		t.Fatal(errClose)
	}
	u.wantSettled("closed")
}

// Close while a read still waits must end that read, not wait behind it.
func TestClaudeSeatCloseEndsAWaitingRead(t *testing.T) {
	u := newSeatUpstream(t, func(_ int, w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, seatStreamHead)
		w.(http.Flusher).Flush()
		awaitHangUp(r)
	})
	u.rt.drainTimeout = time.Hour
	resp, errSend := u.send(context.Background(), "one")
	if errSend != nil {
		t.Fatal(errSend)
	}
	if _, errRead := io.ReadFull(resp.Body, make([]byte, len(seatStreamHead))); errRead != nil {
		t.Fatal(errRead)
	}
	body := resp.Body.(*claudeSeatBody)
	ended := make(chan error, 1)
	go func() {
		_, errRead := body.Read(make([]byte, 1))
		ended <- errRead
	}()
	for body.reading.TryLock() {
		body.reading.Unlock()
		time.Sleep(time.Millisecond)
	}
	if errClose := body.Close(); errClose != nil {
		t.Fatal(errClose)
	}
	select {
	case errRead := <-ended:
		if errRead == nil {
			t.Fatal("the waiting read ended without an error")
		}
	case <-time.After(seatFailSafe):
		t.Fatal("the waiting read did not end")
	}
	u.wantSettled("closed")
}

// The far side takes a whole call off a kept connection, starts to work on it and
// closes the connection at once, with no byte of an answer. The call has left and
// may be paid for: it leaves once, and the caller gets the error.
func TestClaudeSeatWholeCallLeavesOnce(t *testing.T) {
	for name, body := range map[string]string{"small": "two", "large": largeSeatCall} {
		t.Run(name, func(t *testing.T) {
			var begun atomic.Int32
			u := newSeatUpstream(t, func(n int, w http.ResponseWriter, _ *http.Request) {
				if n == 1 {
					writeSeatStream(w)
					return
				}
				begun.Add(1)
				hangUp(w)
			})
			u.stream(context.Background(), "one")
			u.wantSettled("kept")
			if resp, errSend := u.send(context.Background(), body); errSend == nil {
				_ = resp.Body.Close()
				t.Error("want the error of the closed connection")
			}
			if got := begun.Load(); got != 1 {
				t.Errorf("the far side began to work on the call %d times, want once", got)
			}
			u.wantCounts(1, "one", body)
		})
	}
}

// A kept connection that breaks before the call is out whole has given the far side
// nothing to work on: the call is sent once more, whole, on a new connection.
func TestClaudeSeatCallNotOutWholeIsSentOnceMore(t *testing.T) {
	for name, tc := range map[string]struct {
		body   string
		writes int
	}{
		// net/http calls a small call written while it is still in its buffer.
		"small, nothing out":      {"two", 0},
		"small, only its headers": {"two", 1},
		"large, nothing out":      {largeSeatCall, 0},
		"large, only its headers": {largeSeatCall, 1},
		"large, some of its body": {largeSeatCall, 2},
	} {
		t.Run(name, func(t *testing.T) {
			u := newSeatUpstream(t, func(_ int, w http.ResponseWriter, _ *http.Request) { writeSeatStream(w) })
			u.stream(context.Background(), "one")
			u.wantSettled("kept")
			u.cutAfter(tc.writes, nil)
			u.stream(context.Background(), tc.body)
			u.wantSettled("closed")
			u.wantSettled("kept")
			u.wantCounts(2, "one", tc.body)
		})
	}
}

// When one of a seat's idle connections is dead, the others as a rule are too. The
// second send must not be handed the next dead one.
func TestClaudeSeatWithSeveralDeadConnectionsDialsAnew(t *testing.T) {
	var early sync.WaitGroup
	early.Add(2)
	u := newSeatUpstream(t, func(n int, w http.ResponseWriter, _ *http.Request) {
		if n <= 2 {
			early.Done()
			early.Wait() // two calls under way at once need two connections
		}
		writeSeatStream(w)
	})
	var calls sync.WaitGroup
	for range 2 {
		calls.Go(func() { u.stream(context.Background(), "early") })
	}
	calls.Wait()
	u.wantSettled("kept")
	u.wantSettled("kept")
	u.cutAfter(0, nil)
	u.stream(context.Background(), "late")
	u.wantCounts(3, "early", "early", "late")
}

// Every condition of the second send by itself.
func TestKeptConnWatchBrokeBeforeWhole(t *testing.T) {
	closedIdle := errors.New("http: server closed idle connection")
	reset := &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNRESET)}
	brokenPipe := fmt.Errorf("net/http: HTTP/1.x transport connection broken: %w", &net.OpError{Op: "write", Net: "tcp", Err: os.NewSyscallError("write", syscall.EPIPE)})
	for name, tc := range map[string]struct {
		watch *keptConnWatch
		err   error
		want  bool
	}{
		"closed idle connection":            {&keptConnWatch{reused: true}, closedIdle, true},
		"end of file":                       {&keptConnWatch{reused: true}, fmt.Errorf("read: %w", io.EOF), true},
		"reset":                             {&keptConnWatch{reused: true}, reset, true},
		"broken pipe":                       {&keptConnWatch{reused: true}, brokenPipe, true},
		"new connection":                    {&keptConnWatch{}, io.EOF, false},
		"answer had begun":                  {&keptConnWatch{reused: true, answered: true}, io.EOF, false},
		"the request was out whole":         {&keptConnWatch{reused: true, written: true}, io.EOF, false},
		"out whole on a closed connection":  {&keptConnWatch{reused: true, written: true}, closedIdle, false},
		"the network gave up on the peer":   {&keptConnWatch{reused: true}, syscall.ETIMEDOUT, false},
		"a limit of the caller ran out":     {&keptConnWatch{reused: true}, context.DeadlineExceeded, false},
		"an answer that is no HTTP message": {&keptConnWatch{reused: true}, errors.New("malformed HTTP response"), false},
	} {
		if got := tc.watch.brokeBeforeWhole(tc.err); got != tc.want {
			t.Errorf("%s: brokeBeforeWhole = %t, want %t", name, got, tc.want)
		}
	}
}

func TestClaudeSeatUnreadableIdleTimeWarnsOnce(t *testing.T) {
	ResetProxyTransports()
	t.Cleanup(ResetProxyTransports)
	hook := logtest.NewGlobal()
	t.Cleanup(func() { log.StandardLogger().ReplaceHooks(make(log.LevelHooks)) })
	cfg := seatPoolConfig(&config.ProxyConnectionPoolConfig{IdleConnTimeout: "sixty"})
	for range 3 {
		if idle := seatPoolFor(t, cfg, claudeOAuthSeat("s")).IdleConnTimeout; idle != claudeSeatIdleConnTimeout {
			t.Fatalf("idle time = %s, want %s", idle, claudeSeatIdleConnTimeout)
		}
	}
	var warnings []string
	for _, entry := range hook.AllEntries() {
		if entry.Level == log.WarnLevel {
			warnings = append(warnings, entry.Message)
		}
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], `"sixty", using 1m0s`) {
		t.Fatalf("warnings = %q, want one that names the value and the seat default", warnings)
	}
}

func TestClaudeSeatIsNotAskedAgain(t *testing.T) {
	t.Run("when the second send fails too", func(t *testing.T) {
		u := newSeatUpstream(t, func(n int, w http.ResponseWriter, _ *http.Request) {
			if n > 1 {
				hangUp(w)
				return
			}
			writeSeatStream(w)
		})
		u.stream(context.Background(), "one")
		u.wantSettled("kept")
		u.cutAfter(0, nil)
		if _, errSend := u.send(context.Background(), "two"); errSend == nil {
			t.Fatal("want the second send's error")
		}
		u.wantCounts(2, "one", "two")
	})
	t.Run("on a new connection", func(t *testing.T) {
		u := newSeatUpstream(t, func(_ int, w http.ResponseWriter, _ *http.Request) { hangUp(w) })
		if _, errSend := u.send(context.Background(), "one"); errSend == nil {
			t.Fatal("want an error")
		}
		u.wantCounts(1, "one")
	})
	t.Run("once the answer began", func(t *testing.T) {
		u := newSeatUpstream(t, func(n int, w http.ResponseWriter, _ *http.Request) {
			if n == 2 {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, seatStreamHead)
				w.(http.Flusher).Flush()
				hangUp(w)
				return
			}
			writeSeatStream(w)
		})
		u.stream(context.Background(), "one")
		u.wantSettled("kept")
		resp, errSend := u.send(context.Background(), "two")
		if errSend != nil {
			t.Fatal(errSend)
		}
		if _, errRead := io.ReadAll(resp.Body); !errors.Is(errRead, io.ErrUnexpectedEOF) {
			t.Fatalf("read of a cut stream = %v, want unexpected EOF", errRead)
		}
		_ = resp.Body.Close()
		u.wantCounts(1, "one", "two")
	})
	t.Run("for a client that went away", func(t *testing.T) {
		u := newSeatUpstream(t, func(_ int, w http.ResponseWriter, _ *http.Request) { writeSeatStream(w) })
		u.stream(context.Background(), "one")
		u.wantSettled("kept")
		caller := &leavingContext{Context: context.Background()}
		u.cutAfter(0, func() { caller.left.Store(true) })
		if _, errSend := u.send(caller, "two"); errSend == nil {
			t.Fatal("want an error")
		}
		u.wantCounts(1, "one")
	})
}

// leavingContext is a caller's context in the moment after its cancel: Err tells of
// it, and nothing that waits on Done has heard yet.
type leavingContext struct {
	context.Context
	left atomic.Bool
}

func (c *leavingContext) Err() error {
	if c.left.Load() {
		return context.Canceled
	}
	return nil
}

// Where the seat's second send and the pause after a refused connect still meet: the
// kept connection breaks with the call half out, the connect of the second send is
// refused, and the pause asks again. The call then comes in whole, and once.
func TestClaudeSeatCutOffCallGoesOutWholeOnceAfterARefusedConnect(t *testing.T) {
	u := newSeatUpstream(t, func(_ int, w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "answered") })
	var refused atomic.Bool
	dial := u.rt.pool.DialTLSContext
	read := func(resp *http.Response, errSend error) {
		t.Helper()
		if errSend != nil {
			t.Fatal(errSend)
		}
		if _, errRead := io.ReadAll(resp.Body); errRead != nil {
			t.Fatal(errRead)
		}
		if errClose := resp.Body.Close(); errClose != nil {
			t.Fatal(errClose)
		}
	}
	read(u.send(t.Context(), "one"))
	u.wantSettled("kept")

	u.cutAfter(1, nil)
	u.rt.pool.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if !refused.Swap(true) {
			return nil, refusedDial()
		}
		return dial(ctx, network, addr)
	}
	pauseMS := 1
	read(DoClaudeWithConnectRetry(&http.Client{Transport: u.rt}, connectRetryRequest(t, t.Context(), connectRetryTestURL, []byte(largeSeatCall)), &config.Config{ConnectPauseMS: &pauseMS}))
	if !refused.Load() {
		t.Fatal("no connect was refused, the test needs one")
	}
	u.wantCounts(2, "one", largeSeatCall)
}
