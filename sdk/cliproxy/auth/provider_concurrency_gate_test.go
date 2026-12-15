package auth

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const gateTestKey = "compat:pool"

type gateTestExecutor struct {
	entered     chan struct{}
	released    chan struct{}
	releaseOnce sync.Once
	failWith    error
	// immediate names a provider whose requests answer at once instead of
	// blocking, so it can absorb failover while another provider is full.
	immediate string
	stream    chan cliproxyexecutor.StreamChunk
	streamErr error
}

func newGateTestExecutor(t *testing.T) *gateTestExecutor {
	t.Helper()
	e := &gateTestExecutor{entered: make(chan struct{}, 8), released: make(chan struct{})}
	t.Cleanup(e.unblock)
	return e
}

func (e *gateTestExecutor) unblock() { e.releaseOnce.Do(func() { close(e.released) }) }

func (e *gateTestExecutor) Identifier() string { return openAICompatPoolProviderKey }

func (e *gateTestExecutor) Execute(_ context.Context, auth *Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if name := auth.Attributes["compat_name"]; e.immediate != "" && name == e.immediate {
		return cliproxyexecutor.Response{Payload: []byte(name)}, nil
	}
	e.entered <- struct{}{}
	if e.failWith != nil {
		return cliproxyexecutor.Response{}, e.failWith
	}
	<-e.released
	return cliproxyexecutor.Response{Payload: []byte(req.Model)}, nil
}

func (e *gateTestExecutor) ExecuteStream(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	if e.streamErr != nil {
		return nil, e.streamErr
	}
	if e.stream == nil {
		return nil, &Error{HTTPStatus: http.StatusNotImplemented, Message: "ExecuteStream not implemented"}
	}
	return &cliproxyexecutor.StreamResult{Chunks: e.stream}, nil
}

func (e *gateTestExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) { return auth, nil }

func (e *gateTestExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusNotImplemented, Message: "CountTokens not implemented"}
}

func (e *gateTestExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, &Error{HTTPStatus: http.StatusNotImplemented, Message: "HttpRequest not implemented"}
}

func gateTestProvider(name string, limit int) internalconfig.OpenAICompatibility {
	return internalconfig.OpenAICompatibility{
		Name:           name,
		MaxConcurrency: limit,
		Models:         []internalconfig.OpenAICompatibilityModel{{Name: "upstream-" + name, Alias: "aa"}},
	}
}

func newGateTestManager(t *testing.T, limit int, executor ProviderExecutor) *Manager {
	t.Helper()
	return newGateTestManagerWithProviders(t, executor, gateTestProvider("pool", limit))
}

func newGateTestManagerWithProviders(t *testing.T, executor ProviderExecutor, providers ...internalconfig.OpenAICompatibility) *Manager {
	t.Helper()
	m := NewManager(nil, nil, nil)
	m.SetConfig(&internalconfig.Config{OpenAICompatibility: providers})
	m.RegisterExecutor(executor)
	reg := registry.GetGlobalRegistry()
	for _, provider := range providers {
		auth := &Auth{
			ID:       "gate-auth-" + provider.Name + "-" + t.Name(),
			Provider: openAICompatPoolProviderKey,
			Status:   StatusActive,
			Attributes: map[string]string{
				"api_key":      "test-key",
				"compat_name":  provider.Name,
				"provider_key": openAICompatPoolProviderKey,
			},
		}
		if _, err := m.Register(context.Background(), auth); err != nil {
			t.Fatalf("register auth: %v", err)
		}
		reg.RegisterClient(auth.ID, openAICompatPoolProviderKey, []*registry.ModelInfo{{ID: "aa"}})
		t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	}
	return m
}

func executeGateTestRequest(m *Manager) error {
	_, err := m.Execute(context.Background(), []string{openAICompatPoolProviderKey}, cliproxyexecutor.Request{Model: "aa"}, cliproxyexecutor.Options{})
	return err
}

func startGateTestRequest(m *Manager) <-chan error {
	done := make(chan error, 1)
	go func() { done <- executeGateTestRequest(m) }()
	return done
}

func executeGateTestStream(ctx context.Context, t *testing.T, m *Manager) *cliproxyexecutor.StreamResult {
	t.Helper()
	res, err := m.ExecuteStream(ctx, []string{openAICompatPoolProviderKey}, cliproxyexecutor.Request{Model: "aa"}, cliproxyexecutor.Options{Stream: true})
	if err != nil {
		t.Fatalf("ExecuteStream error = %v", err)
	}
	return res
}

func awaitUpstreamEntry(t *testing.T, e *gateTestExecutor, done <-chan error, what string) {
	t.Helper()
	select {
	case <-e.entered:
	case err := <-done:
		t.Fatalf("%s finished before reaching the upstream: %v", what, err)
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not reach the upstream", what)
	}
}

func awaitGateResult(t *testing.T, done <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not finish", what)
		return nil
	}
}

func awaitRefused(t *testing.T, e *gateTestExecutor, done <-chan error, what string) {
	t.Helper()
	select {
	case err := <-done:
		var gateErr *Error
		if !errors.As(err, &gateErr) || gateErr.Code != "provider_concurrency_exceeded" || gateErr.HTTPStatus != http.StatusTooManyRequests {
			t.Fatalf("%s error = %v, want 429 provider_concurrency_exceeded", what, err)
		}
	case <-e.entered:
		t.Fatalf("%s reached the upstream while the only slot was held", what)
	case <-time.After(10 * time.Second):
		t.Fatalf("%s was queued instead of refused", what)
	}
}

func awaitStreamChunk(t *testing.T, chunks <-chan cliproxyexecutor.StreamChunk) {
	t.Helper()
	select {
	case chunk, ok := <-chunks:
		if !ok || chunk.Err != nil {
			t.Fatalf("first stream chunk = %+v (open %t), want a payload", chunk, ok)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("stream produced no chunk")
	}
}

func drainGateTestStream(t *testing.T, chunks <-chan cliproxyexecutor.StreamChunk) {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case _, ok := <-chunks:
			if !ok {
				return
			}
		case <-timeout:
			t.Fatal("stream did not end")
		}
	}
}

func TestProviderConcurrencyCapRefusesWithoutQueueing(t *testing.T) {
	exec := newGateTestExecutor(t)
	m := newGateTestManager(t, 1, exec)

	first := startGateTestRequest(m)
	awaitUpstreamEntry(t, exec, first, "first request")
	awaitRefused(t, exec, startGateTestRequest(m), "second request")
	if got := m.providerConcurrencyGate.inFlight(gateTestKey); got != 1 {
		t.Fatalf("in-flight while first request runs = %d, want 1", got)
	}

	exec.unblock()
	if err := awaitGateResult(t, first, "first request"); err != nil {
		t.Fatalf("first request error = %v", err)
	}
	if got := m.providerConcurrencyGate.inFlight(gateTestKey); got != 0 {
		t.Fatalf("in-flight after first request = %d, want 0", got)
	}
	// The refusal must not cool the credential down.
	if err := executeGateTestRequest(m); err != nil {
		t.Fatalf("request after the slot was freed error = %v", err)
	}
}

func TestProviderConcurrencyCapUnlimitedByDefault(t *testing.T) {
	exec := newGateTestExecutor(t)
	m := newGateTestManager(t, 0, exec)

	first := startGateTestRequest(m)
	awaitUpstreamEntry(t, exec, first, "first request")
	second := startGateTestRequest(m)
	awaitUpstreamEntry(t, exec, second, "second request")

	exec.unblock()
	for _, done := range []<-chan error{first, second} {
		if err := awaitGateResult(t, done, "request"); err != nil {
			t.Fatalf("request error = %v", err)
		}
	}
}

func TestProviderConcurrencyCapFreesSlotAfterFailedAttempt(t *testing.T) {
	exec := newGateTestExecutor(t)
	exec.failWith = &Error{HTTPStatus: http.StatusBadGateway, Message: "upstream down"}
	m := newGateTestManager(t, 1, exec)

	if err := executeGateTestRequest(m); err == nil {
		t.Fatal("request against a failing upstream succeeded")
	}
	if got := m.providerConcurrencyGate.inFlight(gateTestKey); got != 0 {
		t.Fatalf("in-flight after a failed attempt = %d, want 0", got)
	}
}

func TestProviderConcurrencyCapFailsOverToAnotherProvider(t *testing.T) {
	exec := newGateTestExecutor(t)
	exec.immediate = "spare"
	m := newGateTestManagerWithProviders(t, exec, gateTestProvider("capped", 1), gateTestProvider("spare", 0))

	// Selection order is the selector's business: send requests until one
	// holds the capped provider's only slot.
	var held <-chan error
	for attempt := 0; held == nil; attempt++ {
		if attempt == 10 {
			t.Fatal("no request reached the capped provider")
		}
		done := startGateTestRequest(m)
		select {
		case <-exec.entered:
			held = done
		case err := <-done:
			if err != nil {
				t.Fatalf("request served by the spare provider error = %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("request neither finished nor reached the capped provider")
		}
	}

	for i := 0; i < 5; i++ {
		select {
		case err := <-startGateTestRequest(m):
			if err != nil {
				t.Fatalf("request %d while capped is full error = %v, want failover to spare", i, err)
			}
		case <-exec.entered:
			t.Fatalf("request %d reached the capped provider while it was full", i)
		case <-time.After(10 * time.Second):
			t.Fatalf("request %d did not finish", i)
		}
	}

	exec.unblock()
	if err := awaitGateResult(t, held, "held request"); err != nil {
		t.Fatalf("held request error = %v", err)
	}
	if got := m.providerConcurrencyGate.inFlight("compat:capped"); got != 0 {
		t.Fatalf("capped in-flight after release = %d, want 0", got)
	}
}

func TestProviderConcurrencyCapStreamHoldsSlotUntilEnd(t *testing.T) {
	exec := newGateTestExecutor(t)
	exec.stream = make(chan cliproxyexecutor.StreamChunk, 1)
	exec.stream <- cliproxyexecutor.StreamChunk{Payload: []byte("first")}
	m := newGateTestManager(t, 1, exec)

	res := executeGateTestStream(context.Background(), t, m)
	awaitStreamChunk(t, res.Chunks)
	if got := m.providerConcurrencyGate.inFlight(gateTestKey); got != 1 {
		t.Fatalf("in-flight while the stream is open = %d, want 1", got)
	}
	awaitRefused(t, exec, startGateTestRequest(m), "request during the stream")

	close(exec.stream)
	drainGateTestStream(t, res.Chunks)
	if got := m.providerConcurrencyGate.inFlight(gateTestKey); got != 0 {
		t.Fatalf("in-flight after the stream ended = %d, want 0", got)
	}
}

func TestProviderConcurrencyCapStreamFailedAttemptReleases(t *testing.T) {
	exec := newGateTestExecutor(t)
	exec.streamErr = &Error{HTTPStatus: http.StatusBadGateway, Message: "upstream down"}
	m := newGateTestManager(t, 1, exec)

	res, err := m.ExecuteStream(context.Background(), []string{openAICompatPoolProviderKey}, cliproxyexecutor.Request{Model: "aa"}, cliproxyexecutor.Options{Stream: true})
	if err == nil && res != nil {
		drainGateTestStream(t, res.Chunks)
	}
	if got := m.providerConcurrencyGate.inFlight(gateTestKey); got != 0 {
		t.Fatalf("in-flight after a failed stream attempt = %d, want 0", got)
	}
}

func TestProviderConcurrencyCapStreamCancelReleases(t *testing.T) {
	exec := newGateTestExecutor(t)
	exec.stream = make(chan cliproxyexecutor.StreamChunk, 1)
	exec.stream <- cliproxyexecutor.StreamChunk{Payload: []byte("first")}
	m := newGateTestManager(t, 1, exec)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	res := executeGateTestStream(ctx, t, m)
	awaitStreamChunk(t, res.Chunks)

	cancel()
	close(exec.stream)
	drainGateTestStream(t, res.Chunks)
	if got := m.providerConcurrencyGate.inFlight(gateTestKey); got != 0 {
		t.Fatalf("in-flight after the client canceled = %d, want 0", got)
	}
}

func TestProviderConcurrencyCapResolution(t *testing.T) {
	m := newGateTestManager(t, 3, newGateTestExecutor(t))
	compat := &Auth{Provider: openAICompatPoolProviderKey, Attributes: map[string]string{
		"api_key":      "test-key",
		"compat_name":  "pool",
		"provider_key": openAICompatPoolProviderKey,
	}}
	if name, limit := m.providerConcurrencyCap(compat); name != "pool" || limit != 3 {
		t.Fatalf("cap = (%q, %d), want (\"pool\", 3)", name, limit)
	}
	if _, limit := m.providerConcurrencyCap(&Auth{Provider: "claude"}); limit != 0 {
		t.Fatalf("non openai-compatibility cap = %d, want 0", limit)
	}
	other := &Auth{Provider: openAICompatPoolProviderKey, Attributes: map[string]string{
		"api_key":      "test-key",
		"compat_name":  "unconfigured",
		"provider_key": "unconfigured",
	}}
	if _, limit := m.providerConcurrencyCap(other); limit != 0 {
		t.Fatalf("unconfigured provider cap = %d, want 0", limit)
	}
}

func TestProviderSlotStreamHandOff(t *testing.T) {
	gate := newProviderConcurrencyGate()
	if !gate.tryAcquire(gateTestKey, 1) {
		t.Fatal("first acquire refused")
	}
	slot := &providerSlot{gate: gate, key: gateTestKey}
	inner := make(chan cliproxyexecutor.StreamChunk, 1)
	inner <- cliproxyexecutor.StreamChunk{Payload: []byte("first")}
	out := slot.holdUntilStreamEnd(context.Background(), &cliproxyexecutor.StreamResult{Chunks: inner})

	// The deferred release of the attempt runs after the hand-off and must
	// not free a slot the open stream still uses.
	slot.release()
	if gate.tryAcquire(gateTestKey, 1) {
		t.Fatal("slot was freed while the stream was still open")
	}
	if chunk := <-out.Chunks; string(chunk.Payload) != "first" {
		t.Fatalf("forwarded chunk = %q, want first", chunk.Payload)
	}
	close(inner)
	for range out.Chunks {
	}
	if got := gate.inFlight(gateTestKey); got != 0 {
		t.Fatalf("in-flight after the stream ended = %d, want 0", got)
	}

	var none *providerSlot
	none.release()
	result := &cliproxyexecutor.StreamResult{}
	if none.holdUntilStreamEnd(context.Background(), result) != result {
		t.Fatal("nil slot wrapped the stream")
	}
}
