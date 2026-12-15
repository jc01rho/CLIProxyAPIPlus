package helps

import (
	"testing"

	"github.com/tidwall/gjson"
)

func TestResponsesResponseIsEmpty(t *testing.T) {
	tests := []struct {
		name string
		body string
		want bool
	}{
		{"completed with no output and no tokens", `{"status":"completed","output":[],"usage":{"input_tokens":63238,"output_tokens":0}}`, true},
		{"completed with usage only", `{"status":"completed","usage":{"input_tokens":10,"output_tokens":0}}`, true},
		{"incomplete with no output", `{"status":"incomplete","output":[],"usage":{"output_tokens":0}}`, true},
		{"missing status still counts", `{"output":[],"usage":{"output_tokens":0}}`, true},
		{"empty message content", `{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":""}]}],"usage":{"output_tokens":0}}`, true},
		{"empty reasoning item", `{"status":"completed","output":[{"type":"reasoning","summary":[]}],"usage":{"output_tokens":0}}`, true},
		{"output tokens reported", `{"status":"completed","output":[],"usage":{"output_tokens":3}}`, false},
		{"text answer", `{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}],"usage":{"output_tokens":0}}`, false},
		{"refusal", `{"status":"completed","output":[{"type":"message","content":[{"type":"refusal","refusal":"no"}]}],"usage":{"output_tokens":0}}`, false},
		{"function call", `{"status":"completed","output":[{"type":"function_call","name":"eval","arguments":"{}"}],"usage":{"output_tokens":0}}`, false},
		{"unnamed function call is still empty", `{"status":"completed","output":[{"type":"function_call","name":""}],"usage":{"output_tokens":0}}`, true},
		{"encrypted reasoning", `{"status":"completed","output":[{"type":"reasoning","encrypted_content":"abc"}],"usage":{"output_tokens":0}}`, false},
		{"unknown item type", `{"status":"completed","output":[{"type":"web_search_call"}],"usage":{"output_tokens":0}}`, false},
		{"non text message part", `{"status":"completed","output":[{"type":"message","content":[{"type":"output_image"}]}],"usage":{"output_tokens":0}}`, false},
		{"in progress is not terminal", `{"status":"in_progress","output":[],"usage":{"output_tokens":0}}`, false},
		{"failed is handled elsewhere", `{"status":"failed","output":[],"usage":{"output_tokens":0}}`, false},
		{"incomplete that names its reason is delivered", `{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[],"usage":{"input_tokens":3}}`, false},
		{"no usage object means tokens were never counted", `{"status":"completed","output":[]}`, false},
		{"empty usage object", `{"status":"completed","output":[],"usage":{}}`, true},
		{"incomplete reason without a status", `{"incomplete_details":{"reason":"content_filter"},"output":[],"usage":{"output_tokens":0}}`, false},
		{"unknown status", `{"status":"requires_action","output":[],"usage":{"output_tokens":0}}`, false},
		{"completion tokens counted", `{"status":"completed","output":[],"usage":{"completion_tokens":5}}`, false},
		{"hidden reasoning tokens counted", `{"status":"completed","output":[],"usage":{"output_tokens":0,"output_tokens_details":{"reasoning_tokens":7}}}`, false},
		{"plain string message content", `{"status":"completed","output":[{"type":"message","content":["ok"]}],"usage":{"output_tokens":0}}`, false},
		{"message content as one string", `{"status":"completed","output":[{"type":"message","content":"ok"}],"usage":{"output_tokens":0}}`, false},
		{"reasoning summary as strings", `{"status":"completed","output":[{"type":"reasoning","summary":["thought"]}],"usage":{"output_tokens":0}}`, false},
		{"nothing to judge by", `{"status":"completed"}`, false},
		{"not an object", `"x"`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ResponsesResponseIsEmpty(gjson.Parse(tt.body)); got != tt.want {
				t.Fatalf("ResponsesResponseIsEmpty(%s) = %v, want %v", tt.body, got, tt.want)
			}
		})
	}
}
