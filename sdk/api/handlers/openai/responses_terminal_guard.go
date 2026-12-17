package openai

import (
	"bytes"
	"fmt"
	"net/http"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
)

// responsesTerminalGuard tracks whether a terminal response event reached the
// client on the chat-to-responses conversion path.
//
// The converter only emits response.completed once it has started and has seen
// the [DONE] marker, so an upstream that produces no chunks at all, or that
// closes before the converter starts, would leave the stream unterminated.
// Clients then report that the stream ended before a terminal response event.
type responsesTerminalGuard struct {
	emitted      bool
	nextSequence int
	// strict selects a response.failed terminal event over a bare error event.
	// The Responses API defines response.completed, response.incomplete and
	// response.failed as the terminal events; a plain error event is an
	// extension that strict clients such as omo do not accept as an ending.
	strict bool
}

// newResponsesTerminalGuard builds a guard tuned to the calling client.
func newResponsesTerminalGuard(c *gin.Context, extraUserAgents ...string) *responsesTerminalGuard {
	return &responsesTerminalGuard{strict: isOmoClientRequest(c) || isCodexResponsesClientRequest(c, extraUserAgents...)}
}

// write forwards converter output and records any terminal event it carries.
func (g *responsesTerminalGuard) write(c *gin.Context, outputs [][]byte) {
	for _, out := range outputs {
		if len(out) == 0 {
			continue
		}
		if responsesOutputIsTerminal(out) {
			g.emitted = true
		}
		if _, payload, ok := bytes.Cut(out, []byte("\ndata: ")); ok {
			if seq := ojson.GetBytes(bytes.TrimSpace(payload), "sequence_number"); seq.Exists() {
				g.nextSequence = int(seq.Int()) + 1
			}
		}
		if bytes.HasPrefix(out, []byte("event:")) {
			_, _ = c.Writer.Write([]byte("\n"))
		}
		_, _ = c.Writer.Write(out)
		_, _ = c.Writer.Write([]byte("\n"))
	}
}

// ensure writes a terminal event when nothing terminal was emitted, so the turn
// always ends with an event the client recognises.
func (g *responsesTerminalGuard) ensure(c *gin.Context, reason string) {
	if g.emitted {
		return
	}
	g.emitted = true
	if g.strict {
		_, _ = fmt.Fprintf(c.Writer, "\nevent: response.failed\ndata: %s\n\n", buildResponsesFailedBody(reason, g.nextSequence))
		return
	}
	_, _ = fmt.Fprintf(c.Writer, "\nevent: error\ndata: %s\n\n", handlersBuildResponsesErrorBody(reason, g.nextSequence))
}

// responsesOutputIsTerminal reports whether converter output carries a
// terminal response event. Only the SSE event name or the payload type
// counts; the same words inside assistant text must not.
func responsesOutputIsTerminal(out []byte) bool {
	if bytes.HasPrefix(out, []byte("event: error")) {
		return true
	}
	for _, line := range bytes.Split(out, []byte("\n")) {
		if name, ok := bytes.CutPrefix(line, []byte("event:")); ok {
			switch string(bytes.TrimSpace(name)) {
			case "response.completed", "response.incomplete", "response.failed", "response.error":
				return true
			}
		}
	}
	if _, payload, ok := bytes.Cut(out, []byte("\ndata: ")); ok {
		switch ojson.GetBytes(bytes.TrimSpace(payload), "type").String() {
		case "response.completed", "response.incomplete", "response.failed", "response.error", "error":
			return true
		}
	}
	return false
}

// handlersBuildResponsesErrorBody renders the error payload body.
func handlersBuildResponsesErrorBody(reason string, sequence int) string {
	return fmt.Sprintf(`{"type":"error","sequence_number":%d,"code":%d,"message":%q}`, sequence, http.StatusBadGateway, reason)
}

// buildResponsesFailedBody renders a response.failed payload.
func buildResponsesFailedBody(reason string, sequence int) string {
	return fmt.Sprintf(
		`{"type":"response.failed","sequence_number":%d,"response":{"object":"response","status":"failed","error":{"code":"upstream_error","message":%q}}}`,
		sequence, reason)
}
