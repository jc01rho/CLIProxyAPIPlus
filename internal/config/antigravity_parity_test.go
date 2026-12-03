package config_test

import (
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"gopkg.in/yaml.v3"
)

func TestAntigravityOptInSettingsSurviveLoading(t *testing.T) {
	const input = `oauth:
  providers:
    antigravity:
      refresh-mode: lazy
      refresh-lead: 250s
      gzip-request-min-bytes: 0
      preserve-stream-usage-metadata: true
      user-agent-platform: linux/amd64
      strict-hub-envelope: true
      connection-pool:
        share-with-probes: true
`
	cfg, err := config.ParseConfigBytes([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := yaml.Marshal(cfg.CloneForRuntime().Antigravity)
	if err != nil {
		t.Fatal(err)
	}
	for _, setting := range []string{"refresh-mode: lazy", "refresh-lead: 250s", "gzip-request-min-bytes: 0", "preserve-stream-usage-metadata: true", "user-agent-platform: linux/amd64", "strict-hub-envelope: true", "share-with-probes: true"} {
		if !strings.Contains(string(raw), setting) {
			t.Errorf("runtime configuration dropped %q", setting)
		}
	}
}

func TestAntigravityConfigRejectsInvalidSettings(t *testing.T) {
	for _, setting := range []string{"refresh-mode: nope", "refresh-lead: -1s", "gzip-request-min-bytes: -2", "user-agent-platform: linux/nope"} {
		input := "oauth:\n  providers:\n    antigravity:\n      " + setting + "\n"
		if _, err := config.ParseConfigBytes([]byte(input)); err == nil {
			t.Errorf("setting %q was accepted", setting)
		}
	}
}

func TestAntigravityReuseWithinTurnSurvivesLoading(t *testing.T) {
	cfg, err := config.ParseConfigBytes([]byte("oauth:\n  providers:\n    antigravity:\n      connection-pool:\n        reuse-within-turn: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := yaml.Marshal(cfg.CloneForRuntime().Antigravity)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "reuse-within-turn: true") {
		t.Errorf("runtime configuration dropped reuse-within-turn: %s", raw)
	}
}
