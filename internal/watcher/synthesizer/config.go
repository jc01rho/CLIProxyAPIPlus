package synthesizer

import (
	"fmt"
	"strconv"
	"strings"

	kiroauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/kiro"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/diff"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/credentials"
	log "github.com/sirupsen/logrus"
)

// addWeightToAttrs projects the optional credential weight; explicit zero disables selection.
func addWeightToAttrs(weight *int, attrs map[string]string) {
	if weight == nil {
		return
	}
	normalized := *weight
	if normalized <= 0 {
		normalized = 0
	}
	attrs[coreauth.AttributeWeight] = strconv.Itoa(normalized)
}

// ConfigSynthesizer generates Auth entries from configuration API keys.
// It handles Gemini, Interactions, Claude, Codex, xAI, OpenAI-compat, and Vertex-compat providers.
type ConfigSynthesizer struct{}

// NewConfigSynthesizer creates a new ConfigSynthesizer instance.
func NewConfigSynthesizer() *ConfigSynthesizer {
	return &ConfigSynthesizer{}
}

// authProxyConnectionPool converts a per-credential pool override from config into
// the SDK representation carried on the auth record. Values are copied so the auth
// snapshot never aliases a live config field.
func authProxyConnectionPool(pool *config.ProxyConnectionPoolConfig) *coreauth.ProxyConnectionPoolOverride {
	return credentials.ConnectionPoolOverride(pool)
}

// openAICompatConnectionPool resolves the pool override for one OpenAI-compatible
// key: the per-key block wins field by field, so a key that overrides only one value
// keeps inheriting the provider-group default for the rest.
// OpenAICompatConnectionPool resolves the effective connection-pool config for an OpenAI-compatible entry.
func OpenAICompatConnectionPool(compat *config.OpenAICompatibility, entry *config.OpenAICompatibilityAPIKey) *config.ProxyConnectionPoolConfig {
	return openAICompatConnectionPool(compat, entry)
}

func openAICompatConnectionPool(compat *config.OpenAICompatibility, entry *config.OpenAICompatibilityAPIKey) *config.ProxyConnectionPoolConfig {
	var group *config.ProxyConnectionPoolConfig
	if compat != nil {
		group = compat.ConnectionPool
	}
	if entry == nil || entry.ConnectionPool == nil {
		return group
	}
	merged := *entry.ConnectionPool
	if group != nil {
		if merged.Enabled == nil {
			merged.Enabled = group.Enabled
		}
		if strings.TrimSpace(merged.IdleConnTimeout) == "" {
			merged.IdleConnTimeout = group.IdleConnTimeout
		}
		if merged.MaxIdleConnsPerHost == nil {
			merged.MaxIdleConnsPerHost = group.MaxIdleConnsPerHost
		}
	}
	return &merged
}

// ConfigCredential retains the exact source position even when an earlier
// entry was filtered. KeyIndex is -1 unless a nested compatibility key was used.
type ConfigCredential struct {
	Auth     *coreauth.Auth
	Family   string
	Index    int
	KeyIndex int
}

// Synthesize generates Auth entries from config API keys.
func (s *ConfigSynthesizer) Synthesize(ctx *SynthesisContext) ([]*coreauth.Auth, error) {
	rows, err := s.ConfigCredentials(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*coreauth.Auth, len(rows))
	for i := range rows {
		out[i] = rows[i].Auth
	}
	return out, nil
}

// ConfigCredentials returns the generated auths and their configuration origins.
func (s *ConfigSynthesizer) ConfigCredentials(ctx *SynthesisContext) ([]ConfigCredential, error) {
	out := make([]ConfigCredential, 0, 32)
	if ctx == nil || ctx.Config == nil {
		return out, nil
	}
	if ctx.IDGenerator == nil {
		local := *ctx
		local.IDGenerator = NewStableIDGenerator()
		ctx = &local
	}
	if errValidate := ctx.Config.ValidateCredentialWeights(); errValidate != nil {
		return nil, fmt.Errorf("synthesize config API key auths: %w", errValidate)
	}

	// Gemini API Keys
	out = append(out, s.synthesizeGeminiKeys(ctx)...)
	// Native Interactions API Keys
	out = append(out, s.synthesizeInteractionsKeys(ctx)...)
	// Claude API Keys
	out = append(out, s.synthesizeClaudeKeys(ctx)...)
	// Codex API Keys
	out = append(out, s.synthesizeCodexKeys(ctx)...)
	// xAI API Keys
	out = append(out, s.synthesizeXAIKeys(ctx)...)
	// Kiro (AWS CodeWhisperer)
	out = append(out, s.synthesizeKiroKeys(ctx)...)
	// CommandCode API Keys
	out = append(out, s.synthesizeCommandCodeKeys(ctx)...)
	// Mistral API Keys
	out = append(out, s.synthesizeMistralKeys(ctx)...)
	// OpenCode API Keys
	out = append(out, s.synthesizeOpenCodeKeys(ctx)...)
	// Mimocode API Keys
	out = append(out, s.synthesizeMimocodeKeys(ctx)...)
	// DeepAI API Keys
	out = append(out, s.synthesizeDeepAIKeys(ctx)...)
	// Minimax API Keys
	out = append(out, s.synthesizeMinimaxKeys(ctx)...)
	// Meta API Keys
	out = append(out, s.synthesizeMetaKeys(ctx)...)

	// OpenAI-compat
	out = append(out, s.synthesizeOpenAICompat(ctx)...)
	// Vertex-compat
	out = append(out, s.synthesizeVertexCompat(ctx)...)

	return out, nil
}

// synthesizeGeminiKeys creates Auth entries for Gemini API keys.
func (s *ConfigSynthesizer) synthesizeGeminiKeys(ctx *SynthesisContext) []ConfigCredential {
	return s.synthesizeGeminiKeyEntries(ctx, ctx.Config.GeminiKey, "gemini:apikey", "gemini", "gemini-apikey", constant.Gemini)
}

// synthesizeInteractionsKeys creates Auth entries for native Interactions API keys.
func (s *ConfigSynthesizer) synthesizeInteractionsKeys(ctx *SynthesisContext) []ConfigCredential {
	return s.synthesizeGeminiKeyEntries(ctx, ctx.Config.InteractionsKey, "gemini-interactions:apikey", "interactions", "interactions-apikey", constant.GeminiInteractions)
}

func (s *ConfigSynthesizer) synthesizeGeminiKeyEntries(ctx *SynthesisContext, entries []config.GeminiKey, idKind, sourceName, label, provider string) []ConfigCredential {
	now := ctx.Now
	idGen := ctx.IDGenerator

	out := make([]ConfigCredential, 0, len(entries))
	for i := range entries {
		entry := entries[i]
		key := strings.TrimSpace(entry.APIKey)
		base := strings.TrimSpace(entry.BaseURL)
		if key == "" && base == "" {
			continue
		}
		prefix := strings.TrimSpace(entry.Prefix)
		proxyURL := strings.TrimSpace(entry.ProxyURL)
		idParts := []string{key, base, proxyURL, prefix, config.FormatSortedHeaders(entry.Headers)}
		if poolID := config.FormatConnectionPoolDedupID(entry.ConnectionPool); poolID != "" {
			idParts = append(idParts, poolID)
		}
		id, token := idGen.Next(idKind, idParts...)
		attrs := map[string]string{
			"source":       fmt.Sprintf("config:%s[%s]", sourceName, token),
			"config_index": strconv.Itoa(i),
		}
		if key != "" {
			attrs["api_key"] = key
		}
		metadata := map[string]any{}
		if entry.DisableCooling != nil {
			metadata["disable_cooling"] = *entry.DisableCooling
		}
		addRequestRetryToMetadata(entry.RequestRetry, metadata)
		addQuotaCooldownToMetadata(entry.QuotaCooldownSeconds, metadata)
		addRequestScopedErrorsToMetadata(entry.RequestScopedErrors, metadata)
		if entry.Priority != 0 {
			attrs["priority"] = strconv.Itoa(entry.Priority)
		}
		credentials.ApplyAccountID(entry.AccountID, attrs)
		credentials.ApplyWeight(entry.Weight, attrs)
		addWeightToAttrs(entry.Weight, attrs)
		if entry.BillingClass != "" {
			attrs["billing_class"] = string(entry.BillingClass)
		}
		if base != "" {
			attrs["base_url"] = base
		}
		credentials.ApplyGeminiOptions(entry, attrs)
		if hash := diff.ComputeGeminiModelsHash(entry.Models); hash != "" {
			attrs["models_hash"] = hash
		}
		addConfigHeadersToAttrs(entry.Headers, attrs)
		a := &coreauth.Auth{
			ID:         id,
			Provider:   provider,
			Label:      label,
			Prefix:     prefix,
			Status:     coreauth.StatusActive,
			ProxyURL:   proxyURL,
			Attributes: attrs,
			Metadata:   metadata,
			CreatedAt:  now,
			UpdatedAt:  now,

			ProxyConnectionPool: authProxyConnectionPool(entry.ConnectionPool),
		}
		ApplyAuthExcludedModelsMeta(a, entry.ExcludedModels, "apikey")
		if len(a.Metadata) == 0 {
			a.Metadata = nil
		}
		out = append(out, ConfigCredential{Auth: a, Family: a.Provider, Index: i, KeyIndex: -1})
	}
	return out
}

// synthesizeClaudeKeys creates Auth entries for Claude API keys.
func (s *ConfigSynthesizer) synthesizeClaudeKeys(ctx *SynthesisContext) []ConfigCredential {
	cfg := ctx.Config
	now := ctx.Now
	idGen := ctx.IDGenerator

	out := make([]ConfigCredential, 0, len(cfg.ClaudeKey))
	for i := range cfg.ClaudeKey {
		ck := cfg.ClaudeKey[i]
		key := strings.TrimSpace(ck.APIKey)
		base := strings.TrimSpace(ck.BaseURL)
		if key == "" && base == "" {
			continue
		}
		prefix := strings.TrimSpace(ck.Prefix)
		proxyURL := strings.TrimSpace(ck.ProxyURL)
		idParts := []string{key, base, proxyURL, prefix, config.FormatSortedHeaders(ck.Headers)}
		if poolID := config.FormatConnectionPoolDedupID(ck.ConnectionPool); poolID != "" {
			idParts = append(idParts, poolID)
		}
		id, token := idGen.Next("claude:apikey", idParts...)
		attrs := map[string]string{
			"source":       fmt.Sprintf("config:claude[%s]", token),
			"config_index": strconv.Itoa(i),
		}
		if key != "" {
			attrs["api_key"] = key
		}
		metadata := map[string]any{}
		if ck.DisableCooling != nil {
			metadata["disable_cooling"] = *ck.DisableCooling
		}
		addRequestRetryToMetadata(ck.RequestRetry, metadata)
		addQuotaCooldownToMetadata(ck.QuotaCooldownSeconds, metadata)
		addRequestScopedErrorsToMetadata(ck.RequestScopedErrors, metadata)
		if ck.Priority != 0 {
			attrs["priority"] = strconv.Itoa(ck.Priority)
		}
		credentials.ApplyAccountID(ck.AccountID, attrs)
		credentials.ApplyWeight(ck.Weight, attrs)
		addWeightToAttrs(ck.Weight, attrs)
		if ck.BillingClass != "" {
			attrs["billing_class"] = string(ck.BillingClass)
		}
		if base != "" {
			attrs["base_url"] = base
		}
		credentials.ApplyClaudeAttributes(ck, attrs)
		if hash := diff.ComputeClaudeModelsHash(ck.Models); hash != "" {
			attrs["models_hash"] = hash
		}
		addConfigHeadersToAttrs(ck.Headers, attrs)
		a := &coreauth.Auth{
			ID:         id,
			Provider:   "claude",
			Label:      "claude-apikey",
			Prefix:     prefix,
			Status:     coreauth.StatusActive,
			ProxyURL:   proxyURL,
			Attributes: attrs,
			Metadata:   metadata,
			CreatedAt:  now,
			UpdatedAt:  now,

			ProxyConnectionPool: authProxyConnectionPool(ck.ConnectionPool),
		}
		ApplyAuthExcludedModelsMeta(a, ck.ExcludedModels, "apikey")
		if len(a.Metadata) == 0 {
			a.Metadata = nil
		}
		out = append(out, ConfigCredential{Auth: a, Family: a.Provider, Index: i, KeyIndex: -1})
	}
	return out
}

// synthesizeCodexKeys creates Auth entries for Codex API keys.
func (s *ConfigSynthesizer) synthesizeCodexKeys(ctx *SynthesisContext) []ConfigCredential {
	return s.synthesizeCodexStyleKeys(ctx, ctx.Config.CodexKey, "codex")
}

// synthesizeXAIKeys creates Auth entries for xAI API keys.
func (s *ConfigSynthesizer) synthesizeXAIKeys(ctx *SynthesisContext) []ConfigCredential {
	return s.synthesizeCodexStyleKeys(ctx, ctx.Config.XAIKey, "xai")
}

// synthesizeMetaKeys creates Auth entries for Meta API keys.
func (s *ConfigSynthesizer) synthesizeMetaKeys(ctx *SynthesisContext) []ConfigCredential {
	return s.synthesizeCodexStyleKeys(ctx, ctx.Config.MetaKey, "meta")
}

func (s *ConfigSynthesizer) synthesizeCodexStyleKeys(ctx *SynthesisContext, entries []config.CodexKey, provider string) []ConfigCredential {
	now := ctx.Now
	idGen := ctx.IDGenerator

	out := make([]ConfigCredential, 0, len(entries))
	for i := range entries {
		entry := entries[i]
		key := strings.TrimSpace(entry.APIKey)
		baseURL := strings.TrimSpace(entry.BaseURL)
		if key == "" && baseURL == "" {
			continue
		}
		prefix := strings.TrimSpace(entry.Prefix)
		proxyURL := strings.TrimSpace(entry.ProxyURL)
		idParts := []string{key, baseURL, proxyURL, prefix, config.FormatSortedHeaders(entry.Headers)}
		if poolID := config.FormatConnectionPoolDedupID(entry.ConnectionPool); poolID != "" {
			idParts = append(idParts, poolID)
		}
		id, token := idGen.Next(provider+":apikey", idParts...)
		attrs := map[string]string{
			"source":       fmt.Sprintf("config:%s[%s]", provider, token),
			"config_index": strconv.Itoa(i),
		}
		if key != "" {
			attrs["api_key"] = key
		}
		metadata := map[string]any{}
		if entry.DisableCooling != nil {
			metadata["disable_cooling"] = *entry.DisableCooling
		}
		if entry.DisableImageGeneration != nil {
			metadata["disable_image_generation"] = entry.DisableImageGeneration.String()
		}
		addRequestRetryToMetadata(entry.RequestRetry, metadata)
		addQuotaCooldownToMetadata(entry.QuotaCooldownSeconds, metadata)
		addRequestScopedErrorsToMetadata(entry.RequestScopedErrors, metadata)
		if entry.Priority != 0 {
			attrs["priority"] = strconv.Itoa(entry.Priority)
		}
		credentials.ApplyAccountID(entry.AccountID, attrs)
		credentials.ApplyWeight(entry.Weight, attrs)
		addWeightToAttrs(entry.Weight, attrs)
		if entry.BillingClass != "" {
			attrs["billing_class"] = string(entry.BillingClass)
		}
		if baseURL != "" {
			attrs["base_url"] = baseURL

		}
		credentials.ApplyCodexOptions(provider, entry, attrs)
		if hash := diff.ComputeCodexModelsHash(entry.Models); hash != "" {
			attrs["models_hash"] = hash
		}
		addConfigHeadersToAttrs(entry.Headers, attrs)
		a := &coreauth.Auth{
			ID:                  id,
			Provider:            provider,
			Label:               provider + "-apikey",
			Prefix:              prefix,
			Status:              coreauth.StatusActive,
			ProxyURL:            strings.TrimSpace(entry.ProxyURL),
			Attributes:          attrs,
			Metadata:            metadata,
			CreatedAt:           now,
			UpdatedAt:           now,
			ProxyConnectionPool: authProxyConnectionPool(entry.ConnectionPool),
		}
		ApplyAuthExcludedModelsMeta(a, entry.ExcludedModels, "apikey")
		if len(a.Metadata) == 0 {
			a.Metadata = nil
		}
		out = append(out, ConfigCredential{Auth: a, Family: a.Provider, Index: i, KeyIndex: -1})
	}
	return out
}

// synthesizeCommandCodeKeys creates Auth entries for CommandCode API keys.
func (s *ConfigSynthesizer) synthesizeCommandCodeKeys(ctx *SynthesisContext) []ConfigCredential {
	cfg := ctx.Config
	now := ctx.Now
	idGen := ctx.IDGenerator

	out := make([]ConfigCredential, 0, len(cfg.CommandCodeKey))
	for i := range cfg.CommandCodeKey {
		ck := cfg.CommandCodeKey[i]
		prefix := strings.TrimSpace(ck.Prefix)

		// Preferred: multiple API keys under a single provider entry.
		createdEntries := 0
		for j := range ck.APIKeyEntries {
			entry := &ck.APIKeyEntries[j]
			key := strings.TrimSpace(entry.APIKey)
			if key == "" {
				continue
			}
			proxyURL := strings.TrimSpace(entry.ProxyURL)
			id, token := idGen.Next("commandcode:apikey", key, ck.BaseURL, proxyURL)
			attrs := map[string]string{
				"source":  fmt.Sprintf("config:commandcode[%s]", token),
				"api_key": key,
			}
			metadata := map[string]any{}
			if ck.DisableCooling {
				metadata["disable_cooling"] = true
			}
			if ck.Priority != 0 {
				attrs["priority"] = strconv.Itoa(ck.Priority)
			}
			if ck.BillingClass != "" {
				attrs["billing_class"] = string(ck.BillingClass)
			}
			if ck.BaseURL != "" {
				attrs["base_url"] = ck.BaseURL
			}
			addWeightToAttrs(entry.Weight, attrs)
			if hash := diff.ComputeCommandCodeModelsHash(ck.Models); hash != "" {
				attrs["models_hash"] = hash
			}
			attrs["runtime_only"] = "true"
			addConfigHeadersToAttrs(ck.Headers, attrs)
			a := &coreauth.Auth{
				ID:         id,
				Provider:   "commandcode",
				Label:      "commandcode-apikey",
				Prefix:     prefix,
				Status:     coreauth.StatusActive,
				ProxyURL:   proxyURL,
				Attributes: attrs,
				Metadata:   metadata,
				CreatedAt:  now,
				UpdatedAt:  now,
			}
			ApplyAuthExcludedModelsMeta(a, ck.ExcludedModels, "apikey")
			if len(a.Metadata) == 0 {
				a.Metadata = nil
			}
			out = append(out, ConfigCredential{Auth: a, Family: a.Provider, Index: i, KeyIndex: j})
			createdEntries++
		}
		if createdEntries > 0 {
			continue
		}

		// Fallback: single API key (legacy format).
		key := strings.TrimSpace(ck.APIKey)
		if key == "" {
			continue
		}
		id, token := idGen.Next("commandcode:apikey", key, ck.BaseURL)
		attrs := map[string]string{
			"source":  fmt.Sprintf("config:commandcode[%s]", token),
			"api_key": key,
		}
		metadata := map[string]any{}
		if ck.DisableCooling {
			metadata["disable_cooling"] = true
		}
		if ck.Priority != 0 {
			attrs["priority"] = strconv.Itoa(ck.Priority)
		}
		if ck.BillingClass != "" {
			attrs["billing_class"] = string(ck.BillingClass)
		}
		if ck.BaseURL != "" {
			attrs["base_url"] = ck.BaseURL
		}
		if hash := diff.ComputeCommandCodeModelsHash(ck.Models); hash != "" {
			attrs["models_hash"] = hash
		}
		attrs["runtime_only"] = "true"
		addConfigHeadersToAttrs(ck.Headers, attrs)
		proxyURL := strings.TrimSpace(ck.ProxyURL)
		a := &coreauth.Auth{
			ID:         id,
			Provider:   "commandcode",
			Label:      "commandcode-apikey",
			Prefix:     prefix,
			Status:     coreauth.StatusActive,
			ProxyURL:   proxyURL,
			Attributes: attrs,
			Metadata:   metadata,
			CreatedAt:  now,
			UpdatedAt:  now,
		}
		ApplyAuthExcludedModelsMeta(a, ck.ExcludedModels, "apikey")
		if len(a.Metadata) == 0 {
			a.Metadata = nil
		}
		out = append(out, ConfigCredential{Auth: a, Family: a.Provider, Index: i, KeyIndex: -1})
	}
	return out
}

// synthesizeOpenCodeKeys creates Auth entries for OpenCode Zen / Go credentials.
// Entries without an api-key are registered with the anonymous "public"
// credential the OpenCode client uses, which is the free-tier path.
func (s *ConfigSynthesizer) synthesizeOpenCodeKeys(ctx *SynthesisContext) []ConfigCredential {
	cfg := ctx.Config
	now := ctx.Now
	idGen := ctx.IDGenerator

	out := make([]ConfigCredential, 0, len(cfg.OpenCodeKey))
	for i := range cfg.OpenCodeKey {
		ok := cfg.OpenCodeKey[i]
		prefix := strings.TrimSpace(ok.Prefix)

		createdEntries := 0
		for j := range ok.APIKeyEntries {
			entry := &ok.APIKeyEntries[j]
			key := strings.TrimSpace(entry.APIKey)
			if key == "" {
				continue
			}
			proxyURL := strings.TrimSpace(entry.ProxyURL)
			id, token := idGen.Next("opencode:apikey", key, ok.BaseURL, proxyURL)
			attrs := map[string]string{
				"source":  fmt.Sprintf("config:opencode[%s]", token),
				"api_key": key,
			}
			metadata := map[string]any{}
			if ok.DisableCooling {
				metadata["disable_cooling"] = true
			}
			if ok.Priority != 0 {
				attrs["priority"] = strconv.Itoa(ok.Priority)
			}
			if ok.BillingClass != "" {
				attrs["billing_class"] = string(ok.BillingClass)
			}
			if ok.BaseURL != "" {
				attrs["base_url"] = ok.BaseURL
			}
			addWeightToAttrs(entry.Weight, attrs)
			if hash := diff.ComputeOpenCodeModelsHash(ok.Models); hash != "" {
				attrs["models_hash"] = hash
			}
			attrs["runtime_only"] = "true"
			addConfigHeadersToAttrs(ok.Headers, attrs)
			a := &coreauth.Auth{
				ID:         id,
				Provider:   "opencode",
				Label:      "opencode-apikey",
				Prefix:     prefix,
				Status:     coreauth.StatusActive,
				ProxyURL:   proxyURL,
				Attributes: attrs,
				Metadata:   metadata,
				CreatedAt:  now,
				UpdatedAt:  now,
			}
			ApplyAuthExcludedModelsMeta(a, ok.ExcludedModels, "apikey")
			if len(a.Metadata) == 0 {
				a.Metadata = nil
			}
			out = append(out, ConfigCredential{Auth: a, Family: a.Provider, Index: i, KeyIndex: j})
			createdEntries++
		}
		if createdEntries > 0 {
			continue
		}

		key := strings.TrimSpace(ok.APIKey)
		if key == "" {
			// Anonymous free-tier entry: the OpenCode client sends "public"
			// when no account is connected.
			key = "public"
		}
		proxyURL := strings.TrimSpace(ok.ProxyURL)
		id, token := idGen.Next("opencode:apikey", key, ok.BaseURL)
		attrs := map[string]string{
			"source":       fmt.Sprintf("config:opencode[%s]", token),
			"api_key":      key,
			"runtime_only": "true",
		}
		metadata := map[string]any{}
		if ok.DisableCooling {
			metadata["disable_cooling"] = true
		}
		if ok.Priority != 0 {
			attrs["priority"] = strconv.Itoa(ok.Priority)
		}
		if ok.BillingClass != "" {
			attrs["billing_class"] = string(ok.BillingClass)
		}
		if ok.BaseURL != "" {
			attrs["base_url"] = ok.BaseURL
		}
		if hash := diff.ComputeOpenCodeModelsHash(ok.Models); hash != "" {
			attrs["models_hash"] = hash
		}
		addConfigHeadersToAttrs(ok.Headers, attrs)
		a := &coreauth.Auth{
			ID:         id,
			Provider:   "opencode",
			Label:      "opencode-apikey",
			Prefix:     prefix,
			Status:     coreauth.StatusActive,
			ProxyURL:   proxyURL,
			Attributes: attrs,
			Metadata:   metadata,
			CreatedAt:  now,
			UpdatedAt:  now,
		}
		ApplyAuthExcludedModelsMeta(a, ok.ExcludedModels, "apikey")
		if len(a.Metadata) == 0 {
			a.Metadata = nil
		}
		out = append(out, ConfigCredential{Auth: a, Family: a.Provider, Index: i, KeyIndex: -1})
	}
	return out
}

// synthesizeDeepAIKeys creates Auth entries for deepai.org credentials.
// A keyless entry is the anonymous upstream path: the executor mints a
// single-use tryit key per request, so the entry is registered with the
// anonymous marker rather than skipped.
func (s *ConfigSynthesizer) synthesizeDeepAIKeys(ctx *SynthesisContext) []ConfigCredential {
	cfg := ctx.Config
	now := ctx.Now
	idGen := ctx.IDGenerator

	out := make([]ConfigCredential, 0, len(cfg.DeepAIKey))
	for i := range cfg.DeepAIKey {
		dk := cfg.DeepAIKey[i]
		prefix := strings.TrimSpace(dk.Prefix)
		baseURL := strings.TrimSpace(dk.BaseURL)
		headers := config.NormalizeHeaders(dk.Headers)
		add := func(key, proxyURL string, weight *int, comment string) {
			key = strings.TrimSpace(key)
			if key == "" {
				key = config.DeepAIAnonymousAPIKey
			}
			proxyURL = strings.TrimSpace(proxyURL)
			id, token := idGen.Next("deepai:apikey", key, baseURL, proxyURL, prefix, config.FormatSortedHeaders(headers))
			attrs := map[string]string{
				"source":       fmt.Sprintf("config:deepai[%s]", token),
				"api_key":      key,
				"config_index": strconv.Itoa(i),
				"runtime_only": "true",
			}
			if comment != "" {
				attrs["comment"] = strings.TrimSpace(comment)
			}
			if dk.Priority != 0 {
				attrs["priority"] = strconv.Itoa(dk.Priority)
			}
			addWeightToAttrs(weight, attrs)
			if dk.BillingClass != "" {
				attrs["billing_class"] = string(dk.BillingClass)
			}
			if baseURL != "" {
				attrs["base_url"] = baseURL
			}
			if hash := diff.ComputeDeepAIModelsHash(dk.Models); hash != "" {
				attrs["models_hash"] = hash
			}
			addConfigHeadersToAttrs(headers, attrs)
			metadata := map[string]any{}
			if dk.DisableCooling {
				metadata["disable_cooling"] = true
			}
			a := &coreauth.Auth{
				ID:         id,
				Provider:   constant.DeepAI,
				Label:      "deepai-apikey",
				Prefix:     prefix,
				Status:     coreauth.StatusActive,
				ProxyURL:   proxyURL,
				Attributes: attrs,
				Metadata:   metadata,
				CreatedAt:  now,
				UpdatedAt:  now,
			}
			ApplyAuthExcludedModelsMeta(a, dk.ExcludedModels, "apikey")
			if len(a.Metadata) == 0 {
				a.Metadata = nil
			}
			out = append(out, ConfigCredential{Auth: a, Family: a.Provider, Index: i, KeyIndex: -1})
		}
		if len(dk.APIKeyEntries) > 0 {
			for _, entry := range dk.APIKeyEntries {
				add(entry.APIKey, entry.ProxyURL, entry.Weight, entry.Comment)
			}
			continue
		}
		add(dk.APIKey, dk.ProxyURL, nil, dk.Comment)
	}
	return out
}

// synthesizeMinimaxKeys creates Auth entries for MiniMax credentials.
func (s *ConfigSynthesizer) synthesizeMinimaxKeys(ctx *SynthesisContext) []ConfigCredential {
	cfg := ctx.Config
	now := ctx.Now
	idGen := ctx.IDGenerator

	out := make([]ConfigCredential, 0, len(cfg.MinimaxKey))
	for i := range cfg.MinimaxKey {
		dk := cfg.MinimaxKey[i]
		dk.APIKeyEntries = append([]config.OpenAICompatibilityAPIKey(nil), dk.APIKeyEntries...)
		config.FoldMinimaxLegacyAPIKey(&dk)
		prefix := strings.TrimSpace(dk.Prefix)
		baseURL := strings.TrimSpace(dk.BaseURL)
		headers := config.NormalizeHeaders(dk.Headers)
		add := func(key, proxyURL string, weight *int, comment string, pool *config.ProxyConnectionPoolConfig, keyIndex int) {
			key = strings.TrimSpace(key)
			if key == "" {
				return
			}
			proxyURL = strings.TrimSpace(proxyURL)
			idParts := []string{key, baseURL, proxyURL, prefix, config.FormatSortedHeaders(headers)}
			if poolID := config.FormatConnectionPoolDedupID(pool); poolID != "" {
				idParts = append(idParts, poolID)
			}
			id, token := idGen.Next("minimax:apikey", idParts...)
			attrs := map[string]string{
				"source":       fmt.Sprintf("config:minimax[%s]", token),
				"api_key":      key,
				"config_index": strconv.Itoa(i),
				"runtime_only": "true",
			}
			if comment != "" {
				attrs["comment"] = strings.TrimSpace(comment)
			}
			if dk.Priority != 0 {
				attrs["priority"] = strconv.Itoa(dk.Priority)
			}
			addWeightToAttrs(weight, attrs)
			if dk.BillingClass != "" {
				attrs["billing_class"] = string(dk.BillingClass)
			}
			if baseURL != "" {
				attrs["base_url"] = baseURL
			}
			if hash := diff.ComputeMinimaxModelsHash(dk.Models); hash != "" {
				attrs["models_hash"] = hash
			}
			addConfigHeadersToAttrs(headers, attrs)
			metadata := map[string]any{}
			if dk.DisableCooling {
				metadata["disable_cooling"] = true
			}
			a := &coreauth.Auth{
				ID:         id,
				Provider:   constant.Minimax,
				Label:      "minimax-apikey",
				Prefix:     prefix,
				Status:     coreauth.StatusActive,
				ProxyURL:   proxyURL,
				Attributes: attrs,
				Metadata:   metadata,
				CreatedAt:  now,
				UpdatedAt:  now,

				ProxyConnectionPool: authProxyConnectionPool(pool),
			}
			ApplyAuthExcludedModelsMeta(a, dk.ExcludedModels, "apikey")
			if len(a.Metadata) == 0 {
				a.Metadata = nil
			}
			out = append(out, ConfigCredential{Auth: a, Family: a.Provider, Index: i, KeyIndex: keyIndex})
		}
		if len(dk.APIKeyEntries) > 0 {
			for j, entry := range dk.APIKeyEntries {
				add(entry.APIKey, entry.ProxyURL, entry.Weight, entry.Comment, entry.ConnectionPool, j)
			}
			continue
		}
		add(dk.APIKey, dk.ProxyURL, dk.Weight, dk.Comment, dk.ConnectionPool, -1)
	}
	return out
}

// synthesizeMimocodeKeys creates Auth entries for Xiaomi MiMo credentials.
func (s *ConfigSynthesizer) synthesizeMimocodeKeys(ctx *SynthesisContext) []ConfigCredential {
	cfg := ctx.Config
	now := ctx.Now
	idGen := ctx.IDGenerator

	out := make([]ConfigCredential, 0, len(cfg.MimocodeKey))
	for i := range cfg.MimocodeKey {
		mk := cfg.MimocodeKey[i]
		prefix := strings.TrimSpace(mk.Prefix)
		baseURL := strings.TrimSpace(mk.BaseURL)
		headers := cloneHeadersWithMimocodeDefault(mk.Headers)
		add := func(key, proxyURL string, weight *int, comment string) {
			key = strings.TrimSpace(key)
			if key == "" {
				return
			}
			proxyURL = strings.TrimSpace(proxyURL)
			id, token := idGen.Next("mimocode:apikey", key, baseURL, proxyURL, prefix, config.FormatSortedHeaders(headers))
			attrs := map[string]string{
				"source":       fmt.Sprintf("config:mimocode[%s]", token),
				"api_key":      key,
				"config_index": strconv.Itoa(i),
				"runtime_only": "true",
			}
			if comment != "" {
				attrs["comment"] = strings.TrimSpace(comment)
			}
			if mk.Priority != 0 {
				attrs["priority"] = strconv.Itoa(mk.Priority)
			}
			addWeightToAttrs(weight, attrs)
			if mk.BillingClass != "" {
				attrs["billing_class"] = string(mk.BillingClass)
			}
			if baseURL != "" {
				attrs["base_url"] = baseURL
			}
			if hash := diff.ComputeMimocodeModelsHash(mk.Models); hash != "" {
				attrs["models_hash"] = hash
			}
			addConfigHeadersToAttrs(headers, attrs)
			metadata := map[string]any{}
			if mk.DisableCooling {
				metadata["disable_cooling"] = true
			}
			a := &coreauth.Auth{
				ID:         id,
				Provider:   constant.Mimocode,
				Label:      "mimocode-apikey",
				Prefix:     prefix,
				Status:     coreauth.StatusActive,
				ProxyURL:   proxyURL,
				Attributes: attrs,
				Metadata:   metadata,
				CreatedAt:  now,
				UpdatedAt:  now,
			}
			ApplyAuthExcludedModelsMeta(a, mk.ExcludedModels, "apikey")
			if len(a.Metadata) == 0 {
				a.Metadata = nil
			}
			out = append(out, ConfigCredential{Auth: a, Family: a.Provider, Index: i, KeyIndex: -1})
		}
		if len(mk.APIKeyEntries) > 0 {
			for _, entry := range mk.APIKeyEntries {
				add(entry.APIKey, entry.ProxyURL, entry.Weight, entry.Comment)
			}
			continue
		}
		add(mk.APIKey, mk.ProxyURL, nil, mk.Comment)
	}
	return out
}

func cloneHeadersWithMimocodeDefault(headers map[string]string) map[string]string {
	out := make(map[string]string, len(headers)+1)
	hasSource := false
	for key, value := range headers {
		out[key] = value
		if strings.EqualFold(strings.TrimSpace(key), "X-Mimo-Source") {
			hasSource = true
		}
	}
	if !hasSource {
		out["X-Mimo-Source"] = "mimocode-cli"
	}
	return out
}

// synthesizeMistralKeys creates Auth entries for Mistral API keys.
func (s *ConfigSynthesizer) synthesizeMistralKeys(ctx *SynthesisContext) []ConfigCredential {
	cfg := ctx.Config
	now := ctx.Now
	idGen := ctx.IDGenerator

	out := make([]ConfigCredential, 0, len(cfg.MistralKey))
	for i := range cfg.MistralKey {
		mk := cfg.MistralKey[i]
		key := strings.TrimSpace(mk.APIKey)
		if key == "" {
			continue
		}
		prefix := strings.TrimSpace(mk.Prefix)
		id, token := idGen.Next("mistral:apikey", key, mk.BaseURL)
		attrs := map[string]string{
			"source":  fmt.Sprintf("config:mistral[%s]", token),
			"api_key": key,
		}
		metadata := map[string]any{}
		if mk.DisableCooling {
			metadata["disable_cooling"] = true
		}
		if mk.Priority != 0 {
			attrs["priority"] = strconv.Itoa(mk.Priority)
		}
		if mk.BillingClass != "" {
			attrs["billing_class"] = string(mk.BillingClass)
		}
		if wire := strings.ToLower(strings.TrimSpace(mk.Wire)); wire != "" {
			attrs["wire"] = wire
		}
		if mk.BaseURL != "" {
			attrs["base_url"] = mk.BaseURL
		}
		if hash := diff.ComputeMistralModelsHash(mk.Models); hash != "" {
			attrs["models_hash"] = hash
		}
		addConfigHeadersToAttrs(mk.Headers, attrs)
		proxyURL := strings.TrimSpace(mk.ProxyURL)
		a := &coreauth.Auth{
			ID:         id,
			Provider:   "mistral",
			Label:      "mistral-apikey",
			Prefix:     prefix,
			Status:     coreauth.StatusActive,
			ProxyURL:   proxyURL,
			Attributes: attrs,
			Metadata:   metadata,
			CreatedAt:  now,
			UpdatedAt:  now,
		}
		ApplyAuthExcludedModelsMeta(a, mk.ExcludedModels, "apikey")
		if len(a.Metadata) == 0 {
			a.Metadata = nil
		}
		out = append(out, ConfigCredential{Auth: a, Family: a.Provider, Index: i, KeyIndex: -1})
	}
	return out
}

// synthesizeOpenAICompat creates Auth entries for OpenAI-compatible providers.
func (s *ConfigSynthesizer) synthesizeOpenAICompat(ctx *SynthesisContext) []ConfigCredential {
	cfg := ctx.Config
	now := ctx.Now
	idGen := ctx.IDGenerator

	out := make([]ConfigCredential, 0)
	for i := range cfg.OpenAICompatibility {
		compat := &cfg.OpenAICompatibility[i]
		if compat.Disabled {
			continue
		}
		prefix := strings.TrimSpace(compat.Prefix)
		providerName := strings.ToLower(strings.TrimSpace(compat.Name))
		if providerName == "" {
			providerName = "openai-compatibility"
		}
		internalProviderKey := util.OpenAICompatibleProviderKey(providerName)
		base := strings.TrimSpace(compat.BaseURL)
		disableCooling := compat.DisableCooling

		// Handle new APIKeyEntries format (preferred)
		createdEntries := 0
		for j := range compat.APIKeyEntries {
			entry := &compat.APIKeyEntries[j]
			key := strings.TrimSpace(entry.APIKey)
			proxyURL := strings.TrimSpace(entry.ProxyURL)
			effectivePool := openAICompatConnectionPool(compat, entry)
			idKind := fmt.Sprintf("openai-compatibility:%s", providerName)
			idParts := []string{key, base, proxyURL}
			if poolID := config.FormatConnectionPoolDedupID(effectivePool); poolID != "" {
				idParts = append(idParts, poolID)
			}
			id, token := idGen.Next(idKind, idParts...)
			attrs := map[string]string{
				"source":       fmt.Sprintf("config:%s[%s]", providerName, token),
				"base_url":     base,
				"compat_name":  compat.Name,
				"provider_key": internalProviderKey,
				"config_index": strconv.Itoa(i),
			}
			metadata := map[string]any{}
			if disableCooling != nil {
				metadata["disable_cooling"] = *disableCooling
			}
			addRequestRetryToMetadata(compat.RequestRetry, metadata)
			addQuotaCooldownToMetadata(compat.QuotaCooldownSeconds, metadata)
			addRequestScopedErrorsToMetadata(compat.RequestScopedErrors, metadata)
			if compat.Priority != 0 {
				attrs["priority"] = strconv.Itoa(compat.Priority)
			}
			accountID := strings.TrimSpace(entry.AccountID)
			if accountID == "" {
				accountID = strings.TrimSpace(compat.AccountID)
			}
			credentials.ApplyAccountID(accountID, attrs)
			credentials.ApplyWeight(entry.Weight, attrs)
			addWeightToAttrs(entry.Weight, attrs)
			if compat.BillingClass != "" {
				attrs["billing_class"] = string(compat.BillingClass)
			}
			if key != "" {
				attrs["api_key"] = key
			}
			if hash := diff.ComputeOpenAICompatModelsHash(compat.Models); hash != "" {
				attrs["models_hash"] = hash
			}
			addConfigHeadersToAttrs(compat.Headers, attrs)
			a := &coreauth.Auth{
				ID:                  id,
				Provider:            internalProviderKey,
				Label:               compat.Name,
				Prefix:              prefix,
				Status:              coreauth.StatusActive,
				ProxyURL:            proxyURL,
				Attributes:          attrs,
				Metadata:            metadata,
				CreatedAt:           now,
				UpdatedAt:           now,
				ProxyConnectionPool: authProxyConnectionPool(openAICompatConnectionPool(compat, entry)),
			}
			if len(a.Metadata) == 0 {
				a.Metadata = nil
			}
			out = append(out, ConfigCredential{Auth: a, Family: "openai-compatibility", Index: i, KeyIndex: j})
			createdEntries++
		}
		// Fallback: create entry without API key if no APIKeyEntries
		if createdEntries == 0 {
			effectivePool := openAICompatConnectionPool(compat, nil)
			idKind := fmt.Sprintf("openai-compatibility:%s", providerName)
			idParts := []string{base}
			if poolID := config.FormatConnectionPoolDedupID(effectivePool); poolID != "" {
				idParts = append(idParts, poolID)
			}
			id, token := idGen.Next(idKind, idParts...)
			attrs := map[string]string{
				"source":       fmt.Sprintf("config:%s[%s]", providerName, token),
				"base_url":     base,
				"compat_name":  compat.Name,
				"provider_key": internalProviderKey,
				"config_index": strconv.Itoa(i),
			}
			metadata := map[string]any{}
			if disableCooling != nil {
				metadata["disable_cooling"] = *disableCooling
			}
			addRequestRetryToMetadata(compat.RequestRetry, metadata)
			addQuotaCooldownToMetadata(compat.QuotaCooldownSeconds, metadata)
			addRequestScopedErrorsToMetadata(compat.RequestScopedErrors, metadata)
			if compat.Priority != 0 {
				attrs["priority"] = strconv.Itoa(compat.Priority)
			}
			credentials.ApplyAccountID(compat.AccountID, attrs)
			if compat.BillingClass != "" {
				attrs["billing_class"] = string(compat.BillingClass)
			}
			if hash := diff.ComputeOpenAICompatModelsHash(compat.Models); hash != "" {
				attrs["models_hash"] = hash
			}
			addConfigHeadersToAttrs(compat.Headers, attrs)
			a := &coreauth.Auth{
				ID:                  id,
				Provider:            internalProviderKey,
				Label:               compat.Name,
				Prefix:              prefix,
				Status:              coreauth.StatusActive,
				Attributes:          attrs,
				Metadata:            metadata,
				CreatedAt:           now,
				UpdatedAt:           now,
				ProxyConnectionPool: authProxyConnectionPool(openAICompatConnectionPool(compat, nil)),
			}
			if len(a.Metadata) == 0 {
				a.Metadata = nil
			}
			out = append(out, ConfigCredential{Auth: a, Family: "openai-compatibility", Index: i, KeyIndex: -1})
		}
	}
	return out
}

// synthesizeVertexCompat creates Auth entries for Vertex-compatible providers.
func (s *ConfigSynthesizer) synthesizeVertexCompat(ctx *SynthesisContext) []ConfigCredential {
	cfg := ctx.Config
	now := ctx.Now
	idGen := ctx.IDGenerator

	out := make([]ConfigCredential, 0, len(cfg.VertexCompatAPIKey))
	for i := range cfg.VertexCompatAPIKey {
		compat := &cfg.VertexCompatAPIKey[i]
		providerName := "vertex"
		base := strings.TrimSpace(compat.BaseURL)

		key := strings.TrimSpace(compat.APIKey)
		prefix := strings.TrimSpace(compat.Prefix)
		proxyURL := strings.TrimSpace(compat.ProxyURL)
		idKind := "vertex:apikey"
		idParts := []string{key, base, proxyURL}
		if poolID := config.FormatConnectionPoolDedupID(compat.ConnectionPool); poolID != "" {
			idParts = append(idParts, poolID)
		}
		id, token := idGen.Next(idKind, idParts...)
		attrs := map[string]string{
			"source":       fmt.Sprintf("config:vertex-apikey[%s]", token),
			"base_url":     base,
			"provider_key": providerName,
			"config_index": strconv.Itoa(i),
		}
		if compat.Priority != 0 {
			attrs["priority"] = strconv.Itoa(compat.Priority)
		}
		credentials.ApplyAccountID(compat.AccountID, attrs)
		credentials.ApplyWeight(compat.Weight, attrs)
		addWeightToAttrs(compat.Weight, attrs)
		if compat.BillingClass != "" {
			attrs["billing_class"] = string(compat.BillingClass)
		}
		if key != "" {
			attrs["api_key"] = key
		}
		if hash := diff.ComputeVertexCompatModelsHash(compat.Models); hash != "" {
			attrs["models_hash"] = hash
		}
		credentials.ApplyVertexAttributes(*compat, attrs)
		addConfigHeadersToAttrs(compat.Headers, attrs)
		metadata := map[string]any{}
		if compat.DisableCooling != nil {
			metadata["disable_cooling"] = *compat.DisableCooling
		}
		addRequestRetryToMetadata(compat.RequestRetry, metadata)
		addQuotaCooldownToMetadata(compat.QuotaCooldownSeconds, metadata)
		addRequestScopedErrorsToMetadata(compat.RequestScopedErrors, metadata)
		a := &coreauth.Auth{
			ID:         id,
			Provider:   providerName,
			Label:      "vertex-apikey",
			Prefix:     prefix,
			Status:     coreauth.StatusActive,
			ProxyURL:   proxyURL,
			Attributes: attrs,
			Metadata:   metadata,
			CreatedAt:  now,
			UpdatedAt:  now,

			ProxyConnectionPool: authProxyConnectionPool(compat.ConnectionPool),
		}
		ApplyAuthExcludedModelsMeta(a, compat.ExcludedModels, "apikey")
		if len(a.Metadata) == 0 {
			a.Metadata = nil
		}
		out = append(out, ConfigCredential{Auth: a, Family: a.Provider, Index: i, KeyIndex: -1})
	}
	return out
}

// synthesizeKiroKeys creates Auth entries for Kiro (AWS CodeWhisperer) tokens.
func (s *ConfigSynthesizer) synthesizeKiroKeys(ctx *SynthesisContext) []ConfigCredential {
	cfg := ctx.Config
	now := ctx.Now
	idGen := ctx.IDGenerator

	if len(cfg.KiroKey) == 0 {
		return nil
	}

	out := make([]ConfigCredential, 0, len(cfg.KiroKey))
	kAuth := kiroauth.NewKiroAuth(cfg)

	for i := range cfg.KiroKey {
		kk := cfg.KiroKey[i]
		var accessToken, profileArn, refreshToken, apiRegion string

		// Try to load from token file first
		if kk.TokenFile != "" && kAuth != nil {
			tokenData, err := kAuth.LoadTokenFromFile(kk.TokenFile)
			if err != nil {
				log.Warnf("failed to load kiro token file %s: %v", kk.TokenFile, err)
			} else {
				accessToken = tokenData.AccessToken
				profileArn = tokenData.ProfileArn
				refreshToken = tokenData.RefreshToken
				apiRegion = tokenData.APIRegion
			}
		}

		// Override with direct config values if provided
		if kk.AccessToken != "" {
			accessToken = kk.AccessToken
		}
		if kk.ProfileArn != "" {
			profileArn = kk.ProfileArn
		}
		if kk.RefreshToken != "" {
			refreshToken = kk.RefreshToken
		}
		if kk.APIRegion != "" {
			apiRegion = kk.APIRegion
		}

		if accessToken == "" {
			log.Warnf("kiro config[%d] missing access_token, skipping", i)
			continue
		}

		// profileArn is optional for AWS Builder ID users
		id, token := idGen.Next("kiro:token", accessToken, profileArn)
		attrs := map[string]string{
			"source":       fmt.Sprintf("config:kiro[%s]", token),
			"access_token": accessToken,
		}
		if profileArn != "" {
			attrs["profile_arn"] = profileArn
		}
		if kk.Region != "" {
			attrs["region"] = kk.Region
		}
		if apiRegion != "" {
			attrs["api_region"] = apiRegion
		}
		if kk.AgentTaskType != "" {
			attrs["agent_task_type"] = kk.AgentTaskType
		}
		if kk.PreferredEndpoint != "" {
			attrs["preferred_endpoint"] = kk.PreferredEndpoint
		} else if cfg.KiroPreferredEndpoint != "" {
			// Apply global default if not overridden by specific key
			attrs["preferred_endpoint"] = cfg.KiroPreferredEndpoint
		}
		if refreshToken != "" {
			attrs["refresh_token"] = refreshToken
		}
		proxyURL := strings.TrimSpace(kk.ProxyURL)
		a := &coreauth.Auth{
			ID:         id,
			Provider:   "kiro",
			Label:      "kiro-token",
			Status:     coreauth.StatusActive,
			ProxyURL:   proxyURL,
			Attributes: attrs,
			CreatedAt:  now,
			UpdatedAt:  now,
		}

		if refreshToken != "" {
			if a.Metadata == nil {
				a.Metadata = make(map[string]any)
			}
			a.Metadata["refresh_token"] = refreshToken
		}

		out = append(out, ConfigCredential{Auth: a, Family: a.Provider, Index: i, KeyIndex: -1})
	}
	return out
}
