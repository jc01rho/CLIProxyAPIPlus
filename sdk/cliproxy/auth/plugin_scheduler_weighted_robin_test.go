package auth

import (
	"context"
	"testing"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestManagerPluginSchedulerExcludeCandidatesWeightedRobinKeepsAllPriorityTiers(t *testing.T) {
	const picks = 27

	for _, tc := range []struct {
		name             string
		mixed            bool
		acrossPriorities bool
	}{
		{name: "single", mixed: false, acrossPriorities: false},
		{name: "single_across", mixed: false, acrossPriorities: true},
		{name: "mixed", mixed: true, acrossPriorities: false},
		{name: "mixed_across", mixed: true, acrossPriorities: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager := NewManager(nil, &WeightedRobinSelector{}, nil)
			manager.executors["antigravity"] = schedulerTestExecutor{}
			manager.executors["claude"] = schedulerTestExecutor{}

			for _, candidate := range []*Auth{
				{ID: "ag-high-1", Provider: "antigravity", Attributes: map[string]string{"priority": "50"}},
				{ID: "ag-high-2", Provider: "antigravity", Attributes: map[string]string{"priority": "50"}},
				{ID: "ag-mid", Provider: "antigravity", Attributes: map[string]string{"priority": "20"}},
				{ID: "claude-low", Provider: "claude", Attributes: map[string]string{"priority": "7"}},
			} {
				if _, errRegister := manager.Register(context.Background(), candidate); errRegister != nil {
					t.Fatalf("Register(%s) error = %v", candidate.ID, errRegister)
				}
			}

			manager.SetPluginScheduler(&fakePluginScheduler{
				acrossPriorities: tc.acrossPriorities,
				resp: pluginapi.SchedulerPickResponse{
					Handled:           false,
					ExcludeCandidates: []string{"ag-high-1", "ag-high-2"},
				},
				handled: false,
			})

			counts := make(map[string]int)
			for i := 0; i < picks; i++ {
				var (
					selected *Auth
					errPick  error
				)
				if tc.mixed {
					selected, _, _, errPick = manager.pickNextMixed(context.Background(), []string{"antigravity", "claude"}, "", cliproxyexecutor.Options{}, nil)
				} else {
					selected, _, errPick = manager.pickNext(context.Background(), "antigravity", "", cliproxyexecutor.Options{}, nil)
				}
				if errPick != nil {
					t.Fatalf("pick #%d error = %v", i+1, errPick)
				}
				if selected == nil {
					t.Fatalf("pick #%d returned nil auth", i+1)
				}
				counts[selected.ID]++
			}

			if counts["ag-mid"] != 20 || counts["claude-low"] != 7 {
				t.Fatalf("weighted distribution = %v, want ag-mid=20 claude-low=7", counts)
			}
		})
	}
}
