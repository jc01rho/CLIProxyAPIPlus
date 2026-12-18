package synthesizer

import (
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func synthesizeMinimaxForTest(t *testing.T, entries []config.MinimaxKey) []*coreauth.Auth {
	t.Helper()
	auths, errSynthesize := NewConfigSynthesizer().Synthesize(&SynthesisContext{
		Config:      &config.Config{MinimaxKey: entries},
		Now:         time.Now(),
		IDGenerator: NewStableIDGenerator(),
	})
	if errSynthesize != nil {
		t.Fatalf("Synthesize() error = %v", errSynthesize)
	}
	return auths
}

func TestSynthesizeMinimaxSingleKeyCarriesWeight(t *testing.T) {
	weight := 4
	auths := synthesizeMinimaxForTest(t, []config.MinimaxKey{{APIKey: "single", Weight: &weight}})

	if len(auths) != 1 || auths[0].Attributes[coreauth.AttributeWeight] != "4" {
		t.Fatalf("single key auths = %+v", auths)
	}
}

func TestSynthesizeMinimaxGroupedLegacyKeyKeepsWeight(t *testing.T) {
	weight := 6
	auths := synthesizeMinimaxForTest(t, []config.MinimaxKey{{
		APIKey:        "legacy",
		Weight:        &weight,
		APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: "nested"}},
	}})

	if len(auths) != 2 {
		t.Fatalf("auth count = %d, want 2", len(auths))
	}
	for _, auth := range auths {
		switch auth.Attributes["api_key"] {
		case "legacy":
			if auth.Attributes[coreauth.AttributeWeight] != "6" {
				t.Fatalf("folded legacy key lost its weight: %+v", auth.Attributes)
			}
		case "nested":
			if _, ok := auth.Attributes[coreauth.AttributeWeight]; ok {
				t.Fatalf("group weight leaked onto the nested key: %+v", auth.Attributes)
			}
		}
	}
}

func TestSynthesizeMinimaxNestedKeyPassesConnectionPool(t *testing.T) {
	enabled := true
	pool := &config.ProxyConnectionPoolConfig{Enabled: &enabled, IdleConnTimeout: "120s"}
	pooled := synthesizeMinimaxForTest(t, []config.MinimaxKey{{
		APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: "nested", ConnectionPool: pool}, {APIKey: "plain"}},
	}})
	plainOnly := synthesizeMinimaxForTest(t, []config.MinimaxKey{{
		APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: "nested"}},
	}})

	if len(pooled) != 2 {
		t.Fatalf("auth count = %d, want 2", len(pooled))
	}
	if pooled[0].ProxyConnectionPool == nil {
		t.Fatalf("nested key connection-pool was not passed to the auth: %+v", pooled[0])
	}
	if pooled[1].ProxyConnectionPool != nil {
		t.Fatalf("key without a pool got one: %+v", pooled[1].ProxyConnectionPool)
	}
	if pooled[0].ID == plainOnly[0].ID {
		t.Fatalf("pooled and unpooled credentials share an auth ID %q", pooled[0].ID)
	}
}
