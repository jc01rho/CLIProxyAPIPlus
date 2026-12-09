package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func thinkingOnlyStopFrame(text, id string) string {
	return `{"response":{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"` + text + `"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"thoughtsTokenCount":5,"totalTokenCount":15},"modelVersion":"gemini-4-hydrogen","responseId":"` + id + `"}}`
}

func answerStopFrame(text, id string) string {
	return `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"` + text + `"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":8,"totalTokenCount":20},"modelVersion":"gemini-4-hydrogen","responseId":"` + id + `"}}`
}

func newThinkingResendAuth(id, baseURL string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID:       id,
		Provider: "antigravity",
		Metadata: map[string]any{
			"access_token": "token-123",
			"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
			"project_id":   "project-1",
		},
		Attributes: map[string]string{"base_url": baseURL},
	}
}

func runThinkingResendStream(t *testing.T, cfg *config.Config, frames []string) (requestBodies [][]byte, emitted []byte, streamErr error) {
	t.Helper()
	var mu sync.Mutex
	var idx int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		requestBodies = append(requestBodies, bytes.Clone(body))
		frame := frames[len(frames)-1]
		if idx < len(frames) {
			frame = frames[idx]
		}
		idx++
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: "+frame+"\n\n")
	}))
	defer server.Close()

	exec := NewAntigravityExecutor(cfg)
	auth := newThinkingResendAuth(t.Name(), server.URL)
	res, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-4-hydrogen",
		Payload: issue7513RequestPayload(sdktranslator.FormatGemini, "gemini-4-hydrogen", true),
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatGemini,
		ResponseFormat: sdktranslator.FormatGemini,
		Stream:         true,
	})
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}
	var buf bytes.Buffer
	for chunk := range res.Chunks {
		if chunk.Err != nil {
			streamErr = chunk.Err
			continue
		}
		buf.Write(chunk.Payload)
	}
	return requestBodies, buf.Bytes(), streamErr
}

func TestAntigravityThinkingOnlyResendDisabledForwards(t *testing.T) {
	cfg := &config.Config{}
	bodies, emitted, streamErr := runThinkingResendStream(t, cfg, []string{thinkingOnlyStopFrame("thinking once", "resp-1")})
	if streamErr != nil {
		t.Fatalf("stream error = %v", streamErr)
	}
	if len(bodies) != 1 {
		t.Fatalf("upstream requests = %d, want 1 when resend disabled", len(bodies))
	}
	if !bytes.Contains(emitted, []byte("thinking once")) {
		t.Fatalf("disabled path should forward the thinking-only terminal: %s", emitted)
	}
}

func TestAntigravityThinkingOnlyResendOnceThenAnswers(t *testing.T) {
	cfg := &config.Config{Antigravity: config.AntigravityConfig{ResendThinkingOnlyStops: true}}
	bodies, emitted, streamErr := runThinkingResendStream(t, cfg, []string{
		thinkingOnlyStopFrame("thinking first", "resp-1"),
		answerStopFrame("the final answer", "resp-2"),
	})
	if streamErr != nil {
		t.Fatalf("stream error = %v", streamErr)
	}
	if len(bodies) != 2 {
		t.Fatalf("upstream requests = %d, want 2 (one resend)", len(bodies))
	}
	if !bytes.Contains(bodies[1], []byte(antigravityThinkingOnlyResendInstruction)) {
		t.Fatalf("resend body missing answer instruction: %s", bodies[1])
	}
	if !bytes.Contains(emitted, []byte("the final answer")) {
		t.Fatalf("final answer not streamed: %s", emitted)
	}
}

func TestAntigravityThinkingOnlyResendStopsAfterOne(t *testing.T) {
	cfg := &config.Config{Antigravity: config.AntigravityConfig{ResendThinkingOnlyStops: true}}
	bodies, _, streamErr := runThinkingResendStream(t, cfg, []string{
		thinkingOnlyStopFrame("thinking first", "resp-1"),
		thinkingOnlyStopFrame("thinking second", "resp-2"),
	})
	if streamErr != nil {
		t.Fatalf("stream error = %v", streamErr)
	}
	if len(bodies) != 2 {
		t.Fatalf("upstream requests = %d, want exactly 2 (resend budget is one)", len(bodies))
	}
	if !bytes.Contains(bodies[1], []byte(antigravityThinkingOnlyResendInstruction)) {
		t.Fatalf("resend body missing answer instruction: %s", bodies[1])
	}
}
