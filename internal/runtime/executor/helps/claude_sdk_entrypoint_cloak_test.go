package helps

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClaudeSDKEntrypointForCloakedUserAgent(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers http.Header
		want    string
	}{
		{name: "sdk-cli", headers: http.Header{"User-Agent": {"claude-cli/2.1.331 (external, sdk-cli)"}}, want: "sdk-cli"},
		{name: "sdk-ts with agent-sdk field", headers: http.Header{"User-Agent": {"claude-cli/2.1.345 (external, sdk-ts, agent-sdk/0.3.276)"}}, want: "sdk-ts"},
		{name: "sdk-py is not a registered native entrypoint", headers: http.Header{"User-Agent": {"claude-cli/2.1.321 (external, sdk-py, agent-sdk/0.1.0)"}}, want: ""},
		{name: "claude-vscode stays fully cloaked", headers: http.Header{"User-Agent": {"claude-cli/2.1.321 (external, claude-vscode, agent-sdk/0.3.220)"}}, want: ""},
		{name: "cli", headers: http.Header{"User-Agent": {"claude-cli/2.1.321 (external, cli)"}}, want: ""},
		{name: "unregistered sdk entrypoint", headers: http.Header{"User-Agent": {"claude-cli/2.1.321 (external, sdk-go)"}}, want: ""},
		{name: "lowercase header key", headers: http.Header{"user-agent": {"claude-cli/2.1.331 (external, sdk-cli)"}}, want: "sdk-cli"},
		{name: "non Claude Code user agent", headers: http.Header{"User-Agent": {"curl/8.7.1"}}, want: ""},
		{name: "nil headers", headers: nil, want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClaudeSDKEntrypointForCloakedUserAgent(tc.headers); got != tc.want {
				t.Fatalf("ClaudeSDKEntrypointForCloakedUserAgent() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestApplyClaudeDefaultDeviceProfileHeadersWithEntrypoint(t *testing.T) {
	baseline := defaultClaudeDeviceProfile(nil)

	withEntrypoint := httptest.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", nil)
	ApplyClaudeDefaultDeviceProfileHeadersWithEntrypoint(withEntrypoint, nil, "sdk-cli")
	wantUA := ClaudeUserAgentWithEntrypoint(baseline.UserAgent, "sdk-cli")
	if wantUA == baseline.UserAgent {
		t.Fatalf("baseline UA %q cannot carry an entrypoint substitution", baseline.UserAgent)
	}
	if got := withEntrypoint.Header.Get("User-Agent"); got != wantUA {
		t.Fatalf("User-Agent = %q, want %q", got, wantUA)
	}
	if got := withEntrypoint.Header.Get("X-Stainless-Package-Version"); got != baseline.PackageVersion {
		t.Fatalf("X-Stainless-Package-Version = %q, want baseline %q", got, baseline.PackageVersion)
	}
	if got := withEntrypoint.Header.Get("X-Stainless-Runtime-Version"); got != baseline.RuntimeVersion {
		t.Fatalf("X-Stainless-Runtime-Version = %q, want baseline %q", got, baseline.RuntimeVersion)
	}

	empty := httptest.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", nil)
	ApplyClaudeDefaultDeviceProfileHeadersWithEntrypoint(empty, nil, "")
	if got := empty.Header.Get("User-Agent"); got != baseline.UserAgent {
		t.Fatalf("empty entrypoint User-Agent = %q, want baseline %q", got, baseline.UserAgent)
	}

	// The substitution works on a copy of the default profile: a later default
	// call must still produce the plain CLI baseline.
	later := httptest.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", nil)
	ApplyClaudeDefaultDeviceProfileHeaders(later, nil)
	if got := later.Header.Get("User-Agent"); got != baseline.UserAgent {
		t.Fatalf("later default User-Agent = %q, want uncontaminated baseline %q", got, baseline.UserAgent)
	}
	if got := defaultClaudeDeviceProfile(nil).UserAgent; got != baseline.UserAgent {
		t.Fatalf("default profile UserAgent = %q after substitution, want %q", got, baseline.UserAgent)
	}
}
