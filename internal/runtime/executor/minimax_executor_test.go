package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const minimaxTestMessagesResponse = `{"id":"msg_1","type":"message","role":"assistant","model":"MiniMax-M3","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`

func minimaxTestAuth(baseURL string, extra map[string]string) *cliproxyauth.Auth {
	attrs := map[string]string{"api_key": "mm-secret", "base_url": baseURL}
	for key, value := range extra {
		attrs[key] = value
	}
	return &cliproxyauth.Auth{Provider: "minimax", Attributes: attrs}
}

func TestMinimaxExecutorSendsMessagesRequestWithMiniMaxCodeHeaders(t *testing.T) {
	var gotPath string
	var gotHeader http.Header
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.RequestURI()
		gotHeader = r.Header.Clone()
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(minimaxTestMessagesResponse))
	}))
	defer server.Close()

	executor := NewMinimaxExecutor(&config.Config{})
	request := cliproxyexecutor.Request{
		Model:   "MiniMax-M3",
		Payload: []byte(`{"model":"MiniMax-M3","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"read","description":"read a file","input_schema":{"type":"object","properties":{}}},{"type":"web_search_20250305","name":"web_search"}]}`),
	}
	resp, err := executor.Execute(context.Background(), minimaxTestAuth(server.URL, nil), request, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if got := ojson.GetBytes(resp.Payload, "content.0.text").String(); got != "ok" {
		t.Fatalf("response text = %q; payload=%s", got, resp.Payload)
	}
	if gotPath != "/v1/messages" {
		t.Fatalf("request URI = %q, want /v1/messages", gotPath)
	}
	wantHeaders := map[string]string{
		"X-Api-Key":         "mm-secret",
		"Anthropic-Version": "2023-06-01",
		"Anthropic-Dangerous-Direct-Browser-Access": "true",
		"User-Agent":       "MiniMaxCode",
		"Accept":           "application/json",
		"Content-Type":     "application/json",
		"X-Mavis-Agent-Id": "main",
	}
	for name, want := range wantHeaders {
		if got := gotHeader.Get(name); got != want {
			t.Errorf("header %s = %q, want %q", name, got, want)
		}
	}
	if _, err := strconv.Atoi(gotHeader.Get("X-Mavis-Timezone-Offset")); err != nil {
		t.Errorf("X-Mavis-Timezone-Offset = %q, want integer seconds", gotHeader.Get("X-Mavis-Timezone-Offset"))
	}
	for _, name := range []string{"Authorization", "Anthropic-Beta", "X-App"} {
		if got := gotHeader.Get(name); got != "" {
			t.Errorf("header %s = %q, want it absent", name, got)
		}
	}
	if got := ojson.GetBytes(gotBody, "stream"); got.Exists() && got.Bool() {
		t.Errorf("non-stream request sent stream=true; body=%s", gotBody)
	}
	if got := ojson.GetBytes(gotBody, "tools.0.eager_input_streaming").Bool(); !got {
		t.Errorf("custom tool lacks eager_input_streaming; body=%s", gotBody)
	}
	if ojson.GetBytes(gotBody, "tools.1.eager_input_streaming").Exists() {
		t.Errorf("server tool got eager_input_streaming; body=%s", gotBody)
	}
}

func TestMinimaxExecutorCountTokensAppliesPayloadConfig(t *testing.T) {
	payload := []byte(`{"model":"MiniMax-M3","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
	count := func(cfg *config.Config) int {
		t.Helper()
		resp, err := NewMinimaxExecutor(cfg).CountTokens(context.Background(), nil, cliproxyexecutor.Request{Model: "MiniMax-M3", Payload: payload}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
		if err != nil {
			t.Fatalf("CountTokens() error = %v", err)
		}
		got, errAtoi := strconv.Atoi(ojson.GetBytes(resp.Payload, "input_tokens").String())
		if errAtoi != nil {
			t.Fatalf("input_tokens in %s: %v", resp.Payload, errAtoi)
		}
		return got
	}

	plain := count(&config.Config{})
	configured := count(&config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{
		Models: []config.PayloadModelRule{{Name: "MiniMax-M3", Protocol: "claude"}},
		Params: map[string]any{"system": strings.Repeat("configured system prompt ", 50)},
	}}}})

	if configured <= plain {
		t.Fatalf("counted tokens with payload config = %d, without = %d; the configured system prompt was not counted", configured, plain)
	}
}

func TestMinimaxExecutorCountTokensHonorsOriginalRequestForDefaultRules(t *testing.T) {
	payload := []byte(`{"model":"MiniMax-M3","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
	withSystem := []byte(`{"model":"MiniMax-M3","max_tokens":64,"system":"s","messages":[{"role":"user","content":"hi"}]}`)
	cfg := &config.Config{Payload: config.PayloadConfig{Default: []config.PayloadRule{{
		Models: []config.PayloadModelRule{{Name: "MiniMax-M3", Protocol: "claude"}},
		Params: map[string]any{"system": strings.Repeat("default system prompt ", 50)},
	}}}}
	count := func(original []byte) int {
		t.Helper()
		resp, err := NewMinimaxExecutor(cfg).CountTokens(context.Background(), nil, cliproxyexecutor.Request{Model: "MiniMax-M3", Payload: payload}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: original})
		if err != nil {
			t.Fatalf("CountTokens() error = %v", err)
		}
		got, errAtoi := strconv.Atoi(ojson.GetBytes(resp.Payload, "input_tokens").String())
		if errAtoi != nil {
			t.Fatalf("input_tokens in %s: %v", resp.Payload, errAtoi)
		}
		return got
	}

	applied := count(nil)
	skipped := count(withSystem)

	if skipped >= applied {
		t.Fatalf("default rule should apply only when the original request lacks the field: applied=%d skipped=%d", applied, skipped)
	}
}

func TestMinimaxExecutorCustomHeaderOverridesDefault(t *testing.T) {
	var gotUserAgent string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUserAgent = r.Header.Get("User-Agent")
		_, _ = w.Write([]byte(minimaxTestMessagesResponse))
	}))
	defer server.Close()

	executor := NewMinimaxExecutor(&config.Config{})
	request := cliproxyexecutor.Request{
		Model:   "MiniMax-M3",
		Payload: []byte(`{"model":"MiniMax-M3","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`),
	}
	auth := minimaxTestAuth(server.URL, map[string]string{"header:User-Agent": "relay-client/1"})
	if _, err := executor.Execute(context.Background(), auth, request, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude}); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if gotUserAgent != "relay-client/1" {
		t.Fatalf("User-Agent = %q, want relay-client/1", gotUserAgent)
	}
}

func TestMinimaxExecutorTranslatesOpenAIChatToMessages(t *testing.T) {
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(minimaxTestMessagesResponse))
	}))
	defer server.Close()

	executor := NewMinimaxExecutor(&config.Config{})
	request := cliproxyexecutor.Request{
		Model:   "MiniMax-M3",
		Payload: []byte(`{"model":"MiniMax-M3","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hi"}]}`),
	}
	resp, err := executor.Execute(context.Background(), minimaxTestAuth(server.URL, nil), request, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if got := ojson.GetBytes(resp.Payload, "choices.0.message.content").String(); got != "ok" {
		t.Fatalf("chat completion content = %q; payload=%s", got, resp.Payload)
	}
	if got := ojson.GetBytes(gotBody, "messages.0.role").String(); got != "user" {
		t.Fatalf("upstream messages.0.role = %q, want user; body=%s", got, gotBody)
	}
	if !ojson.GetBytes(gotBody, "system").Exists() {
		t.Fatalf("system prompt was not mapped to the Messages system field; body=%s", gotBody)
	}
}

func TestMinimaxExecutorStreamForwardsMessagesEvents(t *testing.T) {
	var gotStream bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotStream = ojson.GetBytes(body, "stream").Bool()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"MiniMax-M3\",\"content\":[],\"usage\":{\"input_tokens\":3,\"output_tokens\":0}}}\n\n" +
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n" +
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n" +
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"))
	}))
	defer server.Close()

	executor := NewMinimaxExecutor(&config.Config{})
	request := cliproxyexecutor.Request{
		Model:   "MiniMax-M3",
		Payload: []byte(`{"model":"MiniMax-M3","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`),
	}
	result, err := executor.ExecuteStream(context.Background(), minimaxTestAuth(server.URL, nil), request, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, Stream: true})
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}
	var streamed strings.Builder
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
		streamed.Write(chunk.Payload)
	}
	if !gotStream {
		t.Fatal("streaming request did not set stream=true upstream")
	}
	for _, want := range []string{"event: message_start", "\"text\":\"ok\"", "event: message_stop"} {
		if !strings.Contains(streamed.String(), want) {
			t.Errorf("stream missing %q; got %s", want, streamed.String())
		}
	}
}

func TestMinimaxExecutorStreamTranslatesToOpenAIChunks(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"MiniMax-M3\",\"content\":[],\"usage\":{\"input_tokens\":3,\"output_tokens\":0}}}\n\n" +
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n" +
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n" +
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"))
	}))
	defer server.Close()

	executor := NewMinimaxExecutor(&config.Config{})
	request := cliproxyexecutor.Request{
		Model:   "MiniMax-M3",
		Payload: []byte(`{"model":"MiniMax-M3","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
	}
	result, err := executor.ExecuteStream(context.Background(), minimaxTestAuth(server.URL, nil), request, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, Stream: true})
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}
	var streamed strings.Builder
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
		streamed.Write(chunk.Payload)
	}
	if !strings.Contains(streamed.String(), "chat.completion.chunk") || !strings.Contains(streamed.String(), `"content":"ok"`) {
		t.Fatalf("stream was not translated to OpenAI chunks: %s", streamed.String())
	}
}

func TestMinimaxExecutorStreamUpstreamErrorIsClassified(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`))
	}))
	defer server.Close()

	executor := NewMinimaxExecutor(&config.Config{})
	request := cliproxyexecutor.Request{
		Model:   "MiniMax-M3",
		Payload: []byte(`{"model":"MiniMax-M3","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`),
	}
	_, err := executor.ExecuteStream(context.Background(), minimaxTestAuth(server.URL, nil), request, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, Stream: true})
	status, ok := err.(interface{ StatusCode() int })
	if !ok || status.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("ExecuteStream() error = %#v, want a 429 status error", err)
	}
}

func TestNormalizeMinimaxRequestDocThinking(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		wantType    string
		wantBudget  bool
		wantDisplay string
	}{
		{name: "enabled becomes adaptive", body: `{"thinking":{"type":"enabled","budget_tokens":2048}}`, wantType: "adaptive", wantDisplay: "summarized"},
		{name: "adaptive keeps explicit display", body: `{"thinking":{"type":"adaptive","display":"omitted"}}`, wantType: "adaptive", wantDisplay: "omitted"},
		{name: "disabled stays disabled", body: `{"thinking":{"type":"disabled"}}`, wantType: "disabled"},
		{name: "absent stays absent", body: `{"messages":[]}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			doc := ojson.NewDocString(test.body)
			normalizeMinimaxRequestDoc(doc, false)
			body := doc.Bytes()
			if got := ojson.GetBytes(body, "thinking.type").String(); got != test.wantType {
				t.Errorf("thinking.type = %q, want %q; body=%s", got, test.wantType, body)
			}
			if got := ojson.GetBytes(body, "thinking.display").String(); got != test.wantDisplay {
				t.Errorf("thinking.display = %q, want %q; body=%s", got, test.wantDisplay, body)
			}
			if ojson.GetBytes(body, "thinking.budget_tokens").Exists() {
				t.Errorf("thinking.budget_tokens must be dropped; body=%s", body)
			}
		})
	}
}

func TestMinimaxSessionIDIsOpaqueAndStable(t *testing.T) {
	request := cliproxyexecutor.Request{Metadata: map[string]any{cliproxyexecutor.CanonicalSessionIDMetadataKey: "downstream-session"}}
	first := minimaxSessionID(context.Background(), request, cliproxyexecutor.Options{})
	second := minimaxSessionID(context.Background(), request, cliproxyexecutor.Options{})
	if first == "" || first != second {
		t.Fatalf("session id = %q then %q, want a stable non-empty id", first, second)
	}
	if strings.Contains(first, "downstream-session") {
		t.Fatalf("session id %q leaks the downstream session", first)
	}
	if got := minimaxSessionID(context.Background(), cliproxyexecutor.Request{}, cliproxyexecutor.Options{}); got != "" {
		t.Fatalf("session id without identity = %q, want empty", got)
	}
}

func TestMinimaxExecutorThinkingReachesUpstreamAsAdaptiveOrDisabled(t *testing.T) {
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient("minimax-thinking-test", "minimax", registry.GetMinimaxModels())
	defer reg.UnregisterClient("minimax-thinking-test")

	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(minimaxTestMessagesResponse))
	}))
	defer server.Close()

	tests := []struct {
		name       string
		model      string
		format     string
		payload    string
		wantType   string
		wantEffort string
	}{
		{name: "budget thinking becomes adaptive", model: "MiniMax-M3", format: "claude", payload: `{"model":"MiniMax-M3","max_tokens":4096,"thinking":{"type":"enabled","budget_tokens":2048},"messages":[{"role":"user","content":"hi"}]}`, wantType: "adaptive"},
		{name: "disabled thinking is kept", model: "MiniMax-M3", format: "claude", payload: `{"model":"MiniMax-M3","max_tokens":4096,"thinking":{"type":"disabled"},"messages":[{"role":"user","content":"hi"}]}`, wantType: "disabled"},
		{name: "reasoning effort maps to output_config", model: "MiniMax-M4", format: "openai", payload: `{"model":"MiniMax-M4","reasoning_effort":"high","messages":[{"role":"user","content":"hi"}]}`, wantType: "adaptive", wantEffort: "high"},
		{name: "no thinking request sends none", model: "MiniMax-M3", format: "openai", payload: `{"model":"MiniMax-M3","messages":[{"role":"user","content":"hi"}]}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			executor := NewMinimaxExecutor(&config.Config{})
			request := cliproxyexecutor.Request{Model: test.model, Payload: []byte(test.payload)}
			if _, err := executor.Execute(context.Background(), minimaxTestAuth(server.URL, nil), request, cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString(test.format)}); err != nil {
				t.Fatalf("Execute() error = %v", err)
			}
			if got := ojson.GetBytes(gotBody, "thinking.type").String(); got != test.wantType {
				t.Errorf("thinking.type = %q, want %q; body=%s", got, test.wantType, gotBody)
			}
			if got := ojson.GetBytes(gotBody, "output_config.effort").String(); got != test.wantEffort {
				t.Errorf("output_config.effort = %q, want %q; body=%s", got, test.wantEffort, gotBody)
			}
			if ojson.GetBytes(gotBody, "thinking.budget_tokens").Exists() {
				t.Errorf("thinking.budget_tokens must not reach MiniMax; body=%s", gotBody)
			}
		})
	}
}
