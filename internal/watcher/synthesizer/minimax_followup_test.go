package synthesizer

import (
	"os"
	"path/filepath"
	"reflect"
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

func TestV8MinimaxWeightedCommentInheritance(t *testing.T) {
	raw := []byte(`config-version: 8
api-keys:
  minimax:
    - name: test
      comment: group-comment
      keys:
        - {api-key: absent, weight: 0}
        - {api-key: null-comment, weight: 1, comment: null}
        - {api-key: override, weight: 2, comment: key-comment}
        - {api-key: empty, weight: 3, comment: ""}
`)
	cfg, err := config.ParseConfigBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err = config.ValidateV8Config(raw); err != nil {
		t.Fatal(err)
	}
	auths := synthesizeMinimaxForTest(t, cfg.MinimaxKey)
	if len(auths) != 4 {
		t.Fatalf("got %d auths, want 4", len(auths))
	}
	for i, want := range []string{"group-comment", "group-comment", "key-comment", ""} {
		if got := auths[i].Attributes["comment"]; got != want {
			t.Errorf("auth %d comment = %q, want %q", i, got, want)
		}
	}
}

func TestV8MinimaxConnectionPoolInheritance(t *testing.T) {
	raw := []byte(`config-version: 8
api-keys:
  minimax:
    - name: test
      base-url: https://example.invalid
      connection-pool: {enabled: true, idle-conn-timeout: 300s, max-idle-conns-per-host: 2}
      keys:
        - {api-key: unweighted-inherited}
        - {api-key: unweighted-partial, connection-pool: {idle-conn-timeout: 60s}}
        - {api-key: weighted-inherited, weight: 0, connection-pool: null}
        - {api-key: weighted-partial, weight: 3, connection-pool: {enabled: false, idle-conn-timeout: null, max-idle-conns-per-host: 4}}
`)
	cfg, err := config.ParseConfigBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err = config.ValidateV8Config(raw); err != nil {
		t.Fatalf("validate v8: %v", err)
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err = os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err = config.SaveConfigPreserveComments(path, cfg); err != nil {
		t.Fatal(err)
	}
	reloaded, err := config.LoadConfig(path)
	if err != nil || !reflect.DeepEqual(cfg.MinimaxKey, reloaded.MinimaxKey) {
		t.Fatalf("save changed MiniMax credentials: %v", err)
	}
	auths := synthesizeMinimaxForTest(t, reloaded.MinimaxKey)
	if len(auths) != 4 {
		t.Fatalf("auth count = %d, want 4", len(auths))
	}
	for _, tc := range []struct {
		index   int
		enabled bool
		idle    string
		max     int
		weight  string
	}{
		{0, true, "300s", 2, ""},
		{1, true, "60s", 2, ""},
		{2, true, "300s", 2, "0"},
		{3, false, "300s", 4, "3"},
	} {
		auth := auths[tc.index]
		pool := auth.ProxyConnectionPool
		if pool == nil || pool.Enabled == nil || *pool.Enabled != tc.enabled || pool.IdleConnTimeout != tc.idle || pool.MaxIdleConnsPerHost == nil || *pool.MaxIdleConnsPerHost != tc.max {
			t.Errorf("auth %d pool = %+v", tc.index, pool)
		}
		if got := auth.Attributes[coreauth.AttributeWeight]; got != tc.weight {
			t.Errorf("auth %d weight = %q, want %q", tc.index, got, tc.weight)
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
