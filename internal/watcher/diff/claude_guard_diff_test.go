package diff

import (
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestBuildConfigChangeDetailsIncludesClaudeGuardLimits(t *testing.T) {
	oldCfg := &config.Config{ClaudeGuard: config.ClaudeGuardConfig{
		Enabled:             true,
		Mode:                config.ClaudeGuardModeObserve,
		QueueTimeoutSeconds: 5,
		Organization:        config.ClaudeGuardLimit{MaxConcurrency: 8},
		APIKey:              config.ClaudeGuardLimit{MaxRequestsPerMinute: 45},
	}}
	newCfg := &config.Config{ClaudeGuard: config.ClaudeGuardConfig{
		Enabled:             true,
		Mode:                config.ClaudeGuardModeEnforce,
		OnExceed:            config.ClaudeGuardOnExceedFallback,
		QueueTimeoutSeconds: 20,
		Organization:        config.ClaudeGuardLimit{MaxConcurrency: 12},
		APIKey:              config.ClaudeGuardLimit{MaxRequestsPerMinute: 60},
	}}
	details := BuildConfigChangeDetails(oldCfg, newCfg)
	var line string
	for _, detail := range details {
		if strings.HasPrefix(detail, "claude-guard:") {
			line = detail
			break
		}
	}
	if line == "" {
		t.Fatalf("details = %v, want a claude-guard entry", details)
	}
	for _, want := range []string{
		"mode observe -> enforce",
		"on-exceed  -> fallback",
		"queue-timeout-seconds 5 -> 20",
		"organization {MaxConcurrency:8 MaxRequestsPerMinute:0 MaxTokensPerMinute:0} -> {MaxConcurrency:12",
		"api-key {MaxConcurrency:0 MaxRequestsPerMinute:45 MaxTokensPerMinute:0} -> {MaxConcurrency:0 MaxRequestsPerMinute:60",
	} {
		if !strings.Contains(line, want) {
			t.Fatalf("claude-guard detail %q missing %q", line, want)
		}
	}
}
