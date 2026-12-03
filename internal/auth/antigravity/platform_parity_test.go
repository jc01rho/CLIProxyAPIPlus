package antigravity

import (
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"net/http"
	"testing"
)

// The fork sends the agy CLI identity (host os/arch) on every request, so the
// configured user-agent platform must not change the default request UA.
func TestConfiguredHubPlatform(t *testing.T) {
	for _, platform := range []string{"", "windows/amd64", "host"} {
		cfg := &config.Config{}
		cfg.Antigravity.UserAgentPlatform = platform
		svc := NewAntigravityAuth(cfg, &http.Client{})
		want := misc.AntigravityCLIUserAgent()
		for _, ua := range []string{svc.shortUserAgent(), svc.onboardUserAgent()} {
			if ua != want {
				t.Errorf("platform=%q UA=%q want=%q", platform, ua, want)
			}
		}
	}
}
