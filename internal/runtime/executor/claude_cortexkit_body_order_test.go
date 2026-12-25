package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// Exact BODY_FIELD_ORDER from cortexkit/anthropic-auth v2.31.0
// packages/core/src/claude-code.ts (reference contract pin).
var claudeCodeBodyFieldOrder = []string{
	"model",
	"messages",
	"system",
	"tools",
	"tool_choice",
	"metadata",
	"max_tokens",
	"temperature",
	"thinking",
	"context_management",
	"output_config",
	"diagnostics",
	"stream",
	"speed",
}

func claudeBodyKeys(t *testing.T, body []byte) []string {
	t.Helper()
	if !ojson.ParseBytes(body).IsObject() {
		t.Fatalf("body is not a JSON object: %s", body)
	}
	keys := make([]string, 0)
	ojson.ParseBytes(body).ForEach(func(key, _ ojson.Result) bool {
		keys = append(keys, key.String())
		return true
	})
	return keys
}

func TestClaudeCortexkitBodyOrderExactReferenceOrder(t *testing.T) {
	input := []byte(`{"speed":"normal","stream":true,"diagnostics":{"trace":1},"output_config":{"effort":"high"},"context_management":{"edits":[]},"thinking":{"type":"enabled"},"temperature":0.5,"max_tokens":2048,"metadata":{"user_id":"u"},"tool_choice":{"type":"auto"},"tools":[],"system":[],"messages":[{"role":"user","content":"hi"}],"model":"claude-opus-4-6","custom_tail":true,"service_tier":"priority"}`)

	want := `{"model":"claude-opus-4-6","messages":[{"role":"user","content":"hi"}],"system":[],"tools":[],"tool_choice":{"type":"auto"},"metadata":{"user_id":"u"},"max_tokens":2048,"temperature":0.5,"thinking":{"type":"enabled"},"context_management":{"edits":[]},"output_config":{"effort":"high"},"diagnostics":{"trace":1},"stream":true,"speed":"normal","custom_tail":true,"service_tier":"priority"}`

	got := orderClaudeCodeBody(input)
	if string(got) != want {
		t.Fatalf("orderClaudeCodeBody mismatch:\n got: %s\nwant: %s", got, want)
	}
	wantKeys := append(append([]string{}, claudeCodeBodyFieldOrder...), "custom_tail", "service_tier")
	if gotKeys := claudeBodyKeys(t, got); !reflect.DeepEqual(gotKeys, wantKeys) {
		t.Fatalf("ordered keys = %v, want %v", gotKeys, wantKeys)
	}
}

func TestClaudeCortexkitBodyOrderUnknownKeysKeepOriginalOrder(t *testing.T) {
	input := []byte(`{"zeta":1,"stream":true,"alpha":2,"model":"claude-opus-4-6","beta":3,"messages":[]}`)
	want := `{"model":"claude-opus-4-6","messages":[],"stream":true,"zeta":1,"alpha":2,"beta":3}`

	got := orderClaudeCodeBody(input)
	if string(got) != want {
		t.Fatalf("orderClaudeCodeBody mismatch:\n got: %s\nwant: %s", got, want)
	}
}

func TestClaudeCortexkitBodyOrderServiceTierDroppedOnlyForOAuth(t *testing.T) {
	const payload = `{"stream":true,"service_tier":"priority","custom_tail":true,"messages":[{"role":"user","content":"hi"}],"model":"claude-opus-4-6","max_tokens":64}`

	for _, tc := range []struct {
		name            string
		apiKey          string
		wantServiceTier bool
	}{
		{name: "oauth", apiKey: "sk-ant-oat-body-order-test", wantServiceTier: false},
		{name: "api_key", apiKey: "sk-ant-api03-body-order-test", wantServiceTier: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var seenBody []byte
			streamResponse := false
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				seenBody = bytes.Clone(body)
				if streamResponse {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte("data: {\"type\":\"message_stop\"}\n\n"))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-4-6","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`))
			}))
			defer server.Close()

			auth := &cliproxyauth.Auth{
				ID: tc.name + "-body-order",
				Attributes: map[string]string{
					"api_key":  tc.apiKey,
					"base_url": server.URL,
				},
			}
			if tc.name == "oauth" {
				auth.Metadata = claudeOAuthTestMetadata()
			}

			executor := NewClaudeExecutor(&config.Config{})
			for _, stream := range []bool{false, true} {
				streamResponse = stream
				seenBody = nil
				req := cliproxyexecutor.Request{
					Model:   "claude-opus-4-6",
					Payload: []byte(payload),
				}
				opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude}
				if stream {
					result, err := executor.ExecuteStream(context.Background(), auth, req, opts)
					if err != nil {
						t.Fatalf("ExecuteStream() error = %v", err)
					}
					for chunk := range result.Chunks {
						if chunk.Err != nil {
							t.Fatalf("unexpected chunk error: %v", chunk.Err)
						}
					}
				} else {
					if _, err := executor.Execute(context.Background(), auth, req, opts); err != nil {
						t.Fatalf("Execute() error = %v", err)
					}
				}

				if len(seenBody) == 0 {
					t.Fatalf("stream=%v: expected captured upstream body", stream)
				}
				hasServiceTier := ojson.GetBytesNoCopy(seenBody, "service_tier").Exists()
				if hasServiceTier != tc.wantServiceTier {
					t.Fatalf("stream=%v: service_tier present = %v, want %v; body: %s", stream, hasServiceTier, tc.wantServiceTier, seenBody)
				}
				keys := claudeBodyKeys(t, seenBody)
				wantKnown := []string{"model", "messages", "max_tokens", "stream"}
				filtered := make([]string, 0, len(keys))
				for _, key := range keys {
					for _, known := range wantKnown {
						if key == known {
							filtered = append(filtered, key)
							break
						}
					}
				}
				if !reflect.DeepEqual(filtered, wantKnown) {
					t.Fatalf("stream=%v: known key order = %v, want %v; body: %s", stream, filtered, wantKnown, seenBody)
				}
				if got := ojson.GetBytesNoCopy(seenBody, "custom_tail").Bool(); !got {
					t.Fatalf("stream=%v: custom_tail missing; body: %s", stream, seenBody)
				}
				if tc.wantServiceTier {
					if got := ojson.GetBytesNoCopy(seenBody, "service_tier").String(); got != "priority" {
						t.Fatalf("stream=%v: service_tier = %q, want priority; body: %s", stream, got, seenBody)
					}
				}
			}
		})
	}
}
