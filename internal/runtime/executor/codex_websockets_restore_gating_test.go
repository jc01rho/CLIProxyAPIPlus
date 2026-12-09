package executor

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
)

// A chained websocket turn (previous_response_id already present) must not
// restore completion status on replayed function calls; a primary send must.
func TestCodexWebsocketRestoreGatingChainedVsPrimary(t *testing.T) {
	chained := ojson.NewDoc([]byte(`{"model":"gpt-6.2","previous_response_id":"p","input":[{"type":"function_call","call_id":"c1"}]}`))
	if !codexTurnIsChainedDoc(chained) {
		t.Fatal("chained doc should be detected")
	}
	// Executor gating: restore only when the turn is not chained.
	if !codexTurnIsChainedDoc(chained) {
		restoreCodexReplayedCallStatusDoc(chained)
	}
	if chained.Get("input.0.status").Exists() {
		t.Fatal("chained turn must skip status restore")
	}

	primary := ojson.NewDoc([]byte(`{"model":"gpt-6.2","input":[{"type":"function_call","call_id":"c1"}]}`))
	if codexTurnIsChainedDoc(primary) {
		t.Fatal("primary doc should not be chained")
	}
	if !codexTurnIsChainedDoc(primary) {
		restoreCodexReplayedCallStatusDoc(primary)
	}
	if !primary.Get("input.0.status").Exists() {
		t.Fatal("primary turn must restore status")
	}
}
