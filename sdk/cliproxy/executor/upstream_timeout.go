package executor

import (
	"errors"
	"fmt"
	"net/http"
	"time"
)

// UpstreamTimeoutError ends an upstream attempt that a credential group's own
// timeout cut short: no first byte of the answer in time, or silence after the
// answer began. It answers 504 so the conductor counts it against the
// credential, as it would an upstream 504: the request moves to the next
// credential and this one cools down. Its text names neither the upstream's
// address nor anything the upstream sent.
type UpstreamTimeoutError struct {
	// FirstByte is true when no byte of the answer arrived in time, false when
	// an answer that had begun went silent.
	FirstByte bool
	// Limit is the timeout that ran out.
	Limit time.Duration
}

func (e *UpstreamTimeoutError) Error() string {
	if e == nil {
		return "upstream timed out"
	}
	if e.FirstByte {
		return fmt.Sprintf("upstream sent no first byte within %s", e.Limit)
	}
	return fmt.Sprintf("upstream went silent for %s mid-answer", e.Limit)
}

// StatusCode reports the gateway timeout the attempt is treated as.
func (e *UpstreamTimeoutError) StatusCode() int { return http.StatusGatewayTimeout }

// AsUpstreamTimeoutError finds an UpstreamTimeoutError in err's chain.
func AsUpstreamTimeoutError(err error) (*UpstreamTimeoutError, bool) {
	var timeout *UpstreamTimeoutError
	if errors.As(err, &timeout) && timeout != nil {
		return timeout, true
	}
	return nil, false
}
