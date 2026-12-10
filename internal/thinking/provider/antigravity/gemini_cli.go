package antigravity

import "github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"

// The fork's Gemini CLI provider shares the Antigravity thinking applier.
func init() {
	thinking.RegisterProvider("gemini-cli", NewApplier())
}
