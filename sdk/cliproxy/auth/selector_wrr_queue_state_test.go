package auth

import "testing"

func TestWeightedRoundRobinQueueStateReportsWeights(t *testing.T) {
	t.Parallel()

	selector := &WeightedRoundRobinSelector{}
	auths := []*Auth{
		{ID: "a", Label: "a", Provider: "openai-compatibility", Attributes: map[string]string{AttributeWeight: "3"}},
		{ID: "b", Label: "b", Provider: "openai-compatibility", Attributes: map[string]string{AttributeWeight: "1"}},
		{ID: "off", Label: "off", Provider: "openai-compatibility", Attributes: map[string]string{AttributeWeight: "0"}},
		{ID: "other", Label: "other", Provider: "claude"},
	}

	snapshot := selector.QueueState("openai-compatibility", "", auths)

	if len(snapshot.Entries) != 3 {
		t.Fatalf("entries = %d, want 3 (provider filter applied)", len(snapshot.Entries))
	}
	if snapshot.Entries[0].AuthID != "a" || snapshot.Entries[0].Weight != 3 {
		t.Fatalf("first entry = %+v, want auth a weight 3", snapshot.Entries[0])
	}
	if snapshot.TotalWeight != 4 {
		t.Fatalf("TotalWeight = %d, want 4 (excluded weight-0 auth)", snapshot.TotalWeight)
	}
	for _, entry := range snapshot.Entries {
		if entry.AuthID == "off" && (entry.InCycle || entry.Available) {
			t.Fatalf("weight-0 auth must be neither in cycle nor available: %+v", entry)
		}
	}
}

func TestUnwrapWeightedRoundRobinSelectorThroughSessionAffinity(t *testing.T) {
	t.Parallel()

	inner := &WeightedRoundRobinSelector{}
	if got := UnwrapWeightedRoundRobinSelector(NewSessionAffinitySelector(inner)); got != inner {
		t.Fatalf("unwrap through session affinity = %p, want %p", got, inner)
	}
	if got := UnwrapWeightedRoundRobinSelector(&RoundRobinSelector{}); got != nil {
		t.Fatalf("round-robin must not unwrap, got %p", got)
	}
}
