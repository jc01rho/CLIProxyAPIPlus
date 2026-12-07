package executor

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestCodexGPTSeriesVersion(t *testing.T) {
	cases := []struct {
		model string
		major int
		minor int
		ok    bool
	}{
		{"gpt-6.2", 6, 2, true},
		{"gpt-6.1", 6, 1, true},
		{"gpt-6.10", 6, 10, true},
		{"gpt-6.2-codex", 6, 2, true},
		{"gpt-6-astra", 6, 0, true},
		{"gpt-5.5", 5, 5, true},
		{"claude-opus-5", 0, 0, false},
		{"", 0, 0, false},
	}
	for _, tc := range cases {
		major, minor, ok := codexGPTSeriesVersion(tc.model)
		if ok != tc.ok || major != tc.major || minor != tc.minor {
			t.Fatalf("codexGPTSeriesVersion(%q) = (%d,%d,%v), want (%d,%d,%v)", tc.model, major, minor, ok, tc.major, tc.minor, tc.ok)
		}
	}
}

func TestRestoreCodexReplayedCallStatusDoc(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "gpt-6.2 completes a status-less replayed call",
			body: `{"model":"gpt-6.2-sol","input":[{"type":"function_call","name":"a","arguments":"{}"},{"type":"function_call_output","call_id":"1","output":"x"}]}`,
			want: `{"model":"gpt-6.2-sol","input":[{"type":"function_call","name":"a","arguments":"{}","status":"completed"},{"type":"function_call_output","call_id":"1","output":"x"}]}`,
		},
		{
			name: "a null status is a missing status",
			body: `{"model":"gpt-6.2","input":[{"type":"function_call","status":null}]}`,
			want: `{"model":"gpt-6.2","input":[{"type":"function_call","status":"completed"}]}`,
		},
		{
			name: "an existing status is preserved",
			body: `{"model":"gpt-6.2","input":[{"type":"function_call","status":"incomplete"}]}`,
			want: `{"model":"gpt-6.2","input":[{"type":"function_call","status":"incomplete"}]}`,
		},
		{
			name: "gpt-6.1 keeps the call untouched",
			body: `{"model":"gpt-6.1-sol","input":[{"type":"function_call"}]}`,
			want: `{"model":"gpt-6.1-sol","input":[{"type":"function_call"}]}`,
		},
		{
			name: "a string input is left alone",
			body: `{"model":"gpt-6.2","input":"hello"}`,
			want: `{"model":"gpt-6.2","input":"hello"}`,
		},
		{
			name: "other item types keep no status",
			body: `{"model":"gpt-6.2","input":[{"type":"message","role":"user"}]}`,
			want: `{"model":"gpt-6.2","input":[{"type":"message","role":"user"}]}`,
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			doc := ojson.NewDoc([]byte(tc.body))
			restoreCodexReplayedCallStatusDoc(doc)
			if got := string(doc.Bytes()); got != tc.want {
				t.Fatalf("restoreReplayedCallStatus body = %s, want %s", got, tc.want)
			}
		})
	}
}
