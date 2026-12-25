package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const claudeGuardV8Doc = "config-version: 8\nserver:\n  port: 8317\nclaude-guard:\n  enabled: true\n  mode: enforce\n  on-exceed: fallback\n  queue-timeout-seconds: 20\n  organization:\n    max-concurrency: 12\n"

// claude-guard is a fork-only root: an unrelated management save must not
// comment it out, because that silently disables the guard.
func TestClaudeGuardSurvivesManagementSave(t *testing.T) {
	if err := ValidateV8Config([]byte(claudeGuardV8Doc)); err != nil {
		t.Fatalf("ValidateV8Config rejected claude-guard: %v", err)
	}
	for name, migrateV8 := range map[string]bool{"v0_api": false, "v8_api": true} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(claudeGuardV8Doc), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfig(path)
			if err != nil {
				t.Fatalf("LoadConfig: %v", err)
			}
			want := cfg.ClaudeGuard
			cfg.RequestLog = !cfg.RequestLog
			if err = SaveConfigPreserveComments(path, cfg, migrateV8); err != nil {
				t.Fatalf("SaveConfigPreserveComments: %v", err)
			}
			saved, err := LoadConfig(path)
			if err != nil {
				t.Fatalf("reload: %v", err)
			}
			if saved.ClaudeGuard != want {
				data, _ := os.ReadFile(path)
				t.Fatalf("claude-guard after save = %+v, want %+v\n%s", saved.ClaudeGuard, want, data)
			}
		})
	}
}

func TestClaudeGuardV8Layout(t *testing.T) {
	out, _, err := NormalizeConfigLayout([]byte("port: 8317\nclaude-guard:\n  enabled: true\n"), true)
	if err != nil {
		t.Fatalf("NormalizeConfigLayout: %v", err)
	}
	if strings.Contains(string(out), "# claude-guard") {
		t.Fatalf("migration commented out claude-guard:\n%s", out)
	}
	var root yaml.Node
	if err = yaml.Unmarshal([]byte("claude-guard:\n  enabled: true\n"), &root); err != nil {
		t.Fatal(err)
	}
	if IsV8ConfigLayout(root.Content[0]) {
		t.Fatal("claude-guard alone must not mark a document as v8")
	}
}
