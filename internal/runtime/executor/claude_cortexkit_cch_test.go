package executor

import (
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

// The cases below port the signing and version-suffix tests from
// cortexkit/anthropic-auth v2.31.0 packages/opencode/src/tests/cch.test.ts
// to CPA's signAnthropicMessagesBody and computeFingerprint.

func TestComputeFingerprint_CortexkitVersionSuffix(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		text    string
		version string
		want    string
	}{
		{
			name:    "visible final text block after leading reminders",
			text:    "What is 2+2? Answer in one sentence.",
			version: "2.1.258",
			want:    "97a",
		},
		{
			name:    "hello world test message",
			text:    "hello world test message",
			version: "2.1.258",
			want:    "ef1",
		},
		{
			name:    "hella world test message",
			text:    "hella world test message",
			version: "2.1.258",
			want:    "9ee",
		},
		{
			name:    "zero-pads missing sampled positions",
			text:    "short",
			version: "2.1.258",
			want:    "587",
		},
		{
			name:    "empty first user text",
			text:    "",
			version: "2.1.258",
			want:    "1e2",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := computeFingerprint(tt.text, tt.version); got != tt.want {
				t.Fatalf("computeFingerprint(%q, %q) = %q, want %q", tt.text, tt.version, got, tt.want)
			}
		})
	}
}

func TestSignAnthropicMessagesBody_CortexkitPlaceholder(t *testing.T) {
	t.Parallel()

	body := `{"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.87.623; cc_entrypoint=sdk-cli; cch=00000;"}]}`
	signed, errSign := signAnthropicMessagesBody([]byte(body))
	if errSign != nil {
		t.Fatalf("signAnthropicMessagesBody() error = %v", errSign)
	}
	if !strings.Contains(string(signed), "cch=12a77;") {
		t.Fatalf("signed body = %s, want cch=12a77;", signed)
	}
}

func TestSignAnthropicMessagesBody_CortexkitLineageAffectsCCH(t *testing.T) {
	t.Parallel()

	base := `{"messages":[{"role":"user","content":"hello"}],"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.258.123; cc_entrypoint=cli; cch=00000;"}]}`
	lineage := `{"messages":[{"role":"user","content":"hello"}],"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.258.123; cc_entrypoint=cli; cch=00000; cc_prev_req=req_011111111111111111111111; cc_prompt_id=00000000-0000-4000-8000-000000000001;"}]}`

	signedBase, errBase := signAnthropicMessagesBody([]byte(base))
	if errBase != nil {
		t.Fatalf("signAnthropicMessagesBody(base) error = %v", errBase)
	}
	signedLineage, errLineage := signAnthropicMessagesBody([]byte(lineage))
	if errLineage != nil {
		t.Fatalf("signAnthropicMessagesBody(lineage) error = %v", errLineage)
	}

	baseCCH := claudeCCHFromBody(t, signedBase)
	lineageCCH := claudeCCHFromBody(t, signedLineage)
	if lineageCCH == baseCCH {
		t.Fatalf("lineage cch = %q, want a value different from base cch %q", lineageCCH, baseCCH)
	}
}

func TestSignAnthropicMessagesBody_CortexkitIdempotent(t *testing.T) {
	t.Parallel()

	body := `{"messages":[{"role":"user","content":"hello"}],"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.258.123; cc_entrypoint=cli; cch=00000;"}]}`
	signed, errSign := signAnthropicMessagesBody([]byte(body))
	if errSign != nil {
		t.Fatalf("signAnthropicMessagesBody() error = %v", errSign)
	}
	resigned, errResign := signAnthropicMessagesBody(signed)
	if errResign != nil {
		t.Fatalf("signAnthropicMessagesBody(signed) error = %v", errResign)
	}
	if string(resigned) != string(signed) {
		t.Fatalf("resigned body = %s, want %s", resigned, signed)
	}
}

func TestSignAnthropicMessagesBody_CortexkitCanonicalFields(t *testing.T) {
	t.Parallel()

	base := `{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hello"}],"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.258.123; cc_entrypoint=cli; cch=00000;"}],"max_tokens":1024,"fallbacks":["claude-haiku-4-5"]}`
	changed := `{"model":"claude-opus-4-6","messages":[{"role":"user","content":"hello"}],"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.258.123; cc_entrypoint=cli; cch=00000;"}],"max_tokens":4096,"fallbacks":["claude-haiku-4-5"]}`
	withoutFallbacks := `{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hello"}],"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.258.123; cc_entrypoint=cli; cch=00000;"}],"max_tokens":1024}`

	signed := signCortexkitBody(t, base)
	changedSigned := signCortexkitBody(t, changed)
	withoutFallbacksSigned := signCortexkitBody(t, withoutFallbacks)

	if got, want := ojson.GetBytes(changedSigned, "system.0.text").String(), ojson.GetBytes(signed, "system.0.text").String(); got != want {
		t.Fatalf("model/max_tokens changed signed header\n got: %q\nwant: %q", got, want)
	}
	if got, want := ojson.GetBytes(withoutFallbacksSigned, "system.0.text").String(), ojson.GetBytes(signed, "system.0.text").String(); got == want {
		t.Fatalf("removing fallbacks kept signed header %q", got)
	}
}

func TestSignAnthropicMessagesBody_CortexkitOnlyBillingHeaderSigned(t *testing.T) {
	t.Parallel()

	historyText := "historical debug content: cch=abcde; cch=00000;"
	body := `{"messages":[{"role":"user","content":[{"type":"text","text":"` + historyText + `"}]}],"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.87.623; cc_entrypoint=sdk-cli; cch=00000;"}]}`
	signed, errSign := signAnthropicMessagesBody([]byte(body))
	if errSign != nil {
		t.Fatalf("signAnthropicMessagesBody() error = %v", errSign)
	}

	if got := ojson.GetBytes(signed, "messages.0.content.0.text").String(); got != historyText {
		t.Fatalf("message history text = %q, want %q", got, historyText)
	}
	billing := ojson.GetBytes(signed, "system.0.text").String()
	if !strings.HasSuffix(billing, "cch="+claudeCCHFromBody(t, signed)+";") {
		t.Fatalf("billing header = %q, want trailing cch=<5 hex>;", billing)
	}
	if strings.Contains(billing, "cch=00000;") {
		t.Fatalf("billing header = %q, still contains placeholder", billing)
	}
}

func signCortexkitBody(t *testing.T, body string) []byte {
	t.Helper()
	signed, errSign := signAnthropicMessagesBody([]byte(body))
	if errSign != nil {
		t.Fatalf("signAnthropicMessagesBody() error = %v", errSign)
	}
	return signed
}
