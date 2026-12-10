package auth

import (
	"context"
	"net/http"
	"testing"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const upstreamGuardsCapacity503 = `{"error":{"code":503,"status":"UNAVAILABLE","message":"No capacity available for model","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_CAPACITY_EXHAUSTED"}]}}`

const upstreamGuardsPlain400 = `{"error":{"type":"invalid_request_error","message":"tools.0.name: field required"}}`

func upstreamGuardsRun(t *testing.T, manager *Manager, ctx context.Context, stream bool, model string) error {
	t.Helper()
	if !stream {
		_, errRun := manager.Execute(ctx, []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
		return errRun
	}
	res, errRun := manager.ExecuteStream(ctx, []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
	if errRun != nil {
		return errRun
	}
	var chunkErr error
	for chunk := range res.Chunks {
		if chunk.Err != nil {
			chunkErr = chunk.Err
		}
	}
	return chunkErr
}

// Upstream stops the Antigravity credits retry on a plain request-invalid 400:
// the same bad request must not be replayed on every account's paid credits. The
// fork's 400/422 credential rotation stays for non-credits attempts.
func TestAntigravityCreditsRetry_Plain400StopsCandidateLoop(t *testing.T) {
	previous := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previous) })

	// The Antigravity credits retry only covers Anthropic routes.
	const model = "claude-sonnet-4-6"
	for _, stream := range []bool{false, true} {
		mode := "execute"
		if stream {
			mode = "stream"
		}
		t.Run(mode+"/post_loop_credits_retry", func(t *testing.T) {
			manager, exec, authIDs := setupIssue7658CreditsManager(t, "ag-guard-400-loop-"+mode, model, 3, nil, 0, nil)
			fail := func(ctx context.Context) error {
				if AntigravityCreditsRequested(ctx) {
					return &Error{HTTPStatus: http.StatusBadRequest, Message: upstreamGuardsPlain400}
				}
				return &Error{HTTPStatus: http.StatusServiceUnavailable, Message: upstreamGuardsCapacity503}
			}
			exec.executeFn = func(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				return cliproxyexecutor.Response{}, fail(ctx)
			}
			exec.streamFn = func(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
				return nil, fail(ctx)
			}

			errRun := upstreamGuardsRun(t, manager, context.Background(), stream, model)
			if errRun == nil {
				t.Fatal("expected the credits 400 to surface, got success")
			}
			if normal := exec.NormalCalls(); len(normal) == 0 {
				t.Fatalf("normalCalls = %v, want the normal round to run first", normal)
			}
			if credits := exec.CreditsCalls(); len(credits) != 1 || credits[0] != authIDs[0] {
				t.Fatalf("creditsCalls = %v, want [%s]: a plain 400 must stop the credits candidate loop", credits, authIDs[0])
			}
			if status := statusCodeFromError(errRun); status != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (err=%v)", status, errRun)
			}
		})

		t.Run(mode+"/explicit_credits_request", func(t *testing.T) {
			manager, exec, authIDs := setupIssue7658CreditsManager(t, "ag-guard-400-explicit-"+mode, model, 3, nil, 0, nil)
			exec.executeFn = func(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusBadRequest, Message: upstreamGuardsPlain400}
			}
			exec.streamFn = func(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
				return nil, &Error{HTTPStatus: http.StatusBadRequest, Message: upstreamGuardsPlain400}
			}

			errRun := upstreamGuardsRun(t, manager, WithAntigravityCredits(context.Background()), stream, model)
			if errRun == nil {
				t.Fatal("expected the credits 400 to surface, got success")
			}
			if status := statusCodeFromError(errRun); status != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (err=%v)", status, errRun)
			}
			if credits := exec.CreditsCalls(); len(credits) != 1 || credits[0] != authIDs[0] {
				t.Fatalf("creditsCalls = %v, want [%s]: a plain 400 on a credits request must not rotate accounts", credits, authIDs[0])
			}
		})
	}
}

// The fork keeps rotating a plain 400 across credentials outside the credits retry.
func TestAntigravityNormalRequest_Plain400StillRotates(t *testing.T) {
	previous := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previous) })

	const model = "gemini-2.5-pro"
	manager, exec, _ := setupIssue7658CreditsManager(t, "ag-guard-400-normal", model, 3, nil, 0, nil)
	exec.executeFn = func(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
		return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusBadRequest, Message: upstreamGuardsPlain400}
	}
	if errRun := upstreamGuardsRun(t, manager, context.Background(), false, model); errRun == nil {
		t.Fatal("expected error, got success")
	}
	if normal := exec.NormalCalls(); len(normal) != 3 {
		t.Fatalf("normalCalls = %v, want all 3 credentials tried (fork 400 rotation)", normal)
	}
	if credits := exec.CreditsCalls(); len(credits) != 0 {
		t.Fatalf("creditsCalls = %v, want none", credits)
	}
}

// A plugin scheduler that rejects a retry round ends the request terminally: no
// further round runs and the Antigravity credits retry is not attempted.
func TestAntigravitySchedulerRejectedRound_EndsWithoutCreditsRetry(t *testing.T) {
	previous := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previous) })

	// The Antigravity credits retry only covers Anthropic routes.
	const model = "claude-sonnet-4-6"
	for _, stream := range []bool{false, true} {
		mode := "execute"
		if stream {
			mode = "stream"
		}
		t.Run(mode, func(t *testing.T) {
			// One credential per round, so round 0 ends on its upstream failure and
			// round 1 still has an untried credential for the scheduler to reject.
			manager, exec, authIDs := setupIssue7658CreditsManager(t, "ag-guard-reject-"+mode, model, 2, nil, 1, nil)
			manager.SetRetryConfig(3, 0, 1)
			exec.executeFn = func(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				if AntigravityCreditsRequested(ctx) {
					return cliproxyexecutor.Response{Payload: []byte("credits")}, nil
				}
				return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusServiceUnavailable, Message: upstreamGuardsCapacity503}
			}
			exec.streamFn = func(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
				if AntigravityCreditsRequested(ctx) {
					ch := make(chan cliproxyexecutor.StreamChunk, 1)
					ch <- cliproxyexecutor.StreamChunk{Payload: []byte("credits")}
					close(ch)
					return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
				}
				return nil, &Error{HTTPStatus: http.StatusServiceUnavailable, Message: upstreamGuardsCapacity503}
			}

			scheduler := &fakePluginScheduler{}
			scheduler.pick = func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
				if scheduler.calls == 1 {
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authIDs[0]}, true, nil
				}
				return pluginapi.SchedulerPickResponse{Handled: true, Reject: true, RejectReason: "round rejected by plugin"}, true, nil
			}
			manager.SetPluginScheduler(scheduler)

			errRun := upstreamGuardsRun(t, manager, context.Background(), stream, model)
			if errRun == nil {
				t.Fatal("expected the first round's failure, got success (credits retry ran after a scheduler reject)")
			}
			if status := statusCodeFromError(errRun); status != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want the first round's 503 (err=%v)", status, errRun)
			}
			if credits := exec.CreditsCalls(); len(credits) != 0 {
				t.Fatalf("creditsCalls = %v, want none after a scheduler-rejected round", credits)
			}
			if normal := exec.NormalCalls(); len(normal) != 1 {
				t.Fatalf("normalCalls = %v, want 1: no round may run after the scheduler reject", normal)
			}
			if scheduler.calls != 2 {
				t.Fatalf("scheduler calls = %d, want 2 (round 0 pick, round 1 reject)", scheduler.calls)
			}
		})
	}
}

// A scheduler that rejects the very first round (no earlier error) must end the
// request without any round or Antigravity credits retry.
func TestAntigravitySchedulerRejectOnFirstRound_NoCreditsRetry(t *testing.T) {
	previous := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previous) })

	const model = "claude-sonnet-4-6"
	for _, stream := range []bool{false, true} {
		mode := "execute"
		if stream {
			mode = "stream"
		}
		t.Run(mode, func(t *testing.T) {
			manager, exec, _ := setupIssue7658CreditsManager(t, "ag-guard-first-reject-"+mode, model, 2, nil, 1, nil)
			manager.SetRetryConfig(3, 0, 1)
			exec.executeFn = func(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				return cliproxyexecutor.Response{Payload: []byte("ok")}, nil
			}
			exec.streamFn = func(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
				ch := make(chan cliproxyexecutor.StreamChunk, 1)
				ch <- cliproxyexecutor.StreamChunk{Payload: []byte("ok")}
				close(ch)
				return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
			}
			picks := 0
			scheduler := &fakePluginScheduler{}
			scheduler.pick = func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
				picks++
				return pluginapi.SchedulerPickResponse{Handled: true, Reject: true, RejectReason: "first round rejected"}, true, nil
			}
			manager.SetPluginScheduler(scheduler)

			if errRun := upstreamGuardsRun(t, manager, context.Background(), stream, model); errRun == nil {
				t.Fatal("expected the scheduler reject to surface, got success")
			}
			if credits := exec.CreditsCalls(); len(credits) != 0 {
				t.Fatalf("creditsCalls = %v, want none after a first-round scheduler reject", credits)
			}
			if normal := exec.NormalCalls(); len(normal) != 0 {
				t.Fatalf("normalCalls = %v, want none: the scheduler rejected before any upstream call", normal)
			}
			if picks != 1 {
				t.Fatalf("scheduler picks = %d, want 1 (no round after the reject)", picks)
			}
		})
	}
}

// A request-scoped 404 (item not persisted) on the credits retry must stop the
// candidate loop, while an ordinary "model not found" 404 keeps rotating as the
// fork always did: the credits variant only switches off the 400/422 rotation.
func TestAntigravityCreditsRetry_404ScopeIsUnchanged(t *testing.T) {
	previous := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previous) })

	const model = "claude-sonnet-4-6"
	for _, tc := range []struct {
		name      string
		message   string
		wantCalls int
	}{
		{"request_scoped_item_not_persisted", "Item with id 'rs_1' not found. Items are not persisted when `store` is set to false.", 1},
		{"ordinary_model_not_found_rotates", "model not found: claude-sonnet-4-6", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, exec, _ := setupIssue7658CreditsManager(t, "ag-guard-404-"+tc.name, model, 3, nil, 0, nil)
			exec.executeFn = func(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				if AntigravityCreditsRequested(ctx) {
					return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusNotFound, Message: tc.message}
				}
				return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusServiceUnavailable, Message: upstreamGuardsCapacity503}
			}
			_ = upstreamGuardsRun(t, manager, context.Background(), false, model)
			if credits := exec.CreditsCalls(); len(credits) != tc.wantCalls {
				t.Fatalf("creditsCalls = %v, want %d attempt(s)", credits, tc.wantCalls)
			}
		})
	}
}

// The credits request-fault stop is Antigravity-only: a plain 400 from another
// provider on a mixed route keeps the fork's credential rotation even while a
// credits context is in flight.
func TestRequestInvalidErrorForAttempt_OnlyAntigravityCreditsStops(t *testing.T) {
	plain400 := &Error{HTTPStatus: http.StatusBadRequest, Message: upstreamGuardsPlain400}
	credits := WithAntigravityCredits(context.Background())
	if !isRequestInvalidErrorForAttempt(credits, "antigravity", plain400) {
		t.Fatal("a plain 400 on an Antigravity credits attempt must count as a request fault")
	}
	if isRequestInvalidErrorForAttempt(credits, "codex", plain400) {
		t.Fatal("a plain 400 from another provider must keep rotating, even with a credits context")
	}
	if isRequestInvalidErrorForAttempt(context.Background(), "antigravity", plain400) {
		t.Fatal("a plain 400 on a non-credits Antigravity attempt must keep the fork rotation")
	}
}

// A plain 400 while preparing a credits candidate stops the retry on that first
// account instead of preparing every other account's credits; the failure that
// surfaces is the prepare error's own 400.
func TestAntigravityCreditsRetry_Plain400OnPrepareStopsCandidateLoop(t *testing.T) {
	previous := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previous) })

	const model = "claude-sonnet-4-6"
	for _, stream := range []bool{false, true} {
		mode := "execute"
		if stream {
			mode = "stream"
		}
		t.Run(mode, func(t *testing.T) {
			manager, exec, _ := setupIssue7658CreditsManager(t, "ag-guard-prepare-400-"+mode, model, 3, nil, 0, nil)
			var prepared []string
			exec.prepareCheck = func(*Auth) bool { return true }
			exec.prepareFn = func(ctx context.Context, auth *Auth) (*Auth, error) {
				if AntigravityCreditsRequested(ctx) {
					prepared = append(prepared, auth.ID)
					return auth, &Error{HTTPStatus: http.StatusBadRequest, Message: upstreamGuardsPlain400}
				}
				return auth, nil
			}
			capacity := func() error {
				return &Error{HTTPStatus: http.StatusServiceUnavailable, Message: upstreamGuardsCapacity503}
			}
			exec.executeFn = func(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				return cliproxyexecutor.Response{}, capacity()
			}
			exec.streamFn = func(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
				return nil, capacity()
			}

			errRun := upstreamGuardsRun(t, manager, context.Background(), stream, model)
			if errRun == nil {
				t.Fatal("expected the credits prepare 400 to surface, got success")
			}
			if status := statusCodeFromError(errRun); status != http.StatusBadRequest {
				t.Fatalf("status = %d, want the prepare error's 400 (err=%v)", status, errRun)
			}
			if len(prepared) != 1 {
				t.Fatalf("credits prepare ran on %v, want exactly one account", prepared)
			}
			if credits := exec.CreditsCalls(); len(credits) != 0 {
				t.Fatalf("creditsCalls = %v, want none after the prepare failure", credits)
			}
		})
	}
}

// Outside a credits retry the fork keeps rotating a plain 400 across accounts, on
// the stream path as well as on the non-stream one.
func TestNormalRequest_Plain400StillRotatesOnStream(t *testing.T) {
	previous := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previous) })

	const model = "claude-sonnet-4-6"
	manager, exec, _ := setupIssue7658CreditsManager(t, "ag-guard-normal-400-stream", model, 3, nil, 0, nil)
	exec.streamFn = func(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
		return nil, &Error{HTTPStatus: http.StatusBadRequest, Message: upstreamGuardsPlain400}
	}
	_ = upstreamGuardsRun(t, manager, context.Background(), true, model)
	if normal := exec.NormalCalls(); len(normal) < 2 {
		t.Fatalf("normalCalls = %v, want the plain 400 to rotate across accounts", normal)
	}
}
