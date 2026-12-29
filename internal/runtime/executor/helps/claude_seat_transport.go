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
	"github.com/router-for-me/CLIProxyAPI/v8/internal/httpwire"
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
// connection broke before the call was out whole. A call that is out whole is never
// sent again: the model may have begun to work on it.
type claudeSeatRoundTripper struct {
	pool         *http.Transport
	drainTimeout time.Duration
}

func newClaudeSeatRoundTripper(pool *http.Transport) *claudeSeatRoundTripper {
	return &claudeSeatRoundTripper{pool: pool, drainTimeout: claudeSeatDrainTimeout}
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
	if errSend != nil && req.Context().Err() == nil && watch.brokeBeforeWhole(errSend) {
		if again := rewoundRequest(ctx, req); again != nil {
			LogWithRequestID(ctx).Infof("claude seat: the kept connection broke before the call was out whole (%v), sending the call once more on a new one", errSend)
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

// keptConnWatch follows one send, to tell a kept connection that broke before the
// call was out whole from every other failure.
type keptConnWatch struct {
	mu       sync.Mutex
	conn     net.Conn
	reused   bool
	answered bool
	written  bool // net/http is done with the request, its last bytes perhaps still in its buffer
}

func (w *keptConnWatch) trace(ctx context.Context) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		// net/http itself goes on to another connection when nothing was written
		// yet, so the last connection is the one that counts.
		GotConn: func(info httptrace.GotConnInfo) {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.conn, w.reused, w.answered, w.written = info.Conn, info.Reused, false, false
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.written = info.Err == nil
		},
		GotFirstResponseByte: func() {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.answered = true
		},
	})
}

// brokeBeforeWhole reports whether errSend is the end of a reused connection that
// brought no byte of an answer and did not take the whole call. net/http returns a
// closed connection's error only when its write loop has ended, so what went out is
// settled by then.
func (w *keptConnWatch) brokeBeforeWhole(errSend error) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	whole := w.written && !httpwire.WriteFailed(w.conn)
	return w.reused && !w.answered && !whole && isClosedConnError(errSend)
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
