package synthesizer

import (
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestConfigSynthesizerCarriesClaudeGroupSettingsOntoCredentials(t *testing.T) {
	cfg := &config.Config{ClaudeKey: []config.ClaudeKey{
		{APIKey: "central-key", BaseURL: "http://central.test", Group: "central", FirstByteTimeoutSeconds: 150, SilenceTimeoutSeconds: 120, Overflow: true},
		{APIKey: "outside-key", BaseURL: "http://outside.test", Group: "outside-a", Outside: true},
		{APIKey: "legacy-key"},
	}}
	auths, errSynth := NewConfigSynthesizer().Synthesize(&SynthesisContext{Config: cfg, Now: time.Now(), IDGenerator: NewStableIDGenerator()})
	if errSynth != nil {
		t.Fatal(errSynth)
	}
	if len(auths) != 3 {
		t.Fatalf("auths = %d, want 3", len(auths))
	}
	central, outside, legacy := auths[0], auths[1], auths[2]
	if coreauth.CredentialGroup(central) != "central" || !coreauth.IsOverflowCredential(central) || coreauth.IsOutsideCredential(central) {
		t.Fatalf("central attrs = %v", central.Attributes)
	}
	if firstByte, silence := coreauth.CredentialTimeouts(central); firstByte != 150*time.Second || silence != 120*time.Second {
		t.Fatalf("central timeouts = %s, %s", firstByte, silence)
	}
	if coreauth.CredentialGroup(outside) != "outside-a" || !coreauth.IsOutsideCredential(outside) || coreauth.IsOverflowCredential(outside) {
		t.Fatalf("outside attrs = %v", outside.Attributes)
	}
	if coreauth.CredentialGroup(legacy) != "claude-3" || coreauth.IsOverflowCredential(legacy) || coreauth.IsOutsideCredential(legacy) {
		t.Fatalf("legacy attrs = %v", legacy.Attributes)
	}
	if firstByte, silence := coreauth.CredentialTimeouts(legacy); firstByte != 0 || silence != 0 {
		t.Fatalf("an entry without timeouts got %s, %s", firstByte, silence)
	}
}
