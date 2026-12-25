package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMT_AutoContinuation_Basic(t *testing.T) {
	var calls [][]byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		calls = append(calls, b)
		w.Header().Set("Content-Type", "application/json")
		msgID := "msg_turn" + string(rune('0'+len(calls)))
		w.Write([]byte(`{"id":"` + msgID + `","type":"message","model":"claude-opus-4-6","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	defer server.Close()

	transport := rtFunc(func(req *http.Request) (*http.Response, error) {
		// forward to test server
		b, _ := io.ReadAll(req.Body)
		calls = append(calls, b)
		resp, err := http.Post(server.URL+req.URL.Path, "application/json", nil)
		_ = resp
		_ = err
		// Instead, build response directly
		msgID := "msg_turn" + string(rune('0'+len(calls)))
		body := `{"id":"` + msgID + `","type":"message","model":"claude-opus-4-6","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
	_ = transport

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rtFunc(func(req *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(req.Body)
		calls = append(calls, b)
		msgID := "msg_turn" + string(rune('0'+len(calls)))
		body := `{"id":"` + msgID + `","type":"message","model":"claude-opus-4-6","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})))

	b := true
	cfg := &config.Config{}
	cfg.Claude.MessageThreadContinuation = &b
	executor := NewClaudeExecutor(cfg)
	auth := &cliproxyauth.Auth{Attributes: map[string]string{
		"api_key":  "sk-ant-oat-test",
		"base_url": "https://api.anthropic.com",
	}, Metadata: map[string]any{"account_uuid": "11111111-2222-4333-8444-555555555555"}}

	payload1 := []byte(`{"model":"claude-opus-4-6","system":[{"type":"text","text":"sys"}],"tools":[{"name":"Read","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"}]}`)
	_, err := executor.Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-4-6", Payload: payload1}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if err != nil {
		t.Fatal(err)
	}

	payload2 := []byte(`{"model":"claude-opus-4-6","system":[{"type":"text","text":"sys"}],"tools":[{"name":"Read","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"text","text":"ok"}]},{"role":"user","content":"next"}]}`)
	_, err = executor.Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-4-6", Payload: payload2}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if err != nil {
		t.Fatal(err)
	}

	if len(calls) != 2 {
		t.Fatalf("expected 2 calls, got %d", len(calls))
	}
	body2 := calls[1]
	t.Logf("turn2 body: %s", body2)
	if ojson.GetBytes(body2, "system").Exists() {
		t.Errorf("system should be absent")
	}
	if ojson.GetBytes(body2, "tools").Exists() {
		t.Errorf("tools should be absent")
	}
	th := ojson.GetBytes(body2, "thread")
	if !th.IsObject() || th.Get("type").String() != "continue" {
		t.Errorf("thread should be continue, got %s", th.Raw)
	}
	if ojson.GetBytes(body2, "thread.previous_message_id").String() == "" {
		t.Errorf("previous_message_id missing")
	}
	msgs := ojson.GetBytes(body2, "messages").Array()
	if len(msgs) != 1 {
		t.Errorf("expected 1 delta message, got %d", len(msgs))
	}
	if ojson.GetBytes(body2, "diagnostics.previous_message_id").String() == "" {
		t.Errorf("diagnostics.previous_message_id missing")
	}
}

func TestMT_StreamContinuation(t *testing.T) {
	var calls [][]byte
	msgCounter := 0
	transport := rtFunc(func(req *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(req.Body)
		calls = append(calls, b)
		msgCounter++
		msgID := "msg_stream" + string(rune('0'+msgCounter))
		// SSE response
		sse := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"" + msgID + "\",\"role\":\"assistant\",\"content\":[],\"model\":\"claude-opus-4-6\"}}\n\n" +
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n" +
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(sse)),
			Request:    req,
		}, nil
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))

	b := true
	cfg := &config.Config{}
	cfg.Claude.MessageThreadContinuation = &b
	executor := NewClaudeExecutor(cfg)
	auth := &cliproxyauth.Auth{Attributes: map[string]string{
		"api_key":  "sk-ant-oat-test",
		"base_url": "https://api.anthropic.com",
	}, Metadata: map[string]any{"account_uuid": "11111111-2222-4333-8444-555555555555"}}

	payload1 := []byte(`{"model":"claude-opus-4-6","system":[{"type":"text","text":"sys"}],"tools":[{"name":"Read","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"}],"stream":true}`)
	res1, err := executor.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-4-6", Payload: payload1}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if err != nil {
		t.Fatal(err)
	}
	if res1 != nil && res1.Chunks != nil {
		for range res1.Chunks {
		}
	}

	payload2 := []byte(`{"model":"claude-opus-4-6","system":[{"type":"text","text":"sys"}],"tools":[{"name":"Read","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"text","text":"ok"}]},{"role":"user","content":"next"}],"stream":true}`)
	res2, err := executor.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-4-6", Payload: payload2}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if err != nil {
		t.Fatal(err)
	}
	if res2 != nil && res2.Chunks != nil {
		for range res2.Chunks {
		}
	}

	if len(calls) != 2 {
		t.Fatalf("expected 2 calls, got %d", len(calls))
	}
	body2 := calls[1]
	if ojson.GetBytes(body2, "system").Exists() {
		t.Errorf("system should be absent")
	}
	if ojson.GetBytes(body2, "tools").Exists() {
		t.Errorf("tools should be absent")
	}
	th := ojson.GetBytes(body2, "thread")
	if !th.IsObject() || th.Get("type").String() != "continue" {
		t.Errorf("thread should be continue, got %s", th.Raw)
	}
}

func TestMT_RejectionResend(t *testing.T) {
	var calls [][]byte
	msgCounter := 0
	transport := rtFunc(func(req *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(req.Body)
		calls = append(calls, b)
		msgCounter++
		if msgCounter == 2 {
			// First continuation rejected with 400
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"invalid_request_error","message":"thread is no longer usable","details":{"error_code":"thread_expired"}}}`)),
				Request:    req,
			}, nil
		}
		msgID := "msg_" + string(rune('0'+msgCounter))
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"` + msgID + `","type":"message","model":"claude-opus-4-6","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
			Request:    req,
		}, nil
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))

	b := true
	cfg := &config.Config{}
	cfg.Claude.MessageThreadContinuation = &b
	executor := NewClaudeExecutor(cfg)
	auth := &cliproxyauth.Auth{Attributes: map[string]string{
		"api_key":  "sk-ant-oat-test",
		"base_url": "https://api.anthropic.com",
	}, Metadata: map[string]any{"account_uuid": "11111111-2222-4333-8444-555555555555"}}

	payload1 := []byte(`{"model":"claude-opus-4-6","system":[{"type":"text","text":"sys"}],"tools":[{"name":"Read","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"}]}`)
	if _, err := executor.Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-4-6", Payload: payload1}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude}); err != nil {
		t.Fatal(err)
	}

	payload2 := []byte(`{"model":"claude-opus-4-6","system":[{"type":"text","text":"sys"}],"tools":[{"name":"Read","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"text","text":"ok"}]},{"role":"user","content":"next"}]}`)
	// The continuation is rejected (400); proxy should resend full request once and succeed.
	if _, err := executor.Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-4-6", Payload: payload2}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude}); err != nil {
		t.Fatal(err)
	}

	// Expect 3 upstream calls: turn1, rejected continuation, full resend.
	if len(calls) != 3 {
		t.Fatalf("expected 3 calls, got %d", len(calls))
	}
	// The third call (resend) should be a full request (system + tools present).
	if !ojson.GetBytes(calls[2], "system").Exists() {
		t.Errorf("resend should include system")
	}
	if !ojson.GetBytes(calls[2], "tools").Exists() {
		t.Errorf("resend should include tools")
	}
}

func TestMT_RejectionClassification(t *testing.T) {
	continued := claudeMessageThreadTurnState{applied: true, continued: true, identity: "a"}
	created := claudeMessageThreadTurnState{applied: true, identity: "a"}
	for name, tc := range map[string]struct {
		state  claudeMessageThreadTurnState
		status int
		body   string
		want   bool
	}{
		"expired thread":         {continued, 404, `{"error":{"type":"not_found_error","details":{"error_code":"thread_not_found"}}}`, true},
		"missing model":          {continued, 404, `{"error":{"type":"not_found_error","message":"model: nope"}}`, false},
		"needs tools":            {continued, 400, `{"error":{"type":"invalid_request_error","message":"tool_choice requires tools"}}`, true},
		"unrelated bad request":  {continued, 400, `{"error":{"type":"invalid_request_error","message":"max_tokens: too large"}}`, false},
		"rate limit":             {continued, 429, `{"error":{"type":"rate_limit_error","details":{"error_code":"thread_x"}}}`, false},
		"thread field refused":   {created, 400, `{"error":{"type":"invalid_request_error","message":"thread: Extra inputs are not permitted"}}`, true},
		"create, other bad body": {created, 400, `{"error":{"type":"invalid_request_error","message":"tools.0: invalid"}}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			e := NewClaudeExecutor(&config.Config{})
			resp := &http.Response{StatusCode: tc.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tc.body))}
			if got := e.claudeMessageThreadRejected(resp, tc.state); got != tc.want {
				t.Fatalf("rejected = %v, want %v", got, tc.want)
			}
			if left, errRead := io.ReadAll(resp.Body); errRead != nil || string(left) != tc.body {
				t.Fatalf("body after classification = %q, %v", left, errRead)
			}
			if got, want := e.messageThreadStore().isDisabled("a"), tc.want && !tc.state.continued; got != want {
				t.Fatalf("threads disabled = %v, want %v", got, want)
			}
		})
	}
}

func TestMT_FingerprintsIgnorePerRequestMarkers(t *testing.T) {
	first := ojson.NewDoc([]byte(`{"system":[{"type":"text","text":"x-anthropic-billing-header: cch=11111;"},{"type":"text","text":"sys"}],"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]}]}`))
	second := ojson.NewDoc([]byte(`{"system":[{"type":"text","text":"x-anthropic-billing-header: cch=22222; cc_prev_req=req_1;"},{"type":"text","text":"sys"}],"messages":[{"role":"user","content":"hi"}]}`))
	if claudeFixedFingerprint(first) != claudeFixedFingerprint(second) {
		t.Fatal("billing block changed the fixed fingerprint")
	}
	if claudeMessageHashes(first)[0] != claudeMessageHashes(second)[0] {
		t.Fatal("cache marker changed the message fingerprint")
	}
	edited := ojson.NewDoc([]byte(`{"system":[{"type":"text","text":"other"}],"messages":[{"role":"user","content":"bye"}]}`))
	if claudeFixedFingerprint(first) == claudeFixedFingerprint(edited) || claudeMessageHashes(first)[0] == claudeMessageHashes(edited)[0] {
		t.Fatal("an edited conversation kept its fingerprint")
	}
}

func TestMT_EffortChangeStartsNewThread(t *testing.T) {
	low := ojson.NewDoc([]byte(`{"model":"m","output_config":{"effort":"low"},"messages":[{"role":"system","content":"","output_config":{"effort":"low"}}]}`))
	high := ojson.NewDoc([]byte(`{"model":"m","output_config":{"effort":"high"},"messages":[{"role":"system","content":"","output_config":{"effort":"high"}}]}`))
	if claudeFixedFingerprint(low) == claudeFixedFingerprint(high) {
		t.Fatal("a request-level effort change kept the fixed fingerprint")
	}
	if claudeMessageHashes(low)[0] == claudeMessageHashes(high)[0] {
		t.Fatal("a message-level effort change kept the message fingerprint")
	}
}

func TestMT_StorePrunesExpiredAnchors(t *testing.T) {
	now := time.Date(2030, 1, 2, 3, 4, 0, 0, time.UTC)
	store := newClaudeMessageThreadStore()
	store.set(claudeMessageThreadAnchor{identity: "a", session: "old", completedAt: now})
	if _, ok := store.get("b", "old", now); ok {
		t.Fatal("anchor leaked to another credential")
	}
	later := now.Add(claudeMessageThreadAnchorTTL + time.Second)
	store.set(claudeMessageThreadAnchor{identity: "a", session: "new", completedAt: later})
	if len(store.entries) != 1 {
		t.Fatalf("stored anchors = %d, want the expired one pruned", len(store.entries))
	}
}
