package auth

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func windowsCodexTLSHandshakeError() error {
	return &url.Error{
		Op:  "Post",
		URL: "https://chatgpt.com/backend-api/codex/responses",
		Err: fmt.Errorf("tls: TLS handshake: %w", &net.OpError{
			Op:     "read",
			Net:    "tcp",
			Source: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1},
			Addr:   &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 2},
			Err:    errors.New("wsarecv: A connection attempt failed because the connected party did not properly respond after a period of time, or established connection failed because connected host has failed to respond."),
		}),
	}
}

func dialRefusedError() error {
	return &url.Error{
		Op:  "Post",
		URL: "https://chatgpt.com/backend-api/codex/responses",
		Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED},
	}
}

func TestManager_ShouldRetryAfterError_RetriesPreHTTPTransportFailure(t *testing.T) {
	m := NewManager(nil, nil, nil)
	m.SetRetryConfig(1, 0, 0)
	model := "gpt-transport-retry-" + uuid.NewString()
	authID := "transport-retry-" + uuid.NewString()
	registry.GetGlobalRegistry().RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
	if _, errRegister := m.Register(context.Background(), &Auth{ID: authID, Provider: "codex"}); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}

	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "windows tls handshake", err: windowsCodexTLSHandshakeError(), want: true},
		{name: "dial refused", err: dialRefusedError(), want: true},
		{name: "unexpected eof", err: io.ErrUnexpectedEOF, want: true},
		{name: "http2 force closed", err: errors.New("http2: client connection force closed via ClientConn.Close"), want: true},
		{name: "http2 conn closed", err: &url.Error{Op: "Post", URL: "https://example.com", Err: errors.New("http2: client conn is closed")}, want: true},
		{name: "unauthorized", err: &Error{HTTPStatus: http.StatusUnauthorized, Message: "unauthorized"}, want: false},
		{name: "canceled", err: context.Canceled, want: false},
		{name: "certificate", err: &url.Error{Op: "Post", URL: "https://chatgpt.com/backend-api/codex/responses", Err: x509.UnknownAuthorityError{}}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wait, shouldRetry := m.shouldRetryAfterError(tc.err, 0, []string{"codex"}, model, 0)
			if shouldRetry != tc.want {
				t.Fatalf("shouldRetryAfterError() = (%v, %t), want retry %t", wait, shouldRetry, tc.want)
			}
			if tc.want && wait != 0 {
				t.Fatalf("shouldRetryAfterError() wait = %v, want 0", wait)
			}
			if tc.want {
				if _, shouldRetry = m.shouldRetryAfterError(tc.err, 1, []string{"codex"}, model, 0); shouldRetry {
					t.Fatal("transport retried after the configured additional round")
				}
			}
		})
	}
}

// TestConfiguredTLSHandshakeTimeoutIsRetryable pins the Issue #6615 retry
// contract: an internal establishment deadline is a transient pre-HTTP
// failure even though its chain contains context.DeadlineExceeded, while
// caller-owned deadline and cancellation shapes remain non-retryable.
func TestConfiguredTLSHandshakeTimeoutIsRetryable(t *testing.T) {
	configuredClaudeErr := &url.Error{
		Op:  "Post",
		URL: "https://api.anthropic.com/v1/messages",
		Err: fmt.Errorf("claude tls: handshake upstream: %w", cliproxyexecutor.NewConfiguredTLSHandshakeTimeoutError(context.DeadlineExceeded)),
	}
	configuredChromeErr := &url.Error{
		Op:  "Post",
		URL: "https://chatgpt.com/backend-api/codex/responses",
		Err: fmt.Errorf("utls: TLS handshake: %w", cliproxyexecutor.NewConfiguredTLSHandshakeTimeoutError(context.DeadlineExceeded)),
	}
	tests := []struct {
		name      string
		err       error
		wantRetry bool
	}{
		{
			name:      "claude configured handshake timeout",
			err:       configuredClaudeErr,
			wantRetry: true,
		},
		{
			name:      "chrome configured handshake timeout",
			err:       configuredChromeErr,
			wantRetry: true,
		},
		{
			name: "caller deadline stays non retryable",
			err: &url.Error{
				Op:  "Post",
				URL: "https://api.anthropic.com/v1/messages",
				Err: context.DeadlineExceeded,
			},
			wantRetry: false,
		},
		{
			name: "percent encoded marker is not trusted",
			err: &url.Error{
				Op:  "Post",
				URL: "https://api.anthropic.com/v1/messages",
				Err: fmt.Errorf("tls%%20handshake%%20timeout: %w", context.DeadlineExceeded),
			},
			wantRetry: false,
		},
		{
			name: "plaintext timeout phrase is not trusted",
			err: &url.Error{
				Op:  "Post",
				URL: "https://api.anthropic.com/v1/messages",
				Err: fmt.Errorf("external transport tls handshake timeout: %w", context.DeadlineExceeded),
			},
			wantRetry: false,
		},
		{
			name: "caller cancellation stays non retryable",
			err: &url.Error{
				Op:  "Post",
				URL: "https://api.anthropic.com/v1/messages",
				Err: context.Canceled,
			},
			wantRetry: false,
		},
		{
			name: "caller cancellation joined with configured timeout stays non retryable",
			err: &url.Error{
				Op:  "Post",
				URL: "https://api.anthropic.com/v1/messages",
				Err: errors.Join(cliproxyexecutor.NewConfiguredTLSHandshakeTimeoutError(context.DeadlineExceeded), context.Canceled),
			},
			wantRetry: false,
		},
		{
			name: "caller deadline joined with configured timeout stays non retryable",
			err: &url.Error{
				Op:  "Post",
				URL: "https://api.anthropic.com/v1/messages",
				Err: errors.Join(cliproxyexecutor.NewConfiguredTLSHandshakeTimeoutError(context.DeadlineExceeded), context.DeadlineExceeded),
			},
			wantRetry: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isTransientTransportError(tt.err); got != tt.wantRetry {
				t.Fatalf("isTransientTransportError(%v) = %t, want %t", tt.err, got, tt.wantRetry)
			}
			if got := isRequestRetryRoundError(tt.err); got != tt.wantRetry {
				t.Fatalf("isRequestRetryRoundError(%v) = %t, want %t", tt.err, got, tt.wantRetry)
			}
			resultErr := resultErrorFromError(tt.err)
			if resultErr == nil {
				t.Fatalf("resultErrorFromError(%v) = nil", tt.err)
			}
			if tt.wantRetry {
				if resultErr.Code != transientTransportErrorCode {
					t.Fatalf("result code = %q, want %q", resultErr.Code, transientTransportErrorCode)
				}
				if !isTransientTransportResultError(resultErr) {
					t.Fatalf("isTransientTransportResultError(%#v) = false, want true", resultErr)
				}
				if isConnectionLifecycleResultError(resultErr) {
					t.Fatalf("configured handshake timeout became a connection-lifecycle result: %#v", resultErr)
				}
			} else if resultErr.Code == transientTransportErrorCode {
				t.Fatalf("caller-owned context error became transient transport: %#v", resultErr)
			}
			if !tt.wantRetry && isTransientTransportResultError(resultErr) {
				t.Fatalf("message-only fallback promoted a non-retryable error: %#v", resultErr)
			}
		})
	}
}

// assertModelTransientCooldown checks that the model state carries the
// configured transient cooldown (at most wantSeconds) after a transport failure.
func assertModelTransientCooldown(t *testing.T, m *Manager, authID, model string, wantSeconds int) {
	t.Helper()
	updated, ok := m.GetByID(authID)
	if !ok || updated == nil {
		t.Fatalf("expected auth to be present")
	}
	state := updated.ModelStates[model]
	if state == nil || !state.Unavailable {
		t.Fatalf("expected model %s to be in transient cooldown, got %#v", model, state)
	}
	remaining := time.Until(state.NextRetryAfter)
	want := time.Duration(wantSeconds) * time.Second
	if remaining < want-2*time.Second || remaining > want {
		t.Fatalf("model cooldown remaining = %v, want within [%v, %v]", remaining, want-2*time.Second, want)
	}
}

func registerTransportTestAuths(t *testing.T, manager *Manager, provider, model, prefix string, count int) []string {
	t.Helper()
	ids := make([]string, 0, count)
	for i := 0; i < count; i++ {
		authID := fmt.Sprintf("%s-%d-%s", prefix, i, uuid.NewString())
		registry.GetGlobalRegistry().RegisterClient(authID, provider, []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
		if _, errRegister := manager.Register(context.Background(), &Auth{ID: authID, Provider: provider}); errRegister != nil {
			t.Fatalf("register auth: %v", errRegister)
		}
		ids = append(ids, authID)
	}
	return ids
}

func TestManager_MarkResult_PreHTTPTransportFailureCoolsLikeTransientError(t *testing.T) {
	previous := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previous) })

	prevTransient := transientErrorCooldownSeconds.Load()
	SetTransientErrorCooldownSeconds(5)
	t.Cleanup(func() { transientErrorCooldownSeconds.Store(prevTransient) })

	model := "gpt-6-astra"
	cases := []struct {
		name string
		err  *Error
	}{
		{name: "typed tls handshake", err: resultErrorFromError(windowsCodexTLSHandshakeError())},
		{name: "connection reset message", err: &Error{Message: "connection reset"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManager(nil, nil, nil)
			auth := &Auth{ID: "auth-transport-" + uuid.NewString(), Provider: "codex"}
			if _, errRegister := m.Register(context.Background(), auth); errRegister != nil {
				t.Fatalf("register auth: %v", errRegister)
			}
			m.MarkResult(context.Background(), Result{
				AuthID:   auth.ID,
				Provider: auth.Provider,
				Model:    model,
				Success:  false,
				Error:    tc.err,
			})
			assertModelTransientCooldown(t, m, auth.ID, model, 5)
		})
	}
}

func TestExecuteRetriesPreHTTPTransportFailureOnNextCredential(t *testing.T) {
	previous := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previous) })

	manager := NewManager(nil, nil, nil)
	manager.SetRetryConfig(1, 0, 0)
	executor := &transportThenSuccessExecutor{
		identifier: "codex",
		fail:       windowsCodexTLSHandshakeError(),
	}
	manager.RegisterExecutor(executor)

	model := "gpt-6-astra-" + uuid.NewString()
	authIDs := registerTransportTestAuths(t, manager, "codex", model, "codex-transport", 2)

	resp, errExecute := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
	if errExecute != nil {
		t.Fatalf("Execute() error = %v, want success after transport retry", errExecute)
	}
	if string(resp.Payload) != "ok" {
		t.Fatalf("Execute() payload = %q, want %q", resp.Payload, "ok")
	}
	if calls := executor.callCount(); calls != 2 {
		t.Fatalf("executor calls = %d, want 2", calls)
	}
	cooled := 0
	for _, authID := range authIDs {
		if updated, ok := manager.GetByID(authID); ok && updated != nil {
			if state := updated.ModelStates[model]; state != nil && state.Unavailable {
				cooled++
			}
		}
	}
	if cooled != 1 {
		t.Fatalf("cooled credentials = %d, want exactly the failed one", cooled)
	}
}

func TestManager_HTTP2ClosedConnectionRespectsRequestRetry(t *testing.T) {
	previous := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previous) })

	for _, message := range []string{
		"http2: client connection force closed via ClientConn.Close",
		"http2: client conn is closed",
	} {
		for _, kind := range []string{"execute", "stream", "count"} {
			for _, retries := range []int{0, 1} {
				t.Run(fmt.Sprintf("%s/%s/retries=%d", message, kind, retries), func(t *testing.T) {
					m := NewManager(nil, nil, nil)
					m.SetRetryConfig(retries, 0, 0)
					executor := &transportThenSuccessExecutor{identifier: "openai-compatibility", fail: errors.New(message)}
					m.RegisterExecutor(executor)
					model := "http2-retry-" + uuid.NewString()
					authID := "http2-auth-" + uuid.NewString()
					registry.GetGlobalRegistry().RegisterClient(authID, executor.Identifier(), []*registry.ModelInfo{{ID: model}})
					t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
					if _, errRegister := m.Register(context.Background(), &Auth{ID: authID, Provider: executor.Identifier()}); errRegister != nil {
						t.Fatalf("register auth: %v", errRegister)
					}
					call := func() error {
						providers := []string{executor.Identifier()}
						req := cliproxyexecutor.Request{Model: model}
						switch kind {
						case "execute":
							_, errExecute := m.Execute(context.Background(), providers, req, cliproxyexecutor.Options{})
							return errExecute
						case "stream":
							stream, errStream := m.ExecuteStream(context.Background(), providers, req, cliproxyexecutor.Options{})
							if errStream != nil {
								return errStream
							}
							for chunk := range stream.Chunks {
								if chunk.Err != nil {
									return chunk.Err
								}
							}
							return nil
						default:
							_, errCount := m.ExecuteCount(context.Background(), providers, req, cliproxyexecutor.Options{})
							return errCount
						}
					}
					errCall := call()
					assertNoCooldown(t, m, authID, model)
					if retries == 0 {
						if !errors.Is(errCall, executor.fail) || executor.callCount() != 1 {
							t.Fatalf("retry disabled: error = %v, calls = %d; want original error and one call", errCall, executor.callCount())
						}
						if errNext := call(); errNext != nil {
							t.Fatalf("next request on the same credential: %v", errNext)
						}
					} else if errCall != nil {
						t.Fatalf("request failed instead of using its retry round: %v", errCall)
					}
					if executor.callCount() != 2 {
						t.Fatalf("executor calls = %d, want 2", executor.callCount())
					}
					assertNoCooldown(t, m, authID, model)
				})
			}
		}
	}
}

func TestExecuteCoolsOnlyFailedCredentialOnPreHTTPTransportFailure(t *testing.T) {
	previous := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previous) })

	manager := NewManager(nil, nil, nil)
	manager.SetRetryConfig(0, 0, 0)
	executor := &transportThenSuccessExecutor{
		identifier: "codex",
		fail:       windowsCodexTLSHandshakeError(),
	}
	manager.RegisterExecutor(executor)

	model := "gpt-6-astra-" + uuid.NewString()
	authIDs := registerTransportTestAuths(t, manager, "codex", model, "codex-transport-poison", 2)

	req := cliproxyexecutor.Request{Model: model}
	if _, errExecute := manager.Execute(context.Background(), []string{"codex"}, req, cliproxyexecutor.Options{}); errExecute != nil {
		t.Fatalf("first Execute() error = %v, want failover to the second credential", errExecute)
	}
	failedCooled := 0
	cooledAuthID := ""
	for _, authID := range authIDs {
		if updated, ok := manager.GetByID(authID); ok && updated != nil {
			if state := updated.ModelStates[model]; state != nil && state.Unavailable {
				failedCooled++
				cooledAuthID = authID
			}
		}
	}
	if failedCooled != 1 {
		t.Fatalf("cooled credentials after first failure = %d, want 1", failedCooled)
	}
	if calls := executor.callCount(); calls != 2 {
		t.Fatalf("executor calls after first Execute = %d, want 2", calls)
	}

	resp, errExecute := manager.Execute(context.Background(), []string{"codex"}, req, cliproxyexecutor.Options{})
	if errExecute != nil {
		t.Fatalf("second Execute() error = %v, want success on the still-available credential", errExecute)
	}
	if string(resp.Payload) != "ok" {
		t.Fatalf("second Execute() payload = %q, want %q", resp.Payload, "ok")
	}
	if calls := executor.callCount(); calls != 3 {
		t.Fatalf("executor calls = %d, want 3", calls)
	}
	if updated, ok := manager.GetByID(cooledAuthID); !ok || updated == nil || updated.ModelStates[model] == nil || !updated.ModelStates[model].Unavailable {
		t.Fatalf("credential %s must stay cooled after the second Execute", cooledAuthID)
	}
}

// TestMarkResult_PreHTTPTransportFailureCooldownScope pins which failures the
// transient cooldown covers: generic providers cool at both model and auth
// level, while Antigravity and status-bearing transient_transport errors
// (Gemini zero-output 502) keep skipping cooldown.
func TestMarkResult_PreHTTPTransportFailureCooldownScope(t *testing.T) {
	previous := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previous) })
	prevTransient := transientErrorCooldownSeconds.Load()
	SetTransientErrorCooldownSeconds(5)
	t.Cleanup(func() { transientErrorCooldownSeconds.Store(prevTransient) })

	headerTimeout := func() *Error {
		return resultErrorFromError(&url.Error{Op: "Post", URL: "https://upstream.example/v1/responses", Err: http2ResponseHeaderTimeoutError{}})
	}
	zeroOutput502 := func() *Error {
		return &Error{Code: transientTransportErrorCode, Message: "zero output", HTTPStatus: http.StatusBadGateway}
	}
	cases := []struct {
		name     string
		provider string
		model    string
		err      *Error
		wantCool bool
	}{
		{name: "generic model level", provider: "openai-compatible-test", model: "m", err: headerTimeout(), wantCool: true},
		{name: "generic auth level", provider: "openai-compatible-test", model: "", err: headerTimeout(), wantCool: true},
		{name: "antigravity model level", provider: "antigravity", model: "m", err: headerTimeout()},
		{name: "antigravity padded mixed case", provider: " Antigravity ", model: "m", err: headerTimeout()},
		{name: "antigravity auth level", provider: "antigravity", model: "", err: headerTimeout()},
		{name: "status bearing transient_transport model level", provider: "gemini", model: "m", err: zeroOutput502()},
		{name: "status bearing transient_transport auth level", provider: "gemini", model: "", err: zeroOutput502()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManager(nil, nil, nil)
			auth := &Auth{ID: "auth-scope-" + uuid.NewString(), Provider: tc.provider}
			if _, errRegister := m.Register(context.Background(), auth); errRegister != nil {
				t.Fatalf("register auth: %v", errRegister)
			}
			m.MarkResult(context.Background(), Result{AuthID: auth.ID, Provider: auth.Provider, Model: tc.model, Error: tc.err})
			updated, ok := m.GetByID(auth.ID)
			if !ok || updated == nil {
				t.Fatal("expected auth to be present")
			}
			if tc.model != "" {
				if tc.wantCool {
					assertModelTransientCooldown(t, m, auth.ID, tc.model, 5)
				} else {
					assertNoCooldown(t, m, auth.ID, tc.model)
				}
				return
			}
			cooled := !updated.NextRetryAfter.IsZero()
			if cooled != tc.wantCool {
				t.Fatalf("auth-level cooled = %t (NextRetryAfter=%v), want %t", cooled, updated.NextRetryAfter, tc.wantCool)
			}
			if tc.wantCool {
				if remaining := time.Until(updated.NextRetryAfter); remaining < 3*time.Second || remaining > 5*time.Second {
					t.Fatalf("auth cooldown remaining = %v, want about 5s", remaining)
				}
			}
		})
	}
}

// http2ResponseHeaderTimeoutError mimics the x/net/http2 timeout surfaced when
// an upstream accepts the connection but never sends response headers.
type http2ResponseHeaderTimeoutError struct{}

func (http2ResponseHeaderTimeoutError) Error() string {
	return "http2: timeout awaiting response headers"
}
func (http2ResponseHeaderTimeoutError) Timeout() bool   { return true }
func (http2ResponseHeaderTimeoutError) Temporary() bool { return true }

// TestManager_MarkResult_HTTP2ResponseHeaderTimeoutUsesDefaultTransientCooldown
// pins the default 60s transient cooldown for the pre-HTTP timeout that
// production hit on an OpenAI-compatible provider.
func TestManager_MarkResult_HTTP2ResponseHeaderTimeoutUsesDefaultTransientCooldown(t *testing.T) {
	previous := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previous) })
	prevTransient := transientErrorCooldownSeconds.Load()
	SetTransientErrorCooldownSeconds(0)
	t.Cleanup(func() { transientErrorCooldownSeconds.Store(prevTransient) })

	resultErr := resultErrorFromError(&url.Error{Op: "Post", URL: "https://upstream.example/v1/responses", Err: http2ResponseHeaderTimeoutError{}})
	if resultErr.Code != transientTransportErrorCode {
		t.Fatalf("result code = %q, want %q", resultErr.Code, transientTransportErrorCode)
	}

	model := "responses-model"
	m := NewManager(nil, nil, nil)
	auth := &Auth{ID: "auth-http2-header-timeout-" + uuid.NewString(), Provider: "openai-compatible-test"}
	if _, errRegister := m.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	m.MarkResult(context.Background(), Result{AuthID: auth.ID, Provider: auth.Provider, Model: model, Error: resultErr})

	assertModelTransientCooldown(t, m, auth.ID, model, int(transientErrorCooldown/time.Second))
	updated, _ := m.GetByID(auth.ID)
	if remaining := time.Until(updated.ModelStates[model].NextRetryAfter); remaining < 50*time.Second {
		t.Fatalf("model cooldown remaining = %v, want about the 60s default", remaining)
	}
}

// alwaysFailExecutor is local to the configured-handshake retry-round test
// because transportThenSuccessExecutor intentionally fails only once.
type alwaysFailExecutor struct {
	identifier string
	fail       error
	calls      int
}

func (e *alwaysFailExecutor) Identifier() string { return e.identifier }

func (e *alwaysFailExecutor) Execute(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.calls++
	return cliproxyexecutor.Response{}, e.fail
}

func (e *alwaysFailExecutor) ExecuteStream(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	e.calls++
	return nil, e.fail
}

func (*alwaysFailExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (e *alwaysFailExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.calls++
	return cliproxyexecutor.Response{}, e.fail
}

func (*alwaysFailExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func (e *alwaysFailExecutor) callCount() int { return e.calls }

// TestExecuteRetriesConfiguredClaudeHandshakeTimeoutToConfiguredRounds
// verifies the complete request-retry round behavior with one credential:
// request-retry 3 means the initial attempt plus three additional rounds,
// and a caller deadline with the same retry setting still runs only once.
func TestExecuteRetriesConfiguredClaudeHandshakeTimeoutToConfiguredRounds(t *testing.T) {
	previous := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previous) })

	configuredErr := &url.Error{
		Op:  "Post",
		URL: "https://api.anthropic.com/v1/messages",
		Err: fmt.Errorf("claude tls: handshake upstream: %w", cliproxyexecutor.NewConfiguredTLSHandshakeTimeoutError(context.DeadlineExceeded)),
	}
	tests := []struct {
		name      string
		err       error
		wantCalls int
	}{
		{name: "configured handshake timeout", err: configuredErr, wantCalls: 4},
		{name: "caller deadline", err: context.DeadlineExceeded, wantCalls: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := NewManager(nil, nil, nil)
			manager.SetRetryConfig(3, 0, 0)
			executor := &alwaysFailExecutor{identifier: "claude", fail: tt.err}
			manager.RegisterExecutor(executor)

			model := "claude-handshake-retry-" + uuid.NewString()
			authIDs := registerTransportTestAuths(t, manager, "claude", model, "claude-handshake-auth", 1)

			_, errExecute := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
			if errExecute == nil {
				t.Fatal("Execute() error = nil, want final handshake failure")
			}
			if calls := executor.callCount(); calls != tt.wantCalls {
				t.Fatalf("executor calls = %d, want %d", calls, tt.wantCalls)
			}
			assertNoCooldown(t, manager, authIDs[0], model)
		})
	}
}

func TestHomeExecuteRetriesPreHTTPTransportFailure(t *testing.T) {
	dispatcher := &retryContractHomeDispatcher{authIDs: []string{"home-retry-a"}}
	executor := &transportThenSuccessExecutor{
		identifier: "home-retry-contract",
		fail:       windowsCodexTLSHandshakeError(),
	}
	manager := NewManager(nil, nil, nil)
	manager.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
	manager.SetRetryConfig(1, 0, 0)
	manager.PublishHomeDispatch(dispatcher, executionregistry.New(), 1)
	manager.RegisterExecutor(executor)

	resp, errExecute := manager.Execute(context.Background(), []string{"home-retry-contract"}, cliproxyexecutor.Request{Model: "gpt"}, cliproxyexecutor.Options{})
	if errExecute != nil {
		t.Fatalf("Execute() error = %v, want success after Home transport retry", errExecute)
	}
	if string(resp.Payload) != "ok" {
		t.Fatalf("Execute() payload = %q, want %q", resp.Payload, "ok")
	}
	if calls := executor.callCount(); calls != 2 {
		t.Fatalf("executor calls = %d, want 2", calls)
	}
}

type transportThenSuccessExecutor struct {
	identifier string
	fail       error

	mu    sync.Mutex
	calls int
}

func (e *transportThenSuccessExecutor) Identifier() string { return e.identifier }

func (e *transportThenSuccessExecutor) Execute(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if e.recordCall() == 1 {
		return cliproxyexecutor.Response{}, e.fail
	}
	return cliproxyexecutor.Response{Payload: []byte("ok")}, nil
}

func (e *transportThenSuccessExecutor) ExecuteStream(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	if e.recordCall() == 1 {
		return nil, e.fail
	}
	chunks := make(chan cliproxyexecutor.StreamChunk, 1)
	chunks <- cliproxyexecutor.StreamChunk{Payload: []byte("ok")}
	close(chunks)
	return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
}

func (*transportThenSuccessExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (e *transportThenSuccessExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if e.recordCall() == 1 {
		return cliproxyexecutor.Response{}, e.fail
	}
	return cliproxyexecutor.Response{Payload: []byte("ok")}, nil
}

func (*transportThenSuccessExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func (e *transportThenSuccessExecutor) recordCall() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls++
	return e.calls
}

func (e *transportThenSuccessExecutor) callCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls
}
