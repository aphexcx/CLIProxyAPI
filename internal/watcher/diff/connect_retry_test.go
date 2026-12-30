package diff

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestBuildConfigChangeDetails_ConnectRetry(t *testing.T) {
	off := 0
	details := BuildConfigChangeDetails(&config.Config{}, &config.Config{ConnectTries: &off})
	expectContains(t, details, "connect-retry: 1 tries, 500ms pause, 8s longest wait -> 0 tries, 0s pause, 0s longest wait")

	tries := config.DefaultConnectTries
	if details = BuildConfigChangeDetails(&config.Config{}, &config.Config{ConnectTries: &tries}); len(details) != 0 {
		t.Fatalf("naming a default is no change, got %v", details)
	}
}
