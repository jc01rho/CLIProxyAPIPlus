package executor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// Refusal fallback modes, matching cortexkit's refusal-fallback modes.
const (
	claudeRefusalFallbackModeClient = "client"
	claudeRefusalFallbackModeServer = "server"
	claudeRefusalFallbackModeOff    = "off"

	// defaultClaudeRefusalFallbackMode is the single source of truth for the
	// default mode when nothing is configured.
	// Off by default: client mode holds an OAuth stream until a refusal is ruled
	// out, so it is opt-in.
	defaultClaudeRefusalFallbackMode = claudeRefusalFallbackModeOff
)

// resolveClaudeRefusalFallbackMode resolves the effective mode from config,
// keeping the legacy server-side-fallback bool compatible.
func resolveClaudeRefusalFallbackMode(cfg *config.Config) string {
	if cfg != nil {
		mode := strings.ToLower(strings.TrimSpace(cfg.Claude.RefusalFallbackMode))
		switch mode {
		case claudeRefusalFallbackModeClient, claudeRefusalFallbackModeServer, claudeRefusalFallbackModeOff:
			return mode
		}
		if cfg.Claude.ServerSideFallback {
			return claudeRefusalFallbackModeServer
		}
	}
	return defaultClaudeRefusalFallbackMode
}

// normalizeRefusalFallbackModel strips the [1m] qualifier and a trailing
// YYYYMMDD date suffix so route lookups match the capability table rows.
func normalizeRefusalFallbackModel(model string) string {
	m := claudeCanonicalModel(model)
	m = strings.TrimSuffix(m, "[1m]")
	if len(m) > 9 {
		parts := strings.Split(m, "-")
		if len(parts) > 1 {
			last := parts[len(parts)-1]
			if len(last) == 8 {
				allDigits := true
				for i := 0; i < len(last); i++ {
					if last[i] < '0' || last[i] > '9' {
						allDigits = false
						break
					}
				}
				if allDigits {
					m = strings.Join(parts[:len(parts)-1], "-")
				}
			}
		}
	}
	return m
}

// claudeRefusalFallbackRoute returns the target model list for a source model
// and refusal category, matching cortexkit's seeded capability table.
func claudeRefusalFallbackRoute(sourceModel, category string) []string {
	canonical := normalizeRefusalFallbackModel(sourceModel)
	category = strings.ToLower(strings.TrimSpace(category))
	switch canonical {
	case "claude-fable-5", "claude-fable-5-1", "claude-fable-5-2":
		switch category {
		case "bio":
			return []string{"claude-opus-5", "claude-opus-4-8"}
		case "cyber":
			return []string{"claude-opus-4-8", "claude-opus-5"}
		}
	case "claude-opus-5":
		switch category {
		case "bio", "cyber":
			return []string{"claude-opus-4-8"}
		}
	case "claude-opus-5-5":
		switch category {
		case "bio", "cyber":
			return []string{"claude-opus-4-8", "claude-opus-5"}
		case "cryptanalysis", "frontier_llm":
			return []string{"claude-opus-5"}
		}
	case "claude-opus-5-6":
		switch category {
		case "bio":
			return []string{"claude-opus-5", "claude-opus-4-8"}
		case "cyber":
			return []string{"claude-opus-4-8", "claude-opus-5"}
		case "cryptanalysis", "frontier_llm":
			return []string{"claude-opus-5-5"}
		}
	case "claude-sonnet-5-6":
		switch category {
		case "bio", "cryptanalysis":
			return []string{"claude-sonnet-5-5"}
		}
	}
	return nil
}

// fitRefusalFallbackMaxTokens returns the clamped max_tokens for a target or -1 if no fit.
func fitRefusalFallbackMaxTokens(targetModel string, body []byte, inputTokens int) int {
	const contextWindow = 1_000_000
	const maxOutputTokens = 128_000
	doc := ojson.NewDoc(body)
	requested := int(doc.Get("max_tokens").Int())
	if requested < 1 {
		return -1
	}
	maxTokens := requested
	if maxTokens > maxOutputTokens {
		maxTokens = maxOutputTokens
	}
	budget := 0
	thinking := doc.Get("thinking")
	if thinking.Exists() && thinking.Type == ojson.JSON {
		budget = int(thinking.Get("budget_tokens").Int())
	}
	if budget >= maxTokens {
		return -1
	}
	if inputTokens+maxTokens > contextWindow {
		return -1
	}
	return maxTokens
}

// measuredRefusalInputTokens sums input/cache tokens from a usage object.
func measuredRefusalInputTokens(usage map[string]any) int {
	total := 0
	has := false
	for _, field := range []string{"input_tokens", "cache_read_input_tokens", "cache_creation_input_tokens"} {
		v, ok := usage[field]
		if !ok || v == nil {
			continue
		}
		var n float64
		switch tv := v.(type) {
		case float64:
			n = tv
		case int:
			n = float64(tv)
		case int64:
			n = float64(tv)
		default:
			return -1
		}
		if n < 0 {
			return -1
		}
		total += int(n)
		has = true
	}
	if !has {
		return -1
	}
	return total
}

// measuredRefusalInputTokensFromBytes extracts usage from a response body (non-stream or SSE) and returns summed tokens or -1.
func measuredRefusalInputTokensFromBytes(data []byte) int {
	// try top-level usage
	u := ojson.GetBytesNoCopy(data, "usage")
	if u.Exists() && u.Type == ojson.JSON {
		m := map[string]any{}
		u.ForEach(func(k, v ojson.Result) bool {
			if v.Type == ojson.Number {
				m[k.String()] = int(v.Int())
			}
			return true
		})
		if n := measuredRefusalInputTokens(m); n >= 0 {
			return n
		}
	}
	// try SSE message_delta usage merged with message_start usage; approximate by scanning last usage
	// fallback: scan all "usage" objects
	best := -1
	for _, line := range bytes.Split(data, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if !bytes.HasPrefix(trimmed, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(trimmed[len("data:"):])
		if !ojson.ValidBytes(payload) {
			continue
		}
		// message_start
		msgUsage := ojson.GetBytesNoCopy(payload, "message.usage")
		if msgUsage.Exists() && msgUsage.Type == ojson.JSON {
			m := map[string]any{}
			msgUsage.ForEach(func(k, v ojson.Result) bool {
				if v.Type == ojson.Number {
					m[k.String()] = int(v.Int())
				}
				return true
			})
			if n := measuredRefusalInputTokens(m); n >= 0 {
				best = n
			}
		}
		deltaUsage := ojson.GetBytesNoCopy(payload, "usage")
		if deltaUsage.Exists() && deltaUsage.Type == ojson.JSON && ojson.GetBytesNoCopy(payload, "type").String() == "message_delta" {
			// merge with best? approximate: use delta usage if it has input_tokens
			m := map[string]any{}
			deltaUsage.ForEach(func(k, v ojson.Result) bool {
				if v.Type == ojson.Number {
					m[k.String()] = int(v.Int())
				}
				return true
			})
			if _, ok := m["input_tokens"]; ok {
				if n := measuredRefusalInputTokens(m); n >= 0 {
					// merge cache from best not tracked; use delta alone if complete
					if m["cache_read_input_tokens"] == nil && m["cache_creation_input_tokens"] == nil {
						// keep best's cache? skip; use best if larger
					} else {
						best = n
					}
				}
			}
		}
	}
	if best >= 0 {
		return best
	}
	return -1
}

// hasEffortMarkers reports whether body carries per-message effort markers.
func hasRefusalEffortMarkers(body []byte) bool {
	doc := ojson.NewDoc(body)
	msgs := doc.Get("messages")
	if !msgs.IsArray() {
		return false
	}
	for _, m := range msgs.Array() {
		oc := m.Get("output_config")
		if oc.Exists() && oc.Type == ojson.JSON && oc.Get("effort").Exists() {
			return true
		}
	}
	return false
}

// foldRefusalFallbackEffort folds per-message effort into newest user turn (mutates a new doc).
func foldRefusalFallbackEffortBytes(sourceModel string, body []byte) []byte {
	doc := ojson.NewDoc(body)
	msgs := doc.Get("messages")
	if !msgs.IsArray() {
		return body
	}
	// Rebuild messages
	type msgMap = map[string]any
	_ = msgMap{}
	// We'll operate on raw JSON via ojson: collect folded messages as bytes.
	// Simpler: use ojson doc manipulation.
	// Find effort in newest user turn.
	// Implementation: remove effort from all messages' output_config; set top-level output_config.effort.
	var activeEffort string
	newestUserEffort := ""
	removed := false
	arr := msgs.Array()
	for _, m := range arr {
		oc := m.Get("output_config")
		hasEffort := oc.Exists() && oc.Type == ojson.JSON && oc.Get("effort").Type == ojson.String
		if hasEffort {
			activeEffort = oc.Get("effort").String()
			removed = true
		}
		if m.Get("role").String() == "user" {
			newestUserEffort = activeEffort
		}
	}
	_ = removed
	_ = newestUserEffort
	// This approach with ojson.Result slices is awkward; fall back to string-based rebuild is risky.
	// Instead, do a simpler mutation: just set top-level output_config.effort and delete per-message effort via paths.
	// Re-run cleanly using doc paths.
	doc2 := ojson.NewDoc(body)
	// delete per-message effort
	msgs2 := doc2.Get("messages")
	if msgs2.IsArray() {
		for i, m := range msgs2.Array() {
			oc := m.Get("output_config")
			if oc.Exists() && oc.Type == ojson.JSON && oc.Get("effort").Exists() {
				_ = doc2.Delete(fmt.Sprintf("messages.%d.output_config.effort", i))
			}
		}
	}
	// set top-level effort
	effort := newestUserEffort
	if effort == "" {
		effort = ojson.GetBytesNoCopy(body, "output_config.effort").String()
	}
	if effort == "" {
		effort = "high"
	}
	if !doc2.Get("output_config").Exists() {
		_ = doc2.SetRawBytes("output_config", []byte(`{}`))
	}
	_ = doc2.Set("output_config.effort", effort)
	_ = removed
	_ = sourceModel
	return doc2.Bytes()
}

// redactClaudeRefusalCredit strips fallback_credit_token from stop_details in a body.
func redactClaudeRefusalCredit(body []byte) []byte {
	if !bytes.Contains(body, []byte("fallback_credit_token")) {
		return body
	}
	doc := ojson.NewDoc(body)
	// top-level stop_details
	_ = doc.Delete("stop_details.fallback_credit_token")
	// delta.stop_details (SSE)
	// find message_delta frames? For a full SSE blob, we can't easily path. Do string replace as fallback.
	// For non-stream JSON, path delta.stop_details.fallback_credit_token
	_ = doc.Delete("delta.stop_details.fallback_credit_token")
	out := doc.Bytes()
	// Also handle SSE frames: remove "fallback_credit_token":"..." from any stop_details.
	// Simple targeted removal via bytes replace is risky; instead leave SSE credit redaction to caller per-event.
	return out
}

// redactClaudeRefusalCreditSSE redacts credit token from a single SSE event's data.
func redactClaudeRefusalCreditSSE(event []byte) []byte {
	if !bytes.Contains(event, []byte("fallback_credit_token")) {
		return event
	}
	// parse data lines
	lines := bytes.Split(event, []byte("\n"))
	for i, line := range lines {
		trimmed := bytes.TrimSpace(line)
		if !bytes.HasPrefix(trimmed, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(trimmed[len("data:"):])
		if !ojson.ValidBytes(payload) {
			continue
		}
		doc := ojson.NewDoc(payload)
		changed := false
		if doc.Delete("delta.stop_details.fallback_credit_token") == nil {
			changed = true
		}
		if doc.Delete("stop_details.fallback_credit_token") == nil {
			changed = true
		}
		if changed {
			newPayload := doc.Bytes()
			// rebuild line preserving "data: " prefix
			prefix := line[:len(line)-len(trimmed)] // leading whitespace
			_ = prefix
			// find the "data:" in original line
			idx := bytes.Index(line, []byte("data:"))
			if idx >= 0 {
				lead := line[:idx]
				lines[i] = append(append([]byte{}, lead...), append([]byte("data: "), newPayload...)...)
				// preserve trailing? no
			}
		}
	}
	return bytes.Join(lines, []byte("\n"))
}

// isClaudeRefusalResponse reports whether data represents a refusal (policy or plain).
func isClaudeRefusalResponse(data []byte) bool {
	_, blocked := clienterror.ClaudePolicyRefusalMessage(data)
	if blocked {
		return true
	}
	// SSE: check any message_delta with refusal
	for _, line := range bytes.Split(data, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if !bytes.HasPrefix(trimmed, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(trimmed[len("data:"):])
		if !ojson.ValidBytes(payload) {
			continue
		}
		if msg, ok := clienterror.ClaudePolicyRefusalMessage(payload); ok && msg != "" {
			// ensure it's a refusal stop
			return true
		}
	}
	return false
}

// refusalCategoryFromData extracts the category from a refusal response.
func refusalCategoryFromData(data []byte) string {
	// non-stream
	cat := ojson.GetBytesNoCopy(data, "stop_details.category").String()
	if cat == "" {
		cat = ojson.GetBytesNoCopy(data, "delta.stop_details.category").String()
	}
	if cat != "" {
		return strings.ToLower(strings.TrimSpace(cat))
	}
	// SSE scan
	for _, line := range bytes.Split(data, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if !bytes.HasPrefix(trimmed, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(trimmed[len("data:"):])
		if !ojson.ValidBytes(payload) {
			continue
		}
		c := ojson.GetBytesNoCopy(payload, "delta.stop_details.category").String()
		if c == "" {
			c = ojson.GetBytesNoCopy(payload, "stop_details.category").String()
		}
		if c != "" {
			return strings.ToLower(strings.TrimSpace(c))
		}
	}
	return ""
}

// refusalCreditFromData extracts fallback_credit_token from a refusal.
func refusalCreditFromData(data []byte) string {
	tok := ojson.GetBytesNoCopy(data, "stop_details.fallback_credit_token").String()
	if tok == "" {
		tok = ojson.GetBytesNoCopy(data, "delta.stop_details.fallback_credit_token").String()
	}
	if tok != "" {
		return tok
	}
	for _, line := range bytes.Split(data, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if !bytes.HasPrefix(trimmed, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(trimmed[len("data:"):])
		if !ojson.ValidBytes(payload) {
			continue
		}
		t := ojson.GetBytesNoCopy(payload, "delta.stop_details.fallback_credit_token").String()
		if t == "" {
			t = ojson.GetBytesNoCopy(payload, "stop_details.fallback_credit_token").String()
		}
		if t != "" {
			return t
		}
	}
	return ""
}

// refusalHasPrefillClaim reports fallback_has_prefill_claim.
func refusalHasPrefillClaim(data []byte) bool {
	for _, path := range []string{"stop_details.fallback_has_prefill_claim", "delta.stop_details.fallback_has_prefill_claim"} {
		if ojson.GetBytesNoCopy(data, path).Bool() {
			return true
		}
	}
	for _, line := range bytes.Split(data, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if !bytes.HasPrefix(trimmed, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(trimmed[len("data:"):])
		if !ojson.ValidBytes(payload) {
			continue
		}
		for _, path := range []string{"delta.stop_details.fallback_has_prefill_claim", "stop_details.fallback_has_prefill_claim"} {
			if ojson.GetBytesNoCopy(payload, path).Bool() {
				return true
			}
		}
	}
	return false
}

// hasForwardedContentInRefusal is approximated by checking if response had text/tool blocks.
func refusalHadForwardedContent(data []byte) bool {
	// non-stream: content array non-empty
	if ojson.GetBytesNoCopy(data, "content.0").Exists() {
		return true
	}
	// SSE: any content_block_start before refusal
	for _, line := range bytes.Split(data, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if !bytes.HasPrefix(trimmed, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(trimmed[len("data:"):])
		if !ojson.ValidBytes(payload) {
			continue
		}
		if ojson.GetBytesNoCopy(payload, "type").String() == "content_block_start" {
			// if it's not the refusal block itself? We can't easily know; treat any content block as content.
			bt := ojson.GetBytesNoCopy(payload, "content_block.type").String()
			if bt != "" && bt != "refusal" {
				return true
			}
		}
	}
	return false
}

// refusalHadForwardedToolUse checks for tool_use blocks.
func refusalHadForwardedToolUse(data []byte) bool {
	if bytes.Contains(data, []byte(`"type":"tool_use"`)) || bytes.Contains(data, []byte(`"type": "tool_use"`)) {
		return true
	}
	return false
}

// buildClaudeRefusalRetryBody builds the retry body from the source final body.
func buildClaudeRefusalRetryBody(srcBody []byte, target string, maxTokens int, credit string, fold bool, sourceModel string) []byte {
	doc := ojson.NewDoc(srcBody)
	_ = doc.Set("model", target)
	_ = doc.Set("max_tokens", maxTokens)
	_ = doc.Delete("fallbacks")
	if credit != "" && !fold {
		_ = doc.Set("fallback_credit_token", credit)
	} else {
		_ = doc.Delete("fallback_credit_token")
	}
	if fold {
		out := foldRefusalFallbackEffortBytes(sourceModel, doc.Bytes())
		doc = ojson.NewDoc(out)
		_ = doc.Set("model", target)
		_ = doc.Set("max_tokens", maxTokens)
		_ = doc.Delete("fallbacks")
		_ = doc.Delete("fallback_credit_token")
	}
	body := doc.Bytes()
	signed, err := signAnthropicMessagesBody(body)
	if err != nil {
		return body
	}
	return signed
}

// redactClaudeRefusalCreditSSEBlob redacts credit tokens from every SSE event in a blob.
func redactClaudeRefusalCreditSSEBlob(data []byte) []byte {
	events := bytes.Split(data, []byte("\n\n"))
	for i, ev := range events {
		events[i] = redactClaudeRefusalCreditSSE(ev)
	}
	return bytes.Join(events, []byte("\n\n"))
}

// retryClaudeRefusal resends a refused request to the fallback models Anthropic
// lists for the refusal category and returns the first complete reply that is
// not itself a refusal, still in wire form.
func (e *ClaudeExecutor) retryClaudeRefusal(ctx context.Context, auth *cliproxyauth.Auth, client *http.Client, httpReq *http.Request, sentBody, refusal []byte, baseModel string, stream bool) ([]byte, bool) {
	srcModel := ojson.GetBytesNoCopy(sentBody, "model").String()
	if srcModel == "" {
		srcModel = baseModel
	}
	route := claudeRefusalFallbackRoute(srcModel, refusalCategoryFromData(refusal))
	credit := refusalCreditFromData(refusal)
	inputTokens := measuredRefusalInputTokensFromBytes(refusal)
	if route == nil || inputTokens < 0 || refusalHadForwardedToolUse(refusal) {
		return nil, false
	}
	if refusalHadForwardedContent(refusal) && (credit == "" || !refusalHasPrefillClaim(refusal)) {
		return nil, false
	}
	tried := map[string]bool{}
	folded := false
	for ctx.Err() == nil {
		target, maxTokens := "", -1
		for _, model := range route {
			if tried[model] {
				continue
			}
			if fit := fitRefusalFallbackMaxTokens(model, sentBody, inputTokens); fit >= 0 {
				target, maxTokens = model, fit
				break
			}
		}
		if target == "" {
			if folded || !hasRefusalEffortMarkers(sentBody) {
				return nil, false
			}
			folded = true
			continue
		}
		tried[target] = true
		retryBody := buildClaudeRefusalRetryBody(sentBody, target, maxTokens, credit, folded, srcModel)
		if reply, ok := e.sendClaudeRefusalRetry(ctx, auth, client, httpReq, retryBody, stream); ok {
			return reply, true
		}
	}
	return nil, false
}

func (e *ClaudeExecutor) sendClaudeRefusalRetry(ctx context.Context, auth *cliproxyauth.Auth, client *http.Client, httpReq *http.Request, body []byte, stream bool) ([]byte, bool) {
	req := httpReq.Clone(httpReq.Context())
	req.Body = io.NopCloser(bytes.NewReader(body))
	req.ContentLength = int64(len(body))
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	resp, errDo := doClaudeUpstreamRequestWithBody(ctx, e.cfg, auth, true, client, req, body)
	if errDo != nil {
		helps.LogWithRequestID(ctx).Warnf("claude refusal fallback request failed: %v", errDo)
		return nil, false
	}
	decoded, errDecode := decodeResponseBody(resp.Body, claudeResponseContentEncoding(resp.Header))
	if errDecode != nil {
		helps.LogWithRequestID(ctx).Warnf("claude refusal fallback response decode failed: %v", errDecode)
		_ = resp.Body.Close()
		return nil, false
	}
	reply, errRead := io.ReadAll(decoded)
	if errClose := decoded.Close(); errClose != nil {
		log.Errorf("response body close error: %v", errClose)
	}
	if errRead != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		helps.LogWithRequestID(ctx).Warnf("claude refusal fallback failed: status=%d read_error=%v", resp.StatusCode, errRead)
		return nil, false
	}
	if isClaudeRefusalResponse(reply) || (stream && !claudeSSECompletedCleanly(reply)) {
		return nil, false
	}
	return reply, true
}

func claudeSSECompletedCleanly(data []byte) bool {
	var messageID string
	var streamErr error
	completed := false
	for _, event := range bytes.Split(data, []byte("\n\n")) {
		observeClaudeSSEEvent(event, &messageID, &completed, &streamErr)
	}
	return completed && streamErr == nil
}
