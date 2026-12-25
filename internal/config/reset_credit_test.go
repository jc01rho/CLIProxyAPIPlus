package config

import (
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// reset-credit-auto-use is a fork-only root: v8 writes must accept it and a v8
// migration must keep it live instead of commenting it out as unknown.
func TestResetCreditAutoUseSurvivesV8Layout(t *testing.T) {
	doc := "config-version: 8\nserver:\n  port: 8317\nreset-credit-auto-use:\n  claude: true\n  before-expiry: 1h\n"
	if err := ValidateV8Config([]byte(doc)); err != nil {
		t.Fatalf("ValidateV8Config rejected reset-credit-auto-use: %v", err)
	}
	if err := ValidateV8Config([]byte(doc + "  bogus: 1\n")); err == nil {
		t.Fatal("ValidateV8Config accepted an unknown reset-credit-auto-use field")
	}

	out, _, err := NormalizeConfigLayout([]byte("port: 8317\nreset-credit-auto-use:\n  codex: true\n"), true)
	if err != nil {
		t.Fatalf("NormalizeConfigLayout: %v", err)
	}
	var migrated struct {
		AutoUse ResetCreditAutoUseConfig `yaml:"reset-credit-auto-use"`
	}
	if errUnmarshal := yaml.Unmarshal(out, &migrated); errUnmarshal != nil {
		t.Fatalf("unmarshal migrated: %v", errUnmarshal)
	}
	if !migrated.AutoUse.Codex || migrated.AutoUse.Claude {
		t.Fatalf("migrated reset-credit-auto-use = %+v", migrated.AutoUse)
	}
}

func TestResetCreditAutoUseWindow(t *testing.T) {
	cases := map[string]time.Duration{
		"":     30 * time.Minute,
		"junk": 30 * time.Minute,
		"-1h":  30 * time.Minute,
		"1m":   5 * time.Minute,
		"90m":  90 * time.Minute,
	}
	for raw, want := range cases {
		if got := (ResetCreditAutoUseConfig{BeforeExpiry: raw}).Window(); got != want {
			t.Errorf("Window(%q) = %s, want %s", raw, got, want)
		}
	}
	if got := (ResetCreditAutoUseConfig{BeforeExpiry: "3h"}).PollInterval(); got != 10*time.Minute {
		t.Errorf("PollInterval(3h) = %s", got)
	}
}
