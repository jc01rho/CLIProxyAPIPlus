package executor

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// commandCodeGenericEnvelope mirrors the wire envelope but keeps message
// content as raw JSON so we can inspect converted blocks without the
// commandCodeWireContentBlock interface (which has no JSON decoder).
type commandCodeGenericEnvelope struct {
	Params struct {
		Messages []struct {
			Role    string            `json:"role"`
			Content []json.RawMessage `json:"content"`
		} `json:"messages"`
	} `json:"params"`
}

// collectCommandCodeWireBlocks walks the converted envelope and returns every
// tool-call/tool-result ToolCallID present in the wire messages.
func collectCommandCodeWireBlocks(t *testing.T, out []byte) (toolCalls []string, toolResults []string) {
	t.Helper()
	var env commandCodeGenericEnvelope
	if err := json.Unmarshal(out, &env); err != nil {
		t.Fatalf("failed to unmarshal wire envelope: %v", err)
	}
	for _, m := range env.Params.Messages {
		for _, raw := range m.Content {
			var hdr struct {
				Type string `json:"type"`
			}
			if err := json.Unmarshal(raw, &hdr); err != nil {
				continue
			}
			switch hdr.Type {
			case "tool-call":
				var b commandCodeWireToolCallBlock
				if err := json.Unmarshal(raw, &b); err == nil {
					toolCalls = append(toolCalls, b.ToolCallID)
				}
			case "tool-result":
				var b commandCodeWireToolResultBlock
				if err := json.Unmarshal(raw, &b); err == nil {
					toolResults = append(toolResults, b.ToolCallID)
				}
			}
		}
	}
	return toolCalls, toolResults
}

// TestCommandCodeSkipsFullyEmptyAssistantMessage verifies that an assistant
// message whose only tool calls all have empty names (and no text content) is
// dropped entirely instead of being sent upstream as an empty-content message.
func TestCommandCodeSkipsFullyEmptyAssistantMessage(t *testing.T) {
	emptyID := "tool_773451ce-636e-4397-9c2d-a3a297c5300"

	payload := []byte(`{
		"model": "higher-coding",
		"messages": [
			{"role":"user","content":"hi"},
			{"role":"assistant","content":null,"tool_calls":[
				{"id":"` + emptyID + `","type":"function","function":{"name":"","arguments":"{}"}}
			]},
			{"role":"tool","tool_call_id":"` + emptyID + `","content":"orphan result"},
			{"role":"assistant","content":"final answer"}
		]
	}`)

	out, err := buildCommandCodePayload(payload, "higher-coding", false)
	if err != nil {
		t.Fatalf("buildCommandCodePayload returned error: %v", err)
	}

	var env commandCodeGenericEnvelope
	if err := json.Unmarshal(out, &env); err != nil {
		t.Fatalf("failed to unmarshal wire envelope: %v", err)
	}

	var roles []string
	for _, m := range env.Params.Messages {
		roles = append(roles, m.Role)
		if len(m.Content) == 0 && m.Role == "assistant" {
			t.Errorf("assistant message with empty content reached the wire payload")
		}
	}

	want := []string{"user", "assistant"}
	if len(roles) != len(want) {
		t.Fatalf("wire message roles = %v, want %v", roles, want)
	}
	for i := range want {
		if roles[i] != want[i] {
			t.Errorf("wire message roles[%d] = %q, want %q", i, roles[i], want[i])
		}
	}
}

// TestCommandCodeSkipsEmptyNameToolCallAndOrphanResult verifies that an
// assistant tool call with an empty function name is dropped, and its matching
// tool-result message is dropped too so the upstream never sees an orphaned
// result ("No function call found for function call output with call_id ...").
func TestCommandCodeSkipsEmptyNameToolCallAndOrphanResult(t *testing.T) {
	emptyID := "tool_773451ce-636e-4397-9c2d-a3a297c5300"
	goodID := "tool_good"

	payload := []byte(`{
		"model": "higher-coding",
		"messages": [
			{"role":"system","content":"sys"},
			{"role":"user","content":"hi"},
			{"role":"assistant","content":null,"tool_calls":[
				{"id":"` + goodID + `","type":"function","function":{"name":"good_tool","arguments":"{}"}},
				{"id":"` + emptyID + `","type":"function","function":{"name":"","arguments":"{}"}}
			]},
			{"role":"tool","tool_call_id":"` + goodID + `","content":"result good"},
			{"role":"tool","tool_call_id":"` + emptyID + `","content":"orphan result"},
			{"role":"assistant","content":"final answer"}
		],
		"tools":[{"type":"function","function":{"name":"good_tool","description":"d","parameters":{}}}]
	}`)

	out, err := buildCommandCodePayload(payload, "higher-coding", false)
	if err != nil {
		t.Fatalf("buildCommandCodePayload returned error: %v", err)
	}

	env := commandCodeGenericEnvelope{}
	if err := json.Unmarshal(out, &env); err != nil {
		t.Fatalf("failed to unmarshal wire envelope: %v", err)
	}

	// The system message is mapped to top-level params.system, so the message array
	// holds: user, assistant(with tool_good call), tool(good result), assistant(final) = 4.
	if len(env.Params.Messages) != 4 {
		t.Fatalf("expected 4 wire messages (orphan tool message dropped), got %d", len(env.Params.Messages))
	}

	toolCalls, toolResults := collectCommandCodeWireBlocks(t, out)

	// The good tool call is preserved.
	if !contains(toolCalls, goodID) {
		t.Fatalf("expected tool call %q to be preserved, got %v", goodID, toolCalls)
	}
	// The empty-name tool call is dropped.
	if contains(toolCalls, emptyID) {
		t.Fatalf("empty-name tool call %q must be dropped, got %v", emptyID, toolCalls)
	}
	// The good tool result is preserved.
	if !contains(toolResults, goodID) {
		t.Fatalf("expected tool result %q to be preserved, got %v", goodID, toolResults)
	}
	// The orphan tool result (referencing the skipped empty-name call) is dropped.
	if contains(toolResults, emptyID) {
		t.Fatalf("orphan tool result %q must be dropped, got %v", emptyID, toolResults)
	}
}

// TestCommandCodeSkipsEmptyNameToolCallNoOrphan verifies a single assistant
// tool call with an empty name is silently dropped without an error.
func TestCommandCodeSkipsEmptyNameToolCallNoOrphan(t *testing.T) {
	emptyID := "tool_empty"
	payload := []byte(`{
		"model": "higher-coding",
		"messages": [
			{"role":"user","content":"hi"},
			{"role":"assistant","content":null,"tool_calls":[
				{"id":"` + emptyID + `","type":"function","function":{"name":"","arguments":"{}"}}
			]}
		]
	}`)

	out, err := buildCommandCodePayload(payload, "higher-coding", false)
	if err != nil {
		t.Fatalf("buildCommandCodePayload returned error: %v", err)
	}

	toolCalls, _ := collectCommandCodeWireBlocks(t, out)
	if contains(toolCalls, emptyID) {
		t.Fatalf("empty-name tool call %q must be dropped, got %v", emptyID, toolCalls)
	}
}

func contains(xs []string, target string) bool {
	for _, x := range xs {
		if x == target {
			return true
		}
	}
	return false
}

// TestCommandCodeRepairsNullTypeToolSchema verifies that a tool whose
// parameters (or any nested schema node) carry "type": null is repaired to a
// valid object schema instead of reaching upstream, which rejects it with
// "Invalid schema for function ...: schema must be a JSON Schema of
// 'type: \"object\"', got 'type: null'".
func TestCommandCodeRepairsNullTypeToolSchema(t *testing.T) {
	tools := []commandCodeOpenAITool{
		{Function: struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
		}{Name: "record_fact", Parameters: json.RawMessage(`{"type":null,"properties":{"fact":{"type":"string"}}}`)}},
		{Function: struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
		}{Name: "empty_params", Parameters: json.RawMessage(`null`)}},
	}
	wire := commandCodeConvertTools(tools)
	if len(wire) != 2 {
		t.Fatalf("wire tools = %d, want 2", len(wire))
	}
	for _, w := range wire {
		var schema struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(w.InputSchema, &schema); err != nil {
			t.Fatalf("tool %q schema is not valid JSON: %v", w.Name, err)
		}
		if schema.Type != "object" {
			t.Errorf("tool %q schema type = %q, want %q (schema=%s)", w.Name, schema.Type, "object", w.InputSchema)
		}
	}
}

// TestCommandCodeFlattensTopLevelCombinatorToolSchema verifies that a tool
// schema with oneOf/anyOf/allOf/enum/const/not at the top level is rewritten to
// a plain object schema, because upstream rejects such schemas ("schema must
// have type 'object' and not have 'oneOf'/'anyOf'/... at the top level").
func TestCommandCodeFlattensTopLevelCombinatorToolSchema(t *testing.T) {
	type toolFn = struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	}
	cases := []struct {
		name         string
		params       string
		wantProps    []string
		wantRequired []string
	}{
		{
			name:         "anyOf branches",
			params:       `{"anyOf":[{"type":"object","properties":{"code":{"type":"string"},"lang":{"type":"string"}},"required":["code","lang"]},{"type":"object","properties":{"code":{"type":"string"},"file":{"type":"string"}},"required":["code","file"]}]}`,
			wantProps:    []string{"code", "file", "lang"},
			wantRequired: []string{"code"},
		},
		{
			name:         "oneOf next to base properties",
			params:       `{"type":"object","properties":{"id":{"type":"string"}},"required":["id"],"oneOf":[{"properties":{"a":{"type":"string"}}},{"properties":{"b":{"type":"string"}}}]}`,
			wantProps:    []string{"a", "b", "id"},
			wantRequired: []string{"id"},
		},
		{
			name:         "allOf and nested anyOf",
			params:       `{"allOf":[{"properties":{"x":{"type":"string"}},"required":["x"]},{"anyOf":[{"properties":{"y":{"type":"string"}},"required":["y"]},{"properties":{"z":{"type":"string"}},"required":["y"]}]}]}`,
			wantProps:    []string{"x", "y", "z"},
			wantRequired: []string{"x", "y"},
		},
		{
			name:      "top-level enum with no properties",
			params:    `{"type":"string","enum":["a","b"]}`,
			wantProps: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wire := commandCodeConvertTools([]commandCodeOpenAITool{{Function: toolFn{Name: "eval", Parameters: json.RawMessage(tc.params)}}})
			if len(wire) != 1 {
				t.Fatalf("wire tools = %d, want 1", len(wire))
			}
			var schema map[string]any
			if err := json.Unmarshal(wire[0].InputSchema, &schema); err != nil {
				t.Fatalf("schema is not valid JSON: %v", err)
			}
			if schema["type"] != "object" {
				t.Fatalf("type = %v, want object (schema=%s)", schema["type"], wire[0].InputSchema)
			}
			for _, key := range commandCodeTopLevelForbiddenKeys {
				if _, exists := schema[key]; exists {
					t.Errorf("top-level %q still present (schema=%s)", key, wire[0].InputSchema)
				}
			}
			props, _ := schema["properties"].(map[string]any)
			var gotProps []string
			for name := range props {
				gotProps = append(gotProps, name)
			}
			sort.Strings(gotProps)
			if strings.Join(gotProps, ",") != strings.Join(tc.wantProps, ",") {
				t.Errorf("properties = %v, want %v", gotProps, tc.wantProps)
			}
			var gotRequired []string
			if list, ok := schema["required"].([]any); ok {
				for _, n := range list {
					gotRequired = append(gotRequired, n.(string))
				}
			}
			if strings.Join(gotRequired, ",") != strings.Join(tc.wantRequired, ",") {
				t.Errorf("required = %v, want %v", gotRequired, tc.wantRequired)
			}
		})
	}
}

// TestCommandCodeReplaysAssistantReasoningContent verifies that the
// reasoning_content of an earlier assistant turn is sent upstream as a leading
// reasoning block. Reasoning models reject a replayed history without it:
// "Missing required parameter: 'messages[2].reasoning_content'".
func TestCommandCodeReplaysAssistantReasoningContent(t *testing.T) {
	payload := []byte(`{
		"model": "reflection/beam-contributor:free",
		"messages": [
			{"role":"user","content":"hi"},
			{"role":"assistant","content":"answer","reasoning_content":"thought it through"},
			{"role":"user","content":"again"},
			{"role":"assistant","content":null,"reasoning_content":"need a tool","tool_calls":[
				{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"}}
			]},
			{"role":"tool","tool_call_id":"call_1","content":"ok"}
		]
	}`)

	out, err := buildCommandCodePayload(payload, "reflection/beam-contributor:free", false)
	if err != nil {
		t.Fatalf("buildCommandCodePayload returned error: %v", err)
	}

	var env commandCodeGenericEnvelope
	if err := json.Unmarshal(out, &env); err != nil {
		t.Fatalf("failed to unmarshal wire envelope: %v", err)
	}

	wantFirst := map[int][2]string{
		1: {"reasoning", "thought it through"},
		3: {"reasoning", "need a tool"},
	}
	for idx, want := range wantFirst {
		msg := env.Params.Messages[idx]
		if msg.Role != "assistant" || len(msg.Content) == 0 {
			t.Fatalf("messages[%d] = %+v, want assistant with content", idx, msg)
		}
		var first struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(msg.Content[0], &first); err != nil {
			t.Fatalf("messages[%d] first block: %v", idx, err)
		}
		if first.Type != want[0] || first.Text != want[1] {
			t.Errorf("messages[%d] first block = %+v, want type %q text %q", idx, first, want[0], want[1])
		}
	}
}

// TestCommandCodeBackfillsMissingAssistantReasoning verifies that kept
// assistant messages lacking non-empty reasoning receive a leading fallback
// reasoning block across text, tool-call, whitespace-only, and inline-part
// shapes without duplicating existing inline reasoning.
func TestCommandCodeBackfillsMissingAssistantReasoning(t *testing.T) {
	payload := []byte(`{
		"model": "reflection/beam-contributor:free",
		"messages": [
			{"role":"user","content":"q1"},
			{"role":"assistant","content":"plain answer"},
			{"role":"user","content":"q2"},
			{"role":"assistant","content":null,"tool_calls":[
				{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"}}
			]},
			{"role":"tool","tool_call_id":"call_1","content":"ok"},
			{"role":"assistant","content":"ws answer","reasoning_content":"   \n\t"},
			{"role":"user","content":"q3"},
			{"role":"assistant","content":[{"type":"reasoning","text":"inline thought"},{"type":"text","text":"part answer"}]},
			{"role":"user","content":"q4"},
			{"role":"assistant","content":[{"type":"reasoning","text":"  "},{"type":"text","text":"after empty reasoning part"}]},
			{"role":"user","content":"q5"},
			{"role":"assistant","content":[{"type":"text","text":"before reasoning"},{"type":"reasoning","text":"reordered thought"}]}
		]
	}`)

	out, err := buildCommandCodePayload(payload, "REFLECTION/beam-contributor:free", false)
	if err != nil {
		t.Fatalf("buildCommandCodePayload returned error: %v", err)
	}

	var env commandCodeGenericEnvelope
	if err := json.Unmarshal(out, &env); err != nil {
		t.Fatalf("failed to unmarshal wire envelope: %v", err)
	}

	wantByIndex := map[int]struct {
		wantLen   int
		firstText string
	}{
		1:  {wantLen: 2, firstText: commandCodeReasoningFallback},
		3:  {wantLen: 2, firstText: commandCodeReasoningFallback},
		5:  {wantLen: 2, firstText: commandCodeReasoningFallback},
		7:  {wantLen: 2, firstText: "inline thought"},
		9:  {wantLen: 2, firstText: commandCodeReasoningFallback},
		11: {wantLen: 2, firstText: "reordered thought"},
	}
	for idx, want := range wantByIndex {
		msg := env.Params.Messages[idx]
		if msg.Role != "assistant" || len(msg.Content) != want.wantLen {
			t.Fatalf("messages[%d] role=%q len=%d, want assistant len=%d", idx, msg.Role, len(msg.Content), want.wantLen)
		}
		var first struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(msg.Content[0], &first); err != nil {
			t.Fatalf("messages[%d] first block: %v", idx, err)
		}
		if first.Type != "reasoning" || first.Text != want.firstText {
			t.Errorf("messages[%d] first block = %+v, want type reasoning text %q", idx, first, want.firstText)
		}
	}
}

// TestCommandCodeSkipsEmptyReasoningOnlyAssistantMessage verifies that
// whitespace-only reasoning_content or empty reasoning content parts do not
// keep an otherwise empty assistant message alive on the wire.
func TestCommandCodeSkipsEmptyReasoningOnlyAssistantMessage(t *testing.T) {
	payload := []byte(`{
		"model": "reflection/beam-contributor:free",
		"messages": [
			{"role":"user","content":"hi"},
			{"role":"assistant","content":null,"reasoning_content":"   ","tool_calls":[
				{"id":"tool_empty","type":"function","function":{"name":"","arguments":"{}"}}
			]},
			{"role":"assistant","content":[{"type":"reasoning","text":"\t "}]},
			{"role":"assistant","content":"final"}
		]
	}`)

	out, err := buildCommandCodePayload(payload, "reflection/beam-contributor:free", false)
	if err != nil {
		t.Fatalf("buildCommandCodePayload returned error: %v", err)
	}

	var env commandCodeGenericEnvelope
	if err := json.Unmarshal(out, &env); err != nil {
		t.Fatalf("failed to unmarshal wire envelope: %v", err)
	}
	if len(env.Params.Messages) != 2 {
		t.Fatalf("len(messages) = %d, want 2 (user + final assistant)", len(env.Params.Messages))
	}
	if env.Params.Messages[0].Role != "user" || env.Params.Messages[1].Role != "assistant" {
		t.Fatalf("unexpected roles: [%s, %s]", env.Params.Messages[0].Role, env.Params.Messages[1].Role)
	}
}

// TestCommandCodeExecutorExecuteStream_OpenAIResponsesBackfillsMissingReasoning
// verifies the full /v1/responses -> OpenAI -> CommandCode wire path when
// earlier assistant turns lack reasoning items (for example, mixed-model pools).
func TestCommandCodeExecutorExecuteStream_OpenAIResponsesBackfillsMissingReasoning(t *testing.T) {
	var captured []byte
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", commandCodeRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
		var errRead error
		captured, errRead = io.ReadAll(req.Body)
		if errRead != nil {
			return nil, errRead
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/x-ndjson"}},
			Body:       io.NopCloser(strings.NewReader("{\"type\":\"text-delta\",\"text\":\"ok\"}\n{\"type\":\"finish\",\"finishReason\":\"stop\"}\n")),
		}, nil
	}))

	responsesPayload := []byte(`{
		"model": "reflection/beam-contributor:free",
		"stream": true,
		"input": [
			{"type":"message","role":"user","content":[{"type":"input_text","text":"turn 1"}]},
			{"type":"message","role":"assistant","content":[{"type":"output_text","text":"from non-reasoning model"}]},
			{"type":"message","role":"user","content":[{"type":"input_text","text":"turn 2"}]},
			{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{}"},
			{"type":"function_call_output","call_id":"call_1","output":"found"},
			{"type":"reasoning","summary":[{"type":"summary_text","text":"real thought"}]},
			{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]},
			{"type":"message","role":"user","content":[{"type":"input_text","text":"turn 3"}]}
		],
		"tools": [
			{"type":"function","name":"lookup","description":"d","parameters":{"type":"object"}}
		]
	}`)

	executor := NewCommandCodeExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "user_test"}}
	res, err := executor.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
		Model:   "reflection/beam-contributor:free",
		Payload: responsesPayload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: responsesPayload,
	})
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}
	for chunk := range res.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream error chunk: %v", chunk.Err)
		}
	}

	var env commandCodeGenericEnvelope
	if err := json.Unmarshal(captured, &env); err != nil {
		t.Fatalf("failed to unmarshal captured wire payload: %v", err)
	}

	wantReasoning := []string{
		commandCodeReasoningFallback,
		commandCodeReasoningFallback,
		"real thought",
	}
	gotIdx := 0
	for i, msg := range env.Params.Messages {
		if msg.Role != "assistant" {
			continue
		}
		if len(msg.Content) == 0 {
			t.Fatalf("assistant message[%d] has empty content", i)
		}
		var first struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(msg.Content[0], &first); err != nil {
			t.Fatalf("assistant message[%d] block 0: %v", i, err)
		}
		if gotIdx >= len(wantReasoning) {
			t.Fatalf("unexpected extra assistant message[%d]", i)
		}
		if first.Type != "reasoning" || first.Text != wantReasoning[gotIdx] {
			t.Errorf("assistant #%d (wire idx %d) block 0 = %+v, want reasoning %q", gotIdx, i, first, wantReasoning[gotIdx])
		}
		gotIdx++
	}
	if gotIdx != len(wantReasoning) {
		t.Fatalf("assistant message count = %d, want %d", gotIdx, len(wantReasoning))
	}
}

// TestCommandCodeSkipsFallbackForNonReasoningRequiredModels verifies that
// models outside the reasoning-required family do not receive synthetic
// fallback reasoning blocks when reasoning_content is absent or whitespace-only,
// while explicit non-empty reasoning_content is still preserved.
func TestCommandCodeSkipsFallbackForNonReasoningRequiredModels(t *testing.T) {
	models := []string{
		"claude-sonnet-4-6",
		"gpt-5.4",
		"stealth/crux-alpha:free",
		"deepseek/deepseek-v4.1-flash",
		"nvidia/nemotron-3-ultra-550b-a55b",
	}
	payload := []byte(`{
		"messages": [
			{"role":"user","content":"q1"},
			{"role":"assistant","content":"plain answer"},
			{"role":"user","content":"q2"},
			{"role":"assistant","content":"ws answer","reasoning_content":"   "},
			{"role":"user","content":"q3"},
			{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},
			{"role":"tool","tool_call_id":"call_1","content":"ok"},
			{"role":"assistant","content":"with reasoning","reasoning_content":"explicit"}
		]
	}`)

	for _, model := range models {
		t.Run(model, func(t *testing.T) {
			out, err := buildCommandCodePayload(payload, model, false)
			if err != nil {
				t.Fatalf("buildCommandCodePayload(%q) error = %v", model, err)
			}
			var env commandCodeGenericEnvelope
			if err := json.Unmarshal(out, &env); err != nil {
				t.Fatalf("unmarshal wire envelope: %v", err)
			}
			for _, idx := range []int{1, 3, 5} {
				msg := env.Params.Messages[idx]
				if len(msg.Content) != 1 {
					t.Fatalf("messages[%d] len=%d, want 1 (no synthetic reasoning)", idx, len(msg.Content))
				}
				var blk struct {
					Type string `json:"type"`
				}
				if err := json.Unmarshal(msg.Content[0], &blk); err != nil {
					t.Fatalf("messages[%d] block 0: %v", idx, err)
				}
				if blk.Type == "reasoning" {
					t.Fatalf("messages[%d] unexpectedly received reasoning block", idx)
				}
			}
			explicitMsg := env.Params.Messages[7]
			if len(explicitMsg.Content) != 2 {
				t.Fatalf("messages[7] len=%d, want 2", len(explicitMsg.Content))
			}
			var first struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			if err := json.Unmarshal(explicitMsg.Content[0], &first); err != nil {
				t.Fatalf("messages[7] block 0: %v", err)
			}
			if first.Type != "reasoning" || first.Text != "explicit" {
				t.Fatalf("messages[7] block 0 = %+v, want reasoning explicit", first)
			}
		})
	}
}
