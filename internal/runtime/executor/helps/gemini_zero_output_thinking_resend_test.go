package helps

import (
	"testing"

	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestGuardThinkingOnlyResendAction(t *testing.T) {
	thoughtFrame := []byte(`{"candidates":[{"content":{"parts":[{"thought":true,"text":"reasoning"}]}}]}`)
	stopFrame := []byte(`{"candidates":[{"content":{"parts":[]},"finishReason":"STOP"}]}`)
	answerStop := []byte(`{"candidates":[{"content":{"parts":[{"text":"answer"}]},"finishReason":"STOP"}]}`)

	t.Run("disabled forwards thinking-only STOP", func(t *testing.T) {
		g := NewGeminiZeroOutputStreamGuard(false, sdktranslator.FormatClaude)
		g.Observe(thoughtFrame)
		if _, action, _ := g.Observe(stopFrame); action != GeminiZeroOutputEmit {
			t.Fatalf("disabled guard action = %v, want Emit", action)
		}
	})

	t.Run("enabled signals resend on thinking-only STOP", func(t *testing.T) {
		g := NewGeminiZeroOutputStreamGuard(false, sdktranslator.FormatClaude)
		g.EnableThinkingOnlyResend()
		g.Observe(thoughtFrame)
		if _, action, reason := g.Observe(stopFrame); action != GeminiZeroOutputResendThinkingOnly || reason != "STOP" {
			t.Fatalf("enabled guard action = %v reason = %q, want ResendThinkingOnly/STOP", action, reason)
		}
	})

	t.Run("enabled does not resend when an answer is present", func(t *testing.T) {
		g := NewGeminiZeroOutputStreamGuard(false, sdktranslator.FormatClaude)
		g.EnableThinkingOnlyResend()
		g.Observe(thoughtFrame)
		if _, action, _ := g.Observe(answerStop); action != GeminiZeroOutputEmit {
			t.Fatalf("answer-present action = %v, want Emit", action)
		}
	})

	t.Run("enabled does not resend a plain empty STOP without thought", func(t *testing.T) {
		g := NewGeminiZeroOutputStreamGuard(false, sdktranslator.FormatClaude)
		g.EnableThinkingOnlyResend()
		if _, action, _ := g.Observe(stopFrame); action == GeminiZeroOutputResendThinkingOnly {
			t.Fatal("plain empty STOP must not trigger thinking-only resend")
		}
	})
}
