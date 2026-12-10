package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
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

func TestAntigravityThinkingOnlyResendAccumulatesFirstLegUsage(t *testing.T) {
	cfg := &config.Config{Antigravity: config.AntigravityConfig{ResendThinkingOnlyStops: true}}
	_, emitted, streamErr := runThinkingResendStream(t, cfg, []string{
		thinkingOnlyStopFrame("thinking first", "resp-1"),
		answerStopFrame("the final answer", "resp-2"),
	})
	if streamErr != nil {
		t.Fatalf("stream error = %v", streamErr)
	}
	// Leg 1 usageMetadata.totalTokenCount is 15 as reported upstream, leg 2 is
	// 20. Prompt tokens resolve to the latest leg (12), candidates and thoughts
	// are summed (5+8=13, 5+0=5), so the combined total is 12+13+5 = 30.
	total := ojson.GetBytesNoCopy(emitted, "usageMetadata.totalTokenCount").Int()
	if total != 30 {
		t.Fatalf("emitted totalTokenCount = %d, want 30 (latest prompt 12 + summed candidates 13 + thoughts 5): %s", total, emitted)
	}
	candidates := ojson.GetBytesNoCopy(emitted, "usageMetadata.candidatesTokenCount").Int()
	if candidates != 13 {
		t.Fatalf("emitted candidatesTokenCount = %d, want 13 (5+8 summed): %s", candidates, emitted)
	}
	thoughts := ojson.GetBytesNoCopy(emitted, "usageMetadata.thoughtsTokenCount").Int()
	if thoughts != 5 {
		t.Fatalf("emitted thoughtsTokenCount = %d, want 5 (carried from first leg): %s", thoughts, emitted)
	}
}

func TestAntigravityThinkingOnlyResendPayloadRuleOrdering(t *testing.T) {
	cfg := &config.Config{
		Antigravity: config.AntigravityConfig{ResendThinkingOnlyStops: true},
		Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-4-hydrogen", Protocol: "antigravity"}},
				Params: map[string]any{
					"contents.0.parts": []any{map[string]any{"text": "OVERRIDE-TEXT"}},
				},
			}},
		},
	}
	bodies, _, streamErr := runThinkingResendStream(t, cfg, []string{
		thinkingOnlyStopFrame("thinking first", "resp-1"),
		answerStopFrame("the final answer", "resp-2"),
	})
	if streamErr != nil {
		t.Fatalf("stream error = %v", streamErr)
	}
	if len(bodies) != 2 {
		t.Fatalf("upstream requests = %d, want 2 (one resend)", len(bodies))
	}
	if !bytes.Contains(bodies[0], []byte("OVERRIDE-TEXT")) {
		t.Fatalf("first-leg body missing payload override: %s", bodies[0])
	}
	// The fixed override sets contents.0.parts on the final wire payload, so
	// the resend instruction appended before payload rules are applied must
	// not survive as a second part: the override wins exactly once.
	if bytes.Contains(bodies[1], []byte(antigravityThinkingOnlyResendInstruction)) {
		t.Fatalf("resend body must not carry the instruction past the final payload barrier: %s", bodies[1])
	}
	if !bytes.Contains(bodies[1], []byte("OVERRIDE-TEXT")) {
		t.Fatalf("resend body missing payload override: %s", bodies[1])
	}
}

func TestAntigravityThinkingOnlyResendBudgetSurvivesTPURetryReset(t *testing.T) {
	cfg := &config.Config{Antigravity: config.AntigravityConfig{ResendThinkingOnlyStops: true}}
	var idx atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "{}")
			return
		}
		n := idx.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		switch n {
		case 1:
			_, _ = io.WriteString(w, "data: "+thinkingOnlyStopFrame("thinking first", "resp-1")+"\n\n")
		case 2:
			// First resend attempt hits an in-band TPU 503 before any byte is
			// emitted; the same-auth micro-retry resets logical state.
			_, _ = io.WriteString(w, "data: {\"error\":{\"code\":503,\"message\":\"tpu device returned error: prefill_queue_overloaded\",\"status\":\"UNAVAILABLE\",\"details\":[{\"@type\":\"type.googleapis.com/google.rpc.RetryInfo\",\"retryDelay\":\"0s\"}]}}\n\n")
		default:
			_, _ = io.WriteString(w, "data: "+thinkingOnlyStopFrame("thinking again", "resp-3")+"\n\n")
		}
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
	var streamErr error
	for chunk := range res.Chunks {
		if chunk.Err != nil {
			streamErr = chunk.Err
			continue
		}
		buf.Write(chunk.Payload)
	}
	if streamErr != nil {
		t.Fatalf("stream error = %v", streamErr)
	}
	// Leg 1 + resend(503) + TPU retry must be the last upstream calls: the
	// retry reset must not re-enable a second thinking-only resend.
	if got := idx.Load(); got != 3 {
		t.Fatalf("upstream requests = %d, want 3 (leg1 + resend 503 + TPU retry, no second resend)", got)
	}
	if !bytes.Contains(buf.Bytes(), []byte("thinking again")) {
		t.Fatalf("second thinking-only terminal should be forwarded after budget exhaustion: %s", buf.Bytes())
	}
	// The reset clears prior-leg usage, so only the final leg's own usage
	// (totalTokenCount 15) may be reported; the first leg must not leak in
	// or be double counted.
	total := ojson.GetBytesNoCopy(buf.Bytes(), "usageMetadata.totalTokenCount").Int()
	if total != 15 {
		t.Fatalf("emitted totalTokenCount = %d, want 15 (final leg only after reset): %s", total, buf.Bytes())
	}
}

func TestAntigravityThinkingOnlyResendSkippedAfterContinuation(t *testing.T) {
	cfg := &config.Config{Antigravity: config.AntigravityConfig{ResendThinkingOnlyStops: true}}
	var idx atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "{}")
			return
		}
		n := idx.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		switch n {
		case 1:
			// Leg 1 ends with a thinking-only CONTINUATION, not STOP, so no
			// resend is armed; leg 2 carries the continuation context.
			_, _ = io.WriteString(w, "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"thought\":true,\"text\":\"still thinking\"}]},\"finishReason\":\"CONTINUATION\",\"continuationToken\":\"tok-leg-2\"}],\"usageMetadata\":{\"promptTokenCount\":10,\"candidatesTokenCount\":5,\"thoughtsTokenCount\":5,\"totalTokenCount\":15},\"modelVersion\":\"gemini-4-hydrogen\",\"responseId\":\"resp-1\"}}\n\n")
		default:
			// Leg 2 ends thinking-only STOP. The resend is leg-1-only, so this
			// terminal must be forwarded without a third upstream call.
			_, _ = io.WriteString(w, "data: "+thinkingOnlyStopFrame("thinking leg two", "resp-2")+"\n\n")
		}
	}))
	defer server.Close()

	exec := NewAntigravityExecutor(cfg)
	auth := newThinkingResendAuth(t.Name(), server.URL)
	// OpenAI response format drives the executor-managed continuation legs
	// (native Gemini passthrough forwards CONTINUATION to the client instead).
	res, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-4-hydrogen",
		Payload: []byte(`{"model":"gemini-4-hydrogen","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAI,
		ResponseFormat: sdktranslator.FormatOpenAI,
		Stream:         true,
	})
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}
	var buf bytes.Buffer
	var streamErr error
	for chunk := range res.Chunks {
		if chunk.Err != nil {
			streamErr = chunk.Err
			continue
		}
		buf.Write(chunk.Payload)
	}
	if streamErr != nil {
		t.Fatalf("stream error = %v", streamErr)
	}
	if got := idx.Load(); got != 2 {
		t.Fatalf("upstream requests = %d, want 2 (leg1 + continuation leg, no resend after continuation)", got)
	}
	if bytes.Contains(buf.Bytes(), []byte(antigravityThinkingOnlyResendInstruction)) {
		t.Fatalf("resend instruction must not appear after continuation: %s", buf.Bytes())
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
