package helps

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// A Claude OAuth seat keeps its connections to api.anthropic.com between calls,
// in a pool of that seat alone. The pool is on by default;
// claude.oauth-connection-pool changes its two numbers or switches it off.
const (
	// claudeSeatIdleConnTimeout is the only protection against a network that
	// drops an idle connection without a word (upstream issue 7357: from 300s on,
	// not at 180s): the hub closes the connection itself long before that.
	claudeSeatIdleConnTimeout = 60 * time.Second

	// claudeSeatMaxIdleConns is how many idle connections one seat keeps. A seat
	// has many calls under way at once, so this number, and not the idle time,
	// decides how many calls find a kept connection.
	claudeSeatMaxIdleConns = 8

	// claudeSeatDrainBytes and claudeSeatDrainTimeout bound how far a closed
	// answer is read on so that its connection can be kept.
	claudeSeatDrainBytes   = 64 << 10
	claudeSeatDrainTimeout = 3 * time.Second

	// claudeSeatResendWindow is how soon after the whole request went out a kept
	// connection must fail for the call to be sent once more. A connection that
	// was dead already fails within a round trip; one that fails later may have
	// carried a call the model has begun to work on.
	claudeSeatResendWindow = 2 * time.Second
)

// claudeSeatPoolSettings returns the pool of a Claude OAuth seat. An empty or
// unreadable idle time stays as it is: pooledTransport puts the seat's default in
// its place, and warns once. It reports false when the pool is switched off, when
// the credential is no Claude OAuth seat, and when it carries a connection-pool
// block of its own.
func claudeSeatPoolSettings(cfg *config.Config, auth *cliproxyauth.Auth) (config.ProxyConnectionPoolConfig, bool) {
	if auth == nil || auth.ProxyConnectionPool != nil || auth.AuthKind() != cliproxyauth.AuthKindOAuth ||
		!strings.EqualFold(strings.TrimSpace(auth.Provider), "claude") {
		return config.ProxyConnectionPoolConfig{}, false
	}
	idle, maxIdle := "", claudeSeatMaxIdleConns
	if cfg != nil && cfg.Claude.OAuthConnectionPool != nil {
		pool := cfg.Claude.OAuthConnectionPool
		if pool.Enabled != nil && !*pool.Enabled {
			return config.ProxyConnectionPoolConfig{}, false
		}
		idle = strings.TrimSpace(pool.IdleConnTimeout)
		if pool.MaxIdleConnsPerHost != nil {
			maxIdle = *pool.MaxIdleConnsPerHost
		}
	}
	if parsed, errParse := time.ParseDuration(idle); (errParse == nil && parsed <= 0) || maxIdle <= 0 {
		return config.ProxyConnectionPoolConfig{}, false
	}
	return config.ProxyConnectionPoolConfig{IdleConnTimeout: idle, MaxIdleConnsPerHost: &maxIdle}, true
}

// claudeSeatRoundTripper sends a seat's calls over the seat's pool. It gives the
// connection of a finished answer back to the pool although the caller stops
// reading at the last event, and it sends a call once more when the kept
// connection it went out on turns out to be dead.
type claudeSeatRoundTripper struct {
	pool         *http.Transport
	drainTimeout time.Duration
	resendWindow time.Duration
}

func newClaudeSeatRoundTripper(pool *http.Transport) *claudeSeatRoundTripper {
	return &claudeSeatRoundTripper{pool: pool, drainTimeout: claudeSeatDrainTimeout, resendWindow: claudeSeatResendWindow}
}

// NewClaudeSeatRoundTripper returns the round tripper a pooled Claude OAuth seat
// sends its calls with, over pool.
func NewClaudeSeatRoundTripper(pool *http.Transport) http.RoundTripper {
	return newClaudeSeatRoundTripper(pool)
}

func (rt *claudeSeatRoundTripper) CloseIdleConnections() { rt.pool.CloseIdleConnections() }

func (rt *claudeSeatRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	// The caller cancels its context as soon as it has the last event. Reading the
	// answer to its end has to outlive that, and nothing else does.
	ctx, detach, release := NewDetachableContext(req.Context())
	watch := &keptConnWatch{}
	resp, errSend := rt.pool.RoundTrip(req.WithContext(watch.trace(ctx)))
	// The caller's own context is asked: its cancel reaches ctx a moment later.
	if errSend != nil && req.Context().Err() == nil && watch.wasDead(errSend, rt.resendWindow) {
		if again := rewoundRequest(ctx, req); again != nil {
			LogWithRequestID(ctx).Infof("claude seat: the kept connection was closed by the far side (%v), sending the call once more on a new one", errSend)
			// The seat's other idle connections are as old: let them go too, so
			// that this try dials.
			rt.pool.CloseIdleConnections()
			resp, errSend = rt.pool.RoundTrip(again)
		}
	}
	if errSend != nil {
		release()
		return nil, errSend
	}
	resp.Body = &claudeSeatBody{body: resp.Body, detach: detach, release: release, drainTimeout: rt.drainTimeout}
	return resp, nil
}

// rewoundRequest returns req with its body from the start, or nil when the body
// cannot be sent a second time.
func rewoundRequest(ctx context.Context, req *http.Request) *http.Request {
	again := req.Clone(ctx)
	if req.Body == nil || req.Body == http.NoBody {
		return again
	}
	if req.GetBody == nil {
		return nil
	}
	body, errBody := req.GetBody()
	if errBody != nil {
		return nil
	}
	again.Body = body
	return again
}

// keptConnWatch follows one send, to tell a kept connection that was dead before
// the call from every other failure.
type keptConnWatch struct {
	mu       sync.Mutex
	reused   bool
	answered bool
	// sentAt is when the whole request was written; zero until then.
	sentAt time.Time
}

func (w *keptConnWatch) trace(ctx context.Context) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		// net/http itself goes on to another connection when nothing was written
		// yet, so the last connection is the one that counts.
		GotConn: func(info httptrace.GotConnInfo) {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.reused, w.answered, w.sentAt = info.Reused, false, time.Time{}
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			w.mu.Lock()
			defer w.mu.Unlock()
			if info.Err == nil {
				w.sentAt = time.Now()
			}
		},
		GotFirstResponseByte: func() {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.answered = true
		},
	})
}

// wasDead reports whether errSend is the end of a reused connection that brought
// no byte of an answer, and came before the whole request was out or within window
// of it. A far side that is only slow never matches: it closes nothing.
func (w *keptConnWatch) wasDead(errSend error, window time.Duration) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.reused || w.answered || !isClosedConnError(errSend) {
		return false
	}
	return w.sentAt.IsZero() || time.Since(w.sentAt) <= window
}

func isClosedConnError(err error) bool {
	for _, closed := range []error{io.EOF, syscall.ECONNRESET, syscall.EPIPE, syscall.ECONNABORTED, net.ErrClosed} {
		if errors.Is(err, closed) {
			return true
		}
	}
	// net/http keeps this error unexported.
	return strings.Contains(err.Error(), "server closed idle connection")
}

// claudeSeatBody is the answer to a seat's call. The stream loop closes it at the
// last event, with the end of the answer still unread, and net/http throws away a
// connection closed like that. So Close lets the caller go and reads the little
// that is left in the background, bounded in bytes and in time.
type claudeSeatBody struct {
	body         io.ReadCloser
	detach       func() bool
	release      func()
	drainTimeout time.Duration

	reading sync.Mutex // held while a Read runs
	ended   bool       // a Read has returned an error, io.EOF included
	closed  atomic.Bool
}

func (b *claudeSeatBody) Read(p []byte) (int, error) {
	b.reading.Lock()
	defer b.reading.Unlock()
	if b.closed.Load() {
		return 0, http.ErrBodyReadAfterClose
	}
	n, errRead := b.body.Read(p)
	if errRead != nil {
		b.ended = true
	}
	return n, errRead
}

func (b *claudeSeatBody) Close() error {
	if b.closed.Swap(true) {
		return nil
	}
	// A Read that still waits is ended by the close below; it cannot be shared.
	if b.reading.TryLock() {
		ended := b.ended
		b.reading.Unlock()
		// detach is false for a caller that went away: its call ends here.
		if !ended && b.detach() {
			go b.drain()
			return nil
		}
	}
	defer b.release()
	return b.body.Close()
}

func (b *claudeSeatBody) drain() {
	defer b.release()
	// Releasing the request's context is what ends a read that waits too long.
	timer := time.AfterFunc(b.drainTimeout, b.release)
	defer timer.Stop()
	_, _ = io.Copy(io.Discard, io.LimitReader(b.body, claudeSeatDrainBytes))
	if errClose := b.body.Close(); errClose != nil {
		log.Debugf("claude seat: close drained answer: %v", errClose)
	}
}
