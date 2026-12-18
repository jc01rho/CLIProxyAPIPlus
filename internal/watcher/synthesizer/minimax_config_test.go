package synthesizer

import (
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestConfigSynthesizerMinimaxBuildsAuthsAndSkipsEmptyKeys(t *testing.T) {
	synth := NewConfigSynthesizer()
	ctx := &SynthesisContext{
		Config: &config.Config{MinimaxKey: []config.MinimaxKey{
			{APIKey: "secret", BaseURL: "https://api.minimaxi.com/anthropic", Headers: map[string]string{"X-Custom": "value"}},
			{APIKey: "   ", BaseURL: "https://ignored.example/anthropic"},
			{APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: "nested-1"}, {APIKey: "nested-2"}}},
		}},
		Now:         time.Now(),
		IDGenerator: NewStableIDGenerator(),
	}
	auths, errSynthesize := synth.Synthesize(ctx)
	if errSynthesize != nil {
		t.Fatalf("Synthesize() error = %v", errSynthesize)
	}
	if len(auths) != 3 {
		t.Fatalf("auth count = %d, want 3", len(auths))
	}
	first := auths[0]
	if first.Provider != "minimax" || first.Attributes["api_key"] != "secret" {
		t.Fatalf("auth = %+v", first)
	}
	if got := first.Attributes["base_url"]; got != "https://api.minimaxi.com/anthropic" {
		t.Fatalf("base_url = %q", got)
	}
	if got := first.Attributes["header:X-Custom"]; got != "value" {
		t.Fatalf("X-Custom = %q", got)
	}
	if auths[1].Attributes["api_key"] != "nested-1" || auths[2].Attributes["api_key"] != "nested-2" {
		t.Fatalf("nested key auths = %+v / %+v", auths[1].Attributes, auths[2].Attributes)
	}
}
