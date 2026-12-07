package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func disableAntigravityQuotaAccountBlock(m *Manager) {
	off := false
	cfg := &internalconfig.Config{}
	if current, _ := m.runtimeConfig.Load().(*internalconfig.Config); current != nil {
		cfg = current.CloneForRuntime()
	}
	cfg.Antigravity.QuotaAccountBlock = &off
	m.SetConfig(cfg)
}

func newAntigravityQuota429Manager(t *testing.T, provider string, ids ...string) *Manager {
	t.Helper()
	ctx := WithSkipPersist(context.Background())
	m := NewManager(nil, &RoundRobinSelector{}, nil)
	for _, id := range ids {
		if _, errRegister := m.Register(ctx, &Auth{ID: id, Provider: provider, Status: StatusActive}); errRegister != nil {
			t.Fatalf("Register(%s) error = %v", id, errRegister)
		}
	}
	return m
}

func antigravityQuota429Result(authID, model string, retryAfter time.Duration) Result {
	retry := retryAfter
	return Result{
		AuthID:     authID,
		Provider:   "antigravity",
		Model:      model,
		Success:    false,
		Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: antigravityGeminiQuota429Body},
		RetryAfter: &retry,
	}
}

// TestAntigravityQuota429BlocksWholeAccountForOneHour pins the fork rule: a 429
// on any Antigravity model takes the whole account out of rotation for an hour.
func TestAntigravityQuota429BlocksWholeAccountForOneHour(t *testing.T) {
	m := newAntigravityQuota429Manager(t, "antigravity", "ag-quota-a", "ag-quota-b")
	before := time.Now()

	markResultBounded(t, m, antigravityQuota429Result("ag-quota-a", "gemini-4-neon-medium", 20*time.Minute))

	blocked, ok := m.GetByID("ag-quota-a")
	if !ok || blocked == nil {
		t.Fatal("rate limited credential missing from manager")
	}
	remaining := blocked.credentialRetryAfter.Sub(before)
	if remaining < 59*time.Minute || remaining > 61*time.Minute {
		t.Fatalf("credential cooldown = %v, want ~1h", remaining)
	}

	for _, model := range []string{"gemini-4-neon-medium", "gemini-3-pro"} {
		modelBlocked, reasonModel, _ := isAuthBlockedForModelForRequest(context.Background(), blocked, model, time.Now())
		if !modelBlocked {
			t.Fatalf("model %s still selectable on the rate limited account (reason=%v)", model, reasonModel)
		}
	}

	available, errSel := m.availableAuthsForRouteModel(m.List(), "antigravity", "gemini-3-pro", time.Now())
	if errSel != nil {
		t.Fatalf("availableAuthsForRouteModel() error = %v", errSel)
	}
	if len(available) != 1 || available[0].ID != "ag-quota-b" {
		ids := make([]string, 0, len(available))
		for _, auth := range available {
			ids = append(ids, auth.ID)
		}
		t.Fatalf("post-429 selection = %v, want [ag-quota-b]", ids)
	}
}

// TestAntigravityQuota429KeepsLongerProviderHint pins the hour as a floor, so a
// longer upstream window still wins.
func TestAntigravityQuota429KeepsLongerProviderHint(t *testing.T) {
	m := newAntigravityQuota429Manager(t, "antigravity", "ag-quota-long")
	before := time.Now()

	markResultBounded(t, m, antigravityQuota429Result("ag-quota-long", "gemini-4-neon-medium", 2*time.Hour))

	blocked, _ := m.GetByID("ag-quota-long")
	if blocked == nil {
		t.Fatal("rate limited credential missing from manager")
	}
	remaining := blocked.credentialRetryAfter.Sub(before)
	if remaining < 119*time.Minute || remaining > 121*time.Minute {
		t.Fatalf("credential cooldown = %v, want ~2h from the provider hint", remaining)
	}
}

// TestNonAntigravityQuota429StaysModelScoped pins the escalation to Antigravity:
// other providers keep their per-model 429 cooldown.
func TestNonAntigravityQuota429StaysModelScoped(t *testing.T) {
	m := newAntigravityQuota429Manager(t, "gemini", "gemini-quota")
	result := antigravityQuota429Result("gemini-quota", "gemini-2.5-pro", 20*time.Minute)
	result.Provider = "gemini"

	markResultBounded(t, m, result)

	auth, _ := m.GetByID("gemini-quota")
	if auth == nil {
		t.Fatal("credential missing from manager")
	}
	if !auth.credentialRetryAfter.IsZero() {
		t.Fatalf("non-antigravity 429 blocked the whole account until %v", auth.credentialRetryAfter)
	}
	available, errSel := m.availableAuthsForRouteModel(m.List(), "gemini", "gemini-2.5-flash", time.Now())
	if errSel != nil {
		t.Fatalf("availableAuthsForRouteModel() error = %v", errSel)
	}
	if len(available) != 1 || available[0].ID != "gemini-quota" {
		t.Fatalf("sibling model not selectable after a model-scoped 429: %v", available)
	}
}

func setAntigravityCreditsForTest(m *Manager) {
	m.SetConfig(&internalconfig.Config{QuotaExceeded: internalconfig.QuotaExceeded{AntigravityCredits: true}})
}

func TestAntigravityQuota429CreditsEnabledKeepsNonGeminiModelScoped(t *testing.T) {
	for _, tc := range []struct {
		name       string
		model      string
		routeModel string
		wantBlock  bool
	}{
		{"non-gemini model", "claude-sonnet-4-6", "", false},
		{"gemini model", "gemini-3-pro", "", true},
		{"gemini route model", "alias-model", "gemini-3-pro", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newAntigravityQuota429Manager(t, "antigravity", "ag-quota-credits")
			setAntigravityCreditsForTest(m)
			result := antigravityQuota429Result("ag-quota-credits", tc.model, 5*time.Minute)
			result.RouteModel = tc.routeModel

			markResultBounded(t, m, result)

			auth, _ := m.GetByID("ag-quota-credits")
			if auth == nil {
				t.Fatal("credential missing from manager")
			}
			if blocked := auth.credentialRetryAfter.After(time.Now().Add(59 * time.Minute)); blocked != tc.wantBlock {
				t.Fatalf("account blocked = %v, want %v (credentialRetryAfter=%v)", blocked, tc.wantBlock, auth.credentialRetryAfter)
			}
		})
	}
}

func TestAntigravityQuota429RequestScopedDoesNotBlockAccount(t *testing.T) {
	m := newAntigravityQuota429Manager(t, "antigravity", "ag-quota-scoped")
	result := antigravityQuota429Result("ag-quota-scoped", "gemini-3-pro", time.Minute)
	result.Error = resultErrorFromError(antigravityLocalRefusal{})

	markResultBounded(t, m, result)

	auth, _ := m.GetByID("ag-quota-scoped")
	if auth == nil {
		t.Fatal("credential missing from manager")
	}
	if !auth.credentialRetryAfter.IsZero() {
		t.Fatalf("request-scoped 429 blocked the account until %v", auth.credentialRetryAfter)
	}
}

func TestAntigravityQuota429AccountBlockCanBeDisabled(t *testing.T) {
	m := newAntigravityQuota429Manager(t, "antigravity", "ag-quota-optout")
	disableAntigravityQuotaAccountBlock(m)

	markResultBounded(t, m, antigravityQuota429Result("ag-quota-optout", "gemini-3-pro", 5*time.Minute))

	auth, _ := m.GetByID("ag-quota-optout")
	if auth == nil {
		t.Fatal("credential missing from manager")
	}
	if !auth.credentialRetryAfter.IsZero() {
		t.Fatalf("opt-out still blocked the account until %v", auth.credentialRetryAfter)
	}
}
