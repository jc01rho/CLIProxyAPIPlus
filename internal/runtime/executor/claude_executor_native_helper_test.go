package executor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

var uuidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

const (
	claudeNativeHelperSessionID = "11111111-2222-4333-8444-555555555555"
	claudeNativeHelperUserID    = `{"device_id":"ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff","account_uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","session_id":"11111111-2222-4333-8444-555555555555"}`
	claudeNativeHelperCoreBetas = "oauth-2025-04-20,interleaved-thinking-2025-05-14,redact-thinking-2026-02-12,thinking-token-count-2026-05-13,context-management-2025-06-27,prompt-caching-scope-2026-01-05"
)

func claudeNativeHelperHeaders(betas, compression string) http.Header {
	headers := http.Header{
		"Accept":            {"application/json"},
		"Accept-Encoding":   {compression},
		"Content-Type":      {"application/json"},
		"User-Agent":        {"claude-cli/2.1.280 (external, cli)"},
		"X-App":             {"cli"},
		"Anthropic-Beta":    {betas},
		"Anthropic-Version": {"2023-06-01"},
		"Anthropic-Dangerous-Direct-Browser-Access": {"true"},
		"X-Claude-Code-Session-Id":                  {claudeNativeHelperSessionID},
		"X-Client-Request-Id":                       {"66666666-7777-4888-8999-aaaaaaaaaaaa"},
		"X-Stainless-Lang":                          {"js"},
		"X-Stainless-Runtime":                       {"node"},
		"X-Stainless-Package-Version":               {"0.94.0"},
		"X-Stainless-Runtime-Version":               {"v26.12.1"},
		"X-Stainless-OS":                            {"MacOS"},
		"X-Stainless-Arch":                          {"arm64"},
		"X-Stainless-Retry-Count":                   {"0"},
		"X-Stainless-Timeout":                       {"600"},
	}
	canonical := make(http.Header, len(headers))
	for name, values := range headers {
		for _, value := range values {
			canonical.Add(name, value)
		}
	}
	return canonical
}

func claudeNativeHelperOAuthAuth(baseURL string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID: "native-helper-oauth",
		Attributes: map[string]string{
			"api_key":  "sk-ant-oat-native-helper",
			"base_url": baseURL,
		},
		Metadata: claudeOAuthTestMetadata(),
	}
}

func TestApplyClaudeHeadersPreservesCallerAsyncWithoutFingerprintOptIn(t *testing.T) {
	for _, test := range []struct {
		name      string
		confirmed bool
		profile   bool
		wantAsync string
	}{
		{name: "confirmed native", confirmed: true, wantAsync: "async"},
		{name: "unconfirmed caller default", wantAsync: "async"},
		{name: "unconfirmed caller profile", profile: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			request, errRequest := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages?beta=true", nil)
			if errRequest != nil {
				t.Fatal(errRequest)
			}
			incoming := http.Header{"X-Stainless-Async": {"async"}}
			auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "test-api-key"}}
			if test.profile {
				auth.Attributes["fingerprint_profile"] = "claude-code-cli"
			}
			if errHeaders := applyClaudeHeaders(
				request,
				auth,
				"test-api-key",
				true,
				nil,
				[]byte(`{"model":"claude-haiku-4-5-20251001"}`),
				&config.Config{},
				incoming,
				test.confirmed,
				claudeNativeHelperSessionID,
			); errHeaders != nil {
				t.Fatalf("applyClaudeHeaders() error = %v", errHeaders)
			}
			if got := request.Header.Get("X-Stainless-Async"); got != test.wantAsync {
				t.Fatalf("X-Stainless-Async = %q, want %q", got, test.wantAsync)
			}
		})
	}
}

func TestClaudeExecutorMinimalNativeHelperCloaksMarkerlessWire(t *testing.T) {
	var upstreamBody []byte
	var upstreamHeaders http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamBody, _ = io.ReadAll(r.Body)
		upstreamHeaders = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-haiku-4-5-20251001","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	defer server.Close()

	payload := []byte(`{"model":"claude-haiku-4-5-20251001","max_tokens":1,"messages":[{"role":"user","content":"helper probe"}],"metadata":{"user_id":"` + strings.ReplaceAll(claudeNativeHelperUserID, `"`, `\"`) + `"}}`)
	headers := claudeNativeHelperHeaders(claudeNativeHelperCoreBetas, "gzip, deflate, br, zstd")
	executor := NewClaudeExecutor(&config.Config{})
	_, errExecute := executor.Execute(context.Background(), claudeNativeHelperOAuthAuth(server.URL), cliproxyexecutor.Request{
		Model:   "claude-haiku-4-5-20251001",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatClaude,
		OriginalRequest: payload,
		Headers:         headers,
	})
	if errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}

	for _, path := range []string{"context_management", "output_config"} {
		if got := ojson.GetBytes(upstreamBody, path); got.Exists() {
			t.Fatalf("helper body unexpectedly contains %s=%s: %s", path, got.Raw, upstreamBody)
		}
	}
	if got := ojson.GetBytes(upstreamBody, "system.#").Int(); got != 2 {
		t.Fatalf("system block count = %d, want masqueraded 2: %s", got, upstreamBody)
	}
	// Independent SHA-256 vector: "helper probe" samples "ep0" at indices 4, 7, 20.
	if got := ojson.GetBytes(upstreamBody, "system.0.text").String(); !strings.HasPrefix(got, "x-anthropic-billing-header: cc_version=2.1.358.30b; cc_entrypoint=cli; cch=") || strings.Contains(got, "cch=00000") {
		t.Fatalf("billing header not re-signed at current baseline: %q", got)
	}
	if got := ojson.GetBytes(upstreamBody, "system.1.text").String(); got != "You are Claude Code, Anthropic's official CLI for Claude." {
		t.Fatalf("system.1.text = %q, want Claude Code identity", got)
	}
	if !ojson.GetBytes(upstreamBody, "system.1.cache_control").Exists() {
		t.Fatalf("identity system block missing cache_control: %s", upstreamBody)
	}
	if !bytes.Contains(upstreamBody, []byte("# currentDate")) {
		t.Fatalf("helper body missing currentDate system-reminder: %s", upstreamBody)
	}
	if !ojson.GetBytes(upstreamBody, "metadata.user_id").Exists() {
		t.Fatalf("helper body missing metadata.user_id: %s", upstreamBody)
	}
	if !bytes.Contains(upstreamBody, []byte(`"text":"helper probe"`)) {
		t.Fatalf("helper probe text not preserved in messages: %s", upstreamBody)
	}
	if got := ojson.GetBytes(upstreamBody, "model").String(); got != "claude-haiku-4-5-20251001" {
		t.Fatalf("model = %q, want preserved haiku helper model", got)
	}
	if got := ojson.GetBytes(upstreamBody, "max_tokens").Int(); got != 1 {
		t.Fatalf("max_tokens = %d, want preserved 1", got)
	}
	assertClaudeNativeHelperHeaders(t, upstreamHeaders, headers, "application/json", "gzip, deflate, br, zstd")
}

func TestClaudeExecutorStructuredNativeHelperPreservesStreamProfile(t *testing.T) {
	var upstreamBody []byte
	var upstreamHeaders http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamBody, _ = io.ReadAll(r.Body)
		upstreamHeaders = r.Header.Clone()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-haiku-4-5-20251001\",\"content\":[],\"stop_reason\":null,\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer server.Close()

	betas := claudeNativeHelperCoreBetas + ",structured-outputs-2025-12-15"
	payload := []byte(`{"model":"claude-haiku-4-5-20251001","messages":[{"role":"user","content":[{"type":"text","text":"helper probe"}]}],"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.258; cc_entrypoint=cli; cch=00000;"},{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude."},{"type":"text","text":"Return a short title."}],"tools":[],"metadata":{"user_id":"` + strings.ReplaceAll(claudeNativeHelperUserID, `"`, `\"`) + `"},"max_tokens":32000,"thinking":{"type":"disabled"},"temperature":1,"output_config":{"format":{"type":"json_schema","schema":{"type":"object","properties":{"title":{"type":"string"}},"required":["title"],"additionalProperties":false}}},"stream":true}`)
	headers := claudeNativeHelperHeaders(betas, "gzip, deflate, br, zstd")
	executor := NewClaudeExecutor(&config.Config{})
	result, errStream := executor.ExecuteStream(context.Background(), claudeNativeHelperOAuthAuth(server.URL), cliproxyexecutor.Request{
		Model:   "claude-haiku-4-5-20251001",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatClaude,
		OriginalRequest: payload,
		Headers:         headers,
	})
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
	}

	if got := ojson.GetBytes(upstreamBody, "system.#").Int(); got != 2 {
		t.Fatalf("system block count = %d, want masqueraded 2: %s", got, upstreamBody)
	}
	if !bytes.Contains(upstreamBody, []byte("<system-reminder>\\nReturn a short title.\\n</system-reminder>")) {
		t.Fatalf("helper instruction not moved into system-reminder message block: %s", upstreamBody)
	}
	if !bytes.HasPrefix(upstreamBody, []byte(`{"model":"claude-haiku-4-5-20251001","messages":`)) {
		t.Fatalf("structured helper top-level order changed: %s", upstreamBody)
	}
	for _, path := range []string{"context_management", "output_config.effort"} {
		if got := ojson.GetBytes(upstreamBody, path); got.Exists() {
			t.Fatalf("structured helper unexpectedly contains %s=%s: %s", path, got.Raw, upstreamBody)
		}
	}
	if got := ojson.GetBytes(upstreamBody, "stream").Bool(); !got {
		t.Fatalf("structured helper stream = false, want true: %s", upstreamBody)
	}
	if got := ojson.GetBytes(upstreamBody, "system.0.text").String(); strings.Contains(got, "cch=00000") || !strings.Contains(got, " cch=") {
		t.Fatalf("structured helper billing CCH was not re-signed: %q", got)
	}
	assertClaudeNativeHelperHeaders(t, upstreamHeaders, headers, "text/event-stream", "identity")
}

func TestClaudeExecutorHaiku55TitlePreservesNativeSession(t *testing.T) {
	const betas = "interleaved-thinking-2025-05-14,context-management-2025-06-27,per-turn-control-2026-07-01,mid-conversation-tool-changes-2026-07-01,inline-tools-2026-09-15,advisor-tool-2026-03-01,thinking-token-count-2026-05-13,effort-2025-11-24,structured-outputs-2025-12-15"
	headers := claudeNativeHelperHeaders(betas, "gzip, deflate, br, zstd")
	headers.Del("X-Client-Request-Id")
	headers.Set("User-Agent", "claude-cli/2.1.330 (external, t3-code, agent-sdk/0.3.321)")
	headers.Set("X-Stainless-Os", "Linux")
	headers.Set("X-Stainless-Arch", "x64")
	// Fork (98b0b5121): native detection floors the SDK package at 0.112.1.
	headers.Set("X-Stainless-Package-Version", "0.112.1")
	payload := []byte(`{"model":"claude-haiku-5-5","max_tokens":128000,"messages":[{"role":"user","content":[{"type":"text","text":"hello"}]}],"metadata":{"user_id":` + fmt.Sprintf("%q", claudeNativeHelperUserID) + `},"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.330.abc; cc_entrypoint=t3-code;"},{"type":"text","text":"You are a Claude agent, built on Anthropic's Claude Agent SDK."},{"type":"text","text":"Return a short title."}],"tools":[],"output_config":{"effort":"medium","format":{"type":"json_schema","schema":{"type":"object","properties":{"title":{"type":"string"}},"required":["title"],"additionalProperties":false}}},"stream":true}`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, name := range []string{"User-Agent", "X-Stainless-Os", "X-Stainless-Arch", "X-Claude-Code-Session-Id"} {
			if got, want := r.Header.Get(name), headers.Get(name); got != want {
				t.Errorf("%s = %q, want %q", name, got, want)
			}
		}
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Error(errRead)
		}
		if got := ojson.GetBytes(body, "system.2.text").String(); got != "Return a short title." {
			t.Errorf("system.2.text = %q, want original title instruction", got)
		}
		userID := ojson.GetBytes(body, "metadata.user_id").String()
		if got := ojson.Get(userID, "session_id").String(); got != claudeNativeHelperSessionID {
			t.Errorf("metadata session_id = %q, want %q", got, claudeNativeHelperSessionID)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer server.Close()
	executor := NewClaudeExecutor(&config.Config{ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{NativeEntrypoints: []string{"t3-code"}}})
	result, errStream := executor.ExecuteStream(context.Background(), claudeNativeHelperOAuthAuth(server.URL), cliproxyexecutor.Request{
		Model: "claude-haiku-5-5", Payload: payload,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: payload, Headers: headers})
	if errStream != nil {
		t.Fatal(errStream)
	}
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatal(chunk.Err)
		}
	}
}

func assertClaudeNativeHelperHeaders(t *testing.T, got, incoming http.Header, wantAccept, wantAcceptEncoding string) {
	t.Helper()
	gotBetas, incomingBetas := got.Get("Anthropic-Beta"), incoming.Get("Anthropic-Beta")
	for _, beta := range strings.Split(incomingBetas, ",") {
		beta = strings.TrimSpace(beta)
		if beta != "" && !strings.Contains(gotBetas, beta) {
			t.Fatalf("Anthropic-Beta = %q, native helper beta %q lost", gotBetas, beta)
		}
	}
	for _, name := range []string{
		"Content-Type",
		"X-App",
		"Anthropic-Version",
		"Anthropic-Dangerous-Direct-Browser-Access",
		"X-Stainless-Lang",
		"X-Stainless-Runtime",
		"X-Stainless-OS",
		"X-Stainless-Arch",
		"X-Stainless-Retry-Count",
		"X-Stainless-Timeout",
	} {
		gotValue := claudeNativeHelperHeaderValue(got, name)
		wantValue := claudeNativeHelperHeaderValue(incoming, name)
		if gotValue != wantValue {
			t.Fatalf("%s = %q, want preserved %q", name, gotValue, wantValue)
		}
	}
	// An outdated caller SDK profile is replaced with the current CLI baseline.
	if got := claudeNativeHelperHeaderValue(got, "X-Stainless-Package-Version"); got != "0.128.0" {
		t.Fatalf("X-Stainless-Package-Version = %q, want fingerprint baseline 0.128.0", got)
	}
	if got := claudeNativeHelperHeaderValue(got, "X-Stainless-Runtime-Version"); got != "v26.12.1" {
		t.Fatalf("X-Stainless-Runtime-Version = %q, want fingerprint baseline v26.12.1", got)
	}
	if got := claudeNativeHelperHeaderValue(got, "X-Stainless-Async"); got != "" {
		t.Fatalf("X-Stainless-Async = %q, want dropped for helper probes", got)
	}
	if got := claudeNativeHelperHeaderValue(got, "X-Client-Request-Id"); got != "" {
		t.Logf("X-Client-Request-Id = %q (regenerated when present)", got)
	}
	if got := claudeNativeHelperHeaderValue(got, "X-Claude-Code-Session-Id"); !uuidRe.MatchString(got) {
		t.Fatalf("X-Claude-Code-Session-Id = %q, want re-derived fingerprint UUID", got)
	}
	if got := claudeNativeHelperHeaderValue(got, "User-Agent"); got != "claude-cli/2.1.358 (external, cli)" {
		t.Fatalf("User-Agent = %q, want pinned fingerprint baseline", got)
	}
	if got := claudeNativeHelperHeaderValue(got, "Accept"); got != wantAccept {
		t.Fatalf("Accept = %q, want stream-negotiated %q", got, wantAccept)
	}
	if got := claudeNativeHelperHeaderValue(got, "Accept-Encoding"); got != wantAcceptEncoding {
		t.Fatalf("Accept-Encoding = %q, want %q", got, wantAcceptEncoding)
	}
}

func claudeNativeHelperHeaderValue(headers http.Header, name string) string {
	for key, values := range headers {
		if strings.EqualFold(key, name) {
			return strings.Join(values, ",")
		}
	}
	return ""
}

// The measured minimal helper has no system field at all, so injecting a billing
// header would itself be the deviation. Keying the fallback on system presence means
// that if a payload rule later attaches a system prompt, the billing header and its
// CCH come back instead of shipping a system block native would never send unsigned.
func TestClaudeBodyNeedsBillingFallbackTracksSystemPresence(t *testing.T) {
	tests := []struct {
		name string
		body string
		want bool
	}{
		{
			name: "measured minimal helper has no system",
			body: `{"model":"claude-haiku-4-5-20251001","max_tokens":1,"messages":[{"role":"user","content":"probe"}]}`,
			want: false,
		},
		{
			name: "structured helper carries its own billing header",
			body: `{"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.220; cc_entrypoint=cli; cch=00000;"}]}`,
			want: true,
		},
		{
			name: "pipeline attached a system prompt without a billing header",
			body: `{"system":[{"type":"text","text":"injected by a payload rule"}]}`,
			want: true,
		},
		{
			name: "string system prompt also needs the fallback",
			body: `{"system":"injected by a payload rule"}`,
			want: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := claudeBodyNeedsBillingFallback([]byte(test.body)); got != test.want {
				t.Fatalf("claudeBodyNeedsBillingFallback() = %v, want %v", got, test.want)
			}
		})
	}
}

// A 2.1.258 helper that reaches CPA through ANTHROPIC_BASE_URL carries no
// x-client-request-id, because the client attaches it only for a first-party base
// URL. The header must stay absent on a custom upstream instead of being
// synthesized, while a helper that did carry one keeps its own value.
func TestApplyClaudeHeadersHelperRequestIDFollowsUpstreamBase(t *testing.T) {
	const nativeRequestID = "66666666-7777-4888-8999-aaaaaaaaaaaa"
	for _, test := range []struct {
		name          string
		url           string
		incomingID    string
		wantGenerated bool
		wantID        string
	}{
		{name: "first party base without caller id", url: "https://api.anthropic.com/v1/messages?beta=true", wantGenerated: true},
		{name: "custom base without caller id", url: "https://gateway.example.com/v1/messages"},
		{name: "custom base keeps caller id", url: "https://gateway.example.com/v1/messages", incomingID: nativeRequestID, wantID: nativeRequestID},
	} {
		t.Run(test.name, func(t *testing.T) {
			request, errRequest := http.NewRequest(http.MethodPost, test.url, nil)
			if errRequest != nil {
				t.Fatal(errRequest)
			}
			incoming := http.Header{}
			if test.incomingID != "" {
				incoming.Set("X-Client-Request-Id", test.incomingID)
			}
			if errHeaders := applyClaudeHeadersWithNativeProfile(
				request,
				&cliproxyauth.Auth{Attributes: map[string]string{"api_key": "test-api-key"}},
				"test-api-key",
				false,
				nil,
				[]byte(`{"model":"claude-haiku-4-5-20251001"}`),
				&config.Config{},
				incoming,
				true,
				true,
				claudeNativeHelperSessionID,
			); errHeaders != nil {
				t.Fatalf("applyClaudeHeadersWithNativeProfile() error = %v", errHeaders)
			}
			got := request.Header.Get("X-Client-Request-Id")
			switch {
			case test.wantID != "":
				if got != test.wantID {
					t.Fatalf("X-Client-Request-Id = %q, want caller value %q", got, test.wantID)
				}
			case test.wantGenerated:
				if _, errParse := uuid.Parse(got); errParse != nil {
					t.Fatalf("X-Client-Request-Id = %q, want a generated UUID", got)
				}
			default:
				if got != "" {
					t.Fatalf("X-Client-Request-Id = %q, want the header to stay absent", got)
				}
			}
		})
	}
}

func TestClaudeExecutor_Native280HaikuTitleHelperPreservesServerSideFallbackBeta(t *testing.T) {
	var seenHeaders http.Header
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		seenHeaders = req.Header.Clone()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"msg_helper","type":"message","model":"claude-haiku-4-5-20251001","role":"assistant","content":[{"type":"text","text":"ok"}]}`)),
			Request:    req,
		}, nil
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	const titleBetas = claudeNativeHelperCoreBetas + ",structured-outputs-2025-12-15,server-side-fallback-2026-06-01,fallback-credit-2026-06-01,cache-diagnosis-2026-04-07"
	headers := claudeNativeHelperHeaders(titleBetas, "gzip, deflate, br, zstd")
	// Native-helper recognition authorizes helper injection only for the pinned
	// fingerprint tuple; the shared fixture models an older SDK package to exercise
	// the non-helper path, so pin the measured baseline package here.
	headers.Set("X-Stainless-Package-Version", "0.112.1")
	payload := []byte(`{"model":"claude-haiku-4-5-20251001","max_tokens":80,"messages":[{"role":"user","content":"generate title"}],"metadata":{"user_id":"` + strings.ReplaceAll(claudeNativeHelperUserID, `"`, `\"`) + `"},"output_config":{"format":{"type":"json_schema","schema":{"type":"object"}}}}`)

	_, err := NewClaudeExecutor(&config.Config{}).Execute(ctx, claudeNativeHelperOAuthAuth("https://api.anthropic.com"), cliproxyexecutor.Request{
		Model:   "claude-haiku-4-5-20251001",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
		Headers:      headers,
	})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	outBeta := helps.HeaderValueCaseInsensitive(seenHeaders, "Anthropic-Beta")
	if !strings.Contains(outBeta, "server-side-fallback-2026-06-01") {
		t.Fatalf("Anthropic-Beta = %q, want server-side-fallback-2026-06-01 preserved for 2.1.280 title helper", outBeta)
	}
}
