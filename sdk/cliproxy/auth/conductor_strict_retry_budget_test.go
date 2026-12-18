package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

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

	for _, stream := range []bool{false, true} {
		mode := "execute"
		if stream {
			mode = "execute_stream"
		}
		t.Run(mode, func(t *testing.T) {
			m := NewManager(nil, &RoundRobinSelector{}, nil)
			m.SetRetryConfig(2, 10*time.Second, 3)
			m.SetStrictMaxRetryCredentials(true)
			m.SetFallbackChain([]string{fallbackModel}, 5)

			reg := registry.GetGlobalRegistry()
			providers := make([]string, 0, 6)
			execs := make([]*providerFallbackExecutor, 0, 6)
			for i := 0; i < 6; i++ {
				prov := fmt.Sprintf("strict-round-%s-p%d", mode, i+1)
				authID := fmt.Sprintf("strict-round-%s-auth-%d", mode, i+1)
				errExec := &Error{HTTPStatus: http.StatusTooManyRequests, Message: fmt.Sprintf("rate-%d", i+1)}
				exec := &providerFallbackExecutor{
					id:         prov,
					executeErr: errExec,
					streamErr:  errExec,
				}
				m.RegisterExecutor(exec)
				meta := map[string]any(nil)
				if i >= 3 {
					meta = map[string]any{"request_retry": 60}
				}
				if _, errReg := m.Register(context.Background(), &Auth{
					ID:         authID,
					Provider:   prov,
					Status:     StatusActive,
					Metadata:   meta,
					Attributes: map[string]string{"priority": fmt.Sprintf("%d", 100-i)},
				}); errReg != nil {
					t.Fatalf("register %s: %v", authID, errReg)
				}
				reg.RegisterClient(authID, prov, []*registry.ModelInfo{{ID: primaryModel}})
				t.Cleanup(func() { reg.UnregisterClient(authID) })
				providers = append(providers, prov)
				execs = append(execs, exec)
			}

			fbProv := fmt.Sprintf("strict-round-%s-fb", mode)
			fbAuthID := fmt.Sprintf("strict-round-%s-fb-auth", mode)
			fbExec := &providerFallbackExecutor{id: fbProv}
			m.RegisterExecutor(fbExec)
			if _, errReg := m.Register(context.Background(), &Auth{ID: fbAuthID, Provider: fbProv, Status: StatusActive}); errReg != nil {
				t.Fatalf("register fallback: %v", errReg)
			}
			reg.RegisterClient(fbAuthID, fbProv, []*registry.ModelInfo{{ID: fallbackModel}})
			t.Cleanup(func() { reg.UnregisterClient(fbAuthID) })

			if stream {
				res, err := m.ExecuteStream(context.Background(), providers, cliproxyexecutor.Request{Model: primaryModel}, cliproxyexecutor.Options{})
				if err != nil {
					t.Fatalf("ExecuteStream error = %v, want fallback success", err)
				}
				for ch := range res.Chunks {
					if ch.Err != nil {
						t.Fatalf("unexpected chunk error: %v", ch.Err)
					}
				}
				if got := len(fbExec.StreamCalls()); got != 1 {
					t.Fatalf("fallback stream calls = %d, want 1", got)
				}
				totalPrimary := 0
				for i, ex := range execs {
					c := len(ex.StreamCalls())
					totalPrimary += c
					if i >= 3 && c != 0 {
						t.Fatalf("provider %d stream calls = %d, want 0", i+1, c)
					}
				}
				if totalPrimary != 3 {
					t.Fatalf("total primary stream attempts = %d, want 3", totalPrimary)
				}
			} else {
				if _, err := m.Execute(context.Background(), providers, cliproxyexecutor.Request{Model: primaryModel}, cliproxyexecutor.Options{}); err != nil {
					t.Fatalf("Execute error = %v, want fallback success", err)
				}
				if got := len(fbExec.ExecuteCalls()); got != 1 {
					t.Fatalf("fallback execute calls = %d, want 1", got)
				}
				totalPrimary := 0
				for i, ex := range execs {
					c := len(ex.ExecuteCalls())
					totalPrimary += c
					if i >= 3 && c != 0 {
						t.Fatalf("provider %d execute calls = %d, want 0", i+1, c)
					}
				}
				if totalPrimary != 3 {
					t.Fatalf("total primary execute attempts = %d, want 3", totalPrimary)
				}
			}
		})
	}
}

func TestStrictMaxRetryCredentials_SingleProviderRetriesWithinRemainingBudget(t *testing.T) {
	const model = "strict-single-retry-model"
	m := NewManager(nil, &RoundRobinSelector{}, nil)
	m.SetRetryConfig(2, time.Second, 3)
	m.SetStrictMaxRetryCredentials(true)

	withQuotaCooldownEnabled(t)
	calls := 0
	shortHint := time.Millisecond
	exec := &customStreamMockExecutor{
		identifier: "single-strict",
		mockCustomErrorExecutor: mockCustomErrorExecutor{
			identifier: "single-strict",
			executeFn: func(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				calls++
				if calls == 1 {
					return cliproxyexecutor.Response{}, customStatusError{
						code:       http.StatusServiceUnavailable,
						msg:        "temporarily unavailable",
						retryAfter: &shortHint,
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
