package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const refusalToolPayload = `{"model":"claude-opus-5-5","max_tokens":1024,"tools":[{"name":"lookup_weather","description":"Weather.","input_schema":{"type":"object","properties":{}}}],"messages":[{"role":"user","content":"hi"}]}`

func runRefusalHeldStream(t *testing.T, handler http.HandlerFunc) (string, error) {
	t.Helper()
	server := httptest.NewServer(handler)
	defer server.Close()
	result, errStream := NewClaudeExecutor(refusalClientConfig()).ExecuteStream(context.Background(), oauthClaudeAuth(server.URL), cliproxyexecutor.Request{
		Model: "claude-opus-5-5", Payload: []byte(refusalToolPayload),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: []byte(refusalToolPayload), Stream: true})
	if errStream != nil {
		t.Fatalf("ExecuteStream error: %v", errStream)
	}
	var out bytes.Buffer
	var errChunk error
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			errChunk = chunk.Err
		}
		out.Write(chunk.Payload)
	}
	return out.String(), errChunk
}

func TestClaudeRefusalFallbackHeldStreamReportsUpstreamFailures(t *testing.T) {
	const start = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-5\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n"
	for name, tc := range map[string]struct{ sse, want string }{
		"error event": {start + "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n", "overloaded_error"},
		"truncated":   {start, "before message_stop"},
	} {
		t.Run(name, func(t *testing.T) {
			out, errChunk := runRefusalHeldStream(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tc.sse)
			})
			if errChunk == nil || !strings.Contains(errChunk.Error(), tc.want) {
				t.Fatalf("stream error = %v, want %q", errChunk, tc.want)
			}
			if out != "" {
				t.Fatalf("held events reached the client before the error: %s", out)
			}
		})
	}
}

func TestClaudeRefusalFallbackRetryReplyRestoresToolNames(t *testing.T) {
	var wireTool string
	serve := func(w http.ResponseWriter, r *http.Request, stream bool) {
		body, _ := io.ReadAll(r.Body)
		model := ojson.GetBytes(body, "model").String()
		if model == "claude-opus-5-5" {
			if stream {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, refusalSSE(model, "bio"))
			} else {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, refusalJSON(model, "bio"))
			}
			return
		}
		wireTool = ojson.GetBytes(body, "tools.0.name").String()
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_2\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\""+model+"\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n"+
				"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\""+wireTool+"\",\"input\":{}}}\n\n"+
				"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n"+
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":5}}\n\n"+
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"model":"`+model+`","id":"msg_2","type":"message","role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"`+wireTool+`","input":{}}],"stop_reason":"tool_use","usage":{"input_tokens":1,"output_tokens":5}}`)
	}
	check := func(t *testing.T, out string) {
		t.Helper()
		if wireTool == "" || wireTool == "lookup_weather" {
			t.Fatalf("wire tool name = %q, want an OAuth alias", wireTool)
		}
		if !strings.Contains(out, `"lookup_weather"`) || strings.Contains(out, wireTool) {
			t.Fatalf("tool name was not restored: %s", out)
		}
		if strings.Contains(out, "refusal") {
			t.Fatalf("refused reply leaked: %s", out)
		}
	}
	t.Run("stream", func(t *testing.T) {
		out, errChunk := runRefusalHeldStream(t, func(w http.ResponseWriter, r *http.Request) { serve(w, r, true) })
		if errChunk != nil {
			t.Fatal(errChunk)
		}
		check(t, out)
	})
	t.Run("non-stream", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { serve(w, r, false) }))
		defer server.Close()
		resp, errExecute := NewClaudeExecutor(refusalClientConfig()).Execute(context.Background(), oauthClaudeAuth(server.URL), cliproxyexecutor.Request{
			Model: "claude-opus-5-5", Payload: []byte(refusalToolPayload),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: []byte(refusalToolPayload)})
		if errExecute != nil {
			t.Fatal(errExecute)
		}
		check(t, string(resp.Payload))
	})
}

func TestClaudeRefusalFallbackHeldStreamForwardsRefusalWithoutCreditToken(t *testing.T) {
	requests := 0
	out, errChunk := runRefusalHeldStream(t, func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "text/event-stream")
		sse := refusalSSE("claude-opus-5-5", "bio")
		_, _ = io.WriteString(w, strings.Replace(sse, `"explanation":"blocked"`, `"explanation":"blocked","fallback_credit_token":"secret-credit"`, 1))
	})
	if requests < 2 {
		t.Fatalf("requests = %d, want the fallback models tried", requests)
	}
	if errChunk == nil || !strings.Contains(errChunk.Error(), "claude refusal") {
		t.Fatalf("stream error = %v, want the refusal", errChunk)
	}
	if !strings.Contains(out, "message_stop") || strings.Contains(out, "secret-credit") {
		t.Fatalf("forwarded refusal = %s", out)
	}
}

func TestFoldRefusalFallbackEffortDropsMarkerMessages(t *testing.T) {
	got := foldRefusalFallbackEffort([]byte(`{"output_config":{"effort":"high"},"messages":[{"role":"user","content":"a"},{"role":"system","content":"","output_config":{"effort":"low"}},{"role":"user","content":"b"}]}`))
	want := `[{"role":"user","content":"a"},{"role":"user","content":"b"}]`
	if messages := ojson.GetBytes(got, "messages").Raw; messages != want {
		t.Fatalf("messages = %s, want %s", messages, want)
	}
	if effort := ojson.GetBytes(got, "output_config.effort").String(); effort != "low" {
		t.Fatalf("effort = %q, want low", effort)
	}
}
