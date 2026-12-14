package helps

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// withCredentialTimeouts bounds every upstream answer sent with a credential
// whose group sets timeouts: the first byte of the answer must arrive within
// the first-byte timeout of the send, and once it has, no read may wait longer
// than the silence timeout. A cut attempt fails with
// *cliproxyexecutor.UpstreamTimeoutError. These are the credential's own
// limits on its upstream, not the caller's: the caller's context is untouched,
// so the conductor goes on to the next credential. A credential without
// timeouts gets the client back unchanged.
func withCredentialTimeouts(client *http.Client, auth *cliproxyauth.Auth) *http.Client {
	firstByte, silence := cliproxyauth.CredentialTimeouts(auth)
	if client == nil || (firstByte <= 0 && silence <= 0) {
		return client
	}
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	clone := *client
	clone.Transport = &credentialTimeoutRoundTripper{base: base, firstByte: firstByte, silence: silence}
	return &clone
}

type credentialTimeoutRoundTripper struct {
	base      http.RoundTripper
	firstByte time.Duration
	silence   time.Duration
}

func (rt *credentialTimeoutRoundTripper) CloseIdleConnections() {
	if closer, ok := rt.base.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func (rt *credentialTimeoutRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(req.Context())
	watch := &answerWatch{cancel: cancel, firstByte: rt.firstByte, silence: rt.silence}
	watch.startFirstByte()
	resp, errRoundTrip := rt.base.RoundTrip(req.WithContext(ctx))
	if errRoundTrip != nil {
		watch.stop()
		timeout := watch.timeout()
		cancel(nil)
		if timeout != nil {
			return nil, timeout
		}
		return nil, errRoundTrip
	}
	if resp == nil || resp.Body == nil {
		watch.stop()
		cancel(nil)
		return resp, nil
	}
	resp.Body = &watchedBody{body: resp.Body, watch: watch}
	return resp, nil
}

// answerWatch holds one attempt's timers. Only time spent waiting inside a
// read counts as silence, so a slow reader downstream never cuts an upstream
// that is answering.
type answerWatch struct {
	mu        sync.Mutex
	cancel    context.CancelCauseFunc
	firstByte time.Duration
	silence   time.Duration
	timer     *time.Timer
	// begun is set once the first byte of the answer has arrived.
	begun bool
	// fired holds the timeout that cut the attempt, once one has.
	fired *cliproxyexecutor.UpstreamTimeoutError
	done  bool
}

var errAnswerTimedOut = errors.New("upstream answer timed out")

func (w *answerWatch) startFirstByte() {
	if w.firstByte <= 0 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.timer = time.AfterFunc(w.firstByte, func() { w.expire(true, w.firstByte) })
}

func (w *answerWatch) expire(firstByte bool, limit time.Duration) {
	w.mu.Lock()
	if w.done || w.fired != nil {
		w.mu.Unlock()
		return
	}
	w.fired = &cliproxyexecutor.UpstreamTimeoutError{FirstByte: firstByte, Limit: limit}
	w.mu.Unlock()
	w.cancel(errAnswerTimedOut)
}

// beforeRead arms the silence timer for a read once the answer has begun;
// until then the first-byte timer, started at the send, keeps running.
func (w *answerWatch) beforeRead() {
	if w.silence <= 0 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.begun || w.done || w.fired != nil {
		return
	}
	w.timer = time.AfterFunc(w.silence, func() { w.expire(false, w.silence) })
}

// afterRead disarms the silence timer, and ends the first-byte bound once a
// byte has arrived.
func (w *answerWatch) afterRead(gotBytes bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.begun {
		if w.timer != nil {
			w.timer.Stop()
			w.timer = nil
		}
		return
	}
	if gotBytes {
		w.begun = true
		if w.timer != nil {
			w.timer.Stop()
			w.timer = nil
		}
	}
}

func (w *answerWatch) timeout() *cliproxyexecutor.UpstreamTimeoutError {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.fired
}

func (w *answerWatch) stop() {
	w.mu.Lock()
	w.done = true
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	w.mu.Unlock()
}

type watchedBody struct {
	body  io.ReadCloser
	watch *answerWatch
}

func (b *watchedBody) Read(p []byte) (int, error) {
	if timeout := b.watch.timeout(); timeout != nil {
		return 0, timeout
	}
	b.watch.beforeRead()
	n, errRead := b.body.Read(p)
	b.watch.afterRead(n > 0)
	if errRead != nil && !errors.Is(errRead, io.EOF) {
		if timeout := b.watch.timeout(); timeout != nil {
			return n, timeout
		}
	}
	return n, errRead
}

func (b *watchedBody) Close() error {
	b.watch.stop()
	errClose := b.body.Close()
	b.watch.cancel(nil)
	return errClose
}
