package config

import (
	"strings"
	"testing"
)

func TestSanitizeMinimaxKeysKeepsRepeatedAliasesInOneGroup(t *testing.T) {
	cases := map[string][]MinimaxModel{
		"same alias":                   {{Name: "MiniMax-M3", Alias: "m"}, {Name: "MiniMax-M4", Alias: "m"}},
		"alias differing only by case": {{Name: "MiniMax-M3", Alias: "m"}, {Name: "MiniMax-M4", Alias: "M"}},
		"alias equal to other name":    {{Name: "MiniMax-M3"}, {Name: "MiniMax-M4", Alias: "minimax-m3"}},
	}
	for name, models := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := &Config{MinimaxKey: []MinimaxKey{{APIKey: "k", Models: models}}}
			if err := cfg.SanitizeMinimaxKeys(); err != nil {
				t.Fatalf("SanitizeMinimaxKeys() error = %v", err)
			}
			if got := len(cfg.MinimaxKey[0].Models); got != len(models) {
				t.Fatalf("models kept = %d, want %d", got, len(models))
			}
		})
	}
}

func TestSanitizeMinimaxKeysAllowsSameAliasInDifferentGroups(t *testing.T) {
	models := []MinimaxModel{{Name: "MiniMax-M3", Alias: "m"}}
	cfg := &Config{MinimaxKey: []MinimaxKey{
		{APIKey: "k1", Models: models},
		{APIKey: "k2", Models: models},
	}}
	if err := cfg.SanitizeMinimaxKeys(); err != nil {
		t.Fatalf("SanitizeMinimaxKeys() error = %v", err)
	}
}

func TestFoldMinimaxLegacyAPIKeyCarriesWeight(t *testing.T) {
	weight := 5
	entry := MinimaxKey{APIKey: "legacy", Weight: &weight, APIKeyEntries: []OpenAICompatibilityAPIKey{{APIKey: "nested"}}}

	FoldMinimaxLegacyAPIKey(&entry)

	if entry.APIKey != "" || entry.Weight != nil || len(entry.APIKeyEntries) != 2 {
		t.Fatalf("folded entry = %+v", entry)
	}
	folded := entry.APIKeyEntries[0]
	if folded.APIKey != "legacy" || folded.Weight == nil || *folded.Weight != 5 {
		t.Fatalf("folded credential lost its weight: %+v", folded)
	}
}

func TestValidateCredentialWeightsChecksMinimaxTopLevelWeight(t *testing.T) {
	tooLarge := MaxCredentialWeight + 1
	cfg := &Config{MinimaxKey: []MinimaxKey{{APIKey: "k", Weight: &tooLarge}}}

	err := cfg.ValidateCredentialWeights()

	if err == nil || !strings.Contains(err.Error(), "minimax-api-key[0].weight") {
		t.Fatalf("ValidateCredentialWeights() error = %v", err)
	}
}

func TestSanitizeMinimaxKeysRejectsGroupLevelWeight(t *testing.T) {
	weight := 2
	cfg := &Config{MinimaxKey: []MinimaxKey{{Weight: &weight, APIKeyEntries: []OpenAICompatibilityAPIKey{{APIKey: "nested"}}}}}

	err := cfg.SanitizeMinimaxKeys()

	if err == nil || !strings.Contains(err.Error(), "weight is only valid on a single api-key") {
		t.Fatalf("SanitizeMinimaxKeys() error = %v", err)
	}
}

func TestSanitizeMinimaxKeysFoldsSingleKeyWeightIntoGroup(t *testing.T) {
	weight := 2
	cfg := &Config{MinimaxKey: []MinimaxKey{{APIKey: "legacy", Weight: &weight, APIKeyEntries: []OpenAICompatibilityAPIKey{{APIKey: "nested"}}}}}

	if err := cfg.SanitizeMinimaxKeys(); err != nil {
		t.Fatalf("SanitizeMinimaxKeys() error = %v", err)
	}
	entry := cfg.MinimaxKey[0]
	if entry.Weight != nil || entry.APIKeyEntries[0].APIKey != "legacy" || entry.APIKeyEntries[0].Weight == nil || *entry.APIKeyEntries[0].Weight != 2 {
		t.Fatalf("folded entry = %+v", entry)
	}
}
