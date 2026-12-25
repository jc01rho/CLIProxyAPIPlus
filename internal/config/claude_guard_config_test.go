package config

import (
	"testing"
)

func TestClaudeGuardConfigParsingAndNormalization(t *testing.T) {
	yamlData := `
claude-guard:
  enabled: true
  mode: " ENFORCE "
  queue-timeout-seconds: 15
  organization:
    max-concurrency: 12
    max-requests-per-minute: 75
    max-tokens-per-minute: 14000000
  api-key:
    max-concurrency: 10
    max-requests-per-minute: -5
    max-tokens-per-minute: 12000000
`
	cfg, err := ParseConfigBytes([]byte(yamlData))
	if err != nil {
		t.Fatalf("ParseConfigBytes: %v", err)
	}
	guard := cfg.ClaudeGuard
	if !guard.Enabled {
		t.Fatal("claude-guard.enabled = false, want true")
	}
	if guard.Mode != ClaudeGuardModeEnforce {
		t.Fatalf("claude-guard.mode = %q, want %q", guard.Mode, ClaudeGuardModeEnforce)
	}
	if guard.QueueTimeoutSeconds != 15 {
		t.Fatalf("queue-timeout-seconds = %d, want 15", guard.QueueTimeoutSeconds)
	}
	if guard.Organization.MaxConcurrency != 12 || guard.Organization.MaxRequestsPerMinute != 75 || guard.Organization.MaxTokensPerMinute != 14000000 {
		t.Fatalf("organization limits = %+v", guard.Organization)
	}
	if guard.APIKey.MaxRequestsPerMinute != 0 {
		t.Fatalf("negative api-key max-requests-per-minute = %d, want 0", guard.APIKey.MaxRequestsPerMinute)
	}
	if guard.APIKey.MaxTokensPerMinute != 12000000 {
		t.Fatalf("api-key max-tokens-per-minute = %d, want 12000000", guard.APIKey.MaxTokensPerMinute)
	}
}

func TestClaudeGuardConfigModeDefaultsToObserve(t *testing.T) {
	cfg := &Config{}
	cfg.NormalizeClaudeGuardConfig()
	if cfg.ClaudeGuard.Mode != ClaudeGuardModeObserve {
		t.Fatalf("empty mode normalized to %q, want %q", cfg.ClaudeGuard.Mode, ClaudeGuardModeObserve)
	}
	cfg.ClaudeGuard.QueueTimeoutSeconds = -3
	cfg.ClaudeGuard.Organization = ClaudeGuardLimit{MaxConcurrency: -1, MaxRequestsPerMinute: -2, MaxTokensPerMinute: -3}
	cfg.NormalizeClaudeGuardConfig()
	if cfg.ClaudeGuard.QueueTimeoutSeconds != 0 {
		t.Fatalf("queue-timeout-seconds = %d, want 0", cfg.ClaudeGuard.QueueTimeoutSeconds)
	}
	if cfg.ClaudeGuard.Organization != (ClaudeGuardLimit{}) {
		t.Fatalf("negative organization limits = %+v, want zero", cfg.ClaudeGuard.Organization)
	}
}

func TestClaudeGuardConfigOnExceed(t *testing.T) {
	for input, want := range map[string]string{"": ClaudeGuardOnExceedReject, " FALLBACK ": ClaudeGuardOnExceedFallback, "reject": ClaudeGuardOnExceedReject} {
		cfg := &Config{ClaudeGuard: ClaudeGuardConfig{OnExceed: input}}
		cfg.NormalizeClaudeGuardConfig()
		if cfg.ClaudeGuard.OnExceed != want {
			t.Fatalf("on-exceed %q normalized to %q, want %q", input, cfg.ClaudeGuard.OnExceed, want)
		}
	}
	if _, err := ParseConfigBytes([]byte("claude-guard:\n  on-exceed: fallbak\n")); err == nil {
		t.Fatal("ParseConfigBytes accepted unknown claude-guard.on-exceed, want validation error")
	}
}

func TestClaudeGuardConfigRejectsUnknownMode(t *testing.T) {
	yamlData := `
claude-guard:
  enabled: true
  mode: enforcee
`
	if _, err := ParseConfigBytes([]byte(yamlData)); err == nil {
		t.Fatal("ParseConfigBytes accepted unknown claude-guard.mode, want validation error")
	}
}
