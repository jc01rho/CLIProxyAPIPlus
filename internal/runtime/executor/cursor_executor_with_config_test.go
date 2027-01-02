package executor

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestCursorExecutorWithConfigRebindsConfiguration(t *testing.T) {
	original := &config.Config{}
	updated := &config.Config{}
	exec := NewCursorExecutor(original)
	if got := exec.cfg.Load(); got != original {
		t.Fatalf("initial config = %p, want %p", got, original)
	}
	if got := exec.WithConfig(updated); got != exec {
		t.Fatalf("WithConfig returned %p, want the same executor %p", got, exec)
	}
	if got := exec.cfg.Load(); got != updated {
		t.Fatalf("rebound config = %p, want %p", got, updated)
	}
}
