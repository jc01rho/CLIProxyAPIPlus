package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	emptyCompletionResponse = `{"id":"r","status":"completed","model":"upstream","output":[],"usage":{"input_tokens":63238,"output_tokens":0}}`
	toolOnlyResponse        = `{"id":"r","status":"completed","model":"upstream","output":[{"type":"function_call","id":"fc","call_id":"c","name":"eval","arguments":"{}"}],"usage":{"input_tokens":10,"output_tokens":0}}`
)

func emptyCompletionStream(terminalResponse string, middle ...string) string {
	var b strings.Builder
	b.WriteString("data: {\"type\":\"response.created\",\"response\":{\"id\":\"r\",\"model\":\"upstream\",\"status\":\"in_progress\"}}\n\n")
	b.WriteString("data: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"r\",\"model\":\"upstream\",\"status\":\"in_progress\"}}\n\n")
	for _, frame := range middle {
		b.WriteString("data: " + frame + "\n\n")
	}
	b.WriteString("data: {\"type\":\"response.completed\",\"response\":" + terminalResponse + "}\n\n")
	return b.String()
}

func runEmptyCompletion(t *testing.T, stream bool, upstream string) (payload string, err error) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
		}
		_, _ = io.WriteString(w, upstream)
	}))
	defer server.Close()

	e, auth := nativeResponsesExecutor(server.URL)
	req := cliproxyexecutor.Request{Model: "upstream", Payload: []byte(`{"input":"hi"}`)}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse}
	if !stream {
		resp, errExec := e.Execute(context.Background(), auth, req, opts)
		return string(resp.Payload), errExec
	}
	result, errStream := e.ExecuteStream(context.Background(), auth, req, opts)
	if errStream != nil {
		return "", errStream
	}
	var b strings.Builder
	for chunk := range result.Chunks {
		b.Write(chunk.Payload)
		if chunk.Err != nil {
			err = chunk.Err
		}
	}
	return b.String(), err
}

func requireEmptyCompletionFailure(t *testing.T, payload string, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("empty completion must fail, got payload %q", payload)
	}
	if payload != "" {
		t.Fatalf("no frame may reach the client before the failure, got %q", payload)
	}
	var coded interface{ ErrorCode() string }
	if !errors.As(err, &coded) || coded.ErrorCode() != cliproxyauth.ErrorCodeTransientTransport {
		t.Fatalf("error %v must carry code %q so the conductor fails over without cooling", err, cliproxyauth.ErrorCodeTransientTransport)
	}
	var withStatus interface{ StatusCode() int }
	if !errors.As(err, &withStatus) || withStatus.StatusCode() != http.StatusBadGateway {
		t.Fatalf("error %v must keep status 502", err)
	}
}

func TestNativeResponsesEmptyCompletionFailsBeforeAnyFrame(t *testing.T) {
	t.Run("stream", func(t *testing.T) {
		payload, err := runEmptyCompletion(t, true, emptyCompletionStream(emptyCompletionResponse))
		requireEmptyCompletionFailure(t, payload, err)
	})
	t.Run("non-stream", func(t *testing.T) {
		payload, err := runEmptyCompletion(t, false, emptyCompletionResponse)
		requireEmptyCompletionFailure(t, payload, err)
	})
}

func TestNativeResponsesKeepsAnswersThatAreNotEmpty(t *testing.T) {
	text := substitutionResponse("upstream")
	t.Run("stream text", func(t *testing.T) {
		payload, err := runEmptyCompletion(t, true, substitutionStream("upstream"))
		if err != nil || !strings.Contains(payload, "ok") {
			t.Fatalf("text answer lost: payload %q err %v", payload, err)
		}
	})
	t.Run("non-stream text", func(t *testing.T) {
		payload, err := runEmptyCompletion(t, false, text)
		if err != nil || !strings.Contains(payload, "ok") {
			t.Fatalf("text answer lost: payload %q err %v", payload, err)
		}
	})
	t.Run("stream tool call without output tokens", func(t *testing.T) {
		item := `{"type":"response.output_item.added","item":{"type":"function_call","id":"fc","call_id":"c","name":"eval","arguments":""}}`
		payload, err := runEmptyCompletion(t, true, emptyCompletionStream(toolOnlyResponse, item))
		if err != nil || !strings.Contains(payload, "eval") {
			t.Fatalf("tool call lost: payload %q err %v", payload, err)
		}
	})
	t.Run("non-stream tool call without output tokens", func(t *testing.T) {
		payload, err := runEmptyCompletion(t, false, toolOnlyResponse)
		if err != nil || !strings.Contains(payload, "eval") {
			t.Fatalf("tool call lost: payload %q err %v", payload, err)
		}
	})
	t.Run("stream opaque item with an empty terminal echo", func(t *testing.T) {
		item := `{"type":"response.output_item.added","item":{"type":"web_search_call","id":"ws"}}`
		payload, err := runEmptyCompletion(t, true, emptyCompletionStream(emptyCompletionResponse, item))
		if err != nil || !strings.Contains(payload, "web_search_call") {
			t.Fatalf("a response that produced a server-side tool item is not empty: payload %q err %v", payload, err)
		}
	})
	t.Run("stream unnamed tool call with an empty terminal echo is still empty", func(t *testing.T) {
		item := `{"type":"response.output_item.added","item":{"type":"function_call","id":"fc","call_id":"c","name":"","arguments":""}}`
		payload, err := runEmptyCompletion(t, true, emptyCompletionStream(emptyCompletionResponse, item))
		requireEmptyCompletionFailure(t, payload, err)
	})
}

func TestNativeResponsesIncompleteStream(t *testing.T) {
	incomplete := func(details string) string {
		response := `{"id":"r","status":"incomplete","model":"upstream","output":[],` + details + `"usage":{"input_tokens":3,"output_tokens":0}}`
		return strings.Replace(emptyCompletionStream(response), "response.completed", "response.incomplete", 1)
	}
	t.Run("without a reason it is an empty completion", func(t *testing.T) {
		payload, err := runEmptyCompletion(t, true, incomplete(""))
		requireEmptyCompletionFailure(t, payload, err)
	})
	t.Run("with a reason it is delivered", func(t *testing.T) {
		payload, err := runEmptyCompletion(t, true, incomplete(`"incomplete_details":{"reason":"max_output_tokens"},`))
		if err != nil || !strings.Contains(payload, "response.incomplete") {
			t.Fatalf("incomplete with a reason lost: payload %q err %v", payload, err)
		}
	})
}
