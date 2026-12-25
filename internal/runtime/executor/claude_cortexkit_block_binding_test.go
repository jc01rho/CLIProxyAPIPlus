package executor

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
)

// Follows applyThinkingBindingControls in cortexkit/anthropic-auth v2.31.0
// (packages/core/src/thinking-binding.ts): only Opus 5.6 and Sonnet 5.6 default
// to drop_block without replayed thinking, and only with adaptive thinking.
func TestClaudeCortexkitBlockBindingFromFirstRequest(t *testing.T) {
	const path = "thinking.block_binding.prefix_mismatch_behavior"
	for _, tc := range []struct {
		name, model, thinking, want string
	}{
		{name: "opus 5.6 adaptive", model: "claude-opus-5-6", thinking: `,"thinking":{"type":"adaptive"}`, want: "drop_block"},
		{name: "sonnet 5.6 adaptive", model: "claude-sonnet-5-6", thinking: `,"thinking":{"type":"adaptive"}`, want: "drop_block"},
		{name: "caller policy kept", model: "claude-opus-5-6", thinking: `,"thinking":{"type":"adaptive","block_binding":{"prefix_mismatch_behavior":"error"}}`, want: "error"},
		{name: "opus 5.6 without thinking", model: "claude-opus-5-6"},
		{name: "opus 5.6 disabled", model: "claude-opus-5-6", thinking: `,"thinking":{"type":"disabled"}`},
		{name: "opus 5.5 adaptive", model: "claude-opus-5-5", thinking: `,"thinking":{"type":"adaptive"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"model":"` + tc.model + `","messages":[{"role":"user","content":"hi"}]` + tc.thinking + `}`)
			got := applyClaudePreservedThinkingBinding(body)
			if value := ojson.GetBytes(got, path).String(); value != tc.want {
				t.Fatalf("%s = %q, want %q; body=%s", path, value, tc.want, got)
			}
		})
	}
}
