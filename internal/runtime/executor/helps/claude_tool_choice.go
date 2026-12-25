package helps

import (
	"github.com/MoeForge/moego/ojson"
	"github.com/MoeForge/moego/regexp"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

// claudeNoForcedToolUseModel lists the models whose catalog capability rejects
// a forced tool_choice: Opus/Sonnet 5.5 and 5.6, Fable/Mythos 5.1 and 5.2.
var claudeNoForcedToolUseModel = regexp.MustCompile(`^(?:claude-(opus|sonnet)-5-(5|6)|claude-(fable|mythos)-5-(1|2))(?:-(high|reasoning))?(?:-[0-9]{8})?(?:\[[^\[\]]+\])?$`)

// NormalizeClaudeToolChoice downgrades forced tool use on models that reject it to auto.
// Use the routed upstream model, not the payload model, and run before thinking
// preparation so forced-mode cleanup cannot discard thinking or signed history.
// Delegated providers keep their own tool-choice contract. User payload rules
// must run afterwards and remain authoritative.
func NormalizeClaudeToolChoice(provider, model string, payload []byte) []byte {
	if len(payload) == 0 || provider != "claude" {
		return payload
	}
	doc := ojson.NewDoc(payload)
	if !NormalizeClaudeToolChoiceDoc(provider, model, doc) {
		return payload
	}
	return doc.Bytes()
}

// NormalizeClaudeToolChoiceDoc downgrades forced tool use on models that reject it to auto in place on doc.
func NormalizeClaudeToolChoiceDoc(provider, model string, doc *ojson.Doc) bool {
	if doc == nil || doc.Len() == 0 || provider != "claude" {
		return false
	}
	// Ignore the provider namespace for matching only; the upstream ID stays intact.
	model = stripModelProviderPrefix(normalizeModelName(model))
	if !claudeNoForcedToolUseModel.MatchString(model) {
		return false
	}
	switch doc.Get("tool_choice.type").String() {
	case "any", "tool":
		_ = doc.Set("tool_choice.type", "auto")
		_ = util.DeleteJSONDocIfExists(doc, "tool_choice.name")
		return true
	}
	return false
}
