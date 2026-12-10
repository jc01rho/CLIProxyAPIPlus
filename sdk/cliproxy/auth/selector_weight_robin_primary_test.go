package auth

import (
	"context"
	"testing"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestWeightedRobinCycleWeightUsesConfiguredPriorityOnly(t *testing.T) {
	t.Parallel()

	primary := &Auth{
		ID: "ag-primary", Provider: "antigravity", Status: StatusActive,
	}
	weighted := &Auth{
		ID: "claude-key", Provider: "claude", Status: StatusActive,
		Attributes: map[string]string{"priority": "3"},
	}
	auths := []*Auth{primary, weighted}

	selector := &WeightedRobinSelector{}
	if _, err := selector.Pick(context.Background(), "mixed", "claude-opus-5-5", cliproxyexecutor.Options{}, auths); err != nil {
		t.Fatalf("Pick() error = %v", err)
	}

	snapshot := selector.QueueState("mixed", "claude-opus-5-5", auths)
	if snapshot.CycleLength != 4 || snapshot.TotalWeight != 4 {
		t.Fatalf("cycle length/total weight = %d/%d, want 4/4", snapshot.CycleLength, snapshot.TotalWeight)
	}
	weights := map[string]int{}
	for _, entry := range snapshot.Entries {
		weights[entry.AuthID] = entry.Weight
	}
	if weights["ag-primary"] != 1 {
		t.Errorf("primary weight = %d, want 1", weights["ag-primary"])
	}
	if weights["claude-key"] != 3 {
		t.Errorf("weighted peer weight = %d, want 3", weights["claude-key"])
	}
}
