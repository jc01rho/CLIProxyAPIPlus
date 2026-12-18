package config

import (
	"strings"
	"testing"
)

func TestSanitizeMinimaxKeysRejectsEmptyAPIKey(t *testing.T) {
	cfg := &Config{MinimaxKey: []MinimaxKey{{BaseURL: "https://api.minimaxi.com/anthropic"}}}
	err := cfg.SanitizeMinimaxKeys()
	if err == nil || !strings.Contains(err.Error(), "minimax-api-key[0].api-key is required") {
		t.Fatalf("SanitizeMinimaxKeys() error = %v, want required api-key error", err)
	}
}

func TestSanitizeMinimaxKeysNormalizesEntry(t *testing.T) {
	cfg := &Config{MinimaxKey: []MinimaxKey{{
		APIKey:  "  secret  ",
		BaseURL: " https://api.minimaxi.com/anthropic ",
		Models:  []MinimaxModel{{Name: " MiniMax-M3 ", Alias: " m3 "}},
	}}}
	if err := cfg.SanitizeMinimaxKeys(); err != nil {
		t.Fatalf("SanitizeMinimaxKeys() error = %v", err)
	}
	entry := cfg.MinimaxKey[0]
	if entry.APIKey != "secret" || entry.BaseURL != "https://api.minimaxi.com/anthropic" {
		t.Fatalf("sanitized entry = %+v", entry)
	}
	if entry.Models[0].Name != "MiniMax-M3" || entry.Models[0].Alias != "m3" {
		t.Fatalf("sanitized model = %+v", entry.Models[0])
	}
}

func TestSanitizeMinimaxKeysFoldsLegacyKeyIntoEntries(t *testing.T) {
	cfg := &Config{MinimaxKey: []MinimaxKey{{
		APIKey:        "legacy",
		APIKeyEntries: []OpenAICompatibilityAPIKey{{APIKey: "nested"}},
	}}}
	if err := cfg.SanitizeMinimaxKeys(); err != nil {
		t.Fatalf("SanitizeMinimaxKeys() error = %v", err)
	}
	entry := cfg.MinimaxKey[0]
	if entry.APIKey != "" || len(entry.APIKeyEntries) != 2 || entry.APIKeyEntries[0].APIKey != "legacy" {
		t.Fatalf("legacy key was not folded into api-key-entries: %+v", entry)
	}
}
