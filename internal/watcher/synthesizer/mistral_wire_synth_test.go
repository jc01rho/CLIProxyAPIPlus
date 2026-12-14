package synthesizer

import (
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestSynthesizeMistralKeysCarriesWire(t *testing.T) {
	cfg := &config.Config{
		MistralKey: []config.MistralKey{
			{APIKey: "mstrl_wire_test", BaseURL: "http://x/v1", Wire: "vibe", Priority: 10},
		},
	}
	ctx := &SynthesisContext{
		Config:      cfg,
		Now:         time.Now(),
		IDGenerator: NewStableIDGenerator(),
	}
	s := &ConfigSynthesizer{}
	out := s.synthesizeMistralKeys(ctx)
	if len(out) != 1 {
		t.Fatalf("out len = %d", len(out))
	}
	a := out[0].Auth
	if a.Attributes["wire"] != "vibe" {
		t.Fatalf("attrs wire = %q, attrs=%v", a.Attributes["wire"], a.Attributes)
	}
	if a.Attributes["priority"] != "10" {
		t.Fatalf("priority = %q", a.Attributes["priority"])
	}
}
