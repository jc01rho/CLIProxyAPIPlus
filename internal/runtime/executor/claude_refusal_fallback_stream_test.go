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

func TestClaudeRefusalFallbackChainsNextTurnToServingReply(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "non-stream", true: "stream"}[stream], func(t *testing.T) {
			var billing []string
			transport := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				body, errRead := io.ReadAll(r.Body)
				if errRead != nil {
					return nil, errRead
				}
				billing = append(billing, ojson.GetBytes(body, "system.0.text").String())
				model := ojson.GetBytes(body, "model").String()
				reply := successJSON(model)
				if refused := len(billing) == 1; stream && refused {
					reply = refusalSSE(model, "bio")
				} else if stream {
					reply = successSSE(model)
				} else if refused {
					reply = refusalJSON(model, "bio")
				}
				header := http.Header{"Content-Type": {"application/json"}, "Request-Id": {[]string{"req_refused_turn_1", "req_serving_turn_1", "req_turn_2"}[len(billing)-1]}}
				if stream {
					header.Set("Content-Type", "text/event-stream")
				}
				return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(strings.NewReader(reply)), Request: r}, nil
			})
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
			cfg := refusalClientConfig()
			gzipOff := false
			cfg.Claude.RequestGzip = &gzipOff
			auth := oauthClaudeAuth("https://api.anthropic.com")
			auth.ID = "refusal-continuity-" + t.Name()
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, Stream: stream,
				Metadata: map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: t.Name()}}
			executor := NewClaudeExecutor(cfg)
			for _, messages := range []string{
				`[{"role":"user","content":"one"}]`,
				`[{"role":"user","content":"one"},{"role":"assistant","content":"ok"},{"role":"user","content":"two"}]`,
			} {
				req := cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: []byte(`{"model":"claude-opus-5-5","max_tokens":1024,"messages":` + messages + `}`)}
				if !stream {
					if _, errExecute := executor.Execute(ctx, auth, req, opts); errExecute != nil {
						t.Fatal(errExecute)
					}
					continue
				}
				result, errStream := executor.ExecuteStream(ctx, auth, req, opts)
				if errStream != nil {
					t.Fatal(errStream)
				}
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						t.Fatal(chunk.Err)
					}
				}
			}
			if len(billing) != 3 {
				t.Fatalf("upstream requests = %d, want 3", len(billing))
			}
			if !strings.Contains(billing[2], "cc_prev_req=req_serving_turn_1;") {
				t.Fatalf("next turn billing = %q, want the serving reply's request ID", billing[2])
			}
		})
	}
}
