package auth

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// statusBudgetRecorder collects the credential order across providers.
type statusBudgetRecorder struct {
	mu    sync.Mutex
	order []string
}

func (r *statusBudgetRecorder) record(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.order = append(r.order, id)
}

func (r *statusBudgetRecorder) calls() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.order...)
}

// statusBudgetError has the shape of the OpenAI-compatible executor's own status error: a plain
// error that exposes StatusCode() and no error code.
type statusBudgetError struct{ code int }

func (e statusBudgetError) Error() string   { return fmt.Sprintf("empty completion (%d)", e.code) }
func (e statusBudgetError) StatusCode() int { return e.code }

// statusBudgetExecutor serves one provider. Its credentials fail with a configured HTTP status
// when failing is set and answer otherwise, for both the buffered and the streaming entry point.
type statusBudgetExecutor struct {
	id       string
	status   int
	failing  bool
	recorder *statusBudgetRecorder
}

func (e *statusBudgetExecutor) Identifier() string { return e.id }

func (e *statusBudgetExecutor) Execute(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.recorder.record(auth.ID)
	if e.failing {
		return cliproxyexecutor.Response{}, statusBudgetError{code: e.status}
	}
	return cliproxyexecutor.Response{Payload: []byte("ok")}, nil
}

func (e *statusBudgetExecutor) ExecuteStream(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	e.recorder.record(auth.ID)
	if e.failing {
		return nil, statusBudgetError{code: e.status}
	}
	chunks := make(chan cliproxyexecutor.StreamChunk, 1)
	chunks <- cliproxyexecutor.StreamChunk{Payload: []byte("ok")}
	close(chunks)
	return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
}

func (e *statusBudgetExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (e *statusBudgetExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, statusBudgetError{code: http.StatusNotImplemented}
}

func (e *statusBudgetExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

// The OpenAI-compatible executor reports an empty completion with an HTTP status. This pins the
// conductor contract that choice relies on, for the buffered and the streaming entry point: with
// max-retry-credentials=2, a provider whose two credentials both fail only hands over to the next
// provider when the status preserves the attempt budget (503). A 502 spends the budget on the two
// credentials of the failing provider and stops there.
func TestExecuteStatusAndAttemptBudgetAcrossProviders(t *testing.T) {
	type invoke func(*Manager, []string, cliproxyexecutor.Request) (string, error)
	entries := map[string]invoke{
		"execute": func(m *Manager, providers []string, req cliproxyexecutor.Request) (string, error) {
			resp, err := m.Execute(context.Background(), providers, req, cliproxyexecutor.Options{})
			return string(resp.Payload), err
		},
		"execute_stream": func(m *Manager, providers []string, req cliproxyexecutor.Request) (string, error) {
			result, err := m.ExecuteStream(context.Background(), providers, req, cliproxyexecutor.Options{})
			if err != nil {
				return "", err
			}
			payload := ""
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					return payload, chunk.Err
				}
				payload += string(chunk.Payload)
			}
			return payload, nil
		},
	}
	for entryName, run := range entries {
		for _, tc := range []struct {
			name      string
			status    int
			wantCalls []string
			wantErr   bool
		}{
			{"503 keeps the attempt budget and reaches the next provider", http.StatusServiceUnavailable, []string{"budget-high-a", "budget-high-b", "budget-low-a"}, false},
			{"502 spends the budget on the failing provider", http.StatusBadGateway, []string{"budget-high-a", "budget-high-b"}, true},
		} {
			t.Run(entryName+"/"+tc.name, func(t *testing.T) {
				manager := NewManager(nil, &RoundRobinSelector{}, nil)
				manager.SetRetryConfig(0, 0, 2)
				recorder := &statusBudgetRecorder{}
				manager.RegisterExecutor(&statusBudgetExecutor{id: "budget-high", status: tc.status, failing: true, recorder: recorder})
				manager.RegisterExecutor(&statusBudgetExecutor{id: "budget-low", recorder: recorder})

				model := "budget-test-model"
				reg := registry.GetGlobalRegistry()
				for _, auth := range []*Auth{
					{ID: "budget-high-a", Provider: "budget-high", Attributes: map[string]string{"priority": "10"}},
					{ID: "budget-high-b", Provider: "budget-high", Attributes: map[string]string{"priority": "10"}},
					{ID: "budget-low-a", Provider: "budget-low", Attributes: map[string]string{"priority": "5"}},
				} {
					auth := auth
					reg.RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
					t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
					if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
						t.Fatalf("register %s: %v", auth.ID, errRegister)
					}
				}

				payload, err := run(manager, []string{"budget-high", "budget-low"}, cliproxyexecutor.Request{Model: model})
				got := recorder.calls()
				if len(got) != len(tc.wantCalls) {
					t.Fatalf("calls = %v, want %v (err %v)", got, tc.wantCalls, err)
				}
				for i := range got {
					if got[i] != tc.wantCalls[i] {
						t.Fatalf("calls = %v, want %v", got, tc.wantCalls)
					}
				}
				if (err != nil) != tc.wantErr {
					t.Fatalf("error = %v, want error %v", err, tc.wantErr)
				}
				if !tc.wantErr && payload != "ok" {
					t.Fatalf("payload = %q, want %q", payload, "ok")
				}
			})
		}
	}
}
