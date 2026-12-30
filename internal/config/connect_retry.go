package config

import "time"

// Defaults of the pause after a refused connect. They hold for a config that
// names none of the three settings.
const (
	DefaultConnectTries     = 3
	DefaultConnectPauseMS   = 500
	DefaultConnectWaitMaxMS = 8000
)

// ConnectRetryPolicy says how a refused connect is asked again on the same
// credential. The zero value means not at all.
type ConnectRetryPolicy struct {
	// Tries is the number of further tries on one credential.
	Tries int
	// Pause is the nominal first pause; each next one is twice as long.
	Pause time.Duration
	// WaitMax bounds all pauses of one request together.
	WaitMax time.Duration
}

// EffectiveConnectRetry resolves the three connect settings. An unset one takes
// its default; zero or less in any of them switches the pause off.
func (cfg *Config) EffectiveConnectRetry() ConnectRetryPolicy {
	tries, pauseMS, waitMaxMS := DefaultConnectTries, DefaultConnectPauseMS, DefaultConnectWaitMaxMS
	if cfg != nil {
		tries = intOrDefault(cfg.ConnectTries, tries)
		pauseMS = intOrDefault(cfg.ConnectPauseMS, pauseMS)
		waitMaxMS = intOrDefault(cfg.ConnectWaitMaxMS, waitMaxMS)
	}
	if tries <= 0 || pauseMS <= 0 || waitMaxMS <= 0 {
		return ConnectRetryPolicy{}
	}
	return ConnectRetryPolicy{
		Tries:   tries,
		Pause:   time.Duration(pauseMS) * time.Millisecond,
		WaitMax: time.Duration(waitMaxMS) * time.Millisecond,
	}
}

func intOrDefault(value *int, fallback int) int {
	if value == nil {
		return fallback
	}
	return *value
}
