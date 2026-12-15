package auth

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// slowResponseCooldownFixture registers one or two auths serving the same
// model alias so candidate protection can be exercised.
func slowResponseCooldownFixture(t *testing.T, ids ...string) (*Manager, []*Auth, string) {
	t.Helper()
	manager := NewManager(nil, nil, nil)
	model := "slow-response-model"
	reg := registry.GetGlobalRegistry()
	auths := make([]*Auth, 0, len(ids))
	for _, id := range ids {
		auth := &Auth{ID: id, Provider: "openai-compat", Status: StatusActive}
		reg.RegisterClient(auth.ID, "openai-compat", []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { reg.UnregisterClient(id) })
		if _, errRegister := manager.Register(WithSkipPersist(context.Background()), auth); errRegister != nil {
			t.Fatalf("Register(%s) returned error: %v", id, errRegister)
		}
		auths = append(auths, auth)
	}
	t.Cleanup(func() { SetSlowResponseCooldownConfig(false, 100, 60, true) })
	return manager, auths, model
}

func slowResponseState(t *testing.T, manager *Manager, authID, model string) *ModelState {
	t.Helper()
	updated, ok := manager.GetByID(authID)
	if !ok || updated == nil {
		t.Fatalf("expected auth %s to be present", authID)
	}
	return updated.ModelStates[model]
}

func TestMarkResult_SlowResponseCooldownDisabledByDefault(t *testing.T) {
	manager, auths, model := slowResponseCooldownFixture(t, "slow-a", "slow-b")
	SetSlowResponseCooldownConfig(false, 100, 60, true)

	manager.MarkResult(context.Background(), Result{
		AuthID:   auths[0].ID,
		Provider: "openai-compat",
		Model:    model,
		Success:  true,
		Duration: 5 * time.Minute,
	})

	got := slowResponseState(t, manager, auths[0].ID, model)
	if got != nil && (!got.NextRetryAfter.IsZero() || got.Unavailable) {
		t.Fatalf("expected no cooldown while the feature is disabled, got %+v", got)
	}
}

func TestMarkResult_SlowResponseCooldownAppliedAboveThreshold(t *testing.T) {
	manager, auths, model := slowResponseCooldownFixture(t, "slow-a", "slow-b")
	SetSlowResponseCooldownConfig(true, 100, 60, true)

	before := time.Now()
	manager.MarkResult(context.Background(), Result{
		AuthID:   auths[0].ID,
		Provider: "openai-compat",
		Model:    model,
		Success:  true,
		Duration: 150 * time.Second,
	})

	got := slowResponseState(t, manager, auths[0].ID, model)
	if got == nil {
		t.Fatal("expected model state to be created")
	}
	if !got.Unavailable {
		t.Fatalf("expected model marked unavailable, got %+v", got)
	}
	if got.LastError == nil || got.LastError.Code != ErrorCodeSlowResponse {
		t.Fatalf("expected slow response error code, got %+v", got.LastError)
	}
	low, high := before.Add(59*time.Second), time.Now().Add(61*time.Second)
	if got.NextRetryAfter.Before(low) || got.NextRetryAfter.After(high) {
		t.Fatalf("expected ~60s cooldown, got %v", got.NextRetryAfter)
	}
	if sibling := slowResponseState(t, manager, auths[1].ID, model); sibling != nil && sibling.Unavailable {
		t.Fatalf("expected sibling auth untouched, got %+v", sibling)
	}
}

func TestMarkResult_SlowResponseCooldownSkippedBelowThreshold(t *testing.T) {
	manager, auths, model := slowResponseCooldownFixture(t, "slow-a", "slow-b")
	SetSlowResponseCooldownConfig(true, 100, 60, true)

	manager.MarkResult(context.Background(), Result{
		AuthID:   auths[0].ID,
		Provider: "openai-compat",
		Model:    model,
		Success:  true,
		Duration: 99 * time.Second,
	})

	got := slowResponseState(t, manager, auths[0].ID, model)
	if got != nil && (got.Unavailable || !got.NextRetryAfter.IsZero()) {
		t.Fatalf("expected no cooldown below threshold, got %+v", got)
	}
}

func TestMarkResult_SlowResponseCooldownSkipsSoleCandidate(t *testing.T) {
	manager, auths, model := slowResponseCooldownFixture(t, "slow-a")
	SetSlowResponseCooldownConfig(true, 100, 60, true)

	manager.MarkResult(context.Background(), Result{
		AuthID:   auths[0].ID,
		Provider: "openai-compat",
		Model:    model,
		Success:  true,
		Duration: 150 * time.Second,
	})

	got := slowResponseState(t, manager, auths[0].ID, model)
	if got != nil && (got.Unavailable || !got.NextRetryAfter.IsZero()) {
		t.Fatalf("expected sole candidate to stay cool-down free, got %+v", got)
	}
}

func TestMarkResult_SlowResponseCooldownCoolsSoleCandidateWhenProtectionOff(t *testing.T) {
	manager, auths, model := slowResponseCooldownFixture(t, "slow-a")
	SetSlowResponseCooldownConfig(true, 100, 60, false)

	manager.MarkResult(context.Background(), Result{
		AuthID:   auths[0].ID,
		Provider: "openai-compat",
		Model:    model,
		Success:  true,
		Duration: 150 * time.Second,
	})

	got := slowResponseState(t, manager, auths[0].ID, model)
	if got == nil || !got.Unavailable {
		t.Fatalf("expected sole candidate cooled when protection is off, got %+v", got)
	}
}

func TestMarkResult_SlowResponseCooldownPreservesUpstreamError(t *testing.T) {
	manager, auths, model := slowResponseCooldownFixture(t, "slow-a", "slow-b")
	SetSlowResponseCooldownConfig(true, 100, 60, true)

	manager.MarkResult(context.Background(), Result{
		AuthID:   auths[0].ID,
		Provider: "openai-compat",
		Model:    model,
		Success:  false,
		Duration: 130 * time.Second,
		Error:    &Error{Code: "upstream_error", Message: "upstream exploded", HTTPStatus: http.StatusBadGateway},
	})

	got := slowResponseState(t, manager, auths[0].ID, model)
	if got == nil || !got.Unavailable || got.NextRetryAfter.IsZero() {
		t.Fatalf("expected slow failed execution to be cooled, got %+v", got)
	}
	if got.LastError == nil || got.LastError.Code == ErrorCodeSlowResponse {
		t.Fatalf("expected the upstream error to survive the slow cooldown, got %+v", got.LastError)
	}
}

func TestMarkResult_SlowResponseCooldownSkipsCountTokensResult(t *testing.T) {
	manager, auths, model := slowResponseCooldownFixture(t, "slow-a", "slow-b")
	SetSlowResponseCooldownConfig(true, 100, 60, true)

	manager.MarkResult(context.Background(), Result{
		AuthID:               auths[0].ID,
		Provider:             "openai-compat",
		Model:                model,
		Success:              true,
		Duration:             5 * time.Minute,
		SkipQuotaObservation: true,
	})

	if got := slowResponseState(t, manager, auths[0].ID, model); got != nil && (got.Unavailable || !got.NextRetryAfter.IsZero()) {
		t.Fatalf("expected count-token executions to be ignored, got %+v", got)
	}
}

func TestMarkResult_SlowResponseCooldownIgnoresResponseAtThreshold(t *testing.T) {
	manager, auths, model := slowResponseCooldownFixture(t, "slow-a", "slow-b")
	SetSlowResponseCooldownConfig(true, 100, 60, true)

	manager.MarkResult(context.Background(), Result{
		AuthID:   auths[0].ID,
		Provider: "openai-compat",
		Model:    model,
		Success:  true,
		Duration: 100 * time.Second,
	})

	if got := slowResponseState(t, manager, auths[0].ID, model); got != nil && (got.Unavailable || !got.NextRetryAfter.IsZero()) {
		t.Fatalf("expected a response at the threshold not to be cooled, got %+v", got)
	}
}

func TestSlowResponseCooldownPolicyDefaults(t *testing.T) {
	t.Cleanup(func() { SetSlowResponseCooldownConfig(false, 100, 60, true) })
	SetSlowResponseCooldownConfig(false, 0, 0, true)
	enabled, threshold, cooldown, skip := slowResponseCooldownPolicy()
	if enabled {
		t.Fatal("expected disabled default")
	}
	if threshold != 100*time.Second {
		t.Fatalf("expected 100s default threshold, got %v", threshold)
	}
	if cooldown != 60*time.Second {
		t.Fatalf("expected 60s default cooldown, got %v", cooldown)
	}
	if !skip {
		t.Fatal("expected single-candidate protection default")
	}
}

type slowResponseResultHook struct {
	NoopHook
	mu      sync.Mutex
	results []Result
}

func (h *slowResponseResultHook) OnResult(_ context.Context, result Result) {
	h.mu.Lock()
	h.results = append(h.results, result)
	h.mu.Unlock()
}

func (h *slowResponseResultHook) durations() []time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]time.Duration, 0, len(h.results))
	for _, result := range h.results {
		out = append(out, result.Duration)
	}
	return out
}

// slowResponseStubExecutor serves openai-compatible credentials and lets the
// tests observe the wall time the slow-response cooldown is computed from.
type slowResponseStubExecutor struct {
	identifier string
}

func (e *slowResponseStubExecutor) Identifier() string { return e.identifier }

func (e *slowResponseStubExecutor) Execute(_ context.Context, auth *Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{Payload: []byte(auth.ID + ":" + req.Model)}, nil
}

func (e *slowResponseStubExecutor) ExecuteStream(_ context.Context, auth *Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	ch := make(chan cliproxyexecutor.StreamChunk, 2)
	ch <- cliproxyexecutor.StreamChunk{Payload: []byte(auth.ID + ":" + req.Model)}
	ch <- cliproxyexecutor.StreamChunk{}
	close(ch)
	return &cliproxyexecutor.StreamResult{Headers: http.Header{"X-Auth": {auth.ID}}, Chunks: ch}, nil
}

func (e *slowResponseStubExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (e *slowResponseStubExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusNotImplemented, Message: "CountTokens not implemented"}
}

func (e *slowResponseStubExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

// slowResponseExecutionManager registers two openai-compatible credentials so
// the route always has another candidate to fall back to.
func slowResponseExecutionManager(t *testing.T) (*Manager, *slowResponseResultHook, string) {
	t.Helper()
	hook := &slowResponseResultHook{}
	manager := NewManager(nil, nil, hook)
	manager.RegisterExecutor(&slowResponseStubExecutor{identifier: "openai-compatible-test"})
	model := "slow-response-route-model"
	reg := registry.GetGlobalRegistry()
	for _, id := range []string{"slow-exec-a", "slow-exec-b"} {
		auth := &Auth{ID: id, Provider: "openai-compatible-test", Status: StatusActive}
		reg.RegisterClient(auth.ID, "openai-compatible-test", []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
		if _, errRegister := manager.Register(WithSkipPersist(context.Background()), auth); errRegister != nil {
			t.Fatalf("Register(%s) returned error: %v", id, errRegister)
		}
	}
	t.Cleanup(func() { SetSlowResponseCooldownConfig(false, 100, 60, true) })
	return manager, hook, model
}

func TestExecuteRecordsExecutionDurationForSlowResponseCooldown(t *testing.T) {
	manager, hook, model := slowResponseExecutionManager(t)
	SetSlowResponseCooldownConfig(true, 100, 60, true)

	if _, err := manager.Execute(context.Background(), []string{"openai-compatible-test"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{}); err != nil {
		t.Fatalf("execute error = %v", err)
	}
	durations := hook.durations()
	if len(durations) != 1 {
		t.Fatalf("expected one recorded result, got %d", len(durations))
	}
	if durations[0] <= 0 {
		t.Fatalf("expected a positive execution duration, got %v", durations[0])
	}
}

func TestExecuteStreamRecordsExecutionDurationForSlowResponseCooldown(t *testing.T) {
	manager, hook, model := slowResponseExecutionManager(t)
	SetSlowResponseCooldownConfig(true, 100, 60, true)

	stream, err := manager.ExecuteStream(context.Background(), []string{"openai-compatible-test"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
	if err != nil {
		t.Fatalf("execute stream error = %v", err)
	}
	for range stream.Chunks {
	}
	durations := hook.durations()
	if len(durations) != 1 {
		t.Fatalf("expected one recorded result, got %d", len(durations))
	}
	if durations[0] <= 0 {
		t.Fatalf("expected a positive stream duration, got %v", durations[0])
	}
}
