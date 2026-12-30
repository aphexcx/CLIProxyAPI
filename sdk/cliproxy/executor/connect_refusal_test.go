package executor

import (
	"context"
	"testing"
	"time"
)

func TestConnectWaitBudgetIsOnePerCall(t *testing.T) {
	ctx := WithConnectWaitBudget(context.Background())
	nested := WithConnectWaitBudget(context.WithValue(ctx, struct{}{}, "attempt"))
	const limit = 8 * time.Second
	if !SpendConnectWait(ctx, 5*time.Second, limit) || SpendConnectWait(nested, 4*time.Second, limit) {
		t.Fatal("a nested attempt must share the call's budget")
	}
	if !SpendConnectWait(nested, 3*time.Second, limit) || SpendConnectWait(ctx, time.Nanosecond, limit) {
		t.Fatal("a refused wait must not be charged, and a full budget must refuse every wait")
	}
	if other := WithConnectWaitBudget(context.Background()); !SpendConnectWait(other, limit, limit) {
		t.Fatal("another call must have its own budget")
	}
}
