package executor

import (
	"errors"
	"net/http"
	"testing"
)

// The translated stream path classifies an error event by its SSE event name,
// so a compatible upstream that sends "event: error" with a payload lacking a
// type field still produces a classified status error.
func TestClassifyClaudeStreamErrorLineUsesEventName(t *testing.T) {
	headers := http.Header{}
	line := []byte("data: {\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}")
	if err := classifyClaudeStreamErrorLine(line, "", headers, false); err != nil {
		t.Fatalf("classification without event name = %v, want nil", err)
	}
	err := classifyClaudeStreamErrorLine(line, "error", headers, false)
	if err == nil {
		t.Fatal("classifyClaudeStreamErrorLine(event: error) = nil, want error")
	}
	var status statusErr
	if !errors.As(err, &status) || status.code != http.StatusServiceUnavailable {
		t.Fatalf("classified error = %#v, want 503 statusErr", err)
	}
}
