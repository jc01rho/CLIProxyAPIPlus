package executor

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/tidwall/gjson"
)

const (
	mistralWireModeVibe           = "vibe"
	mistralVibeVersion            = "3.1.5"
	mistralVibeUserAgent          = "mistral-client-python/Mistral-Vibe/" + mistralVibeVersion
	mistralVibeDefaultTemperature = 0.2
	mistralVibeOS                 = "linux"
	mistralVibeArch               = "x86_64"
	mistralVibeOSVersion          = "4.0.4"
)

func isMistralVibeWire(auth *cliproxyauth.Auth) bool {
	if auth == nil || auth.Attributes == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(auth.Attributes["wire"]), mistralWireModeVibe)
}

func applyMistralVibeHeaders(httpReq *http.Request, apiKey, sessionID string) {
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("User-Agent", mistralVibeUserAgent)
	if sessionID != "" {
		httpReq.Header.Set("x-affinity", sessionID)
	}
}

type mistralVibeChatRequest struct {
	Model             string                  `json:"model"`
	Messages          []json.RawMessage       `json:"messages"`
	Temperature       float64                 `json:"temperature"`
	Stream            bool                    `json:"stream"`
	Metadata          mistralVibeMetadata     `json:"metadata"`
	TopP              *float64                `json:"top_p,omitempty"`
	MaxTokens         *int64                  `json:"max_tokens,omitempty"`
	Tools             []mistralVibeTool       `json:"tools,omitempty"`
	ParallelToolCalls *bool                   `json:"parallel_tool_calls,omitempty"`
	ToolChoice        json.RawMessage         `json:"tool_choice,omitempty"`
	ReasoningEffort   string                  `json:"reasoning_effort,omitempty"`
}

type mistralVibeMetadata struct {
	AgentEntrypoint  string `json:"agent_entrypoint"`
	AgentVersion     string `json:"agent_version"`
	ClientName       string `json:"client_name"`
	ClientVersion    string `json:"client_version"`
	OS               string `json:"os"`
	Arch             string `json:"arch"`
	OSVersion        string `json:"os_version"`
	Version          string `json:"version"`
	TerminalEmulator string `json:"terminal_emulator"`
	SessionID        string `json:"session_id"`
	CallType         string `json:"call_type"`
	CallSource       string `json:"call_source"`
	HostKind         string `json:"host_kind"`
	MessageID        string `json:"message_id"`
}

type mistralVibeTool struct {
	Function mistralVibeToolFunction `json:"function"`
	Type     string                  `json:"type"`
}

type mistralVibeToolFunction struct {
	Name        string          `json:"name"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Description string          `json:"description,omitempty"`
}

type mistralVibeTextPart struct {
	Text string `json:"text"`
	Type string `json:"type"`
}

type mistralVibeThinkingPart struct {
	Thinking []mistralVibeTextPart `json:"thinking"`
	Type     string                `json:"type"`
}

type mistralVibeToolCall struct {
	Function mistralVibeToolCallFunction `json:"function"`
	ID       string                      `json:"id"`
	Type     string                      `json:"type"`
	Index    int                         `json:"index"`
}

type mistralVibeToolCallFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type mistralVibeAssistantMessage struct {
	Role      string                `json:"role"`
	Content   any                   `json:"content"`
	ToolCalls []mistralVibeToolCall `json:"tool_calls,omitempty"`
	Prefix    *bool                 `json:"prefix,omitempty"`
}

type mistralVibeToolMessage struct {
	Content    string `json:"content"`
	Role       string `json:"role"`
	ToolCallID string `json:"tool_call_id"`
	Name       string `json:"name,omitempty"`
}

type mistralVibeGenericMessage struct {
	Content json.RawMessage `json:"content"`
	Role    string          `json:"role"`
}

func formatUUIDv4(b [16]byte) string {
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func mistralVibeSessionID(messages []gjson.Result) string {
	h := sha256.New()
	wrote := false
	for _, msg := range messages {
		role := strings.TrimSpace(msg.Get("role").String())
		if role == "system" {
			h.Write([]byte("sys:"))
			h.Write([]byte(msg.Get("content").Raw))
			wrote = true
			break
		}
	}
	for _, msg := range messages {
		role := strings.TrimSpace(msg.Get("role").String())
		if role == "user" {
			h.Write([]byte("usr:"))
			h.Write([]byte(msg.Get("content").Raw))
			wrote = true
			break
		}
	}
	var raw [16]byte
	if wrote {
		sum := h.Sum(nil)
		raw = [16]byte(sum[:16])
	} else {
		_, _ = rand.Read(raw[:])
	}
	return formatUUIDv4(raw)
}

func mistralVibeMessageID(messages []gjson.Result) string {
	lastUserIdx := -1
	for i, msg := range messages {
		if strings.TrimSpace(msg.Get("role").String()) == "user" {
			lastUserIdx = i
		}
	}
	h := sha256.New()
	iter := 1
	if lastUserIdx >= 0 {
		h.Write([]byte(fmt.Sprintf("%d:", lastUserIdx)))
		h.Write([]byte(messages[lastUserIdx].Get("content").Raw))
		for i := lastUserIdx + 1; i < len(messages); i++ {
			if strings.TrimSpace(messages[i].Get("role").String()) == "assistant" {
				iter++
			}
		}
	} else {
		var rnd [16]byte
		_, _ = rand.Read(rnd[:])
		h.Write(rnd[:])
	}
	sum := h.Sum(nil)
	return fmt.Sprintf("user-turn-%s-%d", hex.EncodeToString(sum[:16]), iter)
}

func mistralVibeCallType(messages []gjson.Result) string {
	// vibe marks the first LLM call of a user turn main_call and every follow-up
	// (tool-driven iterations, compaction) secondary_call. A proxy sees a
	// conversation that already contains an assistant turn as a follow-up.
	for _, msg := range messages {
		if strings.TrimSpace(msg.Get("role").String()) == "assistant" {
			return "secondary_call"
		}
	}
	return "main_call"
}

func isMistralReasoningModel(model string) bool {
	lower := strings.ToLower(strings.TrimSpace(model))
	return strings.Contains(lower, "mistral-large-4") ||
		strings.Contains(lower, "magistral") ||
		strings.Contains(lower, "devstral")
}

func mistralModelCanTurnOffReasoning(model string) bool {
	lower := strings.ToLower(strings.TrimSpace(model))
	// mistral-large-4 has can_turn_off=False in mistral-vibe known_models.py.
	if strings.Contains(lower, "mistral-large-4") {
		return false
	}
	return true
}

func extractRawReasoningEffort(translated, rawOriginal []byte) string {
	for _, src := range [][]byte{translated, rawOriginal} {
		if len(src) == 0 {
			continue
		}
		if v := strings.TrimSpace(gjson.GetBytes(src, "reasoning_effort").String()); v != "" {
			return v
		}
		if v := strings.TrimSpace(gjson.GetBytes(src, "reasoning.effort").String()); v != "" {
			return v
		}
	}
	return ""
}

func normalizeMistralVibeReasoningEffort(model, rawEffort string) string {
	effort := strings.ToLower(strings.TrimSpace(rawEffort))
	reasoning := isMistralReasoningModel(model)
	if effort == "" {
		if reasoning {
			return "low"
		}
		return ""
	}
	if !reasoning {
		// A model known to have no reasoning gets no field for off, and any
		// other level is refused upstream; send nothing.
		return ""
	}
	switch effort {
	case "off", "none":
		if mistralModelCanTurnOffReasoning(model) {
			return "none"
		}
		return "low"
	case "minimal", "low":
		return "low"
	case "medium":
		return "medium"
	case "high":
		return "high"
	case "xhigh":
		return "high"
	case "max":
		return "high"
	default:
		return "low"
	}
}

func buildMistralVibeMessages(messages []gjson.Result) []json.RawMessage {
	out := make([]json.RawMessage, 0, len(messages))
	for _, msg := range messages {
		role := strings.TrimSpace(msg.Get("role").String())
		switch role {
		case "assistant":
			raw, ok := buildMistralVibeAssistantMessage(msg)
			if ok {
				out = append(out, raw)
			}
		case "tool":
			content := msg.Get("content")
			contentStr := content.String()
			if !content.Exists() {
				contentStr = ""
			} else if content.Type != gjson.String {
				contentStr = content.Raw
			}
			tm := mistralVibeToolMessage{
				Content:    contentStr,
				Role:       "tool",
				ToolCallID: msg.Get("tool_call_id").String(),
				Name:       msg.Get("name").String(),
			}
			if b, err := json.Marshal(tm); err == nil {
				out = append(out, b)
			}
		default:
			if role == "" {
				continue
			}
			contentRaw := msg.Get("content").Raw
			if contentRaw == "" {
				contentRaw = `""`
			}
			gm := mistralVibeGenericMessage{
				Content: json.RawMessage(contentRaw),
				Role:    role,
			}
			if b, err := json.Marshal(gm); err == nil {
				out = append(out, b)
			}
		}
	}
	return out
}

func buildMistralVibeAssistantMessage(msg gjson.Result) (json.RawMessage, bool) {
	reasoning := msg.Get("reasoning_content").String()
	contentRes := msg.Get("content")
	toolCallsRes := msg.Get("tool_calls")

	var toolCalls []mistralVibeToolCall
	if toolCallsRes.Exists() && toolCallsRes.IsArray() {
		for idx, tc := range toolCallsRes.Array() {
			tcType := strings.TrimSpace(tc.Get("type").String())
			if tcType == "" {
				tcType = "function"
			}
			toolCalls = append(toolCalls, mistralVibeToolCall{
				Function: mistralVibeToolCallFunction{
					Name:      tc.Get("function.name").String(),
					Arguments: tc.Get("function.arguments").String(),
				},
				ID:    tc.Get("id").String(),
				Type:  tcType,
				Index: idx,
			})
		}
	}

	var contentVal any
	hasContent := false

	if strings.TrimSpace(reasoning) != "" {
		parts := make([]any, 0, 2)
		parts = append(parts, mistralVibeThinkingPart{
			Thinking: []mistralVibeTextPart{{Text: reasoning, Type: "text"}},
			Type:     "thinking",
		})
		if contentRes.Exists() {
			if contentRes.Type == gjson.String {
				if text := contentRes.String(); text != "" {
					parts = append(parts, mistralVibeTextPart{Text: text, Type: "text"})
				}
			} else if contentRes.IsArray() {
				for _, p := range contentRes.Array() {
					if strings.TrimSpace(p.Get("type").String()) == "thinking" {
						continue
					}
					parts = append(parts, json.RawMessage(p.Raw))
				}
			}
		}
		contentVal = parts
		hasContent = true
	} else if contentRes.Exists() && contentRes.IsArray() && len(contentRes.Array()) > 0 {
		contentVal = json.RawMessage(contentRes.Raw)
		hasContent = true
	} else if contentRes.Exists() && contentRes.Type == gjson.String && strings.TrimSpace(contentRes.String()) != "" {
		contentVal = contentRes.String()
		hasContent = true
	}

	if !hasContent && len(toolCalls) == 0 {
		return nil, false
	}
	if !hasContent {
		contentVal = ""
	}

	am := mistralVibeAssistantMessage{
		Role:      "assistant",
		Content:   contentVal,
		ToolCalls: toolCalls,
	}
	if len(toolCalls) > 0 {
		prefixFalse := false
		am.Prefix = &prefixFalse
	}
	b, err := json.Marshal(am)
	if err != nil {
		return nil, false
	}
	return b, true
}

func buildMistralVibeTools(toolsRes gjson.Result) []mistralVibeTool {
	if !toolsRes.Exists() || !toolsRes.IsArray() {
		return nil
	}
	arr := toolsRes.Array()
	if len(arr) == 0 {
		return nil
	}
	out := make([]mistralVibeTool, 0, len(arr))
	for _, t := range arr {
		fn := t.Get("function")
		if !fn.Exists() {
			continue
		}
		tType := strings.TrimSpace(t.Get("type").String())
		if tType == "" {
			tType = "function"
		}
		mt := mistralVibeTool{
			Type: tType,
			Function: mistralVibeToolFunction{
				Name:        fn.Get("name").String(),
				Description: fn.Get("description").String(),
			},
		}
		if params := fn.Get("parameters"); params.Exists() && params.Raw != "" && params.Raw != "null" {
			mt.Function.Parameters = json.RawMessage(params.Raw)
		}
		out = append(out, mt)
	}
	return out
}

func buildMistralVibeRequestBody(baseModel string, translated, rawOriginal []byte) ([]byte, string, error) {
	msgArray := gjson.GetBytes(translated, "messages").Array()
	sessionID := mistralVibeSessionID(msgArray)
	messageID := mistralVibeMessageID(msgArray)
	callType := mistralVibeCallType(msgArray)

	model := strings.TrimSpace(gjson.GetBytes(translated, "model").String())
	if model == "" {
		model = baseModel
	}

	temp := mistralVibeDefaultTemperature
	if t := gjson.GetBytes(translated, "temperature"); t.Exists() && t.Type == gjson.Number {
		temp = t.Float()
	}

	req := mistralVibeChatRequest{
		Model:       model,
		Messages:    buildMistralVibeMessages(msgArray),
		Temperature: temp,
		Stream:      true,
		Metadata: mistralVibeMetadata{
			AgentEntrypoint:  "programmatic",
			AgentVersion:     mistralVibeVersion,
			ClientName:       "vibe_programmatic",
			ClientVersion:    mistralVibeVersion,
			OS:               mistralVibeOS,
			Arch:             mistralVibeArch,
			OSVersion:        mistralVibeOSVersion,
			Version:          mistralVibeVersion,
			TerminalEmulator: "unknown",
			SessionID:        sessionID,
			CallType:         callType,
			CallSource:       "vibe_code",
			HostKind:         "local",
			MessageID:        messageID,
		},
	}

	if tp := gjson.GetBytes(translated, "top_p"); tp.Exists() && tp.Type == gjson.Number {
		v := tp.Float()
		req.TopP = &v
	}

	if mt := gjson.GetBytes(translated, "max_tokens"); mt.Exists() && mt.Type == gjson.Number {
		v := mt.Int()
		req.MaxTokens = &v
	} else if mct := gjson.GetBytes(translated, "max_completion_tokens"); mct.Exists() && mct.Type == gjson.Number {
		v := mct.Int()
		req.MaxTokens = &v
	}

	if tools := buildMistralVibeTools(gjson.GetBytes(translated, "tools")); len(tools) > 0 {
		req.Tools = tools
		parallel := true
		req.ParallelToolCalls = &parallel
		if tc := gjson.GetBytes(translated, "tool_choice"); tc.Exists() && tc.Raw != "" && tc.Raw != "null" {
			req.ToolChoice = json.RawMessage(tc.Raw)
		}
	}

	rawEffort := extractRawReasoningEffort(translated, rawOriginal)
	if effort := normalizeMistralVibeReasoningEffort(model, rawEffort); effort != "" {
		req.ReasoningEffort = effort
	}

	out, err := json.Marshal(req)
	if err != nil {
		return nil, "", err
	}
	return out, sessionID, nil
}

type mistralAggregatedToolCall struct {
	ID       string
	Type     string
	Name     string
	Args     strings.Builder
}

func aggregateMistralVibeSSE(r io.Reader) ([]byte, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(nil, 20*1024*1024)

	var (
		respID       string
		respCreated  int64
		respModel    string
		role         = "assistant"
		contentBuf   strings.Builder
		reasoningBuf strings.Builder
		finishReason string
		usageRaw     json.RawMessage
		toolCalls    = map[int]*mistralAggregatedToolCall{}
	)

	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 || !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(line[len("data:"):])
		if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
			continue
		}
		if payload[0] != '{' {
			continue
		}

		normalized := normalizeMistralArrayContent(payload, true)
		root := gjson.ParseBytes(normalized)

		if v := root.Get("id").String(); v != "" {
			respID = v
		}
		if v := root.Get("created").Int(); v != 0 {
			respCreated = v
		}
		if v := root.Get("model").String(); v != "" {
			respModel = v
		}
		if u := root.Get("usage"); u.Exists() && u.Raw != "" && u.Raw != "null" {
			usageRaw = json.RawMessage(u.Raw)
		}

		choice := root.Get("choices.0")
		if !choice.Exists() {
			continue
		}
		delta := choice.Get("delta")
		if rStr := delta.Get("role").String(); rStr != "" {
			role = rStr
		}
		if cStr := delta.Get("content").String(); cStr != "" {
			contentBuf.WriteString(cStr)
		}
		if rcStr := delta.Get("reasoning_content").String(); rcStr != "" {
			reasoningBuf.WriteString(rcStr)
		}
		if tcs := delta.Get("tool_calls"); tcs.Exists() && tcs.IsArray() {
			for i, tc := range tcs.Array() {
				idx := i
				if tc.Get("index").Exists() {
					idx = int(tc.Get("index").Int())
				}
				acc, ok := toolCalls[idx]
				if !ok {
					acc = &mistralAggregatedToolCall{Type: "function"}
					toolCalls[idx] = acc
				}
				if id := tc.Get("id").String(); id != "" {
					acc.ID = id
				}
				if tp := tc.Get("type").String(); tp != "" {
					acc.Type = tp
				}
				if fnName := tc.Get("function.name").String(); fnName != "" {
					acc.Name += fnName
				}
				if fnArgs := tc.Get("function.arguments").String(); fnArgs != "" {
					acc.Args.WriteString(fnArgs)
				}
			}
		}
		if fr := strings.TrimSpace(choice.Get("finish_reason").String()); fr != "" && fr != "null" {
			finishReason = fr
			if fr == "error" {
				return nil, fmt.Errorf("mistral vibe stream terminated with finish_reason=error")
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}

	msg := map[string]any{
		"role":    role,
		"content": contentBuf.String(),
	}
	if reasoningBuf.Len() > 0 {
		msg["reasoning_content"] = reasoningBuf.String()
	}
	if len(toolCalls) > 0 {
		indices := make([]int, 0, len(toolCalls))
		for idx := range toolCalls {
			indices = append(indices, idx)
		}
		sort.Ints(indices)
		tcs := make([]map[string]any, 0, len(indices))
		for _, idx := range indices {
			acc := toolCalls[idx]
			tcs = append(tcs, map[string]any{
				"id":   acc.ID,
				"type": acc.Type,
				"function": map[string]any{
					"name":      acc.Name,
					"arguments": acc.Args.String(),
				},
			})
		}
		msg["tool_calls"] = tcs
	}

	if finishReason == "" {
		finishReason = "stop"
	}

	resp := map[string]any{
		"id":      respID,
		"object":  "chat.completion",
		"created": respCreated,
		"model":   respModel,
		"choices": []map[string]any{
			{
				"index":         0,
				"message":       msg,
				"finish_reason": finishReason,
			},
		},
	}
	if len(usageRaw) > 0 {
		resp["usage"] = usageRaw
	}
	return json.Marshal(resp)
}
