package executor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"github.com/MoeForge/moego/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// claudeMessageThreadAnchorTTL is the allowed age of a stored anchor.
const claudeMessageThreadAnchorTTL = 5 * time.Minute

// claudeMessageThreadAnchor is the state captured for one completed turn.
type claudeMessageThreadAnchor struct {
	identity         string
	session          string
	messageID        string
	completedAt      time.Time
	messageCount     int
	messageHashes    []string
	replyFingerprint string
	fixedFingerprint string
}

type claudeMessageThreadStore struct {
	mu      sync.Mutex
	entries map[string]claudeMessageThreadAnchor
}

func newClaudeMessageThreadStore() *claudeMessageThreadStore {
	return &claudeMessageThreadStore{entries: make(map[string]claudeMessageThreadAnchor)}
}

func (s *claudeMessageThreadStore) key(identity, session string) string {
	return identity + "\x00" + session
}

func (s *claudeMessageThreadStore) get(identity, session string, now time.Time) (claudeMessageThreadAnchor, bool) {
	if s == nil {
		return claudeMessageThreadAnchor{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.entries[s.key(identity, session)]
	if !ok {
		return claudeMessageThreadAnchor{}, false
	}
	if now.Sub(a.completedAt) > claudeMessageThreadAnchorTTL {
		delete(s.entries, s.key(identity, session))
		return claudeMessageThreadAnchor{}, false
	}
	return a, true
}

func (s *claudeMessageThreadStore) set(a claudeMessageThreadAnchor) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = make(map[string]claudeMessageThreadAnchor)
	}
	for key, entry := range s.entries {
		if a.completedAt.Sub(entry.completedAt) > claudeMessageThreadAnchorTTL {
			delete(s.entries, key)
		}
	}
	s.entries[s.key(a.identity, a.session)] = a
}

// claudeMessageThreadRejected reports the statuses that can mean Anthropic no
// longer accepts a thread continuation. Rate limits and auth errors are not
// about the thread, so they keep the normal error path.
func claudeMessageThreadRejected(status int) bool {
	return status == http.StatusBadRequest || status == http.StatusNotFound
}

// claudeMessageThreadTurnState captures per-request state for committing an anchor.
type claudeMessageThreadTurnState struct {
	enabled          bool
	applied          bool // auto logic ran
	continued        bool
	identity         string
	session          string
	originalBody     []byte
	anchorMessageID  string
	messageCount     int
	messageHashes    []string
	fixedFingerprint string
}

func claudeMessageThreadEnabled(cfg *config.Config) bool {
	if cfg == nil {
		return config.DefaultClaudeMessageThreadContinuation
	}
	return cfg.Claude.MessageThreadContinuationEnabled()
}

func claudeMessageThreadIdentity(auth *cliproxyauth.Auth, apiKey string) string {
	id := claudeDiagnosticsCredentialIdentity(auth)
	if id != "" {
		return id
	}
	if key := strings.TrimSpace(apiKey); key != "" {
		return "key:" + kvHash(key)
	}
	return ""
}

func kvHash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:8])
}

func claudeMessageThreadSessionKey(incoming http.Header, doc *ojson.Doc, body []byte) string {
	if v := strings.TrimSpace(incoming.Get("X-Claude-Code-Session-Id")); v != "" {
		return v
	}
	sid := ojson.GetBytesNoCopy(body, "metadata.user_id")
	if sid.Exists() {
		parsed := ojson.ParseBytes([]byte(sid.String()))
		if v := strings.TrimSpace(parsed.Get("session_id").String()); v != "" {
			return v
		}
	}
	// Fallback: hash of first message.
	msgs := ojson.GetBytesNoCopy(body, "messages")
	if msgs.IsArray() {
		arr := msgs.Array()
		if len(arr) > 0 {
			h := sha256.Sum256([]byte(arr[0].Raw))
			return hex.EncodeToString(h[:])
		}
	}
	return ""
}

func claudeMessageHashes(doc *ojson.Doc) []string {
	msgs := doc.Get("messages")
	if !msgs.IsArray() {
		return nil
	}
	out := make([]string, 0, len(msgs.Array()))
	for _, m := range msgs.Array() {
		h := sha256.Sum256([]byte(m.Raw))
		out = append(out, hex.EncodeToString(h[:]))
	}
	return out
}

func claudeFixedFingerprint(doc *ojson.Doc) string {
	var parts []string
	for _, field := range []string{"model", "system", "tools", "thinking", "tool_choice", "max_tokens", "temperature", "top_p", "top_k", "effort"} {
		v := doc.Get(field)
		if v.Exists() {
			parts = append(parts, field+"="+v.Raw)
		}
	}
	h := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(h[:])
}

// claudeReplyFingerprint computes a fingerprint of an assistant message's content.
// The content JSON is canonicalized (sorted keys) so that reconstructed SSE
// content matches the original upstream content byte-for-byte at the semantic level.
func claudeReplyFingerprint(role, contentRaw string) string {
	canonical := contentRaw
	if bytes := []byte(strings.TrimSpace(contentRaw)); len(bytes) > 0 && (bytes[0] == '[' || bytes[0] == '{') {
		var v any
		if err := json.Unmarshal(bytes, &v); err == nil {
			if b, err := json.Marshal(v); err == nil {
				canonical = string(b)
			}
		}
	}
	h := sha256.Sum256([]byte(role + "\x00" + canonical))
	return hex.EncodeToString(h[:])
}

// claudeReplyFingerprintFromResponse extracts the assistant reply fingerprint from a non-stream response.
func claudeReplyFingerprintFromResponse(data []byte) string {
	if !ojson.ValidBytes(data) {
		return ""
	}
	role := ojson.GetBytesNoCopy(data, "role").String()
	if role == "" {
		role = "assistant"
	}
	content := ojson.GetBytesNoCopy(data, "content")
	if !content.Exists() {
		return ""
	}
	return claudeReplyFingerprint(role, content.Raw)
}

// claudeReplyFingerprintFromSSE extracts the assistant reply fingerprint from an SSE stream.

func claudeMessageThreadEventPayload(event []byte) []byte {
	var lines [][]byte
	for _, line := range bytes.Split(event, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if bytes.HasPrefix(line, []byte("data:")) {
			lines = append(lines, bytes.TrimSpace(line[len("data:"):]))
		}
	}
	if len(lines) == 0 {
		return bytes.TrimSpace(event)
	}
	return bytes.Join(lines, []byte("\n"))
}

func claudeReplyFingerprintFromSSE(data []byte) string {
	// Reconstruct content blocks.
	type block struct {
		typ  string
		id   string
		name string
		text strings.Builder
		json strings.Builder
	}
	blocks := map[int]*block{}
	var order []int
	var role string = "assistant"

	lines := bytes.Split(data, []byte("\n"))
	var eventBuf bytes.Buffer
	for _, line := range lines {
		eventBuf.Write(line)
		eventBuf.WriteByte('\n')
		if len(bytes.TrimSpace(line)) == 0 {
			payload := claudeMessageThreadEventPayload(eventBuf.Bytes())
			eventBuf.Reset()
			if !bytes.HasPrefix(payload, []byte("{")) || !ojson.ValidBytes(payload) {
				continue
			}
			root := ojson.ParseBytes(payload)
			switch root.Get("type").String() {
			case "message_start":
				if r := root.Get("message.role").String(); r != "" {
					role = r
				}
			case "content_block_start":
				idx := int(root.Get("index").Int())
				cb := root.Get("content_block")
				b := &block{typ: cb.Get("type").String(), id: cb.Get("id").String(), name: cb.Get("name").String()}
				if t := cb.Get("text").String(); t != "" {
					b.text.WriteString(t)
				}
				if b.typ == "" {
					b.typ = "text"
				}
				blocks[idx] = b
				order = append(order, idx)
			case "content_block_delta":
				idx := int(root.Get("index").Int())
				b, ok := blocks[idx]
				if !ok {
					b = &block{typ: "text"}
					blocks[idx] = b
					order = append(order, idx)
				}
				delta := root.Get("delta")
				switch delta.Get("type").String() {
				case "text_delta":
					b.text.WriteString(delta.Get("text").String())
				case "input_json_delta":
					b.json.WriteString(delta.Get("partial_json").String())
				}
			}
		}
	}
	if eventBuf.Len() > 0 {
		payload := claudeMessageThreadEventPayload(eventBuf.Bytes())
		if bytes.HasPrefix(payload, []byte("{")) && ojson.ValidBytes(payload) {
			root := ojson.ParseBytes(payload)
			if root.Get("type").String() == "content_block_start" {
				// already handled in loop mostly; skip
			}
		}
	}

	// Build content array JSON.
	var contentBlocks []map[string]any
	seen := make(map[int]bool)
	for _, idx := range order {
		if seen[idx] {
			continue
		}
		seen[idx] = true
		b := blocks[idx]
		if b == nil {
			continue
		}
		switch b.typ {
		case "text":
			contentBlocks = append(contentBlocks, map[string]any{"type": "text", "text": b.text.String()})
		case "tool_use":
			input := map[string]any{}
			if b.json.Len() > 0 {
				_ = json.Unmarshal([]byte(b.json.String()), &input)
			}
			contentBlocks = append(contentBlocks, map[string]any{"type": "tool_use", "id": b.id, "name": b.name, "input": input})
		default:
			contentBlocks = append(contentBlocks, map[string]any{"type": b.typ})
		}
	}
	if len(contentBlocks) == 0 {
		// fallback: try to find any text
	}
	raw, _ := json.Marshal(contentBlocks)
	return claudeReplyFingerprint(role, string(raw))
}

// prepareClaudeMessageThread decides whether to continue and transforms doc in place.
// Returns the turn state. Caller must store anchor on success using response message ID.
func (e *ClaudeExecutor) prepareClaudeMessageThread(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	apiKey, baseURL string,
	doc *ojson.Doc,
	incoming http.Header,
	now time.Time,
) claudeMessageThreadTurnState {
	state := claudeMessageThreadTurnState{enabled: false}
	if claudeMessageThreadResend(ctx) {
		return state
	}
	if !claudeMessageThreadEnabled(e.cfg) {
		return state
	}
	if !isClaudeOAuthToken(apiKey) {
		return state
	}
	if !isAnthropicUpstreamBase(baseURL) {
		return state
	}
	if doc == nil || !doc.Get("messages").IsArray() {
		return state
	}
	// If client manages thread itself, skip.
	if doc.Get("thread").IsObject() {
		return state
	}
	identity := claudeMessageThreadIdentity(auth, apiKey)
	if identity == "" {
		return state
	}
	session := claudeMessageThreadSessionKey(incoming, doc, doc.Bytes())
	if session == "" {
		return state
	}
	state.enabled = true
	state.applied = true
	state.identity = identity
	state.session = session

	state.originalBody = bytes.Clone(doc.Bytes())

	// Look up anchor.
	anchor, hasAnchor := e.messageThreadStore().get(identity, session, now)
	msgs := doc.Get("messages").Array()
	currentHashes := claudeMessageHashes(doc)
	currentFixed := claudeFixedFingerprint(doc)

	canContinue := false
	if hasAnchor {
		// expiry already handled by get
		if anchor.identity == identity && len(msgs) >= anchor.messageCount+2 {
			// prefix match
			prefixOK := len(currentHashes) >= anchor.messageCount
			if prefixOK {
				for i := 0; i < anchor.messageCount; i++ {
					if currentHashes[i] != anchor.messageHashes[i] {
						prefixOK = false
						break
					}
				}
			}
			// assistant at anchor.messageCount
			assistantOK := false
			if prefixOK && anchor.messageCount < len(msgs) {
				if msgs[anchor.messageCount].Get("role").String() == "assistant" {
					assistantOK = true
					// no assistant after
					for i := anchor.messageCount + 1; i < len(msgs); i++ {
						if msgs[i].Get("role").String() == "assistant" {
							assistantOK = false
							break
						}
					}
				}
			}
			// reply fingerprint
			replyOK := false
			rp := ""
			if assistantOK {
				rp = claudeReplyFingerprint("assistant", msgs[anchor.messageCount].Get("content").Raw)
				if rp == anchor.replyFingerprint {
					replyOK = true
				}
			}
			// fixed fingerprint
			fixedOK := currentFixed == anchor.fixedFingerprint
			if prefixOK && assistantOK && replyOK && fixedOK {
				canContinue = true
			}

		}
	}

	if canContinue {
		// Transform to continue.
		deltaStart := anchor.messageCount + 1
		deltaMsgs := msgs[deltaStart:]
		// Build messages array with only delta.
		var arr []byte
		arr = append(arr, '[')
		for i, m := range deltaMsgs {
			if i > 0 {
				arr = append(arr, ',')
			}
			arr = append(arr, []byte(m.Raw)...)
		}
		arr = append(arr, ']')
		_ = doc.SetRawBytes("messages", arr)
		// Remove system and tools.
		_ = doc.Delete("system")
		_ = doc.Delete("tools")
		// Set thread continue.
		threadVal := `{"type":"continue","previous_message_id":` + jsonString(anchor.messageID) + `}`
		_ = doc.SetRawBytes("thread", []byte(threadVal))
		// diagnostics.previous_message_id set by existing diagnostics injection? The existing code injects diagnostics with previousMessageID from continuity, not our anchor. We override here.
		diagVal := `{"previous_message_id":` + jsonString(anchor.messageID) + `}`
		_ = doc.SetRawBytes("diagnostics", []byte(diagVal))

		state.continued = true
		state.anchorMessageID = anchor.messageID
		state.messageCount = len(currentHashes) // full conversation count for new anchor later
		state.messageHashes = currentHashes
		state.fixedFingerprint = currentFixed
		return state
	}

	// Create: add thread create.
	_ = doc.SetRawBytes("thread", []byte(`{"type":"create"}`))
	state.continued = false
	state.messageCount = len(currentHashes)
	state.messageHashes = currentHashes
	state.fixedFingerprint = currentFixed
	return state
}

func (e *ClaudeExecutor) messageThreadStore() *claudeMessageThreadStore {
	if e == nil {
		return newClaudeMessageThreadStore()
	}
	if e.messageThreads == nil {
		e.messageThreads = newClaudeMessageThreadStore()
	}
	return e.messageThreads
}

func (e *ClaudeExecutor) storeClaudeMessageThreadAnchor(state claudeMessageThreadTurnState, messageID, replyFP string, now time.Time) {
	if !state.applied || !state.enabled {
		return
	}
	if messageID == "" {
		return
	}
	a := claudeMessageThreadAnchor{
		identity:         state.identity,
		session:          state.session,
		messageID:        messageID,
		completedAt:      now,
		messageCount:     state.messageCount,
		messageHashes:    state.messageHashes,
		replyFingerprint: replyFP,
		fixedFingerprint: state.fixedFingerprint,
	}
	e.messageThreadStore().set(a)
}

// isAnthropicUpstreamBase is defined elsewhere; reuse.

type claudeMessageThreadResendKey struct{}

func claudeMessageThreadResend(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(claudeMessageThreadResendKey{}).(bool)
	return v
}
