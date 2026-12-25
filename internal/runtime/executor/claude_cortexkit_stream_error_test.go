package executor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// TestClaudeExecutorCortexkitStreamErrorCancelsUpstreamConnection mirrors
// cortexkit/anthropic-auth 21346c03a: after an SSE error event the provider may
// leave the HTTP response open, so the client must cancel the upstream
// connection promptly instead of waiting for it to end.
func TestClaudeExecutorCortexkitStreamErrorCancelsUpstreamConnection(t *testing.T) {
	const streamData = "event: message_start\n" +
		`data: {"type":"message_start","message":{"id":"msg_123","type":"message","role":"assistant","content":[],"model":"claude-opus-5","stop_reason":null,"usage":{"input_tokens":1,"output_tokens":1}}}` + "\n\n" +
		"event: error\n" +
		`data: {"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}` + "\n\n"

	cases := []struct {
		name           string
		sourceFormat   sdktranslator.Format
		responseFormat sdktranslator.Format
		model          string
		payload        string
	}{
		{
			name:           "passthrough",
			sourceFormat:   sdktranslator.FormatClaude,
			responseFormat: sdktranslator.FormatClaude,
			model:          "claude-opus-5",
			payload:        `{"model":"claude-opus-5","messages":[{"role":"user","content":"hi"}],"stream":true}`,
		},
		{
			name:           "translated",
			sourceFormat:   sdktranslator.FormatOpenAIResponse,
			responseFormat: sdktranslator.FormatOpenAIResponse,
			model:          "claude-opus-5",
			payload:        `{"model":"claude-opus-5","messages":[{"role":"user","content":"hi"}],"stream":true}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstreamCanceled := make(chan struct{})
			upstreamClosed := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				flusher, ok := w.(http.Flusher)
				if !ok {
					t.Error("upstream ResponseWriter does not support flushing")
					return
				}
				_, _ = w.Write([]byte(streamData))
				flusher.Flush()
				// Hold the response open like Claude does after an error event.
				select {
				case <-r.Context().Done():
					close(upstreamCanceled)
				case <-upstreamClosed:
				}
			}))
			t.Cleanup(func() {
				close(upstreamClosed)
				server.Close()
			})

			exec := NewClaudeExecutor(&config.Config{})
			auth := &cliproxyauth.Auth{
				ID: t.Name(),
				Attributes: map[string]string{
					"api_key":  "key-123",
					"base_url": server.URL,
				},
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			result, err := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
				Model:   tc.model,
				Payload: []byte(tc.payload),
			}, cliproxyexecutor.Options{
				SourceFormat:   tc.sourceFormat,
				ResponseFormat: tc.responseFormat,
			})
			if err != nil {
				t.Fatalf("ExecuteStream() error = %v", err)
			}

			drainDone := make(chan error, 1)
			go func() {
				var sawErr error
				for chunk := range result.Chunks {
					if chunk.Err != nil && sawErr == nil {
						sawErr = chunk.Err
					}
				}
				drainDone <- sawErr
			}()

			select {
			case sawErr := <-drainDone:
				if sawErr == nil {
					t.Fatal("expected a stream error chunk from the upstream error event, got none")
				}
				if !strings.Contains(sawErr.Error(), "overloaded_error") {
					t.Fatalf("stream error = %v, want it to mention overloaded_error", sawErr)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("ExecuteStream did not finish promptly after the upstream error event")
			}

			select {
			case <-upstreamCanceled:
			case <-time.After(3 * time.Second):
				t.Fatal("upstream handler never observed r.Context().Done() after the stream error event")
			}
		})
	}
}
