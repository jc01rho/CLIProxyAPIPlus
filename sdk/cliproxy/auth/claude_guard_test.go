package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

const claudeGuardTestModel = "claude-sonnet-5-6"

type claudeGuardTestExecutor struct {
	mu        sync.Mutex
	calls     []string
	entered   chan string
	blockAuth string
	release   chan struct{}
	stream    chan cliproxyexecutor.StreamChunk
}

func newClaudeGuardTestExecutor(t *testing.T) *claudeGuardTestExecutor {
	t.Helper()
	return &claudeGuardTestExecutor{entered: make(chan string, 8), release: make(chan struct{})}
}

func (e *claudeGuardTestExecutor) Identifier() string { return "claude" }

func (e *claudeGuardTestExecutor) record(model string) {
	e.mu.Lock()
	e.calls = append(e.calls, model)
	e.mu.Unlock()
}

func (e *claudeGuardTestExecutor) CalledModels() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.calls...)
}

func (e *claudeGuardTestExecutor) waitForRelease(ctx context.Context, auth *Auth) error {
	if e.blockAuth == "" || auth == nil || auth.ID != e.blockAuth {
		return nil
	}
	select {
	case <-e.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *claudeGuardTestExecutor) Execute(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.record(req.Model)
	select {
	case e.entered <- req.Model:
	default:
	}
	if err := e.waitForRelease(ctx, auth); err != nil {
		return cliproxyexecutor.Response{}, err
	}
	return cliproxyexecutor.Response{Payload: []byte(req.Model)}, nil
}

func (e *claudeGuardTestExecutor) ExecuteStream(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	e.record(req.Model)
	if err := e.waitForRelease(ctx, auth); err != nil {
		return nil, err
	}
	if e.stream == nil {
		return nil, &Error{HTTPStatus: http.StatusNotImplemented, Message: "ExecuteStream not implemented"}
	}
	return &cliproxyexecutor.StreamResult{Chunks: e.stream}, nil
}

func (e *claudeGuardTestExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (e *claudeGuardTestExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusNotImplemented, Message: "CountTokens not implemented"}
}

func (e *claudeGuardTestExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, &Error{HTTPStatus: http.StatusNotImplemented, Message: "HttpRequest not implemented"}
}

type claudeGuardFakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *claudeGuardFakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *claudeGuardFakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func useClaudeGuardFakeClock(m *Manager) *claudeGuardFakeClock {
	clock := &claudeGuardFakeClock{now: time.Unix(1_700_000_000, 0)}
	m.claudeGuard.now = clock.Now
	return clock
}

func registerClaudeGuardTestAuth(t *testing.T, m *Manager, id, org string) *Auth {
	t.Helper()
	auth := &Auth{
		ID:         id,
		Provider:   "claude",
		Status:     StatusActive,
		Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth},
		Metadata:   map[string]any{"organization_uuid": org},
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: claudeGuardTestModel}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	if _, err := m.Register(WithSkipPersist(context.Background()), auth); err != nil {
		t.Fatalf("register auth: %v", err)
	}
	return auth
}

func newClaudeGuardTestManager(t *testing.T, cfg internalconfig.ClaudeGuardConfig, orgs ...string) (*Manager, *claudeGuardTestExecutor, []*Auth) {
	t.Helper()
	m := NewManager(nil, nil, nil)
	m.SetConfig(&internalconfig.Config{ClaudeGuard: cfg})
	executor := newClaudeGuardTestExecutor(t)
	m.RegisterExecutor(executor)
	if len(orgs) == 0 {
		orgs = []string{"org-a"}
	}
	auths := make([]*Auth, 0, len(orgs))
	for i, org := range orgs {
		auths = append(auths, registerClaudeGuardTestAuth(t, m, "claude-guard-auth-"+string(rune('a'+i)), org))
	}
	return m, executor, auths
}

func claudeGuardTestContext(apiKey string) context.Context {
	ctx := context.Background()
	if apiKey == "" {
		return ctx
	}
	ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ginCtx.Set("userApiKey", apiKey)
	return context.WithValue(ctx, "gin", ginCtx)
}

func executeClaudeGuardRequest(ctx context.Context, m *Manager) error {
	_, err := m.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{
		Model:   claudeGuardTestModel,
		Payload: []byte(`{"model":"claude-sonnet-5-6","messages":[{"role":"user","content":"hi"}]}`),
	}, cliproxyexecutor.Options{})
	return err
}

func assertClaudeGuardRejected(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("error = nil, want claude guard rejection")
	}
	if !isClaudeGuardError(err) {
		t.Fatalf("error = %v (%T), want *claudeGuardError", err, err)
	}
	if isClaudeGuardBusyError(err) {
		t.Fatalf("error code = %q, want final %q", claudeGuardBusyCode, claudeGuardExceededCode)
	}
	if got := errorCodeFromError(err); got != claudeGuardExceededCode {
		t.Fatalf("error code = %q, want %q", got, claudeGuardExceededCode)
	}
	if got := clienterror.HTTPStatusFromError(err); got != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", got)
	}
	if shouldRewriteClaudeThreadOwnerUnavailable(err) {
		t.Fatal("guard rejection would be rewritten as a Claude thread replay error")
	}
	if got := SafeResponseHeaders(err).Get("Retry-After"); got == "" {
		t.Fatal("Retry-After header is empty")
	}
}

func awaitClaudeGuardDone(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("request did not finish")
		return nil
	}
}

func awaitClaudeGuardEntry(t *testing.T, entered <-chan string) {
	t.Helper()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("request did not reach the executor")
	}
}

func TestClaudeGuardOrganizationConcurrencyEnforcesAndReleases(t *testing.T) {
	m, executor, auths := newClaudeGuardTestManager(t, internalconfig.ClaudeGuardConfig{
		Enabled:      true,
		Mode:         internalconfig.ClaudeGuardModeEnforce,
		Organization: internalconfig.ClaudeGuardLimit{MaxConcurrency: 1},
	})
	executor.blockAuth = auths[0].ID
	done1 := make(chan error, 1)
	go func() { done1 <- executeClaudeGuardRequest(context.Background(), m) }()
	awaitClaudeGuardEntry(t, executor.entered)

	err2 := executeClaudeGuardRequest(context.Background(), m)
	assertClaudeGuardRejected(t, err2)
	if calls := executor.CalledModels(); len(calls) != 1 {
		t.Fatalf("executor calls = %v, want 1 (second request must not reach upstream)", calls)
	}

	close(executor.release)
	if err1 := awaitClaudeGuardDone(t, done1); err1 != nil {
		t.Fatalf("first request error = %v", err1)
	}
	if err3 := executeClaudeGuardRequest(context.Background(), m); err3 != nil {
		t.Fatalf("request after release error = %v", err3)
	}
}

func TestClaudeGuardOrganizationAndAPIKeyLayersAreIndependent(t *testing.T) {
	g := newClaudeGuard()
	cfg := internalconfig.ClaudeGuardConfig{
		Enabled:             true,
		Mode:                internalconfig.ClaudeGuardModeEnforce,
		Organization:        internalconfig.ClaudeGuardLimit{MaxConcurrency: 1},
		APIKey:              internalconfig.ClaudeGuardLimit{MaxConcurrency: 1},
		QueueTimeoutSeconds: 0,
	}
	slotA, denial := g.acquire(cfg, "org:a", "key:a", 10)
	if slotA == nil || denial != nil {
		t.Fatalf("acquire org:a/key:a = (%v, %v), want slot", slotA, denial)
	}
	if _, denial := g.acquire(cfg, "org:a", "key:b", 10); denial == nil || denial.layer != "organization" {
		t.Fatalf("acquire org:a/key:b denial = %+v, want organization layer", denial)
	}
	slotB, denial := g.acquire(cfg, "org:b", "key:b", 10)
	if slotB == nil || denial != nil {
		t.Fatalf("acquire org:b/key:b = (%v, %v), want slot", slotB, denial)
	}
	slotB.release()
	if _, denial := g.acquire(cfg, "org:b", "key:a", 10); denial == nil || denial.layer != "api-key" {
		t.Fatalf("acquire org:b/key:a denial = %+v, want api-key layer", denial)
	}
	slotA.release()
	slotC, denial := g.acquire(cfg, "org:a", "key:b", 10)
	if slotC == nil || denial != nil {
		t.Fatalf("acquire after release = (%v, %v), want slot", slotC, denial)
	}
	slotC.release()
}

func TestClaudeGuardQueueWaitsAndRecovers(t *testing.T) {
	m, executor, auths := newClaudeGuardTestManager(t, internalconfig.ClaudeGuardConfig{
		Enabled:             true,
		Mode:                internalconfig.ClaudeGuardModeEnforce,
		QueueTimeoutSeconds: 5,
		Organization:        internalconfig.ClaudeGuardLimit{MaxConcurrency: 1},
	})
	clock := useClaudeGuardFakeClock(m)
	executor.blockAuth = auths[0].ID

	done1 := make(chan error, 1)
	finished1 := make(chan struct{})
	go func() {
		done1 <- executeClaudeGuardRequest(context.Background(), m)
		close(finished1)
	}()
	awaitClaudeGuardEntry(t, executor.entered)

	var sleepCalls atomic.Int32
	var releaseOnce sync.Once
	m.claudeGuard.sleep = func(ctx context.Context, wait time.Duration) error {
		clock.Advance(wait)
		sleepCalls.Add(1)
		releaseOnce.Do(func() {
			close(executor.release)
			<-finished1
		})
		return nil
	}

	if err2 := executeClaudeGuardRequest(context.Background(), m); err2 != nil {
		t.Fatalf("queued request error = %v, want success after capacity returns", err2)
	}
	if sleepCalls.Load() == 0 {
		t.Fatal("queue wait never slept")
	}
	if err1 := awaitClaudeGuardDone(t, done1); err1 != nil {
		t.Fatalf("first request error = %v", err1)
	}
}

func TestClaudeGuardQueueTimesOutWith429(t *testing.T) {
	m, executor, auths := newClaudeGuardTestManager(t, internalconfig.ClaudeGuardConfig{
		Enabled:             true,
		Mode:                internalconfig.ClaudeGuardModeEnforce,
		QueueTimeoutSeconds: 1,
		Organization:        internalconfig.ClaudeGuardLimit{MaxConcurrency: 1},
	})
	clock := useClaudeGuardFakeClock(m)
	executor.blockAuth = auths[0].ID

	done1 := make(chan error, 1)
	go func() { done1 <- executeClaudeGuardRequest(context.Background(), m) }()
	awaitClaudeGuardEntry(t, executor.entered)

	var sleepCalls atomic.Int32
	m.claudeGuard.sleep = func(_ context.Context, wait time.Duration) error {
		clock.Advance(wait)
		sleepCalls.Add(1)
		return nil
	}
	err2 := executeClaudeGuardRequest(context.Background(), m)
	assertClaudeGuardRejected(t, err2)
	if sleepCalls.Load() != 10 {
		t.Fatalf("sleep calls = %d, want 10 for a 1s queue at 100ms polls", sleepCalls.Load())
	}
	if hdr := SafeResponseHeaders(err2).Get("Retry-After"); hdr == "" {
		t.Fatal("Retry-After header is empty")
	}

	close(executor.release)
	if err1 := awaitClaudeGuardDone(t, done1); err1 != nil {
		t.Fatalf("first request error = %v", err1)
	}
}

func TestClaudeGuardRPMAndTPMBucketsRefill(t *testing.T) {
	t.Run("rpm_per_api_key", func(t *testing.T) {
		m, _, _ := newClaudeGuardTestManager(t, internalconfig.ClaudeGuardConfig{
			Enabled: true,
			Mode:    internalconfig.ClaudeGuardModeEnforce,
			APIKey:  internalconfig.ClaudeGuardLimit{MaxRequestsPerMinute: 2},
		})
		clock := useClaudeGuardFakeClock(m)
		ctxA := claudeGuardTestContext("key-a")
		if err := executeClaudeGuardRequest(ctxA, m); err != nil {
			t.Fatalf("request 1 error = %v", err)
		}
		if err := executeClaudeGuardRequest(ctxA, m); err != nil {
			t.Fatalf("request 2 error = %v", err)
		}
		err := executeClaudeGuardRequest(ctxA, m)
		assertClaudeGuardRejected(t, err)
		if err := executeClaudeGuardRequest(claudeGuardTestContext("key-b"), m); err != nil {
			t.Fatalf("other api key error = %v, want independent bucket", err)
		}
		clock.Advance(31 * time.Second)
		if err := executeClaudeGuardRequest(ctxA, m); err != nil {
			t.Fatalf("request after refill error = %v", err)
		}
	})

	t.Run("tpm_uses_estimated_input_tokens", func(t *testing.T) {
		m, _, _ := newClaudeGuardTestManager(t, internalconfig.ClaudeGuardConfig{
			Enabled: true,
			Mode:    internalconfig.ClaudeGuardModeEnforce,
			APIKey:  internalconfig.ClaudeGuardLimit{MaxTokensPerMinute: 1000},
		})
		clock := useClaudeGuardFakeClock(m)
		ctx := claudeGuardTestContext("key-tpm")
		opts := cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.EstimatedInputTokensMetadataKey: 600}}
		req := cliproxyexecutor.Request{Model: claudeGuardTestModel, Payload: []byte(`{}`)}
		if _, err := m.Execute(ctx, []string{"claude"}, req, opts); err != nil {
			t.Fatalf("request 1 error = %v", err)
		}
		_, err := m.Execute(ctx, []string{"claude"}, req, opts)
		assertClaudeGuardRejected(t, err)
		clock.Advance(60 * time.Second)
		if _, err := m.Execute(ctx, []string{"claude"}, req, opts); err != nil {
			t.Fatalf("request after tpm refill error = %v", err)
		}
	})
}

func captureClaudeGuardLogs(t *testing.T) *logtest.Hook {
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

func TestClaudeGuardObserveModeLogsAndAllows(t *testing.T) {
	hook := captureClaudeGuardLogs(t)
	m, executor, _ := newClaudeGuardTestManager(t, internalconfig.ClaudeGuardConfig{
		Enabled: true,
		Mode:    internalconfig.ClaudeGuardModeObserve,
		APIKey:  internalconfig.ClaudeGuardLimit{MaxRequestsPerMinute: 1},
	})
	ctx := claudeGuardTestContext("key-observe")
	if err := executeClaudeGuardRequest(ctx, m); err != nil {
		t.Fatalf("request 1 error = %v", err)
	}
	if err := executeClaudeGuardRequest(ctx, m); err != nil {
		t.Fatalf("observe violation error = %v, want allowed request", err)
	}
	if calls := executor.CalledModels(); len(calls) != 2 {
		t.Fatalf("executor calls = %d, want 2 in observe mode", len(calls))
	}
	found := false
	for _, entry := range hook.AllEntries() {
		if strings.Contains(entry.Message, "claude guard threshold exceeded") {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("observe violation warning was not logged")
	}
}

func TestClaudeGuardRejectsWithoutFallbackChain(t *testing.T) {
	m := NewManager(nil, nil, nil)
	m.SetConfig(&internalconfig.Config{
		ClaudeGuard: internalconfig.ClaudeGuardConfig{
			Enabled:      true,
			Mode:         internalconfig.ClaudeGuardModeEnforce,
			Organization: internalconfig.ClaudeGuardLimit{MaxConcurrency: 1},
		},
		Routing: internalconfig.RoutingConfig{
			FallbackChain:    []string{"ollama-deepseek-v4.1-flash"},
			FallbackMaxDepth: 1,
		},
	})
	m.SetFallbackChain([]string{"ollama-deepseek-v4.1-flash"}, 1)
	executor := newClaudeGuardTestExecutor(t)
	m.RegisterExecutor(executor)
	auth := &Auth{
		ID:         "claude-guard-fallback-auth",
		Provider:   "claude",
		Status:     StatusActive,
		Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth},
		Metadata:   map[string]any{"organization_uuid": "org-fallback"},
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, "claude", []*registry.ModelInfo{
		{ID: claudeGuardTestModel},
		{ID: "ollama-deepseek-v4.1-flash"},
	})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
	if _, err := m.Register(WithSkipPersist(context.Background()), auth); err != nil {
		t.Fatalf("register auth: %v", err)
	}
	executor.blockAuth = auth.ID

	done1 := make(chan error, 1)
	go func() { done1 <- executeClaudeGuardRequest(context.Background(), m) }()
	awaitClaudeGuardEntry(t, executor.entered)

	err2 := executeClaudeGuardRequest(context.Background(), m)
	assertClaudeGuardRejected(t, err2)

	close(executor.release)
	if err1 := awaitClaudeGuardDone(t, done1); err1 != nil {
		t.Fatalf("first request error = %v", err1)
	}
	for _, model := range executor.CalledModels() {
		if model == "ollama-deepseek-v4.1-flash" {
			t.Fatalf("fallback model was called: %v", executor.CalledModels())
		}
	}
	if len(executor.CalledModels()) != 1 {
		t.Fatalf("executor calls = %v, want only the first request", executor.CalledModels())
	}
	if m.shouldAllowRouteModelFallback(err2) {
		t.Fatal("shouldAllowRouteModelFallback(guard error) = true, want false")
	}
	if _, retry := m.shouldRetryAfterErrorWithAttempted(context.Background(), cliproxyexecutor.Options{}, err2, 0, []string{"claude"}, claudeGuardTestModel, 0, -1, 0, nil); retry {
		t.Fatal("shouldRetryAfterErrorWithAttempted(guard error) retried")
	}
}

func TestClaudeGuardStreamSlotHeldUntilStreamEnds(t *testing.T) {
	m, executor, _ := newClaudeGuardTestManager(t, internalconfig.ClaudeGuardConfig{
		Enabled:      true,
		Mode:         internalconfig.ClaudeGuardModeEnforce,
		Organization: internalconfig.ClaudeGuardLimit{MaxConcurrency: 1},
	})
	executor.stream = make(chan cliproxyexecutor.StreamChunk, 1)
	executor.stream <- cliproxyexecutor.StreamChunk{Payload: []byte("first")}
	result1, errStream := m.ExecuteStream(context.Background(), []string{"claude"}, cliproxyexecutor.Request{
		Model:   claudeGuardTestModel,
		Payload: []byte(`{"stream":true}`),
	}, cliproxyexecutor.Options{Stream: true})
	if errStream != nil {
		t.Fatalf("ExecuteStream error = %v", errStream)
	}
	if result1 == nil {
		t.Fatal("ExecuteStream returned nil result")
	}
	select {
	case chunk, ok := <-result1.Chunks:
		if !ok || len(chunk.Payload) == 0 {
			t.Fatalf("first stream chunk = %+v (open %t), want a payload", chunk, ok)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("stream produced no chunk")
	}

	assertClaudeGuardRejected(t, executeClaudeGuardRequest(context.Background(), m))

	close(executor.stream)
	for range result1.Chunks {
	}
	if err3 := executeClaudeGuardRequest(context.Background(), m); err3 != nil {
		t.Fatalf("request after stream end error = %v", err3)
	}
}

func TestClaudeGuardSkipsAPIKeyCredentialsAndDisabledConfig(t *testing.T) {
	m := NewManager(nil, nil, nil)
	cfg := internalconfig.ClaudeGuardConfig{
		Enabled:      true,
		Mode:         internalconfig.ClaudeGuardModeEnforce,
		Organization: internalconfig.ClaudeGuardLimit{MaxConcurrency: 1},
	}
	m.SetConfig(&internalconfig.Config{ClaudeGuard: cfg})

	apiKeyAuth := &Auth{
		ID:         "claude-apikey-credential",
		Provider:   "claude",
		Status:     StatusActive,
		Attributes: map[string]string{AttributeAuthKind: AuthKindAPIKey, AttributeAPIKey: "sk-ant"},
	}
	slot, err := m.acquireClaudeGuardSlot(context.Background(), apiKeyAuth, "claude", cliproxyexecutor.Options{}, cliproxyexecutor.Request{Model: claudeGuardTestModel})
	if slot != nil || err != nil {
		t.Fatalf("api-key credential slot = (%v, %v), want (nil, nil)", slot, err)
	}

	otherProviderAuth := &Auth{
		ID:         "codex-oauth-credential",
		Provider:   "codex",
		Status:     StatusActive,
		Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth},
	}
	slot, err = m.acquireClaudeGuardSlot(context.Background(), otherProviderAuth, "codex", cliproxyexecutor.Options{}, cliproxyexecutor.Request{Model: "gpt-6"})
	if slot != nil || err != nil {
		t.Fatalf("non-Claude credential slot = (%v, %v), want (nil, nil)", slot, err)
	}

	oauthAuth := &Auth{
		ID:         "claude-oauth-credential",
		Provider:   "claude",
		Status:     StatusActive,
		Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth},
		Metadata:   map[string]any{"organization_uuid": "org-skip"},
	}
	m.SetConfig(&internalconfig.Config{ClaudeGuard: internalconfig.ClaudeGuardConfig{
		Enabled:      false,
		Mode:         internalconfig.ClaudeGuardModeEnforce,
		Organization: internalconfig.ClaudeGuardLimit{MaxConcurrency: 1},
	}})
	slot, err = m.acquireClaudeGuardSlot(context.Background(), oauthAuth, "claude", cliproxyexecutor.Options{}, cliproxyexecutor.Request{Model: claudeGuardTestModel})
	if slot != nil || err != nil {
		t.Fatalf("disabled guard slot = (%v, %v), want (nil, nil)", slot, err)
	}

	m.SetConfig(&internalconfig.Config{ClaudeGuard: cfg})
	slot, err = m.acquireClaudeGuardSlot(context.Background(), oauthAuth, "claude", cliproxyexecutor.Options{}, cliproxyexecutor.Request{Model: claudeGuardTestModel})
	if slot == nil || err != nil {
		t.Fatalf("oauth credential slot = (%v, %v), want slot", slot, err)
	}
	slot.release()
}

func TestClaudeGuardOrganizationKeyFallsBackToAuthID(t *testing.T) {
	auth := &Auth{
		ID:         "claude-no-org-auth",
		Provider:   "claude",
		Status:     StatusActive,
		Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth},
	}
	if got := claudeGuardOrganizationKey(auth); got != "auth:claude-no-org-auth" {
		t.Fatalf("organization key = %q, want auth:claude-no-org-auth", got)
	}
}

func TestClaudeGuardObserveToEnforceResetsBuckets(t *testing.T) {
	m, _, _ := newClaudeGuardTestManager(t, internalconfig.ClaudeGuardConfig{
		Enabled: true,
		Mode:    internalconfig.ClaudeGuardModeObserve,
		APIKey:  internalconfig.ClaudeGuardLimit{MaxRequestsPerMinute: 1},
	})
	ctx := claudeGuardTestContext("key-switch")
	for i := 0; i < 3; i++ {
		if err := executeClaudeGuardRequest(ctx, m); err != nil {
			t.Fatalf("observe request %d error = %v", i+1, err)
		}
	}
	m.SetConfig(&internalconfig.Config{ClaudeGuard: internalconfig.ClaudeGuardConfig{
		Enabled: true,
		Mode:    internalconfig.ClaudeGuardModeEnforce,
		APIKey:  internalconfig.ClaudeGuardLimit{MaxRequestsPerMinute: 1},
	}})
	if err := executeClaudeGuardRequest(ctx, m); err != nil {
		t.Fatalf("first enforce request after observe switch error = %v, want fresh bucket", err)
	}
	assertClaudeGuardRejected(t, executeClaudeGuardRequest(ctx, m))
}

func TestClaudeGuardOversizedTPMRequestIsRejectedWithoutQueueWait(t *testing.T) {
	m, _, _ := newClaudeGuardTestManager(t, internalconfig.ClaudeGuardConfig{
		Enabled:             true,
		Mode:                internalconfig.ClaudeGuardModeEnforce,
		QueueTimeoutSeconds: 5,
		APIKey:              internalconfig.ClaudeGuardLimit{MaxTokensPerMinute: 100},
	})
	useClaudeGuardFakeClock(m)
	var sleepCalls atomic.Int32
	m.claudeGuard.sleep = func(context.Context, time.Duration) error {
		sleepCalls.Add(1)
		return nil
	}
	ctx := claudeGuardTestContext("key-oversized")
	req := cliproxyexecutor.Request{Model: claudeGuardTestModel, Payload: []byte(`{}`)}
	opts := cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.EstimatedInputTokensMetadataKey: 500}}
	_, err := m.Execute(ctx, []string{"claude"}, req, opts)
	assertClaudeGuardRejected(t, err)
	if sleepCalls.Load() != 0 {
		t.Fatalf("queue sleeps = %d, want 0 for an oversized token request", sleepCalls.Load())
	}
	if !strings.Contains(err.Error(), "cannot admit") {
		t.Fatalf("error = %q, want oversized token explanation", err.Error())
	}
}

func TestClaudeGuardQueueStopsOnContextCancel(t *testing.T) {
	m, executor, auths := newClaudeGuardTestManager(t, internalconfig.ClaudeGuardConfig{
		Enabled:             true,
		Mode:                internalconfig.ClaudeGuardModeEnforce,
		QueueTimeoutSeconds: 5,
		Organization:        internalconfig.ClaudeGuardLimit{MaxConcurrency: 1},
	})
	useClaudeGuardFakeClock(m)
	executor.blockAuth = auths[0].ID
	done1 := make(chan error, 1)
	go func() { done1 <- executeClaudeGuardRequest(context.Background(), m) }()
	awaitClaudeGuardEntry(t, executor.entered)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.claudeGuard.sleep = func(ctx context.Context, _ time.Duration) error {
		cancel()
		return ctx.Err()
	}
	err := executeClaudeGuardRequest(ctx, m)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("queued request error = %v, want context.Canceled", err)
	}
	close(executor.release)
	if err1 := awaitClaudeGuardDone(t, done1); err1 != nil {
		t.Fatalf("first request error = %v", err1)
	}
}

func TestClaudeGuardAppliesToOAuthOnlyAndExcludesAPIKeyAndSetupToken(t *testing.T) {
	m := NewManager(nil, nil, nil)
	m.SetConfig(&internalconfig.Config{
		ClaudeGuard: internalconfig.ClaudeGuardConfig{
			Enabled:      true,
			Mode:         internalconfig.ClaudeGuardModeEnforce,
			Organization: internalconfig.ClaudeGuardLimit{MaxConcurrency: 1},
		},
	})

	cases := []struct {
		name        string
		auth        *Auth
		wantApplies bool
		wantOrgKey  string
	}{
		{
			name: "personal_oauth_without_org_uuid",
			auth: &Auth{
				ID:         "personal-oauth-file",
				Provider:   "claude",
				Status:     StatusActive,
				Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth, AttributeSourceBackend: AuthSourceFile},
				Metadata:   map[string]any{"access_token": "sk-ant-oat01-personal"},
			},
			wantApplies: true,
			wantOrgKey:  "auth:personal-oauth-file",
		},
		{
			name: "org_oauth_with_org_uuid",
			auth: &Auth{
				ID:         "org-oauth-file",
				Provider:   "claude",
				Status:     StatusActive,
				Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth, AttributeSourceBackend: AuthSourceFile},
				Metadata:   map[string]any{"access_token": "sk-ant-oat01-org", "organization_uuid": "org-123"},
			},
			wantApplies: true,
			wantOrgKey:  "org:org-123",
		},
		{
			name: "config_direct_api_key_sk_ant_api_skipped",
			auth: &Auth{
				ID:       "config-console-key",
				Provider: "claude",
				Status:   StatusActive,
				Attributes: map[string]string{
					AttributeSource:      "config:claude[abc]",
					AttributeConfigIndex: "0",
					AttributeAPIKey:      "sk-ant-api03-console",
				},
			},
			wantApplies: false,
		},
		{
			name: "config_direct_api_key_sk_ant_oat_skipped",
			auth: &Auth{
				ID:       "config-oat-key",
				Provider: "claude",
				Status:   StatusActive,
				Attributes: map[string]string{
					AttributeSource:      "config:claude[def]",
					AttributeConfigIndex: "0",
					AttributeAPIKey:      "sk-ant-oat01-config",
				},
			},
			wantApplies: false,
		},
		{
			name: "config_source_even_with_oauth_metadata_skipped",
			auth: &Auth{
				ID:         "config-oauth-meta",
				Provider:   "claude",
				Status:     StatusActive,
				Attributes: map[string]string{AttributeSource: "config:claude[ghi]", AttributeAuthKind: AuthKindOAuth},
				Metadata:   map[string]any{"access_token": "sk-ant-oat01-config"},
			},
			wantApplies: false,
		},
		{
			name: "apikey_attr_sk_ant_oat_skipped",
			auth: &Auth{
				ID:         "setup-apikey-attr",
				Provider:   "claude",
				Status:     StatusActive,
				Attributes: map[string]string{AttributeAuthKind: AuthKindAPIKey, AttributeAPIKey: "sk-ant-oat01-setup"},
			},
			wantApplies: false,
		},
		{
			name: "bearer_prefixed_apikey_sk_ant_oat_skipped",
			auth: &Auth{
				ID:         "setup-bearer-prefix",
				Provider:   "claude",
				Status:     StatusActive,
				Attributes: map[string]string{AttributeAuthKind: AuthKindAPIKey, AttributeAPIKey: "Bearer sk-ant-oat01-prefixed"},
			},
			wantApplies: false,
		},
		{
			name: "setup_token_attr_auth_kind_skipped",
			auth: &Auth{
				ID:         "setup-attr-kind",
				Provider:   "claude",
				Status:     StatusActive,
				Attributes: map[string]string{AttributeAuthKind: "setup_token", AttributeAPIKey: "sk-ant-oat01-setup"},
			},
			wantApplies: false,
		},
		{
			name: "setup_token_meta_auth_kind_skipped",
			auth: &Auth{
				ID:       "setup-meta-kind",
				Provider: "claude",
				Status:   StatusActive,
				Metadata: map[string]any{AttributeAuthKind: "setup-token", "access_token": "sk-ant-oat01-setup"},
			},
			wantApplies: false,
		},
		{
			name: "setup_token_is_setup_token_flag_skipped",
			auth: &Auth{
				ID:       "setup-is-flag",
				Provider: "claude",
				Status:   StatusActive,
				Metadata: map[string]any{"is_setup_token": true, "access_token": "sk-ant-oat01-setup"},
			},
			wantApplies: false,
		},
		{
			name: "setup_token_bool_flag_skipped",
			auth: &Auth{
				ID:       "setup-bool-flag",
				Provider: "claude",
				Status:   StatusActive,
				Metadata: map[string]any{"setup_token": true, "access_token": "sk-ant-oat01-setup"},
			},
			wantApplies: false,
		},
		{
			name: "setup_token_restricted_scopes_skipped",
			auth: &Auth{
				ID:         "setup-restricted-scopes",
				Provider:   "claude",
				Status:     StatusActive,
				Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth, AttributeSourceBackend: AuthSourceFile},
				Metadata:   map[string]any{"access_token": "sk-ant-oat01-setup", "scopes": "user:inference user:ccr_inference user:file_upload"},
			},
			wantApplies: false,
		},
		{
			name: "setup_token_restricted_scope_slice_skipped",
			auth: &Auth{
				ID:         "setup-restricted-scope-slice",
				Provider:   "claude",
				Status:     StatusActive,
				Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth, AttributeSourceBackend: AuthSourceFile},
				Metadata:   map[string]any{"access_token": "sk-ant-oat01-setup", "scope": []any{"user:inference", "user:file_upload"}},
			},
			wantApplies: false,
		},
		{
			name: "oauth_with_profile_scope_applies",
			auth: &Auth{
				ID:         "oauth-profile-scope",
				Provider:   "claude",
				Status:     StatusActive,
				Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth, AttributeSourceBackend: AuthSourceFile},
				Metadata:   map[string]any{"access_token": "sk-ant-oat01-profile", "scopes": "user:profile user:inference"},
			},
			wantApplies: true,
			wantOrgKey:  "auth:oauth-profile-scope",
		},
		{
			name: "oauth_with_office_scope_applies",
			auth: &Auth{
				ID:         "oauth-office-scope",
				Provider:   "claude",
				Status:     StatusActive,
				Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth, AttributeSourceBackend: AuthSourceFile},
				Metadata:   map[string]any{"access_token": "sk-ant-oat01-office", "scope": "user:office user:inference", "organization_uuid": "org-office"},
			},
			wantApplies: true,
			wantOrgKey:  "org:org-office",
		},
		{
			name: "non_claude_provider_skipped",
			auth: &Auth{
				ID:         "codex-provider-oauth",
				Provider:   "codex",
				Status:     StatusActive,
				Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth},
			},
			wantApplies: false,
		},
	}

	req := cliproxyexecutor.Request{Model: claudeGuardTestModel}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := claudeGuardApplies(tc.auth.Provider, tc.auth); got != tc.wantApplies {
				t.Fatalf("claudeGuardApplies = %v, want %v", got, tc.wantApplies)
			}
			slot, err := m.acquireClaudeGuardSlot(context.Background(), tc.auth, tc.auth.Provider, cliproxyexecutor.Options{}, req)
			if !tc.wantApplies {
				if slot != nil || err != nil {
					t.Fatalf("skipped credential slot = (%v, %v), want (nil, nil)", slot, err)
				}
				return
			}
			if slot == nil || err != nil {
				t.Fatalf("first oauth slot = (%v, %v), want acquired slot", slot, err)
			}
			defer slot.release()
			if gotOrg := claudeGuardOrganizationKey(tc.auth); gotOrg != tc.wantOrgKey {
				t.Fatalf("organization key = %q, want %q", gotOrg, tc.wantOrgKey)
			}
			slot2, err2 := m.acquireClaudeGuardSlot(context.Background(), tc.auth, tc.auth.Provider, cliproxyexecutor.Options{}, req)
			if slot2 != nil || !isClaudeGuardBusyError(err2) {
				t.Fatalf("second oauth slot = (%v, %v), want busy guard rejection", slot2, err2)
			}
		})
	}
}

func TestClaudeGuardSkipsDirectAPIKeyAndEnforcesPersonalOAuth(t *testing.T) {
	cfg := internalconfig.ClaudeGuardConfig{
		Enabled:      true,
		Mode:         internalconfig.ClaudeGuardModeEnforce,
		Organization: internalconfig.ClaudeGuardLimit{MaxConcurrency: 1},
	}

	t.Run("direct_api_key_is_not_limited", func(t *testing.T) {
		m := NewManager(nil, nil, nil)
		m.SetConfig(&internalconfig.Config{ClaudeGuard: cfg})
		executor := newClaudeGuardTestExecutor(t)
		m.RegisterExecutor(executor)
		auth := &Auth{
			ID:       "claude-direct-apikey-exec",
			Provider: "claude",
			Status:   StatusActive,
			Attributes: map[string]string{
				AttributeSource:      "config:claude[direct]",
				AttributeConfigIndex: "0",
				AttributeAPIKey:      "sk-ant-oat01-direct-config",
			},
		}
		registry.GetGlobalRegistry().RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: claudeGuardTestModel}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
		if _, err := m.Register(WithSkipPersist(context.Background()), auth); err != nil {
			t.Fatalf("register auth: %v", err)
		}

		executor.blockAuth = auth.ID
		done1 := make(chan error, 1)
		go func() { done1 <- executeClaudeGuardRequest(context.Background(), m) }()
		awaitClaudeGuardEntry(t, executor.entered)

		executor.blockAuth = ""
		if err := executeClaudeGuardRequest(context.Background(), m); err != nil {
			t.Fatalf("concurrent direct API key request error = %v, want allowed without guard", err)
		}

		close(executor.release)
		if err1 := awaitClaudeGuardDone(t, done1); err1 != nil {
			t.Fatalf("first direct API key request error = %v", err1)
		}
	})

	t.Run("personal_oauth_without_org_uuid_is_limited", func(t *testing.T) {
		m := NewManager(nil, nil, nil)
		m.SetConfig(&internalconfig.Config{ClaudeGuard: cfg})
		executor := newClaudeGuardTestExecutor(t)
		m.RegisterExecutor(executor)
		auth := &Auth{
			ID:         "claude-personal-oauth-exec",
			Provider:   "claude",
			Status:     StatusActive,
			Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth, AttributeSourceBackend: AuthSourceFile},
			Metadata:   map[string]any{"access_token": "sk-ant-oat01-personal-exec"},
		}
		registry.GetGlobalRegistry().RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: claudeGuardTestModel}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
		if _, err := m.Register(WithSkipPersist(context.Background()), auth); err != nil {
			t.Fatalf("register auth: %v", err)
		}

		executor.blockAuth = auth.ID
		done1 := make(chan error, 1)
		go func() { done1 <- executeClaudeGuardRequest(context.Background(), m) }()
		awaitClaudeGuardEntry(t, executor.entered)

		assertClaudeGuardRejected(t, executeClaudeGuardRequest(context.Background(), m))

		close(executor.release)
		if err1 := awaitClaudeGuardDone(t, done1); err1 != nil {
			t.Fatalf("first personal OAuth request error = %v", err1)
		}
		if err := executeClaudeGuardRequest(context.Background(), m); err != nil {
			t.Fatalf("personal OAuth request after release error = %v", err)
		}
	})
}
