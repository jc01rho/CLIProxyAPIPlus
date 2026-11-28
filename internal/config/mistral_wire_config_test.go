package config

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func TestMistralWireV8GroupUnmarshal(t *testing.T) {
	data := []byte("api-keys:\n  mistral:\n  - name: mistral-1\n    base-url: http://127.0.0.1:1/v1\n    models:\n    - name: mistral-large-4\n      alias: ''\n    keys:\n    - api-key: mstrl_test_wire\n      wire: vibe\n      priority: 10\n")
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(cfg.MistralKey) != 1 {
		t.Fatalf("MistralKey len = %d", len(cfg.MistralKey))
	}
	if cfg.MistralKey[0].Wire != "vibe" {
		t.Fatalf("Wire = %q, want vibe", cfg.MistralKey[0].Wire)
	}
	if cfg.MistralKey[0].Priority != 10 {
		t.Fatalf("Priority = %d", cfg.MistralKey[0].Priority)
	}
}
