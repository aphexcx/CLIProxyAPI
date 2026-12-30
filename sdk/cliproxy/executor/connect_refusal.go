package executor

import (
	"context"
	"errors"
	"sync"
	"time"
)

// connectRefusalSpentError marks a refused connect whose further tries on the
// same credential are used up. It changes neither the text nor the chain of the
// error it holds, so every other rule still sees the refused connect itself.
type connectRefusalSpentError struct{ cause error }

func (e *connectRefusalSpentError) Error() string { return e.cause.Error() }
func (e *connectRefusalSpentError) Unwrap() error { return e.cause }

// NewConnectRefusalSpentError marks err, a refused connect, as asked again on
// its credential as often as one request may.
func NewConnectRefusalSpentError(err error) error {
	if err == nil {
		return nil
	}
	return &connectRefusalSpentError{cause: err}
}

// IsConnectRefusalSpent reports whether err carries that mark.
func IsConnectRefusalSpent(err error) bool {
	var spent *connectRefusalSpentError
	return errors.As(err, &spent)
}

type connectWaitBudgetContextKey struct{}

type connectWaitBudget struct {
	mu    sync.Mutex
	spent time.Duration
}

// WithConnectWaitBudget binds one budget for pauses after refused connects to a
// request, shared by all its credentials and rounds. A budget already bound is
// kept.
func WithConnectWaitBudget(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, bound := ctx.Value(connectWaitBudgetContextKey{}).(*connectWaitBudget); bound {
		return ctx
	}
	return context.WithValue(ctx, connectWaitBudgetContextKey{}, &connectWaitBudget{})
}

// SpendConnectWait charges wait to the request's budget and reports true, or
// charges nothing and reports false when wait would take it past limit or the
// request has no budget. A wait is never shortened to fit: requests refused
// together would all come back together at the end of their budgets.
func SpendConnectWait(ctx context.Context, wait, limit time.Duration) bool {
	budget, bound := ctx.Value(connectWaitBudgetContextKey{}).(*connectWaitBudget)
	if !bound {
		return false
	}
	budget.mu.Lock()
	defer budget.mu.Unlock()
	if budget.spent+wait > limit {
		return false
	}
	budget.spent += wait
	return true
}
