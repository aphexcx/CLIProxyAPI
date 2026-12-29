package registry

import (
	"slices"
	"testing"
)

func TestModelRefreshCallbackReleaseRemovesOnlyItsOwn(t *testing.T) {
	refreshCallbackMu.Lock()
	previousCallback, previousPending := refreshCallback, pendingRefreshChanges
	refreshCallback, pendingRefreshChanges = nil, nil
	refreshCallbackMu.Unlock()
	t.Cleanup(func() {
		refreshCallbackMu.Lock()
		refreshCallback, pendingRefreshChanges = previousCallback, previousPending
		refreshCallbackMu.Unlock()
	})

	var first, second, third []string
	releaseFirst := SetModelRefreshCallback(func(providers []string) { first = append(first, providers...) })
	releaseSecond := SetModelRefreshCallback(func(providers []string) { second = append(second, providers...) })

	releaseFirst()
	notifyModelRefresh([]string{"claude"})
	if len(first) != 0 || !slices.Equal(second, []string{"claude"}) {
		t.Fatalf("after the replaced callback's release: first=%v second=%v, want only second notified", first, second)
	}

	releaseSecond()
	notifyModelRefresh([]string{"devin"})
	if !slices.Equal(second, []string{"claude"}) {
		t.Fatalf("a released callback was notified: %v", second)
	}
	// With no callback in place the change waits for the next one.
	SetModelRefreshCallback(func(providers []string) { third = append(third, providers...) })
	if !slices.Equal(third, []string{"devin"}) {
		t.Fatalf("the next callback got %v, want the change it missed", third)
	}
}
