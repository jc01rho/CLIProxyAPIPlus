package auth

import (
	"context"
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

// statusBudgetExecutor serves one provider. Its credentials fail with a configured HTTP status
// when failing is set and answer otherwise.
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
		return cliproxyexecutor.Response{}, &Error{HTTPStatus: e.status, Message: "empty completion"}
	}
	return cliproxyexecutor.Response{Payload: []byte("ok")}, nil
}

func (e *statusBudgetExecutor) ExecuteStream(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, &Error{HTTPStatus: http.StatusNotImplemented, Message: "unused"}
}

func (e *statusBudgetExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (e *statusBudgetExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusNotImplemented, Message: "unused"}
}

func (e *statusBudgetExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

// The OpenAI-compatible executor reports an empty completion with an HTTP status. This pins the
// conductor contract that choice relies on: with max-retry-credentials=2, a provider whose two
// credentials both fail only hands over to the next provider when the status preserves the
// attempt budget (503). A 502 spends the budget on the two credentials of the failing provider.
func TestExecuteStatusAndAttemptBudgetAcrossProviders(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		wantReached bool
	}{
		{"503 keeps the attempt budget and reaches the next provider", http.StatusServiceUnavailable, true},
		{"502 spends the budget on the failing provider", http.StatusBadGateway, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			manager.SetRetryConfig(0, 0, 2)
			recorder := &statusBudgetRecorder{}
			manager.RegisterExecutor(&statusBudgetExecutor{id: "budget-high", status: tc.status, failing: true, recorder: recorder})
			manager.RegisterExecutor(&statusBudgetExecutor{id: "budget-low", recorder: recorder})

			model := "budget-test-model"
			reg := registry.GetGlobalRegistry()
			auths := []*Auth{
				{ID: "budget-high-a", Provider: "budget-high", Attributes: map[string]string{"priority": "10"}},
				{ID: "budget-high-b", Provider: "budget-high", Attributes: map[string]string{"priority": "10"}},
				{ID: "budget-low-a", Provider: "budget-low", Attributes: map[string]string{"priority": "5"}},
			}
			for _, auth := range auths {
				reg.RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
				if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
					t.Fatalf("register %s: %v", auth.ID, errRegister)
				}
			}
			t.Cleanup(func() {
				for _, auth := range auths {
					reg.UnregisterClient(auth.ID)
				}
			})

			_, errExecute := manager.Execute(context.Background(), []string{"budget-high", "budget-low"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
			reached := false
			for _, id := range recorder.calls() {
				if id == "budget-low-a" {
					reached = true
				}
			}
			if reached != tc.wantReached {
				t.Fatalf("next provider reached = %v, want %v (calls %v, err %v)", reached, tc.wantReached, recorder.calls(), errExecute)
			}
			if tc.wantReached && errExecute != nil {
				t.Fatalf("the next provider answered, Execute() error = %v", errExecute)
			}
		})
	}
}
