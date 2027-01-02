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
		got := newSessionHeaders(h).get(name)
		want := sessionHeaderValueScan(h, name)
		if got != want {
			t.Fatalf("map[%d]: fast path = %q, scan = %q", i, got, want)
		}
	}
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
