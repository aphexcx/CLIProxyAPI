package config

import "strings"

// APIKeyPolicy is the optional rule set for one client key
// (access.api-key-policies.<key>).
type APIKeyPolicy struct {
	// Label names the key in usage reads and logs, for example the id of the
	// machine that holds it. The key itself is never shown there.
	Label string `yaml:"label,omitempty" json:"label,omitempty"`

	// AllowedGroups lists the credential groups the key may use. Empty or
	// omitted allows every group. A Claude API-key group is named by its
	// api-keys.claude[].name; API keys of every other provider form
	// "<provider>-api-key" whatever their group's name, and OAuth credentials
	// form "<provider>-oauth" (for example "claude-oauth").
	AllowedGroups []string `yaml:"allowed-groups,omitempty" json:"allowed-groups,omitempty"`

	// MonthlyCaps limits the key's use of a group per UTC calendar month,
	// keyed by group name. A group without an entry has no cap.
	MonthlyCaps map[string]MonthlyCap `yaml:"monthly-caps,omitempty" json:"monthly-caps,omitempty"`
}

// MonthlyCap is a client key's monthly allowance on one credential group.
// Any limit that is reached stops the key on that group until the month
// turns; the hub then answers 429 "monthly cap reached" if no other group
// can serve. Zero leaves a limit unset.
type MonthlyCap struct {
	// USD caps the cost the upstream itself reported for the key's calls.
	// The hub holds no prices: calls whose upstream reports no cost add 0.
	USD float64 `yaml:"usd,omitempty" json:"usd,omitempty"`

	// Tokens caps each model's tokens separately (input, output, cache-read
	// and cache-write tokens all count).
	Tokens int64 `yaml:"tokens,omitempty" json:"tokens,omitempty"`

	// ModelTokens sets a model's token cap in place of Tokens.
	ModelTokens map[string]int64 `yaml:"model-tokens,omitempty" json:"model-tokens,omitempty"`
}

// TokenCapFor returns the token cap that applies to model, 0 when none does.
func (c MonthlyCap) TokenCapFor(model string) int64 {
	model = strings.ToLower(strings.TrimSpace(model))
	for name, limit := range c.ModelTokens {
		if strings.ToLower(strings.TrimSpace(name)) == model && limit > 0 {
			return limit
		}
	}
	if c.Tokens > 0 {
		return c.Tokens
	}
	return 0
}

// Set reports whether the cap limits anything.
func (c MonthlyCap) Set() bool {
	if c.USD > 0 || c.Tokens > 0 {
		return true
	}
	for _, limit := range c.ModelTokens {
		if limit > 0 {
			return true
		}
	}
	return false
}

// APIKeyPolicyFor returns the policy of a client key, if it has one.
func (c *SDKConfig) APIKeyPolicyFor(key string) (APIKeyPolicy, bool) {
	if c == nil || key == "" || len(c.APIKeyPolicies) == 0 {
		return APIKeyPolicy{}, false
	}
	policy, ok := c.APIKeyPolicies[key]
	return policy, ok
}

// AllowsGroup reports whether the policy lets its key use group.
func (p APIKeyPolicy) AllowsGroup(group string) bool {
	if len(p.AllowedGroups) == 0 {
		return true
	}
	for _, allowed := range p.AllowedGroups {
		if strings.EqualFold(strings.TrimSpace(allowed), group) {
			return true
		}
	}
	return false
}

// CapFor returns the key's cap on group, if one is set.
func (p APIKeyPolicy) CapFor(group string) (MonthlyCap, bool) {
	for name, limit := range p.MonthlyCaps {
		if strings.EqualFold(strings.TrimSpace(name), group) && limit.Set() {
			return limit, true
		}
	}
	return MonthlyCap{}, false
}
