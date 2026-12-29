package auth

import (
	"context"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// maxFurtherCredentialsAfterRefusedConnect is how many further credentials a
// request may try once its tries on one are spent on a refused connect. The
// refusal is the line's and not the credential's, so a walk over all of them
// would ask the same line many more times. The bound counts credentials of every
// kind: after the third refused one an overflow group is not asked either.
const maxFurtherCredentialsAfterRefusedConnect = 2

type connectRefusalWalkContextKey struct{}

// connectRefusalWalk counts, over all rounds of one execution, the credentials
// whose tries were spent on a refused connect. Attempts of one execution run one
// after the other.
type connectRefusalWalk struct{ credentials int }

// withConnectRefusalWalk starts the count for one execution. The budget for the
// pauses belongs to the whole request and is kept when a caller already bound it.
func withConnectRefusalWalk(ctx context.Context) context.Context {
	return context.WithValue(cliproxyexecutor.WithConnectWaitBudget(ctx), connectRefusalWalkContextKey{}, &connectRefusalWalk{})
}

// noteConnectRefusal counts the credential that ended with err, if a refused
// connect spent its tries. Any other failure leaves the walk as it is.
func noteConnectRefusal(ctx context.Context, err error) {
	if walk, ok := ctx.Value(connectRefusalWalkContextKey{}).(*connectRefusalWalk); ok && cliproxyexecutor.IsConnectRefusalSpent(err) {
		walk.credentials++
	}
}

// connectRefusalEndsWalk reports whether the request may try no further credential.
func connectRefusalEndsWalk(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	walk, ok := ctx.Value(connectRefusalWalkContextKey{}).(*connectRefusalWalk)
	return ok && walk.credentials > maxFurtherCredentialsAfterRefusedConnect
}
