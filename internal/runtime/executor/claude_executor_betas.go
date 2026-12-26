package executor

import (
	"slices"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
)

const (
	claudeInterleavedThinkingBeta = "interleaved-thinking-2025-05-14"
	claudeContextManagementBeta   = "context-management-2025-06-27"
	claudePromptCachingScopeBeta  = "prompt-caching-scope-2026-01-05"
	claudeSideQueryBeta           = "claude-code-side-query-2026-09-29"
	// claudeServerSideFallbackDefaultBeta is the beta version that accepts
	// fallbacks:"default". A fallbacks array still needs the 2026-06-01 version.
	claudeServerSideFallbackDefaultBeta = "server-side-fallback-2026-07-01"
)

// The three lists below are what Claude Code 2.1.358 sends per request class,
// as recorded in cortexkit/anthropic-auth 79fc5d6fd (model-capabilities.ts).
// They apply to requests CPA itself dresses as Claude Code. A confirmed native
// client keeps its own list, see claudeCodeCLIBetasForEntrypoint.

// claudePersonaMainBetas is the list of a conversation turn.
var claudePersonaMainBetas = []string{
	claudeCodeBeta,
	claudeOAuthBeta,
	claudeInterleavedThinkingBeta,
	claudeContextManagementBeta,
	claudePromptCachingScopeBeta,
	claudeMidConvToolChangesBeta,
	claudeToolProvenanceBeta,
	claudeThinkingTokenCountBeta,
	claudeAdvancedToolUseBeta,
	claudeMidConvSystemClearAtBeta,
	claudeEffortBeta,
	claudeThinkingBindingBeta,
	claudeThinkingDisplayUpdatesBeta,
	claudeExtendedCacheTTLBeta,
	claudeCacheDiagnosisBeta,
}

// claudePersonaTitleBetas is the list of an auxiliary request that is not a
// one-token quota probe.
var claudePersonaTitleBetas = []string{
	claudeOAuthBeta,
	claudeInterleavedThinkingBeta,
	claudeRedactThinkingBeta,
	claudeContextManagementBeta,
	claudePromptCachingScopeBeta,
	claudeMidConvToolChangesBeta,
	claudeToolProvenanceBeta,
	claudeThinkingTokenCountBeta,
	claudeMidConvSystemClearAtBeta,
	claudeSideQueryBeta,
	claudeEffortBeta,
	claudeCacheDiagnosisBeta,
}

// claudePersonaQuotaBetas is the list of a one-token quota probe.
var claudePersonaQuotaBetas = []string{
	claudeOAuthBeta,
	claudeInterleavedThinkingBeta,
	claudeRedactThinkingBeta,
	claudeContextManagementBeta,
	claudePromptCachingScopeBeta,
}

// claudePersonaBodyBetas are betas a proxied body can need although Claude
// Code's own lists never carry them. They follow the list in this order.
var claudePersonaBodyBetas = []string{
	claudeAdvisorToolBeta,
	claudeInlineToolsBeta,
	claudePerTurnTimingBeta,
	claudeDangerousToolUseBeta,
	claudeFallbackCreditBeta,
	claudePromptCachingEvictBeta,
}

// claudePersonaBetas builds the Anthropic-Beta header of a request CPA sends as
// Claude Code, following cortexkit selectClaudeCodeBetas: the request class
// picks the list, the model adjusts it, and everything the body or the caller
// adds goes to the end, except structured outputs (before cache-diagnosis) and
// the server-side fallback beta (after effort).
//
// callerOrder lists the caller's betas in the order they were sent.
func claudePersonaBetas(body []byte, callerOrder []string, oauthToken bool) string {
	summary := helps.ParseClaudeRequestBodySummary(body)
	return claudePersonaBetasFromSummary(&summary, callerOrder, oauthToken)
}

func claudePersonaBetasFromSummary(summary *helps.ClaudeRequestBodySummary, callerOrder []string, oauthToken bool) string {
	model := summary.Model()
	auxiliary := summary.IsProbeOrHelper()
	baseline := claudePersonaMainBetas
	if auxiliary {
		baseline = claudePersonaTitleBetas
		if summary.IsQuotaProbe() {
			baseline = claudePersonaQuotaBetas
		}
	}

	betas := make([]string, 0, len(baseline)+8)
	add := func(beta string) {
		if beta != "" && !slices.Contains(betas, beta) {
			betas = append(betas, beta)
		}
	}
	codeAfterScope := isClaudeHaiku55Model(model)
	for _, beta := range baseline {
		if beta == claudeCodeBeta && codeAfterScope {
			continue
		}
		if beta == claudeOAuthBeta && !oauthToken {
			continue
		}
		if beta == claudeExtendedCacheTTLBeta && !oauthToken && !summary.Has1hTTL() && !slices.Contains(callerOrder, beta) {
			continue
		}
		add(beta)
		if beta == claudePromptCachingScopeBeta {
			if codeAfterScope && !auxiliary {
				add(claudeCodeBeta)
			}
			if claudePersonaPerTurnControl(model) {
				add(claudePerTurnControlBeta)
			}
		}
	}

	if summary.HasMessageClearAt() {
		add(claudeMidConvSystemClearAtBeta)
	}
	if summary.HasThinkingBlockBinding() {
		add(claudeThinkingBindingBeta)
	}
	if summary.OutputFormatType() == "json_schema" {
		index := slices.Index(betas, claudeCacheDiagnosisBeta)
		if index < 0 {
			index = len(betas)
		}
		betas = slices.Insert(betas, index, claudeStructuredOutputsBeta)
	}
	if fallback := claudePersonaFallbackBeta(model, summary); fallback != "" {
		if index := slices.Index(betas, claudeEffortBeta); index >= 0 {
			betas = slices.Insert(betas, index+1, fallback)
		} else {
			add(fallback)
		}
	}
	for _, beta := range claudePersonaBodyBetas {
		if claudePersonaBodyNeedsBeta(beta, summary, oauthToken) {
			add(beta)
		}
	}
	for _, beta := range callerOrder {
		if claudePersonaForwardsCallerBeta(beta) {
			add(beta)
		}
	}
	if summary.HasThreadObject() {
		add(claudeMessageThreadsBeta)
	}
	return strings.Join(betas, ",")
}

// claudePersonaPerTurnControl reports the models whose recorded lists carry
// per-turn-control-2026-07-01 on every request.
func claudePersonaPerTurnControl(model string) bool {
	return claudeModelHasPerTurnEffort(model) ||
		claudeModelIsAny(model, "claude-mythos-5-1", "claude-mythos-5-2", "claude-opus-5")
}

// claudePersonaFallbackBeta returns the server-side fallback beta for body.
// Claude Code sends it on every request to a model with safety fallbacks, even
// when the body does not ask for one.
func claudePersonaFallbackBeta(model string, summary *helps.ClaudeRequestBodySummary) string {
	if summary.HasFallbacksArray() {
		return claudeServerSideFallbackBeta
	}
	if claudeModelIsAny(model, "claude-fable-5", "claude-fable-5-1", "claude-fable-5-2",
		"claude-opus-5", "claude-opus-5-5", "claude-opus-5-6", "claude-sonnet-5-6") {
		return claudeServerSideFallbackDefaultBeta
	}
	return ""
}

func claudePersonaBodyNeedsBeta(beta string, summary *helps.ClaudeRequestBodySummary, oauthToken bool) bool {
	switch beta {
	case claudeAdvisorToolBeta:
		return summary.HasAdvisorTool()
	case claudeInlineToolsBeta:
		return summary.HasInlineToolAddition()
	case claudePerTurnTimingBeta:
		return claudeIncludePerTurnTimingFromSummary(summary, nil)
	case claudeDangerousToolUseBeta:
		return summary.HasSafeguards()
	case claudeFallbackCreditBeta:
		return summary.HasFallbackCreditToken() ||
			(oauthToken && summary.HasFallbacksArray())
	case claudePromptCachingEvictBeta:
		return summary.HasEvictOnComplete()
	}
	return false
}

// claudePersonaForwardsCallerBeta reports whether a beta the caller named may
// join a persona request. The lists above decide credential- and class-scoped
// betas, so a caller cannot add those; optional features stay available.
func claudePersonaForwardsCallerBeta(beta string) bool {
	switch beta {
	case claudeContext1MBeta, claudeMidConvSystemBeta, claudePerTurnControlBeta, claudePerTurnTimingBeta, claudeInlineToolsBeta,
		claudeAdvisorToolBeta, claudeDangerousToolUseBeta, claudeFallbackCreditBeta, claudeStructuredOutputsBeta,
		claudeThinkingResumptionBeta, claudeAFKModeBeta, claudePromptCachingEvictBeta, claudeMessageThreadsBeta:
		return true
	}
	return false
}

// claudeModelIsAny reports whether model is one of ids, allowing a date, tier
// or bracket suffix but not a longer minor version ("claude-opus-5" does not
// match "claude-opus-5-5").
func claudeModelIsAny(model string, ids ...string) bool {
	model = strings.ReplaceAll(claudeCanonicalModel(model), ".", "-")
	for _, id := range ids {
		rest, found := strings.CutPrefix(model, id)
		if !found {
			continue
		}
		if rest == "" || rest[0] == '[' {
			return true
		}
		if rest[0] != '-' {
			continue
		}
		suffix, _, _ := strings.Cut(rest[1:], "-")
		suffix, _, _ = strings.Cut(suffix, "[")
		if len(suffix) > 2 || strings.Trim(suffix, "0123456789") != "" {
			return true
		}
	}
	return false
}

// claudeCallerBetaOrder lists the caller's betas once each, header first, then
// the ones lifted from the body.
func claudeCallerBetaOrder(incomingBetas string, extraBetas []string) []string {
	order := make([]string, 0, len(extraBetas)+8)
	for _, beta := range append(strings.Split(incomingBetas, ","), extraBetas...) {
		if beta = strings.TrimSpace(beta); beta != "" && !slices.Contains(order, beta) {
			order = append(order, beta)
		}
	}
	return order
}
