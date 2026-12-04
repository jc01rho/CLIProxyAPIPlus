package executor

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
)

const firstPartySignalsPromptID = "11111111-2222-4333-8444-555555555555"

func firstPartySignalsBody(extra string) []byte {
	return []byte(`{"model":"claude-opus-5-5","max_tokens":64,"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.302.abc; cc_entrypoint=cli; cch=00000; cc_prompt_id=` +
		firstPartySignalsPromptID + `;"}],"messages":[{"role":"user","content":"hi"}]` + extra + `}`)
}

// firstPartySignalsProbeBody is a max_tokens=1 quota probe ("quota" prompt)
// that still carries a billing cc_prompt_id.
func firstPartySignalsProbeBody() []byte {
	body := strings.Replace(string(firstPartySignalsBody("")), `"max_tokens":64`, `"max_tokens":1`, 1)
	return []byte(strings.Replace(body, `"content":"hi"`, `"content":"quota"`, 1))
}

func applyFirstPartySignalsHeaders(t *testing.T, rawURL string, body []byte, cfg *config.Config, incoming http.Header, confirmed bool, seed func(http.Header)) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, rawURL, strings.NewReader("{}"))
	req.Header = http.Header{}
	if seed != nil {
		seed(req.Header)
	}
	auth := fixtureAuth()
	if err := applyClaudeHeadersWithDeviceProfile(req, auth, "sk-ant-oat01-first-party", false, nil, body, cfg, incoming, confirmed, false, nil); err != nil {
		t.Fatalf("applyClaudeHeadersWithDeviceProfile: %v", err)
	}
	return req
}

// headerKeysEqualFold returns every map key matching name case-insensitively.
func headerKeysEqualFold(h http.Header, name string) []string {
	var keys []string
	for key := range h {
		if strings.EqualFold(key, name) {
			keys = append(keys, key)
		}
	}
	return keys
}

func TestApplyClaudeHeadersWithDeviceProfile_ConfirmedSDKSubclientKeepsEntrypoint(t *testing.T) {
	stabilize := true
	cfg := &config.Config{ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{StabilizeDeviceProfile: &stabilize}}
	version := helps.DefaultClaudeVersion(cfg)
	for _, tc := range []struct {
		name, userAgent, want string
	}{
		{name: "sdk-cli keeps entrypoint", userAgent: "claude-cli/2.1.331 (external, sdk-cli)", want: "claude-cli/" + version + " (external, sdk-cli)"},
		{name: "sdk-ts keeps entrypoint without agent-sdk field", userAgent: "claude-cli/2.1.345 (external, sdk-ts, agent-sdk/0.3.276)", want: "claude-cli/" + version + " (external, sdk-ts)"},
		{name: "claude-vscode stays cloaked to cli", userAgent: "claude-cli/2.1.331 (external, claude-vscode, agent-sdk/0.3.220)", want: "claude-cli/" + version + " (external, cli)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			incoming := http.Header{"User-Agent": {tc.userAgent}, "X-App": {"cli"}}
			req := applyFirstPartySignalsHeaders(t, "https://api.anthropic.com/v1/messages?beta=true", firstPartySignalsBody(""), cfg, incoming, true, nil)
			if got := req.Header.Get("User-Agent"); got != tc.want {
				t.Fatalf("User-Agent = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestApplyClaudeHeadersWithDeviceProfile_SandyPloverWireCasingAndCondition(t *testing.T) {
	const sandyWire = "x-claude-code-sandy-plover"

	t.Run("first-party main turn with prompt id sends one lowercase default", func(t *testing.T) {
		req := applyFirstPartySignalsHeaders(t, "https://api.anthropic.com/v1/messages?beta=true", firstPartySignalsBody(""), &config.Config{}, nil, false, nil)
		if got := req.Header.Get("X-Claude-Code-Sandy-Plover"); got != "[]" {
			t.Fatalf("Sandy-Plover before send boundary = %q, want []", got)
		}
		applyClaudeWireHeaderCasing(req)
		if keys := headerKeysEqualFold(req.Header, sandyWire); len(keys) != 1 || keys[0] != sandyWire {
			t.Fatalf("Sandy-Plover keys = %v, want exactly [%s]", keys, sandyWire)
		}
		var count int
		for _, name := range serializedHeaderNames(t, req) {
			if strings.EqualFold(name, sandyWire) {
				count++
				if name != sandyWire {
					t.Fatalf("serialized Sandy-Plover name = %q, want %q", name, sandyWire)
				}
			}
		}
		if count != 1 {
			t.Fatalf("serialized Sandy-Plover count = %d, want 1", count)
		}
	})

	t.Run("confirmed client value wins and case variants are folded", func(t *testing.T) {
		incoming := http.Header{
			"User-Agent":     {"claude-cli/2.1.302 (external, cli)"},
			"X-App":          {"cli"},
			"Anthropic-Beta": {"claude-code-20250219"},
			sandyWire:        {`["kept"]`},
		}
		seed := func(h http.Header) { h[sandyWire] = []string{`["stale"]`} }
		req := applyFirstPartySignalsHeaders(t, "https://api.anthropic.com/v1/messages?beta=true", firstPartySignalsBody(""), &config.Config{}, incoming, true, seed)
		keys := headerKeysEqualFold(req.Header, sandyWire)
		if len(keys) != 1 {
			t.Fatalf("Sandy-Plover keys = %v, want one entry", keys)
		}
		if got := req.Header[keys[0]]; len(got) != 1 || got[0] != `["kept"]` {
			t.Fatalf("Sandy-Plover = %v, want the confirmed client's [\"kept\"]", got)
		}
		applyClaudeWireHeaderCasing(req)
		if keys := headerKeysEqualFold(req.Header, sandyWire); len(keys) != 1 || keys[0] != sandyWire {
			t.Fatalf("Sandy-Plover keys after casing = %v, want exactly [%s]", keys, sandyWire)
		}
	})

	for _, tc := range []struct {
		name, rawURL string
		body         []byte
	}{
		{name: "no billing prompt id", rawURL: "https://api.anthropic.com/v1/messages?beta=true", body: []byte(`{"model":"claude-opus-5-5","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)},
		{name: "custom gateway", rawURL: "https://gateway.example.com/v1/messages", body: firstPartySignalsBody("")},
		{name: "quota probe", rawURL: "https://api.anthropic.com/v1/messages?beta=true", body: firstPartySignalsProbeBody()},
	} {
		t.Run(tc.name+" sends none", func(t *testing.T) {
			req := applyFirstPartySignalsHeaders(t, tc.rawURL, tc.body, &config.Config{}, nil, false, nil)
			if keys := headerKeysEqualFold(req.Header, sandyWire); len(keys) != 0 {
				t.Fatalf("Sandy-Plover keys = %v, want none", keys)
			}
		})
	}
}

func TestApplyClaudeHeadersWithDeviceProfile_UnconfirmedPromptIDRemovedOnProbe(t *testing.T) {
	probeBody := firstPartySignalsProbeBody()
	if !helps.IsClaudeProbeOrHelperRequest(probeBody) {
		t.Fatal("fixture body is not recognised as a quota probe")
	}
	seed := func(h http.Header) {
		h.Set("X-Claude-Code-Prompt-Id", "forged-canonical")
		h["x-claude-code-prompt-id"] = []string{"forged-lowercase"}
	}
	req := applyFirstPartySignalsHeaders(t, "https://api.anthropic.com/v1/messages?beta=true", probeBody, &config.Config{}, http.Header{"User-Agent": {"curl/8.7.1"}}, false, seed)
	if keys := headerKeysEqualFold(req.Header, "X-Claude-Code-Prompt-Id"); len(keys) != 0 {
		t.Fatalf("prompt id keys = %v, want the unconfirmed caller's prompt id removed", keys)
	}
	if keys := headerKeysEqualFold(req.Header, "X-Claude-Code-Request-Class"); len(keys) != 0 {
		t.Fatalf("request class keys = %v, want a quota probe left unlabelled", keys)
	}
}

func TestApplyClaudeHeadersWithDeviceProfile_SubagentNotLabelledMain(t *testing.T) {
	main := applyFirstPartySignalsHeaders(t, "https://api.anthropic.com/v1/messages?beta=true", firstPartySignalsBody(""), &config.Config{}, nil, false, nil)
	if got := main.Header.Get("X-Claude-Code-Request-Class"); got != "main" {
		t.Fatalf("main-thread request class = %q, want main", got)
	}
	if got := main.Header.Get("X-Claude-Code-Prompt-Id"); got != firstPartySignalsPromptID {
		t.Fatalf("main-thread prompt id = %q, want %q", got, firstPartySignalsPromptID)
	}

	for _, tc := range []struct {
		name     string
		body     []byte
		incoming http.Header
	}{
		{name: "agent id header", body: firstPartySignalsBody(""), incoming: http.Header{"X-Claude-Code-Agent-Id": {"agent-1"}}},
		{name: "parent session in metadata", body: firstPartySignalsBody(`,"metadata":{"user_id":{"parent_session_id":"parent-1"}}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !helps.IsClaudeSubagentRequest(tc.incoming, tc.body) {
				t.Fatal("fixture is not recognised as a subagent request")
			}
			req := applyFirstPartySignalsHeaders(t, "https://api.anthropic.com/v1/messages?beta=true", tc.body, &config.Config{}, tc.incoming, false, nil)
			if got := req.Header.Get("X-Claude-Code-Request-Class"); got != "" {
				t.Fatalf("subagent request class = %q, want unlabelled", got)
			}
		})
	}
}
