// commandcode_request_convert.go holds the message/tool conversion helpers for
// the CommandCode request wire conversion defined in commandcode_request.go.

package executor

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// commandCodeMessageContent splits the OpenAI content union (plain string or
// structured part array) into typed values at the boundary.
func commandCodeMessageContent(raw json.RawMessage) (string, []commandCodeOpenAIContentPart, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil, nil
	}
	switch raw[0] {
	case '"':
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			return "", nil, fmt.Errorf("commandcode: message content: %w", err)
		}
		return text, nil, nil
	case '[':
		var parts []commandCodeOpenAIContentPart
		if err := json.Unmarshal(raw, &parts); err != nil {
			return "", nil, fmt.Errorf("commandcode: message content parts: %w", err)
		}
		return "", parts, nil
	default:
		return "", nil, fmt.Errorf("commandcode: unsupported message content shape %s", raw)
	}
}

func commandCodeUserMessage(msg commandCodeOpenAIMessage) (commandCodeWireMessage, error) {
	text, parts, err := commandCodeMessageContent(msg.Content)
	if err != nil {
		return commandCodeWireMessage{}, err
	}
	blocks := make([]commandCodeWireContentBlock, 0, len(parts)+1)
	if text != "" {
		blocks = append(blocks, commandCodeWireTextBlock{Type: "text", Text: text})
	}
	for _, part := range parts {
		switch part.Type {
		case "text":
			blocks = append(blocks, commandCodeWireTextBlock{Type: "text", Text: part.Text})
		case "image_url":
			if part.ImageURL == nil || part.ImageURL.URL == "" {
				return commandCodeWireMessage{}, fmt.Errorf("commandcode: image_url part without url")
			}
			url := part.ImageURL.URL
			mime, ok := strings.CutPrefix(url, "data:")
			if !ok {
				return commandCodeWireMessage{}, fmt.Errorf("commandcode: unsupported non-data image url")
			}
			mime, _, _ = strings.Cut(mime, ";")
			if mime == "" {
				return commandCodeWireMessage{}, fmt.Errorf("commandcode: image data url without mime type")
			}
			blocks = append(blocks, commandCodeWireImageBlock{Type: "image", Image: url, MimeType: mime})
		default:
			return commandCodeWireMessage{}, fmt.Errorf("commandcode: unsupported user content part type %q", part.Type)
		}
	}
	return commandCodeWireMessage{Role: "user", Content: blocks}, nil
}

// commandCodeReasoningFallback satisfies upstream reasoning models (such as
// reflection/beam-contributor) that require a non-empty reasoning block on every
// replayed assistant turn, including turns originating from non-reasoning models
// or clients that omit reasoning_content.
const commandCodeReasoningFallback = "[reasoning unavailable]"

// commandCodeRequiresAssistantReasoning reports whether the resolved upstream
// model rejects replayed assistant messages that omit a non-empty reasoning
// block. Models outside this family (including Claude, GPT, Gemini, and other
// CommandCode free/paid models) accept assistant history without synthetic
// reasoning blocks.
func commandCodeRequiresAssistantReasoning(model string) bool {
	lower := strings.ToLower(strings.TrimSpace(model))
	return strings.HasPrefix(lower, "reflection/")
}

func commandCodeAssistantMessage(msg commandCodeOpenAIMessage, backfillReasoning bool) (commandCodeWireMessage, error) {
	text, parts, err := commandCodeMessageContent(msg.Content)
	if err != nil {
		return commandCodeWireMessage{}, err
	}
	// Collect reasoning blocks separately so both replayed reasoning_content and
	// inline reasoning parts always lead the assistant turn, matching the CLI.
	reasoningBlocks := make([]commandCodeWireContentBlock, 0, 2)
	if strings.TrimSpace(msg.ReasoningContent) != "" {
		reasoningBlocks = append(reasoningBlocks, commandCodeWireTextBlock{Type: "reasoning", Text: msg.ReasoningContent})
	}
	otherBlocks := make([]commandCodeWireContentBlock, 0, len(parts)+len(msg.ToolCalls)+1)
	if text != "" {
		otherBlocks = append(otherBlocks, commandCodeWireTextBlock{Type: "text", Text: text})
	}
	for _, part := range parts {
		switch part.Type {
		case "text":
			otherBlocks = append(otherBlocks, commandCodeWireTextBlock{Type: "text", Text: part.Text})
		case "reasoning":
			if strings.TrimSpace(part.Text) == "" {
				continue
			}
			reasoningBlocks = append(reasoningBlocks, commandCodeWireTextBlock{Type: "reasoning", Text: part.Text})
		default:
			return commandCodeWireMessage{}, fmt.Errorf("commandcode: unsupported assistant content part type %q", part.Type)
		}
	}
	for _, call := range msg.ToolCalls {
		if call.ID == "" {
			return commandCodeWireMessage{}, fmt.Errorf("commandcode: invalid tool call: id=%q name=%q", call.ID, call.Function.Name)
		}
		if call.Function.Name == "" {
			continue
		}
		input, err := commandCodeToolCallInput(call)
		if err != nil {
			return commandCodeWireMessage{}, err
		}
		otherBlocks = append(otherBlocks, commandCodeWireToolCallBlock{
			Type:       "tool-call",
			ToolCallID: commandCodeNormalizeCallID(call.ID),
			ToolName:   call.Function.Name,
			Input:      input,
		})
	}
	// Prepend the fallback only for reasoning-required models and only when at
	// least one content/tool-call block survived, so fully empty assistant
	// messages still produce zero blocks and get skipped by the caller.
	if backfillReasoning && len(reasoningBlocks) == 0 && len(otherBlocks) > 0 {
		reasoningBlocks = append(reasoningBlocks, commandCodeWireTextBlock{Type: "reasoning", Text: commandCodeReasoningFallback})
	}
	blocks := make([]commandCodeWireContentBlock, 0, len(reasoningBlocks)+len(otherBlocks))
	blocks = append(blocks, reasoningBlocks...)
	blocks = append(blocks, otherBlocks...)
	return commandCodeWireMessage{Role: "assistant", Content: blocks}, nil
}

// commandCodeToolCallInput parses the OpenAI arguments string into the raw JSON
// object the wire tool-call block carries.
func commandCodeToolCallInput(call commandCodeOpenAIToolCall) (json.RawMessage, error) {
	raw := call.Function.Arguments
	if len(raw) == 0 || string(raw) == "null" {
		return json.RawMessage(`{}`), nil
	}
	if raw[0] == '"' {
		var encoded string
		if err := json.Unmarshal(raw, &encoded); err != nil {
			return nil, fmt.Errorf("commandcode: tool call %q arguments: %w", call.ID, err)
		}
		raw = json.RawMessage(strings.TrimSpace(encoded))
		if len(raw) == 0 {
			return json.RawMessage(`{}`), nil
		}
	}
	if raw[0] != '{' || !json.Valid(raw) {
		return nil, fmt.Errorf("commandcode: tool call %q arguments are not a JSON object", call.ID)
	}
	return raw, nil
}

func commandCodeToolMessage(msg commandCodeOpenAIMessage, toolNames map[string]string) (commandCodeWireMessage, error) {
	if msg.ToolCallID == "" {
		return commandCodeWireMessage{}, fmt.Errorf("commandcode: tool message without tool_call_id")
	}
	text, err := commandCodeTextContent(msg)
	if err != nil {
		return commandCodeWireMessage{}, err
	}
	return commandCodeWireMessage{
		Role: "tool",
		Content: []commandCodeWireContentBlock{commandCodeWireToolResultBlock{
			Type:       "tool-result",
			ToolCallID: commandCodeNormalizeCallID(msg.ToolCallID),
			ToolName:   toolNames[msg.ToolCallID],
			Output:     commandCodeWireToolOutput{Type: "text", Value: text},
		}},
	}, nil
}

// commandCodeTextContent flattens text-only content (system/developer/tool
// messages) into a single string; non-text parts fail.
func commandCodeTextContent(msg commandCodeOpenAIMessage) (string, error) {
	text, parts, err := commandCodeMessageContent(msg.Content)
	if err != nil {
		return "", err
	}
	if parts == nil {
		return text, nil
	}
	texts := make([]string, 0, len(parts))
	for _, part := range parts {
		if part.Type != "text" {
			return "", fmt.Errorf("commandcode: unsupported %s content part type %q", msg.Role, part.Type)
		}
		texts = append(texts, part.Text)
	}
	return strings.Join(texts, "\n"), nil
}

// commandCodeConvertTools converts OpenAI function tools to the CommandCode
// {name, description, input_schema} wire shape without the type:"function" wrapper.
// Schemas with a JSON null type ("type":null at any depth, produced by some
// clients for tools like record_fact) are repaired to "object": upstream
// rejects them with "Invalid schema for function ...: schema must be a JSON
// Schema of 'type: \"object\"', got 'type: null'".
func commandCodeConvertTools(tools []commandCodeOpenAITool) []commandCodeWireTool {
	if len(tools) == 0 {
		return nil
	}
	wire := make([]commandCodeWireTool, 0, len(tools))
	for _, tool := range tools {
		parameters := commandCodeRepairNullTypeSchema(tool.Function.Parameters)
		wire = append(wire, commandCodeWireTool{
			Name:        tool.Function.Name,
			Description: tool.Function.Description,
			InputSchema: parameters,
		})
	}
	return wire
}

// commandCodeRepairNullTypeSchema returns a valid object schema for the wire.
// Empty, null, or unparsable parameters become {"type":"object","properties":{}};
// a top-level or nested "type":null is repaired to "object" recursively, and a
// top-level oneOf/anyOf/allOf/enum/const/not is flattened into an object schema.
func commandCodeRepairNullTypeSchema(parameters json.RawMessage) json.RawMessage {
	if len(parameters) == 0 || string(parameters) == "null" {
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}
	var schema any
	if err := json.Unmarshal(parameters, &schema); err != nil {
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}
	flattened := flattenTopLevelSchemaCombinators(schema)
	if repairJSONSchemaNullType(schema) || flattened {
		if fixed, err := json.Marshal(schema); err == nil {
			return fixed
		}
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}
	return parameters
}

// commandCodeTopLevelForbiddenKeys are the keywords upstream rejects at the top
// level of a tool schema ("schema must have type 'object' and not have
// 'oneOf'/'anyOf'/'allOf'/'enum'/'const'/'not' at the top level").
var commandCodeTopLevelForbiddenKeys = []string{"oneOf", "anyOf", "allOf", "enum", "const", "not"}

// flattenTopLevelSchemaCombinators rewrites a top-level schema that uses
// oneOf/anyOf/allOf/enum/const/not into a plain {"type":"object","properties":...}
// schema. Properties of all branches are merged (first definition wins);
// "required" keeps the base list, allOf branches' lists, and the names required
// by every oneOf/anyOf branch. Nested schemas are left untouched. It reports
// whether the schema was rewritten.
func flattenTopLevelSchemaCombinators(node any) bool {
	obj, ok := node.(map[string]any)
	if !ok {
		return false
	}
	found := false
	for _, key := range commandCodeTopLevelForbiddenKeys {
		if _, exists := obj[key]; exists {
			found = true
			break
		}
	}
	if !found {
		return false
	}
	props := map[string]any{}
	if base, ok := obj["properties"].(map[string]any); ok {
		for name, sub := range base {
			props[name] = sub
		}
	}
	required := map[string]bool{}
	addRequired := func(raw any) {
		if names, ok := raw.([]any); ok {
			for _, n := range names {
				if s, ok := n.(string); ok {
					required[s] = true
				}
			}
		}
	}
	addRequired(obj["required"])
	for _, key := range []string{"allOf", "oneOf", "anyOf"} {
		branches, _ := obj[key].([]any)
		var common map[string]bool
		for i, branch := range branches {
			flattenTopLevelSchemaCombinators(branch)
			b, ok := branch.(map[string]any)
			if !ok {
				continue
			}
			if bp, ok := b["properties"].(map[string]any); ok {
				for name, sub := range bp {
					if _, exists := props[name]; !exists {
						props[name] = sub
					}
				}
			}
			names := map[string]bool{}
			if list, ok := b["required"].([]any); ok {
				for _, n := range list {
					if s, ok := n.(string); ok {
						names[s] = true
					}
				}
			}
			switch {
			case key == "allOf":
				for n := range names {
					required[n] = true
				}
			case i == 0:
				common = names
			default:
				for n := range common {
					if !names[n] {
						delete(common, n)
					}
				}
			}
		}
		for n := range common {
			required[n] = true
		}
	}
	for _, key := range commandCodeTopLevelForbiddenKeys {
		delete(obj, key)
	}
	obj["type"] = "object"
	obj["properties"] = props
	delete(obj, "required")
	if len(required) > 0 {
		names := make([]string, 0, len(required))
		for n := range required {
			names = append(names, n)
		}
		sort.Strings(names)
		list := make([]any, len(names))
		for i, n := range names {
			list[i] = n
		}
		obj["required"] = list
	}
	return true
}

// repairJSONSchemaNullType replaces "type":null with "object" at every depth.
// It reports whether anything was repaired. Non-object schemas and unknown
// shapes are left untouched.
func repairJSONSchemaNullType(node any) bool {
	obj, ok := node.(map[string]any)
	if !ok {
		return false
	}
	repaired := false
	if typ, exists := obj["type"]; exists && typ == nil {
		obj["type"] = "object"
		repaired = true
	}
	if _, exists := obj["properties"]; !exists {
		if typ, _ := obj["type"].(string); typ == "object" {
			obj["properties"] = map[string]any{}
			repaired = true
		}
	}
	for _, key := range []string{"properties", "definitions", "$defs", "patternProperties"} {
		if sub, ok := obj[key].(map[string]any); ok {
			for _, child := range sub {
				if repairJSONSchemaNullType(child) {
					repaired = true
				}
			}
		}
	}
	for _, key := range []string{"items", "additionalProperties", "unevaluatedProperties", "contains", "not", "if", "then", "else"} {
		if child, ok := obj[key]; ok {
			if repairJSONSchemaNullType(child) {
				repaired = true
			}
		}
	}
	for _, key := range []string{"anyOf", "oneOf", "allOf", "prefixItems"} {
		if arr, ok := obj[key].([]any); ok {
			for _, child := range arr {
				if repairJSONSchemaNullType(child) {
					repaired = true
				}
			}
		}
	}
	return repaired
}
