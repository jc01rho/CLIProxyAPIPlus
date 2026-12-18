package auth

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func withTransientErrorCooldownDisabled(t *testing.T) {
	t.Helper()
	prev := transientErrorCooldownSeconds.Load()
	SetTransientErrorCooldownSeconds(-1)
	t.Cleanup(func() { SetTransientErrorCooldownSeconds(int(prev)) })
}

func registerStrictBudgetTestProviders(t *testing.T, m *Manager, prefix, model string, errs []error, fallbackModel string) ([]string, []*providerFallbackExecutor, *providerFallbackExecutor) {
	t.Helper()
	reg := registry.GetGlobalRegistry()
	providers := make([]string, 0, len(errs))
	execs := make([]*providerFallbackExecutor, 0, len(errs))
	for i, errExec := range errs {
		prov := fmt.Sprintf("%s-p%d", prefix, i+1)
		authID := fmt.Sprintf("%s-auth-%d", prefix, i+1)
		exec := &providerFallbackExecutor{
			id:                  prov,
			executeErr:          errExec,
			countErr:            errExec,
			streamErr:           errExec,
			streamFirstChunkErr: nil,
		}
		m.RegisterExecutor(exec)
		if _, errReg := m.Register(context.Background(), &Auth{
			ID:         authID,
			Provider:   prov,
			Status:     StatusActive,
			Attributes: map[string]string{"priority": fmt.Sprintf("%d", 100-i)},
		}); errReg != nil {
			t.Fatalf("register %s: %v", authID, errReg)
		}
		reg.RegisterClient(authID, prov, []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { reg.UnregisterClient(authID) })
		providers = append(providers, prov)
		execs = append(execs, exec)
	}

	fbProv := prefix + "-fb"
	fbAuthID := prefix + "-fb-auth"
	fbExec := &providerFallbackExecutor{id: fbProv}
	m.RegisterExecutor(fbExec)
	if _, errReg := m.Register(context.Background(), &Auth{
		ID:       fbAuthID,
		Provider: fbProv,
		Status:   StatusActive,
	}); errReg != nil {
		t.Fatalf("register fallback %s: %v", fbAuthID, errReg)
	}
	reg.RegisterClient(fbAuthID, fbProv, []*registry.ModelInfo{{ID: fallbackModel}})
	t.Cleanup(func() { reg.UnregisterClient(fbAuthID) })

	return providers, execs, fbExec
}

func TestStrictMaxRetryCredentials_CapsOverloadAndTriggersRouteFallback(t *testing.T) {
	const (
		primaryModel  = "strict-alias-primary"
		fallbackModel = "strict-alias-fallback"
	)

	overloadErrs := []error{
		&Error{HTTPStatus: http.StatusServiceUnavailable, Message: "busy-1"},
		&Error{HTTPStatus: http.StatusTooManyRequests, Message: "rate-2"},
		&Error{HTTPStatus: http.StatusGatewayTimeout, Message: "timeout-3"},
		&Error{HTTPStatus: http.StatusServiceUnavailable, Message: "busy-4"},
		&Error{HTTPStatus: http.StatusTooManyRequests, Message: "rate-5"},
	}

	type entry struct {
		name string
		run  func(*Manager, []string) (string, error)
		hits func(*providerFallbackExecutor) []string
	}
	entries := []entry{
		{
			name: "execute",
			run: func(m *Manager, providers []string) (string, error) {
				resp, err := m.Execute(context.Background(), providers, cliproxyexecutor.Request{Model: primaryModel}, cliproxyexecutor.Options{})
				return string(resp.Payload), err
			},
			hits: func(e *providerFallbackExecutor) []string { return e.ExecuteCalls() },
		},
		{
			name: "execute_count",
			run: func(m *Manager, providers []string) (string, error) {
				resp, err := m.ExecuteCount(context.Background(), providers, cliproxyexecutor.Request{Model: primaryModel}, cliproxyexecutor.Options{})
				return string(resp.Payload), err
			},
			hits: func(e *providerFallbackExecutor) []string { return e.CountCalls() },
		},
		{
			name: "execute_stream",
			run: func(m *Manager, providers []string) (string, error) {
				res, err := m.ExecuteStream(context.Background(), providers, cliproxyexecutor.Request{Model: primaryModel}, cliproxyexecutor.Options{})
				if err != nil {
					return "", err
				}
				var out []byte
				for ch := range res.Chunks {
					if ch.Err != nil {
						return string(out), ch.Err
					}
					out = append(out, ch.Payload...)
				}
				return string(out), nil
			},
			hits: func(e *providerFallbackExecutor) []string { return e.StreamCalls() },
		},
	}

	for _, e := range entries {
		for _, strict := range []bool{true, false} {
			mode := "legacy_preserved"
			wantPrimaryCalls := 5
			if strict {
				mode = "strict_capped"
				wantPrimaryCalls = 3
			}
			t.Run(e.name+"/"+mode, func(t *testing.T) {
				withQuotaCooldownEnabled(t)
				m := NewManager(nil, &RoundRobinSelector{}, nil)
				m.SetRetryConfig(0, 0, 3)
				m.SetStrictMaxRetryCredentials(strict)
				m.SetFallbackChain([]string{fallbackModel}, 5)

				prefix := fmt.Sprintf("%s-%s", e.name, mode)
				providers, execs, fbExec := registerStrictBudgetTestProviders(t, m, prefix, primaryModel, overloadErrs, fallbackModel)

				payload, err := e.run(m, providers)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if len(e.hits(fbExec)) != 1 {
					t.Fatalf("fallback calls = %v, want 1", e.hits(fbExec))
				}
				if payload == "" {
					t.Fatal("expected non-empty fallback payload")
				}

				totalPrimary := 0
				for _, ex := range execs {
					totalPrimary += len(e.hits(ex))
				}
				if totalPrimary != wantPrimaryCalls {
					t.Fatalf("primary attempts = %d, want %d (strict=%v)", totalPrimary, wantPrimaryCalls, strict)
				}
				if strict {
					for i := 0; i < 3; i++ {
						authID := fmt.Sprintf("%s-auth-%d", prefix, i+1)
						auth, ok := m.GetByID(authID)
						if !ok || auth == nil {
							t.Fatalf("missing auth %s", authID)
						}
						blocked, _, _ := isAuthBlockedForModelForRequest(context.Background(), auth, primaryModel, time.Now())
						if !blocked {
							t.Fatalf("expected failed provider auth %s to be in cooldown", authID)
						}
					}
					for i := 3; i < 5; i++ {
						if got := len(e.hits(execs[i])); got != 0 {
							t.Fatalf("expected provider %d not to be called under strict cap, got %d calls", i+1, got)
						}
					}
				}
			})
		}
	}
}

func TestStrictMaxRetryCredentials_StreamFirstChunkErrorCapped(t *testing.T) {
	const (
		primaryModel  = "strict-stream-chunk-primary"
		fallbackModel = "strict-stream-chunk-fallback"
	)

	m := NewManager(nil, &RoundRobinSelector{}, nil)
	m.SetRetryConfig(0, 0, 3)
	m.SetStrictMaxRetryCredentials(true)
	m.SetFallbackChain([]string{fallbackModel}, 5)

	errs := []error{
		&Error{HTTPStatus: http.StatusTooManyRequests, Message: "chunk-429-1"},
		&Error{HTTPStatus: http.StatusServiceUnavailable, Message: "chunk-503-2"},
		&Error{HTTPStatus: http.StatusGatewayTimeout, Message: "chunk-504-3"},
		&Error{HTTPStatus: http.StatusTooManyRequests, Message: "chunk-429-4"},
	}
	providers, execs, fbExec := registerStrictBudgetTestProviders(t, m, "stream-chunk", primaryModel, errs, fallbackModel)
	for i, ex := range execs {
		ex.streamErr = nil
		ex.streamFirstChunkErr = errs[i]
	}

	res, err := m.ExecuteStream(context.Background(), providers, cliproxyexecutor.Request{Model: primaryModel}, cliproxyexecutor.Options{})
	if err != nil {
		t.Fatalf("ExecuteStream error = %v, want fallback success", err)
	}
	var out []byte
	for ch := range res.Chunks {
		if ch.Err != nil {
			t.Fatalf("unexpected chunk err: %v", ch.Err)
		}
		out = append(out, ch.Payload...)
	}
	if len(out) == 0 || len(fbExec.StreamCalls()) != 1 {
		t.Fatalf("fallback stream calls = %v, payload = %q", fbExec.StreamCalls(), string(out))
	}
	totalPrimary := 0
	for _, ex := range execs {
		totalPrimary += len(ex.StreamCalls())
	}
	if totalPrimary != 3 {
		t.Fatalf("primary stream attempts = %d, want 3", totalPrimary)
	}
}

func TestStrictMaxRetryCredentials_MixedErrorsAndCooldownRecovery(t *testing.T) {
	const (
		primaryModel  = "strict-mixed-primary"
		fallbackModel = "strict-mixed-fallback"
	)

	withQuotaCooldownEnabled(t)
	m := NewManager(nil, &RoundRobinSelector{}, nil)
	m.SetRetryConfig(0, 0, 3)
	m.SetStrictMaxRetryCredentials(true)
	m.SetFallbackChain([]string{fallbackModel}, 5)

	mixedErrs := []error{
		&Error{HTTPStatus: http.StatusForbidden, Message: "forbidden-1"},
		&Error{HTTPStatus: http.StatusServiceUnavailable, Message: "busy-2"},
		&Error{HTTPStatus: http.StatusTooManyRequests, Message: "rate-3"},
		&Error{HTTPStatus: http.StatusBadGateway, Message: "bad-4"},
	}
	providers, execs, fbExec := registerStrictBudgetTestProviders(t, m, "mixed", primaryModel, mixedErrs, fallbackModel)

	if _, err := m.Execute(context.Background(), providers, cliproxyexecutor.Request{Model: primaryModel}, cliproxyexecutor.Options{}); err != nil {
		t.Fatalf("Execute error = %v, want fallback success", err)
	}
	if got := len(fbExec.ExecuteCalls()); got != 1 {
		t.Fatalf("fallback calls = %d, want 1", got)
	}
	for i := 0; i < 3; i++ {
		if got := len(execs[i].ExecuteCalls()); got != 1 {
			t.Fatalf("provider %d calls = %d, want 1", i+1, got)
		}
	}
	if got := len(execs[3].ExecuteCalls()); got != 0 {
		t.Fatalf("provider 4 calls = %d, want 0 (strict cap at 3)", got)
	}

	execs[3].mu.Lock()
	execs[3].executeErr = nil
	execs[3].mu.Unlock()

	resp, err := m.Execute(context.Background(), providers, cliproxyexecutor.Request{Model: primaryModel}, cliproxyexecutor.Options{})
	if err != nil {
		t.Fatalf("second Execute error = %v, want p4 success", err)
	}
	if len(resp.Payload) == 0 {
		t.Fatal("expected non-empty second Execute payload")
	}
	if got := len(execs[3].ExecuteCalls()); got != 1 {
		t.Fatalf("provider 4 calls = %d, want 1", got)
	}
}

func TestStrictMaxRetryCredentials_CapsAcrossRequestRetryRoundsAndProviderOverrides(t *testing.T) {
	const (
		primaryModel  = "strict-rounds-primary"
		fallbackModel = "strict-rounds-fallback"
	)

	runMode := func(m *Manager, providers []string, stream bool) (string, error) {
		if !stream {
			resp, err := m.Execute(context.Background(), providers, cliproxyexecutor.Request{Model: primaryModel}, cliproxyexecutor.Options{})
			return string(resp.Payload), err
		}
		res, err := m.ExecuteStream(context.Background(), providers, cliproxyexecutor.Request{Model: primaryModel}, cliproxyexecutor.Options{})
		if err != nil {
			return "", err
		}
		var out []byte
		for ch := range res.Chunks {
			if ch.Err != nil {
				return string(out), ch.Err
			}
			out = append(out, ch.Payload...)
		}
		return string(out), nil
	}
	hitsFor := func(e *providerFallbackExecutor, stream bool) []string {
		if stream {
			return e.StreamCalls()
		}
		return e.ExecuteCalls()
	}

	for _, stream := range []bool{false, true} {
		mode := "execute"
		if stream {
			mode = "execute_stream"
		}
		for _, strict := range []bool{true, false} {
			policyLabel := "legacy_preserved"
			if strict {
				policyLabel = "strict_capped"
			}

			// Sub-budget per round (1 execution/round): verifies cross-round remainingBudget
			// stops retry rounds once cumulative attempts hit max-retry-credentials=3.
			t.Run(mode+"/single_provider_"+policyLabel, func(t *testing.T) {
				withQuotaCooldownEnabled(t)
				withTransientErrorCooldownDisabled(t)
				m := NewManager(nil, &RoundRobinSelector{}, nil)
				m.SetRetryConfig(5, 0, 3)
				m.SetStrictMaxRetryCredentials(strict)
				m.SetFallbackChain([]string{fallbackModel}, 5)

				prefix := fmt.Sprintf("strict-single-%s-%s", mode, policyLabel)
				errs := []error{&Error{HTTPStatus: http.StatusServiceUnavailable, Message: "busy"}}
				providers, execs, fbExec := registerStrictBudgetTestProviders(t, m, prefix, primaryModel, errs, fallbackModel)

				payload, err := runMode(m, providers, stream)
				if err != nil {
					t.Fatalf("%s error = %v, want fallback success", mode, err)
				}
				if payload == "" {
					t.Fatal("expected non-empty fallback payload")
				}
				if got := len(hitsFor(fbExec, stream)); got != 1 {
					t.Fatalf("fallback calls = %d, want 1", got)
				}
				wantCalls := 6
				if strict {
					wantCalls = 3
				}
				if got := len(hitsFor(execs[0], stream)); got != wantCalls {
					t.Fatalf("primary calls = %d, want %d (strict=%v)", got, wantCalls, strict)
				}
			})

			// Sub-budget per round (2 executions/round) with per-provider request_retry=60:
			// verifies remainingBudget (3 -> 1) caps round 1 at 1 execution before fallback.
			t.Run(mode+"/multi_round_override_"+policyLabel, func(t *testing.T) {
				withQuotaCooldownEnabled(t)
				withTransientErrorCooldownDisabled(t)
				m := NewManager(nil, &RoundRobinSelector{}, nil)
				m.SetRetryConfig(0, 0, 3)
				m.SetStrictMaxRetryCredentials(strict)
				m.SetFallbackChain([]string{fallbackModel}, 5)

				reg := registry.GetGlobalRegistry()
				providers := make([]string, 0, 2)
				execs := make([]*providerFallbackExecutor, 0, 2)
				for i := 0; i < 2; i++ {
					prov := fmt.Sprintf("strict-multi-%s-%s-p%d", mode, policyLabel, i+1)
					authID := fmt.Sprintf("strict-multi-%s-%s-auth-%d", mode, policyLabel, i+1)
					errExec := &Error{HTTPStatus: http.StatusServiceUnavailable, Message: fmt.Sprintf("busy-%d", i+1)}
					exec := &providerFallbackExecutor{
						id:         prov,
						executeErr: errExec,
						streamErr:  errExec,
					}
					m.RegisterExecutor(exec)
					if _, errReg := m.Register(context.Background(), &Auth{
						ID:         authID,
						Provider:   prov,
						Status:     StatusActive,
						Metadata:   map[string]any{"request_retry": 60},
						Attributes: map[string]string{"priority": fmt.Sprintf("%d", 100-i)},
					}); errReg != nil {
						t.Fatalf("register %s: %v", authID, errReg)
					}
					reg.RegisterClient(authID, prov, []*registry.ModelInfo{{ID: primaryModel}})
					t.Cleanup(func() { reg.UnregisterClient(authID) })
					providers = append(providers, prov)
					execs = append(execs, exec)
				}

				fbProv := fmt.Sprintf("strict-multi-%s-%s-fb", mode, policyLabel)
				fbAuthID := fmt.Sprintf("strict-multi-%s-%s-fb-auth", mode, policyLabel)
				fbExec := &providerFallbackExecutor{id: fbProv}
				m.RegisterExecutor(fbExec)
				if _, errReg := m.Register(context.Background(), &Auth{ID: fbAuthID, Provider: fbProv, Status: StatusActive}); errReg != nil {
					t.Fatalf("register fallback: %v", errReg)
				}
				reg.RegisterClient(fbAuthID, fbProv, []*registry.ModelInfo{{ID: fallbackModel}})
				t.Cleanup(func() { reg.UnregisterClient(fbAuthID) })

				payload, err := runMode(m, providers, stream)
				if err != nil {
					t.Fatalf("%s error = %v, want fallback success", mode, err)
				}
				if payload == "" {
					t.Fatal("expected non-empty fallback payload")
				}
				if got := len(hitsFor(fbExec, stream)); got != 1 {
					t.Fatalf("fallback calls = %d, want 1", got)
				}
				p1Calls := len(hitsFor(execs[0], stream))
				p2Calls := len(hitsFor(execs[1], stream))
				totalPrimary := p1Calls + p2Calls
				if strict {
					if totalPrimary != 3 || p1Calls != 2 || p2Calls != 1 {
						t.Fatalf("strict primary calls = (p1=%d, p2=%d, total=%d), want (2, 1, 3)", p1Calls, p2Calls, totalPrimary)
					}
				} else {
					if totalPrimary != 122 || p1Calls != 61 || p2Calls != 61 {
						t.Fatalf("legacy primary calls = (p1=%d, p2=%d, total=%d), want (61, 61, 122)", p1Calls, p2Calls, totalPrimary)
					}
				}
			})
		}
	}
}

func TestStrictMaxRetryCredentials_SingleProviderRetriesWithinRemainingBudget(t *testing.T) {
	const model = "strict-single-retry-model"
	withQuotaCooldownEnabled(t)
	withTransientErrorCooldownDisabled(t)
	m := NewManager(nil, &RoundRobinSelector{}, nil)
	m.SetRetryConfig(2, 0, 3)
	m.SetStrictMaxRetryCredentials(true)

	calls := 0
	exec := &customStreamMockExecutor{
		identifier: "single-strict",
		mockCustomErrorExecutor: mockCustomErrorExecutor{
			identifier: "single-strict",
			executeFn: func(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				calls++
				if calls == 1 {
					return cliproxyexecutor.Response{}, customStatusError{
						code: http.StatusServiceUnavailable,
						msg:  "temporarily unavailable",
					}
				}
				return cliproxyexecutor.Response{Payload: []byte("recovered")}, nil
			},
		},
	}
	m.RegisterExecutor(exec)
	authID := "single-strict-auth"
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authID, "single-strict", []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { reg.UnregisterClient(authID) })
	if _, errReg := m.Register(context.Background(), &Auth{ID: authID, Provider: "single-strict", Status: StatusActive}); errReg != nil {
		t.Fatalf("register auth: %v", errReg)
	}

	resp, err := m.Execute(context.Background(), []string{"single-strict"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
	if err != nil {
		t.Fatalf("Execute error = %v, want recovery on second round", err)
	}
	if string(resp.Payload) != "recovered" || calls != 2 {
		t.Fatalf("payload=%q calls=%d, want recovered / 2", string(resp.Payload), calls)
	}
}

func TestStrictMaxRetryCredentials_AttemptBudgetRequiresStrictContext(t *testing.T) {
	executed := map[string]struct{}{"a": {}, "b": {}}
	if attemptBudgetReached(context.Background(), 2, nil, executed) {
		t.Fatal("expected attemptBudgetReached=false without strict round context")
	}

	roundCtx, roundCount := withStrictRoundExecutions(context.Background())
	if !attemptBudgetReached(roundCtx, 2, nil, executed) {
		t.Fatal("expected attemptBudgetReached=true when strict round context is present")
	}

	plainExecuted := map[string]struct{}{}
	recordStrictRoundExecution(context.Background(), plainExecuted, "a")
	if len(plainExecuted) != 0 {
		t.Fatalf("expected plain context not to record strict round execution, got %+v", plainExecuted)
	}

	strictExecuted := map[string]struct{}{}
	recordStrictRoundExecution(roundCtx, strictExecuted, "a")
	recordStrictRoundExecution(roundCtx, strictExecuted, "a")
	if len(strictExecuted) != 1 || roundCount.Load() != 1 {
		t.Fatalf("strictExecuted=%d roundCount=%d, want (1, 1)", len(strictExecuted), roundCount.Load())
	}

	clearedCtx := withoutStrictRoundExecutions(roundCtx)
	if attemptBudgetReached(clearedCtx, 2, nil, executed) {
		t.Fatal("expected withoutStrictRoundExecutions to clear strict context")
	}
}

type strictHomeSequenceDispatcher struct {
	authIDs []string
	calls   atomic.Int32
}

func (*strictHomeSequenceDispatcher) HeartbeatOK() bool { return true }

func (d *strictHomeSequenceDispatcher) RPopAuth(context.Context, string, string, http.Header, int) ([]byte, error) {
	idx := int(d.calls.Add(1)) - 1
	if idx < 0 || idx >= len(d.authIDs) {
		return []byte(`{"error":{"type":"no_auth","message":"exhausted"}}`), nil
	}
	return json.Marshal(homeAuthDispatchResponse{Auth: Auth{
		ID:       d.authIDs[idx],
		Provider: "strict-home-test",
		Status:   StatusActive,
	}})
}

func (*strictHomeSequenceDispatcher) AbortAmbiguousDispatch() {}

type strictHomeSequenceExecutor struct {
	mu    sync.Mutex
	calls []string
}

func (*strictHomeSequenceExecutor) Identifier() string { return "strict-home-test" }

func (e *strictHomeSequenceExecutor) Execute(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.mu.Lock()
	e.calls = append(e.calls, auth.ID)
	e.mu.Unlock()
	cliproxyexecutor.MarkUpstreamAttempt(ctx)
	if auth.ID != "home-c" {
		return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "busy-" + auth.ID}
	}
	return cliproxyexecutor.Response{Payload: []byte(auth.ID)}, nil
}

func (e *strictHomeSequenceExecutor) ExecuteStream(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	e.mu.Lock()
	e.calls = append(e.calls, auth.ID)
	e.mu.Unlock()
	cliproxyexecutor.MarkUpstreamAttempt(ctx)
	if auth.ID != "home-c" {
		return nil, &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "busy-" + auth.ID}
	}
	ch := make(chan cliproxyexecutor.StreamChunk, 1)
	ch <- cliproxyexecutor.StreamChunk{Payload: []byte(auth.ID)}
	close(ch)
	return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
}

func (*strictHomeSequenceExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (*strictHomeSequenceExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (*strictHomeSequenceExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func (e *strictHomeSequenceExecutor) Calls() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]string, len(e.calls))
	copy(out, e.calls)
	return out
}

func TestStrictMaxRetryCredentials_ExcludedInHomeMode(t *testing.T) {
	for _, stream := range []bool{false, true} {
		mode := "execute"
		if stream {
			mode = "execute_stream"
		}
		t.Run(mode, func(t *testing.T) {
			withQuotaCooldownEnabled(t)
			withTransientErrorCooldownDisabled(t)

			m := NewManager(nil, &RoundRobinSelector{}, nil)
			m.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
			m.SetRetryConfig(2, 0, 1)
			m.SetStrictMaxRetryCredentials(true)
			m.PublishHomeDispatch(&strictHomeSequenceDispatcher{authIDs: []string{"home-a", "home-b", "home-c"}}, executionregistry.New(), 1)
			exec := &strictHomeSequenceExecutor{}
			m.RegisterExecutor(exec)

			var payload string
			var err error
			if stream {
				var res *cliproxyexecutor.StreamResult
				res, err = m.ExecuteStream(context.Background(), []string{"strict-home-test"}, cliproxyexecutor.Request{Model: "home-model"}, cliproxyexecutor.Options{Stream: true})
				if err == nil {
					var out []byte
					for ch := range res.Chunks {
						if ch.Err != nil {
							err = ch.Err
							break
						}
						out = append(out, ch.Payload...)
					}
					payload = string(out)
				}
			} else {
				var resp cliproxyexecutor.Response
				resp, err = m.Execute(context.Background(), []string{"strict-home-test"}, cliproxyexecutor.Request{Model: "home-model"}, cliproxyexecutor.Options{})
				payload = string(resp.Payload)
			}
			if err != nil {
				t.Fatalf("%s error = %v, want home-c success", mode, err)
			}
			if payload != "home-c" {
				t.Fatalf("%s payload = %q, want home-c", mode, payload)
			}
			got := exec.Calls()
			if len(got) != 3 || got[0] != "home-a" || got[1] != "home-b" || got[2] != "home-c" {
				t.Fatalf("%s calls = %v, want [home-a home-b home-c]", mode, got)
			}
		})
	}
}

func TestStrictMaxRetryCredentials_RequestScopedContinueCapped(t *testing.T) {
	const (
		primaryModel  = "strict-rse-continue-primary"
		fallbackModel = "strict-rse-continue-fallback"
	)

	cases := []struct {
		name       string
		stream     bool
		firstChunk bool
	}{
		{name: "execute", stream: false, firstChunk: false},
		{name: "execute_stream_start", stream: true, firstChunk: false},
		{name: "execute_stream_first_chunk", stream: true, firstChunk: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withQuotaCooldownEnabled(t)
			withTransientErrorCooldownDisabled(t)

			m := NewManager(nil, &RoundRobinSelector{}, nil)
			m.SetRetryConfig(0, 0, 2)
			m.SetStrictMaxRetryCredentials(true)
			m.SetFallbackChain([]string{fallbackModel}, 5)

			reg := registry.GetGlobalRegistry()
			providers := make([]string, 0, 4)
			execs := make([]*providerFallbackExecutor, 0, 4)
			rules := []internalconfig.RequestScopedErrorRule{{
				Status: http.StatusBadRequest,
				Match:  []string{"strict_continue_400"},
				Action: RequestScopedActionContinue,
			}}
			for i := 0; i < 4; i++ {
				prov := fmt.Sprintf("strict-rse-%s-p%d", tc.name, i+1)
				authID := fmt.Sprintf("strict-rse-%s-auth-%d", tc.name, i+1)
				errExec := &Error{HTTPStatus: http.StatusBadRequest, Message: "strict_continue_400"}
				exec := &providerFallbackExecutor{id: prov, executeErr: errExec}
				if tc.firstChunk {
					exec.streamFirstChunkErr = errExec
				} else {
					exec.streamErr = errExec
				}
				m.RegisterExecutor(exec)
				if _, errReg := m.Register(context.Background(), &Auth{
					ID:         authID,
					Provider:   prov,
					Status:     StatusActive,
					Metadata:   map[string]any{"request_scoped_errors": rules},
					Attributes: map[string]string{"priority": fmt.Sprintf("%d", 100-i)},
				}); errReg != nil {
					t.Fatalf("register %s: %v", authID, errReg)
				}
				reg.RegisterClient(authID, prov, []*registry.ModelInfo{{ID: primaryModel}})
				t.Cleanup(func() { reg.UnregisterClient(authID) })
				providers = append(providers, prov)
				execs = append(execs, exec)
			}

			fbProv := fmt.Sprintf("strict-rse-%s-fb", tc.name)
			fbAuthID := fmt.Sprintf("strict-rse-%s-fb-auth", tc.name)
			fbExec := &providerFallbackExecutor{id: fbProv}
			m.RegisterExecutor(fbExec)
			if _, errReg := m.Register(context.Background(), &Auth{ID: fbAuthID, Provider: fbProv, Status: StatusActive}); errReg != nil {
				t.Fatalf("register fallback: %v", errReg)
			}
			reg.RegisterClient(fbAuthID, fbProv, []*registry.ModelInfo{{ID: fallbackModel}})
			t.Cleanup(func() { reg.UnregisterClient(fbAuthID) })

			var payload string
			var err error
			if !tc.stream {
				var resp cliproxyexecutor.Response
				resp, err = m.Execute(context.Background(), providers, cliproxyexecutor.Request{Model: primaryModel}, cliproxyexecutor.Options{})
				payload = string(resp.Payload)
			} else {
				var res *cliproxyexecutor.StreamResult
				res, err = m.ExecuteStream(context.Background(), providers, cliproxyexecutor.Request{Model: primaryModel}, cliproxyexecutor.Options{})
				if err == nil {
					var out []byte
					for ch := range res.Chunks {
						if ch.Err != nil {
							err = ch.Err
							break
						}
						out = append(out, ch.Payload...)
					}
					payload = string(out)
				}
			}
			if err != nil {
				t.Fatalf("%s error = %v, want fallback success", tc.name, err)
			}
			if payload == "" {
				t.Fatalf("%s expected non-empty fallback payload", tc.name)
			}

			fbCalls := len(fbExec.ExecuteCalls())
			if tc.stream {
				fbCalls = len(fbExec.StreamCalls())
			}
			if fbCalls != 1 {
				t.Fatalf("%s fallback calls = %d, want 1", tc.name, fbCalls)
			}

			totalPrimary := 0
			for _, ex := range execs {
				if tc.stream {
					totalPrimary += len(ex.StreamCalls())
				} else {
					totalPrimary += len(ex.ExecuteCalls())
				}
			}
			if totalPrimary != 2 {
				t.Fatalf("%s primary calls = %d, want 2 (strict max-retry-credentials=2)", tc.name, totalPrimary)
			}
		})
	}
}
