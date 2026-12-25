package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestClaudeExecutorBaseURLJoin(t *testing.T) {
	for _, suffix := range []string{"", "/", "/v1", "/v1/", "/gateway/", "/gateway/v1"} {
		t.Run(suffix, func(t *testing.T) {
			var paths []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths = append(paths, r.URL.Path)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
			}))
			defer server.Close()
			prefix := ""
			if len(suffix) > len("/gateway") {
				prefix = "/gateway"
			}
			auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "sk-ant-api03-test", "base_url": server.URL + suffix}}
			req := cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: []byte(`{"model":"claude-opus-5-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude}
			if _, errExecute := NewClaudeExecutor(&config.Config{}).Execute(context.Background(), auth, req, opts); errExecute != nil {
				t.Fatal(errExecute)
			}
			if want := prefix + "/v1/messages"; len(paths) != 1 || paths[0] != want {
				t.Fatalf("paths = %v, want one %s", paths, want)
			}
		})
	}
}
