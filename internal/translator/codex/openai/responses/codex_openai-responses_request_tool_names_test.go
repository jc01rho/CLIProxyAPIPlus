package responses

import (
	"regexp"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestConvertOpenAIResponsesRequestToCodexSanitizesHistoryToolCallNames(t *testing.T) {
	input := `{"tools":[{"type":"function","name":"keep.me"}],"input":[
		{"type":"message","role":"user","name":"user name","content":[{"type":"input_text","text":"hi"}]},
		{"type":"function_call","call_id":"call_1","name":"mcp server:tool name","arguments":"{}"},
		{"type":"function_call_output","call_id":"call_1","output":"ok"},
		{"type":"custom_tool_call","call_id":"call_2","name":"apply patch/한글","input":"x"},
		{"type":"custom_tool_call_output","call_id":"call_2","output":"ok"},
		{"type":"function_call","call_id":"call_3","name":"valid.name-1_ok","arguments":"{}"}
	]}`
	out, err := ConvertOpenAIResponsesRequestToCodex("codex-test", []byte(input), false)
	if err != nil {
		t.Fatalf("ConvertOpenAIResponsesRequestToCodex() error = %v", err)
	}
	want := map[string]string{
		"input.0.name": "user_name",
		"input.1.name": "mcp_server_tool_name",
		"input.3.name": "apply_patch___",
		"input.5.name": "valid.name-1_ok",
		"tools.0.name": "keep.me",
	}
	for path, wantName := range want {
		if got := ojson.GetBytesNoCopy(out, path).String(); got != wantName {
			t.Fatalf("%s = %q, want %q; output=%s", path, got, wantName, out)
		}
	}
	valid := regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)
	for _, path := range []string{"input.1.name", "input.3.name", "input.5.name"} {
		if got := ojson.GetBytesNoCopy(out, path).String(); !valid.MatchString(got) {
			t.Fatalf("%s = %q does not match the Codex name pattern", path, got)
		}
	}
}
