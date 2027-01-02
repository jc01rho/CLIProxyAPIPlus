package session

import (
	"net/http"
	"strings"
	"testing"
)

// TestSessionHeadersCanonicalFastPathMatchesScan verifies that the canonical
// direct-lookup path returns exactly what the case-insensitive scan returns,
// including non-canonical header maps and multi-value headers.
func TestSessionHeadersCanonicalFastPathMatchesScan(t *testing.T) {
	maps := []http.Header{
		nil,
		{},
		{"X-Claude-Code-Session-Id": {"  abc  "}},
		{"X-Claude-Code-Session-Id": {"", "  ", "first-real"}},
		{"x-claude-code-session-id": {"lower"}},
		{"X-Claude-Code-Session-Id": {"canon"}, "x-claude-code-session-id": {"lower-dup"}},
		{"X-Other": {"v"}, "X-Claude-Code-Session-Id": {"canon"}},
	}
	const name = "X-Claude-Code-Session-Id"
	for i, h := range maps {
		view := newSessionHeaders(h)
		got := view.get(name)
		want := sessionHeaderValueScan(h, name)
		if got != want {
			t.Fatalf("map[%d]: fast path = %q, scan = %q", i, got, want)
		}
		wantCanonical := i == 2 || i == 3 || i == 6
		if view.canonical != wantCanonical {
			t.Fatalf("map[%d]: canonical = %v, want %v", i, view.canonical, wantCanonical)
		}
	}
}

// TestSessionHeadersFirstValueMatchesScan pins the raw first-value lookup used
// for X-Codex-Turn-Metadata against the original map scan, including the rule
// that a matching key with an empty value list does not stop the scan.
func TestSessionHeadersFirstValueMatchesScan(t *testing.T) {
	maps := []http.Header{
		nil,
		{},
		{"X-Codex-Turn-Metadata": {`  {"session_id":"s"}  `}},
		{"X-Codex-Turn-Metadata": {"", "second"}},
		{"X-Codex-Turn-Metadata": {}},
		{"x-codex-turn-metadata": {"lower"}},
		{"X-Other": {"v"}, "X-Codex-Turn-Metadata": {"canon"}},
	}
	const name = "X-Codex-Turn-Metadata"
	for i, h := range maps {
		got := newSessionHeaders(h).firstValue(name)
		want := sessionHeaderFirstValueScan(h, name)
		if got != want {
			t.Fatalf("map[%d]: fast path = %q, scan = %q", i, got, want)
		}
	}
}

// sessionHeaderFirstValueScan is the original loop kept as the reference.
func sessionHeaderFirstValueScan(headers http.Header, name string) string {
	for k, v := range headers {
		if strings.EqualFold(k, name) && len(v) > 0 {
			return strings.TrimSpace(v[0])
		}
	}
	return ""
}

// sessionHeaderValueScan is the original case-insensitive lookup kept as the
// reference implementation for the parity test.
func sessionHeaderValueScan(headers http.Header, name string) string {
	if headers == nil {
		return ""
	}
	if value := normalizedSessionCandidate(headers.Get(name)); value != "" {
		return value
	}
	for key, values := range headers {
		if !strings.EqualFold(key, name) {
			continue
		}
		for _, value := range values {
			if normalized := normalizedSessionCandidate(value); normalized != "" {
				return normalized
			}
		}
	}
	return ""
}
