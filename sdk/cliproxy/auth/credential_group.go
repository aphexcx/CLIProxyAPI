package auth

import (
	"strconv"
	"strings"
	"time"
)

// Credential attributes written by the config synthesizer for an API-key
// group's settings, read per request without a config lookup.
const (
	// CredentialGroupAttribute names the configured group of an API-key credential.
	CredentialGroupAttribute = "group"
	// FirstByteTimeoutAttribute holds the group's first-byte timeout in seconds.
	FirstByteTimeoutAttribute = "first_byte_timeout_seconds"
	// SilenceTimeoutAttribute holds the group's silence timeout in seconds.
	SilenceTimeoutAttribute = "silence_timeout_seconds"
	// OverflowAttribute is "true" on a group used only when nothing else can serve.
	OverflowAttribute = "overflow"
	// OutsideAttribute is "true" on an endpoint whose failures are answered with a fixed body.
	OutsideAttribute = "outside"
)

// CredentialGroup names the group a credential belongs to, the name client-key
// policies, caps and the usage meter use. A configured API-key group keeps its
// own name; OAuth credentials of a provider form "<provider>-oauth", and API
// keys of a provider without group names form "<provider>-api-key".
func CredentialGroup(auth *Auth) string {
	if auth == nil {
		return ""
	}
	if group := strings.TrimSpace(auth.Attributes[CredentialGroupAttribute]); group != "" {
		return group
	}
	provider := strings.ToLower(strings.TrimSpace(auth.Provider))
	if provider == "" {
		provider = "unknown"
	}
	if auth.AuthKind() == AuthKindAPIKey {
		return provider + "-api-key"
	}
	return provider + "-oauth"
}

// IsOverflowCredential reports whether the credential's group is marked overflow.
func IsOverflowCredential(auth *Auth) bool {
	return auth != nil && strings.EqualFold(strings.TrimSpace(auth.Attributes[OverflowAttribute]), "true")
}

// IsOutsideCredential reports whether the credential's group is marked outside.
func IsOutsideCredential(auth *Auth) bool {
	return auth != nil && strings.EqualFold(strings.TrimSpace(auth.Attributes[OutsideAttribute]), "true")
}

// CredentialTimeouts returns the credential group's first-byte and silence
// timeouts; zero means no bound.
func CredentialTimeouts(auth *Auth) (firstByte, silence time.Duration) {
	if auth == nil {
		return 0, 0
	}
	return secondsAttribute(auth, FirstByteTimeoutAttribute), secondsAttribute(auth, SilenceTimeoutAttribute)
}

func secondsAttribute(auth *Auth, key string) time.Duration {
	seconds, errParse := strconv.Atoi(strings.TrimSpace(auth.Attributes[key]))
	if errParse != nil || seconds <= 0 {
		return 0
	}
	return time.Duration(seconds) * time.Second
}
