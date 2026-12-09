package executor

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestAppendAntigravityThinkingOnlyResendInstruction(t *testing.T) {
	instr := antigravityThinkingOnlyResendInstruction

	t.Run("ordinary user tail gains one text part", func(t *testing.T) {
		in := []byte(`{"model":"x","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		out, appended := appendAntigravityThinkingOnlyResendInstruction(in)
		if !appended {
			t.Fatalf("expected appended=true")
		}
		doc := ojson.NewDoc(out)
		parts := doc.Get("request.contents.0.parts").Array()
		if len(parts) != 2 {
			t.Fatalf("want 2 parts, got %d: %s", len(parts), out)
		}
		if got := parts[1].Get("text").String(); got != instr {
			t.Fatalf("instruction text = %q", got)
		}
		if n := len(doc.Get("request.contents").Array()); n != 1 {
			t.Fatalf("contents count changed to %d: %s", n, out)
		}
	})

	t.Run("tool-result tail gets a new user content", func(t *testing.T) {
		in := []byte(`{"request":{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"f","response":{}}}]}]}}`)
		out, appended := appendAntigravityThinkingOnlyResendInstruction(in)
		if !appended {
			t.Fatalf("expected appended=true")
		}
		doc := ojson.NewDoc(out)
		contents := doc.Get("request.contents").Array()
		if len(contents) != 2 {
			t.Fatalf("want 2 contents, got %d: %s", len(contents), out)
		}
		last := contents[1]
		if role := last.Get("role").String(); role != "user" {
			t.Fatalf("new content role = %q", role)
		}
		if got := last.Get("parts.0.text").String(); got != instr {
			t.Fatalf("new content text = %q", got)
		}
	})

	t.Run("non-user tail gets a new user content", func(t *testing.T) {
		in := []byte(`{"request":{"contents":[{"role":"model","parts":[{"text":"thinking"}]}]}}`)
		out, appended := appendAntigravityThinkingOnlyResendInstruction(in)
		if !appended {
			t.Fatalf("expected appended=true")
		}
		doc := ojson.NewDoc(out)
		contents := doc.Get("request.contents").Array()
		if len(contents) != 2 {
			t.Fatalf("want 2 contents, got %d: %s", len(contents), out)
		}
		if role := contents[1].Get("role").String(); role != "user" {
			t.Fatalf("appended role = %q", role)
		}
	})

	t.Run("top-level contents fallback", func(t *testing.T) {
		in := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
		out, appended := appendAntigravityThinkingOnlyResendInstruction(in)
		if !appended {
			t.Fatalf("expected appended=true")
		}
		doc := ojson.NewDoc(out)
		if n := len(doc.Get("contents.0.parts").Array()); n != 2 {
			t.Fatalf("want 2 parts via top-level contents, got %d: %s", n, out)
		}
	})

	t.Run("no contents array reports not appended", func(t *testing.T) {
		in := []byte(`{"model":"x","request":{}}`)
		out, appended := appendAntigravityThinkingOnlyResendInstruction(in)
		if appended {
			t.Fatalf("expected appended=false for no-op")
		}
		if string(out) != string(in) {
			t.Fatalf("expected no-op, got %s", out)
		}
	})
}
