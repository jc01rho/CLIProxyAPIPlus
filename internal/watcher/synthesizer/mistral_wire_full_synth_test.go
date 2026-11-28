package synthesizer

import (
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestSynthesizeFullCarriesMistralWire(t *testing.T) {
	cfg := &config.Config{
		MistralKey: []config.MistralKey{
			{APIKey: "mstrl_full_wire", BaseURL: "http://x/v1", Wire: "Vibe", Priority: 7},
		},
	}
	s := NewConfigSynthesizer()
	out, err := s.Synthesize(&SynthesisContext{Config: cfg, Now: time.Now(), IDGenerator: NewStableIDGenerator()})
	if err != nil {
		t.Fatalf("synthesize: %v", err)
	}
	found := false
	for _, a := range out {
		if a.Attributes["api_key"] == "mstrl_full_wire" {
			found = true
			t.Logf("auth attrs = %v", a.Attributes)
			if a.Attributes["wire"] != "vibe" {
				t.Fatalf("wire attr = %q, want vibe", a.Attributes["wire"])
			}
		}
	}
	if !found {
		t.Fatal("mistral auth not found in synthesize output")
	}
}
