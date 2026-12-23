package auth

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

func TestWarnLogOnAuthUnavailableOncePerWindow(t *testing.T) {
	previousCooldown := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previousCooldown) })

	hook := setupTestLoggerHook(t)
	m := NewManager(nil, nil, nil)
	const provider = "claude"
	models := []string{"throttle-model-a", "throttle-model-b"}
	next := time.Now().Add(time.Hour)
	auth := &Auth{
		ID:             "auth-throttle-cooling",
		Provider:       provider,
		Status:         StatusActive,
		FileName:       "claude-throttle.json",
		Quota:          QuotaState{Exceeded: true, Reason: "quota_exceeded", NextRecoverAt: next},
		NextRetryAfter: next,
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, provider, []*registry.ModelInfo{{ID: models[0]}, {ID: models[1]}})
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	if _, err := m.Register(context.Background(), auth); err != nil {
		t.Fatalf("register auth: %v", err)
	}
	m.RegisterExecutor(&mockCustomErrorExecutor{identifier: provider})
	hook.Reset()

	execute := func(model string) {
		req := cliproxyexecutor.Request{Model: model}
		if _, err := m.Execute(context.Background(), []string{provider}, req, cliproxyexecutor.Options{}); err == nil {
			t.Fatalf("Execute(%q) = nil error, want auth unavailable", model)
		}
	}
	warnings := func() []string {
		var messages []string
		for _, entry := range hook.AllEntries() {
			if entry.Level == log.WarnLevel && strings.HasPrefix(entry.Message, "auth unavailable:") {
				messages = append(messages, entry.Message)
			}
		}
		return messages
	}

	execute(models[0])
	execute(models[0])
	execute(models[0])
	if got := warnings(); len(got) != 1 || strings.Contains(got[0], "suppressed=") {
		t.Fatalf("warnings inside the window = %#v, want one without suppressed count", got)
	}

	execute(models[1])
	if got := warnings(); len(got) != 2 {
		t.Fatalf("warnings after another model = %#v, want its own line", got)
	}

	// Age every entry past the window instead of waiting for it.
	m.authUnavailableWarn.mu.Lock()
	suppressedBefore := 0
	for key, state := range m.authUnavailableWarn.seen {
		if key.model == models[0] {
			suppressedBefore = state.suppressed
		}
		state.last = state.last.Add(-authUnavailableWarnInterval)
		m.authUnavailableWarn.seen[key] = state
	}
	m.authUnavailableWarn.mu.Unlock()
	if suppressedBefore < 2 {
		t.Fatalf("suppressed = %d, want at least 2", suppressedBefore)
	}

	hook.Reset()
	execute(models[0])
	want := ", suppressed=" + strconv.Itoa(suppressedBefore)
	if got := warnings(); len(got) != 1 || !strings.HasSuffix(got[0], want) {
		t.Fatalf("warnings after the window = %#v, want one ending in %q", got, want)
	}
}

func TestAuthUnavailableWarnThrottleStaysBounded(t *testing.T) {
	var throttle authUnavailableWarnThrottle
	start := time.Unix(1_000_000, 0)
	for i := 0; i <= authUnavailableWarnCap; i++ {
		key := authUnavailableWarnKey{providers: "claude", model: strconv.Itoa(i)}
		if _, allow := throttle.allow(key, start.Add(time.Duration(i)*time.Millisecond)); !allow {
			t.Fatalf("first warning for key %d was suppressed", i)
		}
	}
	if got := len(throttle.seen); got != authUnavailableWarnCap {
		t.Fatalf("entries = %d, want %d", got, authUnavailableWarnCap)
	}
	if _, ok := throttle.seen[authUnavailableWarnKey{providers: "claude", model: "0"}]; ok {
		t.Fatal("oldest entry was not evicted")
	}
}

func TestAuthUnavailableWarnKeyCanonicalizesProviders(t *testing.T) {
	want := newAuthUnavailableWarnKey([]string{"claude", "kimi"}, "m")
	got := newAuthUnavailableWarnKey([]string{" KIMI.com ", "Claude", "claude"}, "m")
	if got != want {
		t.Fatalf("key = %#v, want %#v", got, want)
	}
	if other := newAuthUnavailableWarnKey([]string{"claude"}, "m"); other == want {
		t.Fatalf("distinct provider sets share the key %#v", other)
	}
}
