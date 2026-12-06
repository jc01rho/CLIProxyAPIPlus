package thinking_test

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/thinking/provider/claude"
)

// glm-5.4 on zcode always thinks and api.z.ai rejects thinking.type="disabled"
// (error 1210), so a disable request must become the lowest supported effort.
func TestZcodeGLM54DisableFallsBackToLowEffort(t *testing.T) {
	reg := registry.GetGlobalRegistry()
	clientID := "test-zcode-glm54-disable"
	reg.RegisterClient(clientID, "zcode", registry.GetZcodeModels())
	t.Cleanup(func() { reg.UnregisterClient(clientID) })

	body := []byte(`{"model":"glm-5.4","messages":[{"role":"user","content":"hi"}],"thinking":{"type":"disabled"}}`)
	out, err := thinking.ApplyThinking(body, "glm-5.4", "claude", "claude", "zcode")
	if err != nil {
		t.Fatalf("ApplyThinking returned error: %v", err)
	}
	if got := ojson.GetBytes(out, "thinking.type").String(); got == "disabled" {
		t.Fatalf("thinking.type = disabled, must not be sent to glm-5.4: %s", out)
	}
	if got := ojson.GetBytes(out, "output_config.effort").String(); got != "low" {
		t.Fatalf("output_config.effort = %q, want low: %s", got, out)
	}
}
