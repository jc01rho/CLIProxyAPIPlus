package executor

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type refusalTestServer struct {
	mu            sync.Mutex
	requests      []string
	refuseModels  map[string]string // model -> category
	successModel  string
	streamSuccess bool
}

func (s *refusalTestServer) record(model string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, model)
}

func (s *refusalTestServer) count() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.requests...)
}

func refusalJSON(model, category string) string {
	return `{"model":"` + model + `","id":"msg_ref","type":"message","role":"assistant","content":[],"stop_reason":"refusal","stop_sequence":null,"stop_details":{"type":"refusal","category":"` + category + `","explanation":"blocked"},"usage":{"input_tokens":100,"output_tokens":0}}`
}

func successJSON(model string) string {
	return `{"model":"` + model + `","id":"msg_ok","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":100,"output_tokens":5}}`
}

func refusalSSE(model, category string) string {
	return "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_ref\",\"type\":\"message\",\"model\":\"" + model + "\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":100,\"output_tokens\":0}}}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"refusal\",\"stop_details\":{\"type\":\"refusal\",\"category\":\"" + category + "\",\"explanation\":\"blocked\"}},\"usage\":{\"output_tokens\":0}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
}

func successSSE(model string) string {
	return "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_ok\",\"type\":\"message\",\"model\":\"" + model + "\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":100,\"output_tokens\":0}}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n" +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
}

func makeRefusalServer(t *testing.T, s *refusalTestServer) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		model := ojson.GetBytes(body, "model").String()
		s.record(model)
		if cat, ok := s.refuseModels[model]; ok {
			if s.streamSuccess {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(refusalSSE(model, cat)))
			} else {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(refusalJSON(model, cat)))
			}
			return
		}
		if s.streamSuccess {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(successSSE(model)))
		} else {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(successJSON(model)))
		}
	}))
}

func refusalClientConfig() *config.Config {
	return &config.Config{Claude: config.ClaudeConfig{RefusalFallbackMode: "client"}}
}

func oauthClaudeAuth(baseURL string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID:         "refusal-oauth",
		Attributes: map[string]string{"api_key": "sk-ant-oat-test", "base_url": baseURL},
		Metadata:   map[string]any{"account_uuid": "11111111-2222-4333-8444-555555555555"},
	}
}

func TestClaudeRefusalFallbackNonStreamRetriesToTarget(t *testing.T) {
	s := &refusalTestServer{refuseModels: map[string]string{"claude-opus-5-5": "bio"}}
	server := makeRefusalServer(t, s)
	defer server.Close()

	payload := []byte(`{"model":"claude-opus-5-5","stream":false,"max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`)
	resp, errExecute := NewClaudeExecutor(refusalClientConfig()).Execute(context.Background(), oauthClaudeAuth(server.URL), cliproxyexecutor.Request{
		Model: "claude-opus-5-5", Payload: payload,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: payload})
	if errExecute != nil {
		t.Fatalf("execute error: %v", errExecute)
	}
	if got := ojson.GetBytes(resp.Payload, "content.0.text").String(); got != "ok" {
		t.Fatalf("response text = %q, payload=%s", got, resp.Payload)
	}
	want := []string{"claude-opus-5-5", "claude-opus-4-8"}
	if got := s.count(); !equalStrings(got, want) {
		t.Fatalf("requests = %v, want %v", got, want)
	}
}

func TestClaudeRefusalFallbackNonStreamCategories(t *testing.T) {
	cases := []struct {
		source   string
		category string
		first    string
	}{
		{"claude-opus-5-6", "bio", "claude-opus-5"},
		{"claude-opus-5-6", "cyber", "claude-opus-4-8"},
		{"claude-opus-5-6", "cryptanalysis", "claude-opus-5-5"},
		{"claude-opus-5-6", "frontier_llm", "claude-opus-5-5"},
		{"claude-fable-5-2", "bio", "claude-opus-5"},
		{"claude-sonnet-5-6", "bio", "claude-sonnet-5-5"},
	}
	for _, tc := range cases {
		t.Run(tc.source+"-"+tc.category, func(t *testing.T) {
			s := &refusalTestServer{refuseModels: map[string]string{tc.source: tc.category}}
			server := makeRefusalServer(t, s)
			defer server.Close()
			payload := []byte(`{"model":"` + tc.source + `","stream":false,"max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`)
			_, errExecute := NewClaudeExecutor(refusalClientConfig()).Execute(context.Background(), oauthClaudeAuth(server.URL), cliproxyexecutor.Request{
				Model: tc.source, Payload: payload,
			}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: payload})
			if errExecute != nil {
				t.Fatalf("execute error: %v", errExecute)
			}
			reqs := s.count()
			if len(reqs) != 2 || reqs[1] != tc.first {
				t.Fatalf("requests = %v, want second target %q", reqs, tc.first)
			}
		})
	}
}

func TestClaudeRefusalFallbackNonStreamExhaustedTargets(t *testing.T) {
	s := &refusalTestServer{refuseModels: map[string]string{
		"claude-opus-5-5": "cryptanalysis",
		"claude-opus-5":   "cryptanalysis",
	}}
	server := makeRefusalServer(t, s)
	defer server.Close()
	payload := []byte(`{"model":"claude-opus-5-5","stream":false,"max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`)
	_, errExecute := NewClaudeExecutor(refusalClientConfig()).Execute(context.Background(), oauthClaudeAuth(server.URL), cliproxyexecutor.Request{
		Model: "claude-opus-5-5", Payload: payload,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: payload})
	if errExecute == nil {
		t.Fatal("expected error after exhausted targets")
	}
	var statusCoder interface{ StatusCode() int }
	if !errors.As(errExecute, &statusCoder) || statusCoder.StatusCode() != http.StatusBadRequest {
		t.Fatalf("expected HTTP 400, got %v", errExecute)
	}
	reqs := s.count()
	if len(reqs) != 2 {
		t.Fatalf("requests = %v, want source + one target (cryptanalysis route has single target)", reqs)
	}
}

func TestClaudeRefusalFallbackOffModeNoRetry(t *testing.T) {
	s := &refusalTestServer{refuseModels: map[string]string{"claude-opus-5-5": "bio"}}
	server := makeRefusalServer(t, s)
	defer server.Close()
	payload := []byte(`{"model":"claude-opus-5-5","stream":false,"max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`)
	cfg := &config.Config{Claude: config.ClaudeConfig{RefusalFallbackMode: "off"}}
	_, errExecute := NewClaudeExecutor(cfg).Execute(context.Background(), oauthClaudeAuth(server.URL), cliproxyexecutor.Request{
		Model: "claude-opus-5-5", Payload: payload,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: payload})
	if errExecute == nil {
		t.Fatal("expected refusal error in off mode")
	}
	if reqs := s.count(); len(reqs) != 1 {
		t.Fatalf("off mode must not retry, requests = %v", reqs)
	}
}

func TestClaudeRefusalFallbackServerModeNoClientRetry(t *testing.T) {
	s := &refusalTestServer{refuseModels: map[string]string{"claude-opus-5-5": "bio"}}
	server := makeRefusalServer(t, s)
	defer server.Close()
	payload := []byte(`{"model":"claude-opus-5-5","stream":false,"max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`)
	cfg := &config.Config{Claude: config.ClaudeConfig{ServerSideFallback: true}}
	_, errExecute := NewClaudeExecutor(cfg).Execute(context.Background(), oauthClaudeAuth(server.URL), cliproxyexecutor.Request{
		Model: "claude-opus-5-5", Payload: payload,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: payload})
	if errExecute == nil {
		t.Fatal("expected refusal error in server mode")
	}
	if reqs := s.count(); len(reqs) != 1 {
		t.Fatalf("server mode must not client-retry, requests = %v", reqs)
	}
}

func TestClaudeRefusalFallbackStreamRetriesToTarget(t *testing.T) {
	s := &refusalTestServer{refuseModels: map[string]string{"claude-opus-5-5": "bio"}, streamSuccess: true}
	server := makeRefusalServer(t, s)
	defer server.Close()
	payload := []byte(`{"model":"claude-opus-5-5","stream":true,"max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`)
	resp, errExecute := NewClaudeExecutor(refusalClientConfig()).Execute(context.Background(), oauthClaudeAuth(server.URL), cliproxyexecutor.Request{
		Model: "claude-opus-5-5", Payload: payload,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, OriginalRequest: payload})
	if errExecute != nil {
		t.Fatalf("execute error: %v", errExecute)
	}
	if ojson.GetBytes(resp.Payload, "choices.0.message.content").String() != "ok" {
		t.Fatalf("retry stream should contain ok text, payload=%s", resp.Payload)
	}
	want := []string{"claude-opus-5-5", "claude-opus-4-8"}
	if got := s.count(); !equalStrings(got, want) {
		t.Fatalf("requests = %v, want %v", got, want)
	}
}

func TestClaudeRefusalFallbackStreamOffModeNoRetry(t *testing.T) {
	s := &refusalTestServer{refuseModels: map[string]string{"claude-opus-5-5": "bio"}, streamSuccess: true}
	server := makeRefusalServer(t, s)
	defer server.Close()
	payload := []byte(`{"model":"claude-opus-5-5","stream":true,"max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`)
	cfg := &config.Config{Claude: config.ClaudeConfig{RefusalFallbackMode: "off"}}
	_, errExecute := NewClaudeExecutor(cfg).Execute(context.Background(), oauthClaudeAuth(server.URL), cliproxyexecutor.Request{
		Model: "claude-opus-5-5", Payload: payload,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, OriginalRequest: payload})
	if errExecute == nil {
		t.Fatal("expected refusal error in off mode stream")
	}
	if reqs := s.count(); len(reqs) != 1 {
		t.Fatalf("off mode stream must not retry, requests = %v", reqs)
	}
}

func TestClaudeRefusalFallbackRedactsCreditToken(t *testing.T) {
	s := &refusalTestServer{refuseModels: map[string]string{"claude-opus-5-5": "cryptanalysis", "claude-opus-5": "cryptanalysis"}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		model := ojson.GetBytes(body, "model").String()
		s.record(model)
		w.Header().Set("Content-Type", "application/json")
		if model == "claude-opus-5-5" {
			_, _ = w.Write([]byte(`{"model":"` + model + `","id":"msg_ref","type":"message","role":"assistant","content":[],"stop_reason":"refusal","stop_sequence":null,"stop_details":{"type":"refusal","category":"cryptanalysis","fallback_credit_token":"SECRET-TOKEN","explanation":"blocked"},"usage":{"input_tokens":100,"output_tokens":0}}`))
			return
		}
		_, _ = w.Write([]byte(refusalJSON(model, "cryptanalysis")))
	}))
	defer server.Close()
	payload := []byte(`{"model":"claude-opus-5-5","stream":false,"max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`)
	cfg := &config.Config{Claude: config.ClaudeConfig{RefusalFallbackMode: "off"}}
	_, errExecute := NewClaudeExecutor(cfg).Execute(context.Background(), oauthClaudeAuth(server.URL), cliproxyexecutor.Request{
		Model: "claude-opus-5-5", Payload: payload,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: payload})
	if errExecute == nil {
		t.Fatal("expected refusal error")
	}
	if strings.Contains(errExecute.Error(), "SECRET-TOKEN") {
		t.Fatalf("credit token leaked in error: %v", errExecute)
	}
	var payloadErr interface{ ResponseBody() []byte }
	if errors.As(errExecute, &payloadErr) && bytes.Contains(payloadErr.ResponseBody(), []byte("SECRET-TOKEN")) {
		t.Fatalf("credit token leaked in response body")
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
