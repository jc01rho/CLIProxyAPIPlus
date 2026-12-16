package auth

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

var gateTestKey = providerConcurrencyKey{name: "pool", apiKeyHash: sha256.Sum256([]byte("test-key"))}

type gateTestExecutor struct {
	entered     chan struct{}
	released    chan struct{}
	releaseOnce sync.Once
	failWith    error
	// immediate names a provider whose requests answer at once instead of
	// blocking, so it can absorb failover while another provider is full.
	immediate string
	// failing names a provider whose requests fail at once with failingErr.
	failing    string
	failingErr error
	stream     chan cliproxyexecutor.StreamChunk
	streamErr  error
	// streamServed, when set, receives the provider name of every stream.
	streamServed chan string
}

func newGateTestExecutor(t *testing.T) *gateTestExecutor {
	t.Helper()
	e := &gateTestExecutor{entered: make(chan struct{}, 8), released: make(chan struct{})}
	t.Cleanup(e.unblock)
	return e
}

func (e *gateTestExecutor) unblock() { e.releaseOnce.Do(func() { close(e.released) }) }

func (e *gateTestExecutor) Identifier() string { return openAICompatPoolProviderKey }

func (e *gateTestExecutor) Execute(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	name := auth.Attributes["compat_name"]
	if e.immediate != "" && name == e.immediate {
		return cliproxyexecutor.Response{Payload: []byte(name)}, nil
	}
	if e.failing != "" && name == e.failing {
		// A real executor marks the attempt in its HTTP transport before the
		// upstream answers with an error.
		cliproxyexecutor.MarkUpstreamAttempt(ctx)
		return cliproxyexecutor.Response{}, e.failingErr
	}
	e.entered <- struct{}{}
	if e.failWith != nil {
		return cliproxyexecutor.Response{}, e.failWith
	}
	<-e.released
	return cliproxyexecutor.Response{Payload: []byte(req.Model)}, nil
}

func (e *gateTestExecutor) ExecuteStream(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	if e.streamServed != nil {
		e.streamServed <- auth.Attributes["compat_name"]
	}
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
	for index, provider := range providers {
		registerGateTestKey(t, m, index, provider, "test-key")
	}
	return m
}

// registerGateTestKey registers one API key credential of the provider entry at
// index; calling it twice for one entry models a provider with two keys.
func registerGateTestKey(t *testing.T, m *Manager, index int, provider internalconfig.OpenAICompatibility, apiKey string) {
	t.Helper()
	auth := &Auth{
		ID:       fmt.Sprintf("gate-auth-%d-%s-%s", index, apiKey, t.Name()),
		Provider: openAICompatPoolProviderKey,
		Status:   StatusActive,
		Attributes: map[string]string{
			"api_key":      apiKey,
			"compat_name":  provider.Name,
			"provider_key": openAICompatPoolProviderKey,
			"base_url":     provider.BaseURL,
			"source":       fmt.Sprintf("config:%s[%d-%s]", provider.Name, index, apiKey),
			"config_index": fmt.Sprintf("%d", index),
		},
	}
	if _, err := m.Register(context.Background(), auth); err != nil {
		t.Fatalf("register auth: %v", err)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, openAICompatPoolProviderKey, []*registry.ModelInfo{{ID: "aa"}})
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
}

// captureGateRefusals records log entries on the standard logger for this test
// only and restores its hooks and level afterwards.
func captureGateRefusals(t *testing.T) *logtest.Hook {
	t.Helper()
	logger := log.StandardLogger()
	previousLevel := logger.GetLevel()
	previousHooks := logger.ReplaceHooks(make(log.LevelHooks))
	logger.SetLevel(log.InfoLevel)
	hook := logtest.NewGlobal()
	t.Cleanup(func() {
		logger.ReplaceHooks(previousHooks)
		logger.SetLevel(previousLevel)
	})
	return hook
}

func countGateRefusals(hook *logtest.Hook) int {
	refusals := 0
	for _, entry := range hook.AllEntries() {
		if strings.Contains(entry.Message, "reached max-concurrency") {
			refusals++
		}
	}
	return refusals
}

func assertGateBusy(t *testing.T, err error, what string) {
	t.Helper()
	var gateErr *Error
	if !errors.As(err, &gateErr) || gateErr.Code != providerConcurrencyExceededCode || gateErr.HTTPStatus != http.StatusTooManyRequests {
		t.Fatalf("%s error = %v, want 429 provider_concurrency_exceeded", what, err)
	}
}

// streamGateError returns the error a stream request ended with, whether it
// came back directly or as an error chunk of the returned stream.
func streamGateError(t *testing.T, res *cliproxyexecutor.StreamResult, err error) error {
	t.Helper()
	if err != nil || res == nil {
		return err
	}
	var chunkErr error
	timeout := time.After(10 * time.Second)
	for {
		select {
		case chunk, ok := <-res.Chunks:
			if !ok {
				return chunkErr
			}
			if chunk.Err != nil && chunkErr == nil {
				chunkErr = chunk.Err
			}
		case <-timeout:
			t.Fatal("stream did not end")
			return nil
		}
	}
}

// holdCappedProvider sends requests until one of them holds the only slot of
// the capped provider; requests that land elsewhere must finish as want says.
func holdCappedProvider(t *testing.T, m *Manager, e *gateTestExecutor, want func(error) bool) <-chan error {
	t.Helper()
	for attempt := 0; attempt < 10; attempt++ {
		done := startGateTestRequest(m)
		select {
		case <-e.entered:
			return done
		case err := <-done:
			if !want(err) {
				t.Fatalf("request served by the other provider error = %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("request neither finished nor reached the capped provider")
		}
	}
	t.Fatal("no request reached the capped provider")
	return nil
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
		assertGateBusy(t, err, what)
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
	held := holdCappedProvider(t, m, exec, func(err error) bool { return err == nil })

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
	if got := m.providerConcurrencyGate.inFlight(providerConcurrencyKey{name: "capped", apiKeyHash: sha256.Sum256([]byte("test-key"))}); got != 0 {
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

func TestWrapStreamResultReleaseFreesOnCancelBeforeUpstreamEnds(t *testing.T) {
	inner := make(chan cliproxyexecutor.StreamChunk)
	released := make(chan struct{})
	var once sync.Once
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := wrapStreamResultRelease(&cliproxyexecutor.StreamResult{Chunks: inner}, func() {
		once.Do(func() { close(released) })
	}, ctx)

	// The upstream stream stays open: only the cancel path can free the slot.
	cancel()
	select {
	case <-released:
	case <-time.After(10 * time.Second):
		t.Fatal("slot was not released when the client canceled")
	}
	close(inner)
	drainGateTestStream(t, out.Chunks)
}

func TestProviderConcurrencyCapCountsEachKeySeparately(t *testing.T) {
	exec := newGateTestExecutor(t)
	provider := gateTestProvider("pool", 1)
	m := newGateTestManagerWithProviders(t, exec, provider)
	registerGateTestKey(t, m, 0, provider, "second-key")

	// A cap of 1 per key lets one request run on each of the two keys; a
	// request landing on the full key fails over to the other one.
	first := startGateTestRequest(m)
	awaitUpstreamEntry(t, exec, first, "first request")
	second := startGateTestRequest(m)
	awaitUpstreamEntry(t, exec, second, "request on the other key")
	awaitRefused(t, exec, startGateTestRequest(m), "request with both keys full")

	exec.unblock()
	for name, done := range map[string]<-chan error{"first request": first, "second request": second} {
		if err := awaitGateResult(t, done, name); err != nil {
			t.Fatalf("%s error = %v", name, err)
		}
	}
}

func TestProviderConcurrencyCapMixedRoundReturnsUpstreamError(t *testing.T) {
	exec := newGateTestExecutor(t)
	exec.failing = "broken"
	exec.failingErr = &Error{HTTPStatus: http.StatusBadGateway, Message: "upstream down"}
	// Without cooling the broken provider stays a candidate in every round,
	// so each request meets both the refusal and the upstream failure.
	broken := gateTestProvider("broken", 0)
	noCooling := true
	broken.DisableCooling = &noCooling
	m := newGateTestManagerWithProviders(t, exec, gateTestProvider("capped", 1), broken)
	isUpstreamFailure := func(err error) bool { return statusCodeFromError(err) == http.StatusBadGateway }
	held := holdCappedProvider(t, m, exec, isUpstreamFailure)

	// Round-robin alternates which candidate comes first, so these requests
	// cover both orders of the refused and the failing provider.
	for i := 0; i < 4; i++ {
		select {
		case err := <-startGateTestRequest(m):
			if !isUpstreamFailure(err) {
				t.Fatalf("request %d error = %v, want the upstream 502 over the saturation refusal", i, err)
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
}

func TestProviderConcurrencyCapStreamFailsOverToAnotherProvider(t *testing.T) {
	exec := newGateTestExecutor(t)
	exec.immediate = "spare"
	exec.streamServed = make(chan string, 4)
	m := newGateTestManagerWithProviders(t, exec, gateTestProvider("capped", 1), gateTestProvider("spare", 0))
	held := holdCappedProvider(t, m, exec, func(err error) bool { return err == nil })
	hook := captureGateRefusals(t)

	// Selection order is the selector's business: several streams make sure
	// at least one picks the full capped provider first and fails over.
	for i := 0; i < 5; i++ {
		exec.stream = make(chan cliproxyexecutor.StreamChunk, 1)
		exec.stream <- cliproxyexecutor.StreamChunk{Payload: []byte("first")}
		res := executeGateTestStream(context.Background(), t, m)
		select {
		case served := <-exec.streamServed:
			if served != "spare" {
				t.Fatalf("stream %d served by %q while capped was full, want spare", i, served)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("stream %d reached no upstream", i)
		}
		awaitStreamChunk(t, res.Chunks)
		close(exec.stream)
		drainGateTestStream(t, res.Chunks)
	}
	if refusals := countGateRefusals(hook); refusals == 0 {
		t.Fatal("no stream was refused by the full capped provider, so failover was never exercised")
	}

	exec.unblock()
	if err := awaitGateResult(t, held, "held request"); err != nil {
		t.Fatalf("held request error = %v", err)
	}
}

func TestProviderConcurrencyCapKeepsSameNamedEntriesApart(t *testing.T) {
	exec := newGateTestExecutor(t)
	firstEntry := gateTestProvider("pool", 1)
	firstEntry.BaseURL = "https://a.example/v1"
	secondEntry := gateTestProvider("pool", 1)
	secondEntry.BaseURL = "https://b.example/v1"
	m := newGateTestManagerWithProviders(t, exec, firstEntry, secondEntry)

	first := startGateTestRequest(m)
	awaitUpstreamEntry(t, exec, first, "first request")
	second := startGateTestRequest(m)
	awaitUpstreamEntry(t, exec, second, "second request")
	awaitRefused(t, exec, startGateTestRequest(m), "third request")

	exec.unblock()
	for _, done := range []<-chan error{first, second} {
		if err := awaitGateResult(t, done, "request"); err != nil {
			t.Fatalf("request error = %v", err)
		}
	}
}

func TestProviderConcurrencyCapRefusalDoesNotSpinRetryRounds(t *testing.T) {
	hook := captureGateRefusals(t)
	exec := newGateTestExecutor(t)
	m := newGateTestManager(t, 1, exec)
	m.SetRetryConfig(3, 0, 0)

	first := startGateTestRequest(m)
	awaitUpstreamEntry(t, exec, first, "first request")
	hook.Reset()
	awaitRefused(t, exec, startGateTestRequest(m), "second request")

	if refusals := countGateRefusals(hook); refusals != 1 {
		t.Fatalf("refusals logged = %d, want 1: a saturated provider must not be retried in more rounds", refusals)
	}
	exec.unblock()
	if err := awaitGateResult(t, first, "first request"); err != nil {
		t.Fatalf("first request error = %v", err)
	}
}

func TestProviderConcurrencyCapStreamRefusalDoesNotSpinRetryRounds(t *testing.T) {
	hook := captureGateRefusals(t)
	exec := newGateTestExecutor(t)
	m := newGateTestManager(t, 1, exec)
	m.SetRetryConfig(3, 0, 0)

	first := startGateTestRequest(m)
	awaitUpstreamEntry(t, exec, first, "first request")
	hook.Reset()
	res, err := m.ExecuteStream(context.Background(), []string{openAICompatPoolProviderKey}, cliproxyexecutor.Request{Model: "aa"}, cliproxyexecutor.Options{Stream: true})
	assertGateBusy(t, streamGateError(t, res, err), "stream request")

	if refusals := countGateRefusals(hook); refusals != 1 {
		t.Fatalf("stream refusals logged = %d, want 1", refusals)
	}
	exec.unblock()
	if errFirst := awaitGateResult(t, first, "first request"); errFirst != nil {
		t.Fatalf("first request error = %v", errFirst)
	}
}

func TestProviderConcurrencyCapResolution(t *testing.T) {
	m := newGateTestManager(t, 3, newGateTestExecutor(t))
	compat := &Auth{Provider: openAICompatPoolProviderKey, Attributes: map[string]string{
		"api_key":      "test-key",
		"compat_name":  "pool",
		"provider_key": openAICompatPoolProviderKey,
	}}
	if key, name, limit := m.providerConcurrencyCap(compat); key != gateTestKey || name != "pool" || limit != 3 {
		t.Fatalf("cap = (%+v, %q, %d), want (%+v, \"pool\", 3)", key, name, limit, gateTestKey)
	}
	upper := providerConcurrencyKeyFor(&internalconfig.OpenAICompatibility{Name: "Pool", BaseURL: "HTTPS://API.Example/v1/TenantA/"})
	if want := (providerConcurrencyKey{name: "pool", baseURL: "https://api.example/v1/TenantA"}); upper != want {
		t.Fatalf("key = %+v, want %+v (scheme and host folded, path kept)", upper, want)
	}
	if lower := providerConcurrencyKeyFor(&internalconfig.OpenAICompatibility{Name: "pool", BaseURL: "https://api.example/v1/tenanta"}); lower == upper {
		t.Fatal("base URLs that differ only in path case share one key")
	}
	if _, _, limit := m.providerConcurrencyCap(&Auth{Provider: "claude"}); limit != 0 {
		t.Fatalf("non openai-compatibility cap = %d, want 0", limit)
	}
	other := &Auth{Provider: openAICompatPoolProviderKey, Attributes: map[string]string{
		"api_key":      "test-key",
		"compat_name":  "unconfigured",
		"provider_key": "unconfigured",
	}}
	if _, _, limit := m.providerConcurrencyCap(other); limit != 0 {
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
