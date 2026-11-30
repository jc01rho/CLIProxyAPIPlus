package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestManagerSessionAffinityPromotePriorityReturnsToHigherTier(t *testing.T) {
	for _, testCase := range []struct {
		name           string
		providerSuffix string
		pick           func(*Manager, context.Context, string, string, cliproxyexecutor.Options, map[string]struct{}) (*Auth, error)
	}{
		{
			name:           "single provider",
			providerSuffix: "single",
			pick: func(manager *Manager, ctx context.Context, provider, model string, opts cliproxyexecutor.Options, tried map[string]struct{}) (*Auth, error) {
				auth, _, errPick := manager.pickNext(ctx, provider, model, opts, tried)
				return auth, errPick
			},
		},
		{
			name:           "mixed provider",
			providerSuffix: "mixed",
			pick: func(manager *Manager, ctx context.Context, provider, model string, opts cliproxyexecutor.Options, tried map[string]struct{}) (*Auth, error) {
				auth, _, _, errPick := manager.pickNextMixed(ctx, []string{provider}, model, opts, tried)
				return auth, errPick
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			ctx := context.Background()
			provider := "affinity-promote-" + testCase.providerSuffix
			model := "affinity-promote-model"
			highID := provider + "-high"
			lowID := provider + "-low"

			manager := NewManager(nil, nil, nil)
			affinity := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
				Fallback:        &RoundRobinSelector{},
				TTL:             time.Hour,
				PromotePriority: true,
			})
			defer affinity.Stop()
			manager.SetSelector(affinity)
			manager.RegisterExecutor(schedulerTestExecutor{provider: provider})

			for _, auth := range []*Auth{
				{ID: highID, Provider: provider, Status: StatusActive, Attributes: map[string]string{"priority": "1"}},
				{ID: lowID, Provider: provider, Status: StatusActive, Attributes: map[string]string{"priority": "0"}},
			} {
				if _, errRegister := manager.Register(WithSkipPersist(ctx), auth); errRegister != nil {
					t.Fatalf("Register(%s): %v", auth.ID, errRegister)
				}
				registry.GetGlobalRegistry().RegisterClient(auth.ID, provider, []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
			}

			opts := cliproxyexecutor.Options{Metadata: map[string]any{
				cliproxyexecutor.DerivedSessionIDMetadataKey: "stable-session",
			}}
			pick := func(tried map[string]struct{}) string {
				t.Helper()
				auth, errPick := testCase.pick(manager, ctx, provider, model, opts, tried)
				if errPick != nil {
					t.Fatalf("pick: %v", errPick)
				}
				if auth == nil {
					t.Fatal("pick returned nil auth")
				}
				return auth.ID
			}

			if got := pick(nil); got != highID {
				t.Fatalf("cold binding = %q, want high priority %q", got, highID)
			}

			manager.MarkResult(ctx, Result{
				AuthID:   highID,
				Provider: provider,
				Model:    model,
				Success:  false,
				Error:    &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota"},
			})
			if got := pick(nil); got != lowID {
				t.Fatalf("failover binding = %q, want %q", got, lowID)
			}

			expireSessionAffinityPriorityModelCooldown(t, manager, highID, model)
			if got := pick(nil); got != highID {
				t.Fatalf("binding after higher-priority recovery = %q, want promoted %q", got, highID)
			}

			// A retry inside one request must overflow to the lower tier instead of
			// promoting back to the credential that just failed.
			if got := pick(map[string]struct{}{highID: {}}); got != lowID {
				t.Fatalf("overflow retry = %q, want lower tier %q", got, lowID)
			}
			if got := pick(nil); got != highID {
				t.Fatalf("next request after overflow = %q, want promoted %q", got, highID)
			}
		})
	}
}

func TestSessionAffinityPromotePriorityPromotesOnlyOutrankedBindings(t *testing.T) {
	high := &Auth{ID: "a-high", Provider: "test", Status: StatusActive, Attributes: map[string]string{"priority": "1"}}
	low := &Auth{ID: "z-low", Provider: "test", Status: StatusActive, Attributes: map[string]string{"priority": "0"}}
	opts := cliproxyexecutor.Options{Metadata: map[string]any{
		cliproxyexecutor.DerivedSessionIDMetadataKey: "stable-session",
	}}

	for _, testCase := range []struct {
		name     string
		cfg      SessionAffinityConfig
		wantBack string
	}{
		{name: "enabled", cfg: SessionAffinityConfig{PromotePriority: true}, wantBack: high.ID},
		{name: "disabled", cfg: SessionAffinityConfig{}, wantBack: low.ID},
		{name: "never rebind wins", cfg: SessionAffinityConfig{PromotePriority: true, RebindOn: SessionAffinityRebindOnNever}, wantBack: low.ID},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			testCase.cfg.Fallback = lastAuthSelector{}
			testCase.cfg.TTL = time.Hour
			selector := NewSessionAffinitySelectorWithConfig(testCase.cfg)
			defer selector.Stop()

			pick := func(auths []*Auth) string {
				t.Helper()
				got, errPick := selector.Pick(context.Background(), "test", "model", opts, auths)
				if errPick != nil {
					t.Fatalf("Pick: %v", errPick)
				}
				return got.ID
			}

			if got := pick([]*Auth{low}); got != low.ID {
				t.Fatalf("initial binding = %q, want %q", got, low.ID)
			}
			if got := pick([]*Auth{high, low}); got != testCase.wantBack {
				t.Fatalf("pick with high available = %q, want %q", got, testCase.wantBack)
			}
			if got := pick([]*Auth{high, low}); got != testCase.wantBack {
				t.Fatalf("repeat pick = %q, want %q", got, testCase.wantBack)
			}
		})
	}
}
