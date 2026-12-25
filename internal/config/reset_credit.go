package config

import (
	"strings"
	"time"
)

// Reset-credit auto-use timing defaults.
const (
	DefaultResetCreditBeforeExpiry = 30 * time.Minute
	// MinResetCreditBeforeExpiry keeps room for more than one attempt before expiry.
	MinResetCreditBeforeExpiry = 5 * time.Minute
)

// ResetCreditAutoUseConfig spends OAuth usage-limit reset credits that are about
// to expire. Spending a credit cannot be undone, so both providers default to off.
type ResetCreditAutoUseConfig struct {
	// Claude enables auto-use of Claude reset grants.
	Claude bool `yaml:"claude" json:"claude"`
	// Codex enables auto-use of Codex rate-limit reset credits.
	Codex bool `yaml:"codex" json:"codex"`
	// BeforeExpiry is how long before expiry a credit is spent (Go duration).
	// Empty or invalid means 30m; values under 5m are raised to 5m.
	BeforeExpiry string `yaml:"before-expiry,omitempty" json:"before-expiry,omitempty"`
}

// Window returns the effective BeforeExpiry duration.
func (c ResetCreditAutoUseConfig) Window() time.Duration {
	d, err := time.ParseDuration(strings.TrimSpace(c.BeforeExpiry))
	if err != nil || d <= 0 {
		return DefaultResetCreditBeforeExpiry
	}
	return max(d, MinResetCreditBeforeExpiry)
}

// PollInterval is how often credential status is read: three times per window,
// capped at ten minutes so upstream usage endpoints are not hammered.
func (c ResetCreditAutoUseConfig) PollInterval() time.Duration {
	return min(c.Window()/3, 10*time.Minute)
}
