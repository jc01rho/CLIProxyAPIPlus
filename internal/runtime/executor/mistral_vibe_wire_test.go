package executor

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func vibeAuth() *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID:       "mistral:apikey:test",
		Provider: "mistral",
		Status:   cliproxyauth.StatusActive,
		Attributes: map[string]string{
			"api_key": "mstrl_test_key",
			"wire":    "vibe",
		},
	}
}

func TestBuildMistralVibeRequestBodyGolden(t *testing.T) {
	translated := []byte(`{
		"model": "mistral-large-4",
		"messages": [
			{"role": "system", "content": "You are helpful."},
			{"role": "user", "content": "Read hello.txt"}
		],
		"temperature": 0.2,
		"max_tokens": 4096,
		"tools": [
			{"type": "function", "function": {"name": "read_file", "description": "Read a file", "parameters": {"type": "object", "properties": {"path": {"type": "string"}}}}}
		],
		"tool_choice": "auto",
		"reasoning_effort": "medium",
		"stream_options": {"include_usage": true},
		"presence_penalty": 0.5
	}`)
	rawOriginal := []byte(`{"model": "mistral-large-4", "messages": [{"role": "user", "content": "Read hello.txt"}], "reasoning_effort": "medium"}`)

	body, sessionID, err := buildMistralVibeRequestBody("mistral-large-4", translated, rawOriginal)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if sessionID == "" {
		t.Fatal("session id empty")
	}

	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	expectKeys := []string{"model", "messages", "temperature", "stream", "metadata", "max_tokens", "tools", "parallel_tool_calls", "tool_choice", "reasoning_effort"}
	gotKeys := make([]string, 0, len(decoded))
	for k := range decoded {
		gotKeys = append(gotKeys, k)
	}
	if len(gotKeys) != len(expectKeys) {
		t.Fatalf("top-level keys = %v, want %v", gotKeys, expectKeys)
	}
	for _, k := range expectKeys {
		if _, ok := decoded[k]; !ok {
			t.Fatalf("missing key %q in %v", k, gotKeys)
		}
	}
	for _, banned := range []string{"stream_options", "presence_penalty", "reasoning", "reasoningSummary", "include", "verbosity", "interleaved", "thinking"} {
		if _, ok := decoded[banned]; ok {
			t.Fatalf("banned key %q leaked: %s", banned, body)
		}
	}

	if decoded["stream"] != true {
		t.Fatalf("stream = %v, want true", decoded["stream"])
	}
	if decoded["temperature"] != 0.2 {
		t.Fatalf("temperature = %v, want 0.2", decoded["temperature"])
	}
	if decoded["reasoning_effort"] != "medium" {
		t.Fatalf("reasoning_effort = %v, want medium", decoded["reasoning_effort"])
	}
	if decoded["parallel_tool_calls"] != true {
		t.Fatalf("parallel_tool_calls = %v, want true", decoded["parallel_tool_calls"])
	}
	tools, ok := decoded["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("tools = %v", decoded["tools"])
	}
	tool0 := tools[0].(map[string]any)
	if tool0["type"] != "function" {
		t.Fatalf("tool type = %v", tool0["type"])
	}
	fn := tool0["function"].(map[string]any)
	for _, k := range []string{"name", "parameters", "description"} {
		if _, ok := fn[k]; !ok {
			t.Fatalf("tool function missing %q: %v", k, fn)
		}
	}
	meta := decoded["metadata"].(map[string]any)
	for _, k := range []string{"agent_entrypoint", "agent_version", "client_name", "client_version", "os", "arch", "os_version", "version", "terminal_emulator", "session_id", "call_type", "call_source", "host_kind", "message_id"} {
		if _, ok := meta[k]; !ok {
			t.Fatalf("metadata missing %q", k)
		}
	}
	if meta["call_source"] != "vibe_code" {
		t.Fatalf("call_source = %v", meta["call_source"])
	}
	if meta["call_type"] != "main_call" {
		t.Fatalf("call_type = %v", meta["call_type"])
	}
	if meta["session_id"] != sessionID {
		t.Fatalf("metadata session_id %v != header affinity %v", meta["session_id"], sessionID)
	}
	msgs := decoded["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("messages len = %d", len(msgs))
	}
}

func TestBuildMistralVibeAssistantThinkingReplay(t *testing.T) {
	translated := []byte(`{
		"model": "mistral-large-4",
		"messages": [
			{"role": "user", "content": "hi"},
			{"role": "assistant", "content": "", "reasoning_content": "Let me think.", "tool_calls": [{"id": "call_1", "type": "function", "index": 0, "function": {"name": "read_file", "arguments": "{"path": "a.txt"}"}}]},
			{"role": "tool", "tool_call_id": "call_1", "name": "read_file", "content": "{"ok": true}"},
			{"role": "user", "content": "done?"}
		]
	}`)
	body, sessionID, err := buildMistralVibeRequestBody("mistral-large-4", translated, nil)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatal(err)
	}
	msgs := decoded["messages"].([]any)
	assistant := msgs[1].(map[string]any)
	content := assistant["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("assistant content parts = %v", content)
	}
	part := content[0].(map[string]any)
	if part["type"] != "thinking" {
		t.Fatalf("part type = %v, want thinking", part["type"])
	}
	thinking := part["thinking"].([]any)
	if len(thinking) != 1 || thinking[0].(map[string]any)["text"] != "Let me think." {
		t.Fatalf("thinking = %v", part["thinking"])
	}
	if assistant["prefix"] != false {
		t.Fatalf("assistant prefix = %v, want false", assistant["prefix"])
	}
	toolMsg := msgs[2].(map[string]any)
	if toolMsg["role"] != "tool" || toolMsg["tool_call_id"] != "call_1" || toolMsg["name"] != "read_file" {
		t.Fatalf("tool msg = %v", toolMsg)
	}
	meta := decoded["metadata"].(map[string]any)
	if meta["call_type"] != "secondary_call" {
		t.Fatalf("call_type = %v, want secondary_call", meta["call_type"])
	}
	if meta["session_id"] != sessionID {
		t.Fatal("session id mismatch")
	}
	if strings.Contains(string(body), "reasoning_content") {
		t.Fatalf("reasoning_content leaked: %s", body)
	}
}

func TestNormalizeMistralVibeReasoningEffort(t *testing.T) {
	cases := []struct {
		model, in, want string
	}{
		{"mistral-large-4", "", "low"},
		{"mistral-large-4", "off", "low"},
		{"mistral-large-4", "none", "low"},
		{"mistral-large-4", "high", "high"},
		{"mistral-large-4", "xhigh", "high"},
		{"magistral-medium", "off", "none"},
		{"pixtral-12b", "", ""},
		{"pixtral-12b", "high", ""},
	}
	for _, c := range cases {
		if got := normalizeMistralVibeReasoningEffort(c.model, c.in); got != c.want {
			t.Errorf("model=%s in=%q got=%q want=%q", c.model, c.in, got, c.want)
		}
	}
}

func TestApplyMistralVibeHeaders(t *testing.T) {
	req, _ := http.NewRequest(http.MethodPost, "http://x", nil)
	applyMistralVibeHeaders(req, "mstrl_k", "sess-1")
	if got := req.Header.Get("User-Agent"); got != "mistral-client-python/Mistral-Vibe/3.1.5" {
		t.Fatalf("UA = %q", got)
	}
	if got := req.Header.Get("Accept"); got != "text/event-stream" {
		t.Fatalf("Accept = %q", got)
	}
	if got := req.Header.Get("x-affinity"); got != "sess-1" {
		t.Fatalf("x-affinity = %q", got)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer mstrl_k" {
		t.Fatalf("Authorization = %q", got)
	}
}

func TestIsMistralVibeWire(t *testing.T) {
	if !isMistralVibeWire(vibeAuth()) {
		t.Fatal("vibe wire not detected")
	}
	plain := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "k"}}
	if isMistralVibeWire(plain) {
		t.Fatal("plain key misdetected as vibe wire")
	}
	if isMistralVibeWire(nil) {
		t.Fatal("nil auth misdetected")
	}
}
