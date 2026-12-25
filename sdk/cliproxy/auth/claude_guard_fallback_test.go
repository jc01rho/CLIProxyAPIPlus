package auth

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const (
	guardFallbackProvider    = "guardfallbackprovider"
	guardFallbackModel       = "guard-fallback-model"
	guardFallbackClaudeModel = "claude-opus-5-6"
)

type guardRouteExecutor struct {
	id    string
	fail  error
	mu    sync.Mutex
	calls []string
}

func (e *guardRouteExecutor) Identifier() string { return e.id }

func (e *guardRouteExecutor) record(auth *Auth, model string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, auth.ID+"|"+model)
}

func (e *guardRouteExecutor) Calls() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.calls...)
}

func (e *guardRouteExecutor) Execute(_ context.Context, auth *Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.record(auth, req.Model)
	if e.fail != nil {
		return cliproxyexecutor.Response{}, e.fail
	}
	return cliproxyexecutor.Response{Payload: []byte(auth.ID)}, nil
}

func (e *guardRouteExecutor) ExecuteStream(_ context.Context, auth *Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	e.record(auth, req.Model)
	if e.fail != nil {
		return nil, e.fail
	}
	chunks := make(chan cliproxyexecutor.StreamChunk, 1)
	chunks <- cliproxyexecutor.StreamChunk{Payload: []byte(auth.ID)}
	close(chunks)
	return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
}

func (e *guardRouteExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) { return auth, nil }

func (e *guardRouteExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *guardRouteExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

type guardRouteFixture struct {
	m        *Manager
	cfg      internalconfig.ClaudeGuardConfig
	claude   *guardRouteExecutor
	fallback *guardRouteExecutor
}

// newGuardRouteFixture builds a session-affinity manager with one Claude OAuth
// credential per organization and a non-Claude fallback model.
func newGuardRouteFixture(t *testing.T, onExceed string, orgs ...string) *guardRouteFixture {
	t.Helper()
	return newGuardRouteFixtureWithSelector(t, NewSessionAffinitySelector(&RoundRobinSelector{}), onExceed, orgs...)
}

func newGuardRouteFixtureWithSelector(t *testing.T, selector *SessionAffinitySelector, onExceed string, orgs ...string) *guardRouteFixture {
	t.Helper()
	t.Cleanup(selector.Stop)
	cfg := internalconfig.ClaudeGuardConfig{
		Enabled:      true,
		Mode:         internalconfig.ClaudeGuardModeEnforce,
		OnExceed:     onExceed,
		Organization: internalconfig.ClaudeGuardLimit{MaxConcurrency: 1},
	}
	f := &guardRouteFixture{
		m:        NewManager(nil, selector, nil),
		cfg:      cfg,
		claude:   &guardRouteExecutor{id: "claude"},
		fallback: &guardRouteExecutor{id: guardFallbackProvider},
	}
	f.m.SetConfig(&internalconfig.Config{ClaudeGuard: cfg})
	f.m.SetFallbackChain([]string{guardFallbackClaudeModel, guardFallbackModel}, 3)
	f.m.RegisterExecutor(f.claude)
	f.m.RegisterExecutor(f.fallback)
	register := func(auth *Auth, models ...*registry.ModelInfo) {
		registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, models)
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
		if _, err := f.m.Register(WithSkipPersist(context.Background()), auth); err != nil {
			t.Fatalf("register auth: %v", err)
		}
	}
	for _, org := range orgs {
		register(&Auth{
			ID:         "guard-route-" + org,
			Provider:   "claude",
			Status:     StatusActive,
			Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth},
			Metadata:   map[string]any{"organization_uuid": org},
		}, &registry.ModelInfo{ID: claudeGuardTestModel}, &registry.ModelInfo{ID: guardFallbackClaudeModel})
	}
	register(&Auth{ID: "guard-route-fallback", Provider: guardFallbackProvider, Status: StatusActive}, &registry.ModelInfo{ID: guardFallbackModel})
	return f
}

// saturate occupies the only concurrency slot of an organization.
func (f *guardRouteFixture) saturate(t *testing.T, org string) *claudeGuardSlot {
	t.Helper()
	slot, denial := f.m.claudeGuard.acquire(f.cfg, "org:"+org, "", 1)
	if slot == nil || denial != nil {
		t.Fatalf("saturate %s = (%v, %v), want slot", org, slot, denial)
	}
	return slot
}

func (f *guardRouteFixture) run(t *testing.T, session string, payload string) (string, error) {
	t.Helper()
	if payload == "" {
		payload = `{"messages":[{"role":"user","content":"hi"}]}`
	}
	resp, err := f.m.Execute(context.Background(), []string{"claude"},
		cliproxyexecutor.Request{Model: claudeGuardTestModel, Payload: []byte(payload)},
		cliproxyexecutor.Options{Headers: http.Header{"Session-Id": []string{session}}, OriginalRequest: []byte(payload)})
	return string(resp.Payload), err
}

func orgOfGuardRouteAuth(authID string) string { return authID[len("guard-route-"):] }

func TestClaudeGuardSpilloverKeepsSessionBinding(t *testing.T) {
	f := newGuardRouteFixture(t, internalconfig.ClaudeGuardOnExceedReject, "org-a", "org-b")
	bound, err := f.run(t, "spill-session", "")
	if err != nil {
		t.Fatalf("first request error = %v", err)
	}
	slot := f.saturate(t, orgOfGuardRouteAuth(bound))
	spilled, err := f.run(t, "spill-session", "")
	if err != nil {
		t.Fatalf("spillover request error = %v", err)
	}
	if spilled == bound {
		t.Fatalf("spillover served by saturated credential %s", bound)
	}
	slot.release()
	for i := 0; i < 3; i++ {
		got, errRun := f.run(t, "spill-session", "")
		if errRun != nil {
			t.Fatalf("request after release error = %v", errRun)
		}
		if got != bound {
			t.Fatalf("request after release served by %s, want bound %s", got, bound)
		}
	}
}

func TestClaudeGuardNewSessionBindsWhereServed(t *testing.T) {
	f := newGuardRouteFixture(t, internalconfig.ClaudeGuardOnExceedReject, "org-a", "org-b")
	slot := f.saturate(t, "org-a")
	sessions := []string{"new-1", "new-2", "new-3", "new-4"}
	for _, session := range sessions {
		got, err := f.run(t, session, "")
		if err != nil || got != "guard-route-org-b" {
			t.Fatalf("%s while org-a is full = (%s, %v), want org-b", session, got, err)
		}
	}
	slot.release()
	for _, session := range sessions {
		got, err := f.run(t, session, "")
		if err != nil || got != "guard-route-org-b" {
			t.Fatalf("%s after release = (%s, %v), want the credential that served it", session, got, err)
		}
	}
}

func TestClaudeGuardFallbackServesOnceAndKeepsSessionBinding(t *testing.T) {
	f := newGuardRouteFixture(t, internalconfig.ClaudeGuardOnExceedFallback, "org-a", "org-b")
	bound, err := f.run(t, "fallback-session", "")
	if err != nil {
		t.Fatalf("first request error = %v", err)
	}
	slotA := f.saturate(t, "org-a")
	slotB := f.saturate(t, "org-b")
	claudeCalls := len(f.claude.Calls())

	got, err := f.run(t, "fallback-session", "")
	if err != nil {
		t.Fatalf("over-limit request error = %v, want fallback", err)
	}
	if got != "guard-route-fallback" {
		t.Fatalf("over-limit request served by %q, want the fallback credential", got)
	}
	if calls := f.claude.Calls(); len(calls) != claudeCalls {
		t.Fatalf("claude executor calls = %v, want none while over limit", calls)
	}

	slotA.release()
	slotB.release()
	for i := 0; i < 3; i++ {
		after, errRun := f.run(t, "fallback-session", "")
		if errRun != nil {
			t.Fatalf("request after release error = %v", errRun)
		}
		if after != bound {
			t.Fatalf("request after release served by %s, want bound %s", after, bound)
		}
	}
}

func TestClaudeGuardNeverRebindModelWaitsForItsCredential(t *testing.T) {
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		TTL:      time.Hour,
		RebindOn: SessionAffinityRebindOnNever,
	})
	f := newGuardRouteFixtureWithSelector(t, selector, internalconfig.ClaudeGuardOnExceedReject, "org-a", "org-b")
	bound, err := f.run(t, "never-session", "")
	if err != nil {
		t.Fatalf("first request error = %v", err)
	}
	slot := f.saturate(t, orgOfGuardRouteAuth(bound))
	before := len(f.claude.Calls())
	_, err = f.run(t, "never-session", "")
	assertClaudeGuardRejected(t, err)
	if calls := f.claude.Calls(); len(calls) != before {
		t.Fatalf("claude executor calls = %v, want no spillover for a never-rebind model", calls)
	}
	slot.release()
	after, err := f.run(t, "never-session", "")
	if err != nil || after != bound {
		t.Fatalf("request after release = (%s, %v), want bound %s", after, err, bound)
	}
}

func TestClaudeGuardFallbackStream(t *testing.T) {
	f := newGuardRouteFixture(t, internalconfig.ClaudeGuardOnExceedFallback, "org-a")
	slot := f.saturate(t, "org-a")
	defer slot.release()
	result, err := f.m.ExecuteStream(context.Background(), []string{"claude"},
		cliproxyexecutor.Request{Model: claudeGuardTestModel, Payload: []byte(`{"stream":true}`)},
		cliproxyexecutor.Options{Stream: true})
	if err != nil {
		t.Fatalf("ExecuteStream error = %v, want fallback", err)
	}
	var body []byte
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
		body = append(body, chunk.Payload...)
	}
	if string(body) != "guard-route-fallback" {
		t.Fatalf("stream served by %q, want the fallback credential", body)
	}
	if calls := f.claude.Calls(); len(calls) != 0 {
		t.Fatalf("claude executor calls = %v, want none", calls)
	}
}

func TestClaudeGuardFallbackKeeps429ForContinuations(t *testing.T) {
	for name, payload := range map[string]string{
		"claude_thread":      `{"thread":{"type":"continue","previous_message_id":"msg_01"}}`,
		"responses_previous": `{"previous_response_id":"resp_01","input":"next"}`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newGuardRouteFixture(t, internalconfig.ClaudeGuardOnExceedFallback, "org-a")
			slot := f.saturate(t, "org-a")
			defer slot.release()
			_, err := f.run(t, "continuation-"+name, payload)
			assertClaudeGuardRejected(t, err)
			if calls := f.fallback.Calls(); len(calls) != 0 {
				t.Fatalf("fallback calls = %v, want none for a continuation", calls)
			}
		})
	}
}

func TestClaudeGuardFallbackFailureReturnsGuardRejection(t *testing.T) {
	f := newGuardRouteFixture(t, internalconfig.ClaudeGuardOnExceedFallback, "org-a")
	f.fallback.fail = &Error{HTTPStatus: http.StatusInternalServerError, Message: "fallback upstream down"}
	slot := f.saturate(t, "org-a")
	defer slot.release()
	_, err := f.run(t, "fallback-down", "")
	assertClaudeGuardRejected(t, err)
	if calls := f.fallback.Calls(); len(calls) == 0 {
		t.Fatal("fallback was not attempted")
	}
	if calls := f.claude.Calls(); len(calls) != 0 {
		t.Fatalf("claude executor calls = %v, want none", calls)
	}
}

func TestClaudeGuardFallbackSkipsPersonalOAuthAndAllowsDirectAPIKey(t *testing.T) {
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	t.Cleanup(selector.Stop)
	cfg := internalconfig.ClaudeGuardConfig{
		Enabled:      true,
		Mode:         internalconfig.ClaudeGuardModeEnforce,
		OnExceed:     internalconfig.ClaudeGuardOnExceedFallback,
		Organization: internalconfig.ClaudeGuardLimit{MaxConcurrency: 1},
	}
	m := NewManager(nil, selector, nil)
	m.SetConfig(&internalconfig.Config{ClaudeGuard: cfg})
	m.SetFallbackChain([]string{guardFallbackClaudeModel, guardFallbackModel}, 3)
	claudeExec := &guardRouteExecutor{id: "claude"}
	fallbackExec := &guardRouteExecutor{id: guardFallbackProvider}
	m.RegisterExecutor(claudeExec)
	m.RegisterExecutor(fallbackExec)

	register := func(auth *Auth, models ...*registry.ModelInfo) {
		registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, models)
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
		if _, err := m.Register(WithSkipPersist(context.Background()), auth); err != nil {
			t.Fatalf("register auth: %v", err)
		}
	}
	personalOAuthA := &Auth{
		ID:         "guard-route-personal-oauth-a",
		Provider:   "claude",
		Status:     StatusActive,
		Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth, AttributeSourceBackend: AuthSourceFile},
		Metadata:   map[string]any{"access_token": "sk-ant-oat01-a"},
	}
	// personalOAuthB serves the fallback Claude model and stays unsaturated so only the
	// guard-fallback credential filter prevents it from handling the fallback hop.
	personalOAuthB := &Auth{
		ID:         "guard-route-personal-oauth-b",
		Provider:   "claude",
		Status:     StatusActive,
		Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth, AttributeSourceBackend: AuthSourceFile},
		Metadata:   map[string]any{"access_token": "sk-ant-oat01-b"},
	}
	register(personalOAuthA, &registry.ModelInfo{ID: claudeGuardTestModel})
	register(personalOAuthB, &registry.ModelInfo{ID: guardFallbackClaudeModel})
	register(&Auth{ID: "guard-route-fallback", Provider: guardFallbackProvider, Status: StatusActive}, &registry.ModelInfo{ID: guardFallbackModel})

	payload := []byte("{\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}")
	runSession := func() (string, error) {
		resp, err := m.Execute(context.Background(), []string{"claude"},
			cliproxyexecutor.Request{Model: claudeGuardTestModel, Payload: payload},
			cliproxyexecutor.Options{Headers: http.Header{"Session-Id": []string{"personal-oauth-fallback-session"}}, OriginalRequest: payload})
		return string(resp.Payload), err
	}

	bound, err := runSession()
	if err != nil {
		t.Fatalf("first personal OAuth request error = %v", err)
	}
	if bound != personalOAuthA.ID {
		t.Fatalf("first personal OAuth request bound to %q, want %q", bound, personalOAuthA.ID)
	}
	slotA, denialA := m.claudeGuard.acquire(cfg, "auth:"+personalOAuthA.ID, "", 1)
	if slotA == nil || denialA != nil {
		t.Fatalf("saturate personalOAuthA = (%v, %v), want slot", slotA, denialA)
	}
	claudeCalls := len(claudeExec.Calls())

	got, err := runSession()
	if err != nil {
		t.Fatalf("over-limit personal OAuth request error = %v, want fallback", err)
	}
	if got != "guard-route-fallback" {
		t.Fatalf("over-limit request served by %q, want guard-route-fallback", got)
	}
	if calls := claudeExec.Calls(); len(calls) != claudeCalls {
		t.Fatalf("claude executor calls = %v, want personalOAuthB skipped cleanly during fallback", calls)
	}

	slotA.release()
	for i := 0; i != 3; i++ {
		after, errAfter := runSession()
		if errAfter != nil || after != bound {
			t.Fatalf("request after release = (%s, %v), want bound %s", after, errAfter, bound)
		}
	}

	// Direct claude-api-key fallback target stays eligible during an OAuth guard spillover.
	directKeyFallback := &Auth{
		ID:       "guard-route-direct-apikey",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			AttributeSource:      "config:claude[direct]",
			AttributeConfigIndex: "0",
			AttributeAPIKey:      "sk-ant-oat01-direct",
		},
	}
	register(directKeyFallback, &registry.ModelInfo{ID: guardFallbackClaudeModel})
	slotA2, denialA2 := m.claudeGuard.acquire(cfg, "auth:"+personalOAuthA.ID, "", 1)
	if slotA2 == nil || denialA2 != nil {
		t.Fatalf("re-saturate personalOAuthA = (%v, %v), want slot", slotA2, denialA2)
	}
	defer slotA2.release()
	gotDirect, errDirect := runSession()
	if errDirect != nil {
		t.Fatalf("over-limit fallback with direct API key error = %v, want served", errDirect)
	}
	if gotDirect != directKeyFallback.ID {
		t.Fatalf("over-limit fallback served by %q, want %q", gotDirect, directKeyFallback.ID)
	}
}
