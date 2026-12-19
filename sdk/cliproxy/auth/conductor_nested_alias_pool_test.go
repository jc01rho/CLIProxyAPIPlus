package auth

import (
	"bytes"
	"context"
	"net/http"
	"testing"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestResolveConfiguredUpstreamModelPoolSharedAliasAcrossNestedProviders(t *testing.T) {
	nested := []internalconfig.OpenAICompatibilityAPIKey{{APIKey: "nested-key"}}
	cases := []struct {
		name     string
		provider string
		cfg      *internalconfig.Config
	}{
		{"minimax top-level", "minimax", &internalconfig.Config{MinimaxKey: []internalconfig.MinimaxKey{{
			APIKey: "top-key",
			Models: []internalconfig.MinimaxModel{{Name: "m-a", Alias: "pool"}, {Name: "m-b", Alias: "POOL"}, {Name: "m-c", Alias: "other"}},
		}}}},
		{"minimax nested", "minimax", &internalconfig.Config{MinimaxKey: []internalconfig.MinimaxKey{{
			APIKeyEntries: nested,
			Models:        []internalconfig.MinimaxModel{{Name: "m-a", Alias: "pool"}, {Name: "m-b", Alias: "POOL"}, {Name: "m-c", Alias: "other"}},
		}}}},
		{"mimocode nested", "mimocode", &internalconfig.Config{MimocodeKey: []internalconfig.MimocodeKey{{
			APIKeyEntries: nested,
			Models:        []internalconfig.MimocodeModel{{Name: "m-a", Alias: "pool"}, {Name: "m-b", Alias: "pool"}, {Name: "m-c", Alias: "other"}},
		}}}},
		{"deepai nested", "deepai", &internalconfig.Config{DeepAIKey: []internalconfig.DeepAIKey{{
			APIKeyEntries: nested,
			Models:        []internalconfig.DeepAIModel{{Name: "m-a", Alias: "pool"}, {Name: "m-b", Alias: "pool"}, {Name: "m-c", Alias: "other"}},
		}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key := "top-key"
			if tc.name != "minimax top-level" {
				key = "nested-key"
			}
			auth := &Auth{ID: "a1", Provider: tc.provider, Attributes: map[string]string{AttributeAPIKey: key}}

			got := resolveConfiguredUpstreamModelPool(tc.cfg, auth, "pool")
			if len(got) != 2 || got[0] != "m-a" || got[1] != "m-b" {
				t.Fatalf("pool = %v, want [m-a m-b]", got)
			}
			other := resolveConfiguredUpstreamModelPool(tc.cfg, auth, "other")
			if len(other) != 1 || other[0] != "m-c" {
				t.Fatalf("other pool = %v, want [m-c]", other)
			}
		})
	}
}

func TestResolveNestedCredentialConfigRejectsUnknownKeyAndBase(t *testing.T) {
	entries := []internalconfig.MinimaxKey{{
		BaseURL:       "https://a.example",
		APIKeyEntries: []internalconfig.OpenAICompatibilityAPIKey{{APIKey: "k1"}},
	}}
	if got := resolveNestedCredentialConfig(entries, &Auth{Attributes: map[string]string{AttributeAPIKey: "other"}}); got != nil {
		t.Fatalf("unknown key resolved to %+v", got)
	}
	if got := resolveNestedCredentialConfig(entries, &Auth{Attributes: map[string]string{AttributeAPIKey: "k1", "base_url": "https://b.example"}}); got != nil {
		t.Fatalf("other base url resolved to %+v", got)
	}
	if got := resolveNestedCredentialConfig(entries, &Auth{Attributes: map[string]string{AttributeAPIKey: "k1", "base_url": "https://A.example"}}); got == nil {
		t.Fatal("matching key and base url did not resolve")
	}
}

func newMinimaxAliasPoolManager(t *testing.T) (*Manager, *aliasModelPoolExecutor, *Auth) {
	t.Helper()
	exec := &aliasModelPoolExecutor{provider: "minimax", failFor: map[string]error{}}
	manager := NewManager(nil, &FillFirstSelector{}, nil)
	manager.RegisterExecutor(exec)
	manager.SetConfig(&internalconfig.Config{MinimaxKey: []internalconfig.MinimaxKey{{
		APIKeyEntries: []internalconfig.OpenAICompatibilityAPIKey{{APIKey: "minimax-nested-pool-key"}},
		Models: []internalconfig.MinimaxModel{
			{Name: "MiniMax-M3", Alias: "mm"},
			{Name: "MiniMax-M4", Alias: "mm"},
		},
	}}})
	manager.SetRetryConfig(0, 0, 1)
	auth := &Auth{ID: "minimax-nested-a", Provider: "minimax", Status: StatusActive, Attributes: map[string]string{AttributeAPIKey: "minimax-nested-pool-key"}}
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatalf("register: %v", err)
	}
	reg := registry.GetGlobalRegistry()
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	// A shared alias is registered once, pointing at the first member, exactly as the service publishes it.
	reg.RegisterClient(auth.ID, "minimax", []*registry.ModelInfo{{ID: "mm", ExecutionTarget: "MiniMax-M3"}})
	return manager, exec, auth
}

func TestMinimaxSharedAliasFailsOverToNextModelOnQuota(t *testing.T) {
	m, exec, auth := newMinimaxAliasPoolManager(t)
	exec.failFor[auth.ID+":MiniMax-M3"] = &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota"}

	resp, err := m.Execute(context.Background(), []string{"minimax"}, cliproxyexecutor.Request{Model: "mm"}, cliproxyexecutor.Options{})
	if err != nil {
		t.Fatalf("Execute() error = %v, want failover to the second alias member", err)
	}
	want := auth.ID + ":MiniMax-M4"
	if !bytes.Equal(resp.Payload, []byte(want)) {
		t.Fatalf("payload = %q, want %q", resp.Payload, want)
	}
	if got := exec.ExecuteCalls(); len(got) != 2 || got[0] != auth.ID+":MiniMax-M3" || got[1] != want {
		t.Fatalf("calls = %v, want M3 then M4", got)
	}
}

func TestMinimaxSharedAliasRotatesAcrossRequests(t *testing.T) {
	m, exec, auth := newMinimaxAliasPoolManager(t)

	for i := 0; i < 4; i++ {
		if _, err := m.Execute(context.Background(), []string{"minimax"}, cliproxyexecutor.Request{Model: "mm"}, cliproxyexecutor.Options{}); err != nil {
			t.Fatalf("Execute() #%d error = %v", i, err)
		}
	}

	calls := exec.ExecuteCalls()
	seen := map[string]int{}
	for _, call := range calls {
		seen[call]++
	}
	if seen[auth.ID+":MiniMax-M3"] != 2 || seen[auth.ID+":MiniMax-M4"] != 2 {
		t.Fatalf("calls = %v, want both alias members used twice", calls)
	}
}

func TestResolveConfiguredUpstreamModelPoolMatchesSynthesizedMinimaxAuth(t *testing.T) {
	cfg := &internalconfig.Config{MinimaxKey: []internalconfig.MinimaxKey{{
		APIKeyEntries: []internalconfig.OpenAICompatibilityAPIKey{{APIKey: "k1"}},
		Models:        []internalconfig.MinimaxModel{{Name: "m-a", Alias: "pool"}, {Name: "m-b", Alias: "pool"}},
	}}}
	// Attributes exactly as synthesizeMinimaxKeys writes them: runtime_only makes
	// the source kind "memory", which the resolver must still accept.
	auth := &Auth{Provider: "minimax", Attributes: map[string]string{
		AttributeAPIKey: "k1", "source": "config:minimax[abc]", "config_index": "0", "runtime_only": "true",
	}}

	got := resolveConfiguredUpstreamModelPool(cfg, auth, "pool")

	if len(got) != 2 || got[0] != "m-a" || got[1] != "m-b" {
		t.Fatalf("pool = %v, want [m-a m-b]", got)
	}
}

func TestResolveNestedCredentialConfigPicksTheMatchingGroup(t *testing.T) {
	entries := []internalconfig.MinimaxKey{
		{APIKeyEntries: []internalconfig.OpenAICompatibilityAPIKey{{APIKey: "shared", ProxyURL: "http://p1"}}, Comment: "g0"},
		{APIKeyEntries: []internalconfig.OpenAICompatibilityAPIKey{{APIKey: "shared", ProxyURL: "http://p2"}}, Comment: "g1"},
		{APIKeyEntries: []internalconfig.OpenAICompatibilityAPIKey{{APIKey: "other"}}, Comment: "g2"},
	}
	pick := func(auth *Auth) string {
		got := resolveNestedCredentialConfig(entries, auth)
		if got == nil {
			return ""
		}
		return got.Comment
	}

	if got := pick(&Auth{ProxyURL: "http://p2", Attributes: map[string]string{AttributeAPIKey: "shared"}}); got != "g1" {
		t.Fatalf("proxy selects group %q, want g1", got)
	}
	if got := pick(&Auth{Attributes: map[string]string{AttributeAPIKey: "other"}}); got != "g2" {
		t.Fatalf("key selects group %q, want g2", got)
	}
	indexed := func(index, key, proxy string) *Auth {
		return &Auth{ProxyURL: proxy, Attributes: map[string]string{AttributeAPIKey: key, "source": "config:minimax[x]", "config_index": index}}
	}
	if got := pick(indexed("1", "shared", "http://p2")); got != "g1" {
		t.Fatalf("config_index 1 selects %q, want g1", got)
	}
	if got := pick(indexed("0", "shared", "http://p2")); got != "" {
		t.Fatalf("config_index pointing at a non-matching group resolved to %q, want none", got)
	}
}

func TestConfiguredModelAliasEntriesNilConfigAndAuth(t *testing.T) {
	auth := &Auth{Provider: "minimax", Attributes: map[string]string{AttributeAPIKey: "k"}}
	for _, provider := range []string{"minimax", "mimocode", "deepai"} {
		auth.Provider = provider
		if got := configuredModelAliasEntries(nil, auth); got != nil {
			t.Fatalf("%s with nil config = %v, want none", provider, got)
		}
		if got := resolveConfiguredUpstreamModelPool(nil, auth, "pool"); got != nil {
			t.Fatalf("%s pool with nil config = %v, want none", provider, got)
		}
		if got := configuredModelAliasEntries(&internalconfig.Config{}, nil); got != nil {
			t.Fatalf("%s with nil auth = %v, want none", provider, got)
		}
		if got := configuredModelAliasEntries(&internalconfig.Config{}, auth); got != nil {
			t.Fatalf("%s with empty config = %v, want none", provider, got)
		}
	}
}
