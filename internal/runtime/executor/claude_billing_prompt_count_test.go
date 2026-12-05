package executor

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
)

// claudeCountUserPrompts counts user messages that carry anything besides tool
// results. A tool-result message continues the prompt before it, so its
// request keeps that prompt's position, as Claude Code's cc_prompt_index does.
// The wire-vector tests use it to derive the stateless billing prompt count;
// production billing takes its counters from the continuity store instead.
func claudeCountUserPrompts(payload []byte) int {
	count := 0
	ojson.GetBytesNoCopy(payload, "messages").ForEach(func(_, message ojson.Result) bool {
		if message.Get("role").String() != "user" {
			return true
		}
		content := message.Get("content")
		if content.IsArray() {
			blocks := content.Array()
			onlyToolResults := len(blocks) > 0
			for _, block := range blocks {
				if block.Get("type").String() != "tool_result" {
					onlyToolResults = false
					break
				}
			}
			if onlyToolResults {
				return true
			}
		}
		count++
		return true
	})
	return count
}

func TestGenerateBillingHeaderOmitsTurnOriginWithoutPromptIDOrCount(t *testing.T) {
	const prefix = "x-anthropic-billing-header: cc_version=2.1.302."
	for _, tc := range []struct {
		name        string
		promptID    string
		promptIndex int
		origin      string
		want        string
	}{
		{name: "human turn with prompt id and count", promptID: "p-1", promptIndex: 2, origin: "human", want: " cch=00000; cc_prompt_id=p-1; cc_turn_origin=human; cc_prompt_index=2; cc_turn_index=2;"},
		{name: "human turn without prompt id", promptIndex: 2, origin: "human", want: " cch=00000;"},
		{name: "human turn without user prompts", promptID: "p-1", origin: "human", want: " cch=00000; cc_prompt_id=p-1;"},
		{name: "no origin", promptID: "p-1", promptIndex: 1, want: " cch=00000; cc_prompt_id=p-1;"},
		{name: "sdk origin is not stateless", promptID: "p-1", promptIndex: 1, origin: "sdk", want: " cch=00000; cc_prompt_id=p-1;"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := generateBillingHeader(true, "2.1.302", "hello", "cli", "", false, "", tc.promptID, tc.promptIndex, tc.origin)
			fp := computeFingerprint("hello", "2.1.302")
			want := prefix + fp + "; cc_entrypoint=cli;" + tc.want
			if got != want {
				t.Fatalf("billing header\n got %q\nwant %q", got, want)
			}
		})
	}
}

func TestClaudeCountUserPromptsSkipsToolResultOnlyMessages(t *testing.T) {
	payload := []byte(`{"messages":[` +
		`{"role":"user","content":"first"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"x","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t2","content":"ok"},{"type":"text","text":"second"}]}` +
		`]}`)
	if got := claudeCountUserPrompts(payload); got != 2 {
		t.Fatalf("claudeCountUserPrompts = %d, want 2", got)
	}
}
