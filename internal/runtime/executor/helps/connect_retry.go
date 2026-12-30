package helps

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"syscall"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/httptransport"
)

// DoClaudeWithConnectRetry sends req. When the connect to Anthropic's own address
// is refused, nothing has been sent and the refusal says nothing about the
// credential, so it pauses and asks again on the same one instead of moving the
// conversation to another. Every other failure, and a refusal by any other
// upstream or by the credential's proxy, is returned as it came.
//
// It pauses above the client, so a pause never counts against a credential
// group's own first-byte timeout.
func DoClaudeWithConnectRetry(client httptransport.Doer, req *http.Request, cfg *config.Config) (*http.Response, error) {
	resp, errDo := httptransport.Do(client, req)
	policy := cfg.EffectiveConnectRetry()
	if policy.Tries <= 0 || !IsAnthropicUpstreamURL(req.URL) {
		return resp, errDo
	}
	ctx := cliproxyexecutor.WithConnectWaitBudget(req.Context())
	for try, pause := 1, policy.Pause; upstreamRefusedConnect(errDo); try, pause = try+1, pause*2 {
		// Between half and one and a half of the pause, so that requests refused
		// together do not come back together.
		wait := pause/2 + rand.N(pause+1)
		if try > policy.Tries || !cliproxyexecutor.SpendConnectWait(ctx, wait, policy.WaitMax) {
			return nil, cliproxyexecutor.NewConnectRefusalSpentError(errDo)
		}
		LogWithRequestID(ctx).Warnf("upstream connect refused: asking again on the same credential in %s (further try %d of %d)", wait.Round(time.Millisecond), try, policy.Tries)
		if errWait := waitConnectPause(ctx, wait); errWait != nil {
			return nil, errWait
		}
		if req.GetBody != nil {
			body, errBody := req.GetBody()
			if errBody != nil {
				return nil, fmt.Errorf("rewind request body after a refused connect: %w", errBody)
			}
			req.Body = body
		}
		resp, errDo = httptransport.Do(client, req)
	}
	return resp, errDo
}

// upstreamRefusedConnect reports whether err is a connect that the upstream's own
// address refused. Through a proxy the outermost operation names the proxy's part
// ("proxyconnect", "socks connect"): the proxy itself refused, or a SOCKS proxy
// reports in words that its own connect was refused. Neither is asked again here.
func upstreamRefusedConnect(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial" && errors.Is(op, syscall.ECONNREFUSED)
}

func waitConnectPause(ctx context.Context, wait time.Duration) error {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
