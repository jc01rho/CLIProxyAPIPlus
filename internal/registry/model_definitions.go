// Package registry provides model definitions and lookup helpers for various AI providers.
// Static model metadata is loaded from the embedded models.json file and can be refreshed from network.
package registry

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/antigravitycatalog"
)

const (
	codexBuiltinImage15ModelID         = "gpt-image-1.5"
	codexBuiltinImageModelID           = "gpt-image-2"
	codexBuiltinImage25FlareModelID    = "gpt-image-2.5-flare"
	codexBuiltinImage25SunburstModelID = "gpt-image-2.5-sunburst"
	codexBuiltinImage25ModelID         = "gpt-image-2.5"
	codexBuiltinImage26FlareModelID    = "gpt-image-2.6-flare"
	codexBuiltinImage26SunburstModelID = "gpt-image-2.6-sunburst"
	codexBuiltinImage26ModelID         = "gpt-image-2.6"
	xaiBuiltinImageModelID             = "grok-imagine-image"
	xaiBuiltinImageQualityModelID      = "grok-imagine-image-quality"
	xaiBuiltinImage20ModelID           = "grok-imagine-image-2.0"
	xaiBuiltinVideoModelID             = "grok-imagine-video"
	xaiBuiltinVideo15ModelID           = "grok-imagine-video-1.5"
	xaiBuiltinVideo15PreviewID         = "grok-imagine-video-1.5-preview"
	xaiBuiltinVideo15LiteModelID       = "grok-imagine-video-1.5-lite"
	xaiBuiltinSpeechModelID            = "grok-tts"
	xaiBuiltinSpeechVoiceModelID       = "grok-voice-tts-1.0"
)

// staticModelsJSON mirrors the top-level structure of models.json.
type staticModelsJSON struct {
	Copilot     []*ModelInfo `json:"copilot"`
	Claude      []*ModelInfo `json:"claude"`
	Gemini      []*ModelInfo `json:"gemini"`
	GeminiCLI   []*ModelInfo `json:"gemini-cli"`
	Vertex      []*ModelInfo `json:"vertex"`
	AIStudio    []*ModelInfo `json:"aistudio"`
	CodexFree   []*ModelInfo `json:"codex-free"`
	CodexTeam   []*ModelInfo `json:"codex-team"`
	CodexPlus   []*ModelInfo `json:"codex-plus"`
	CodexPro    []*ModelInfo `json:"codex-pro"`
	Kimi        []*ModelInfo `json:"kimi"`
	Antigravity []*ModelInfo `json:"antigravity"`
	XAI         []*ModelInfo `json:"xai"`
	Mistral     []*ModelInfo `json:"mistral"`
	Devin       []*ModelInfo `json:"devin"`
	Meta        []*ModelInfo `json:"meta"`
	GoogleUltra []*ModelInfo `json:"google-ultra"`
}

// GetClaudeModels returns the standard Claude model definitions.
func GetClaudeModels() []*ModelInfo {
	return cloneModelInfos(getModels().Claude)
}

// GetCopilotModels returns the Copilot presets from the active model catalog.
func GetCopilotModels() []*ModelInfo {
	return cloneModelInfos(getModels().Copilot)
}

// GetGeminiModels returns the standard Gemini model definitions.
func GetGeminiModels() []*ModelInfo {
	return cloneModelInfos(getModels().Gemini)
}

// GetGeminiCLIModels returns the model definitions advertised by Gemini CLI OAuth credentials.
func GetGeminiCLIModels() []*ModelInfo {
	return cloneModelInfos(getModels().GeminiCLI)
}

// GetGeminiVertexModels returns Gemini model definitions for Vertex AI.
func GetGeminiVertexModels() []*ModelInfo {
	return cloneModelInfos(getModels().Vertex)
}

// GetAIStudioModels returns model definitions for AI Studio.
func GetAIStudioModels() []*ModelInfo {
	return cloneModelInfos(getModels().AIStudio)
}

// GetCodexFreeModels returns model definitions for the Codex free plan tier.
func GetCodexFreeModels() []*ModelInfo {
	return WithCodexBuiltins(cloneModelInfos(getModels().CodexFree))
}

// GetCodexTeamModels returns model definitions for the Codex team plan tier.
func GetCodexTeamModels() []*ModelInfo {
	return WithCodexPaidBuiltins(WithCodexBuiltins(cloneModelInfos(getModels().CodexTeam)))
}

// GetCodexPlusModels returns model definitions for the Codex plus plan tier.
func GetCodexPlusModels() []*ModelInfo {
	return WithCodexPaidBuiltins(WithCodexBuiltins(cloneModelInfos(getModels().CodexPlus)))
}

// GetCodexProModels returns model definitions for the Codex pro plan tier.
func GetCodexProModels() []*ModelInfo {
	return WithCodexPaidBuiltins(WithCodexBuiltins(cloneModelInfos(getModels().CodexPro)))
}

// GetKimiModels returns the standard Kimi (Moonshot AI) model definitions.
func GetKimiModels() []*ModelInfo {
	return cloneModelInfos(getModels().Kimi)
}

// GetAntigravityModels returns the standard Antigravity model definitions.
func GetAntigravityModels() []*ModelInfo {
	return cloneModelInfos(getModels().Antigravity)
}

// AntigravityWebSearchModelFor returns the Antigravity model that should run a
// native web search request for modelID.
func AntigravityWebSearchModelFor(modelID string) string {
	modelID = normalizeAntigravityCapabilityModelID(modelID)
	if modelID == "" {
		return ""
	}
	for _, model := range GetGlobalRegistry().GetAvailableModelsByProvider("antigravity") {
		if model == nil {
			continue
		}
		currentModelID := normalizeAntigravityCapabilityModelID(model.ID)
		if currentModelID == "" {
			continue
		}
		if currentModelID == modelID {
			if model.SupportsWebSearch {
				return currentModelID
			}
			return ""
		}
	}
	return ""
}

// AntigravityStaticThinkingVariantSupportsWebSearch reports whether a grouped
// Antigravity thinking variant inherits native web search support from a
// static Antigravity model definition in the same thinking group.
// An explicit static native_capabilities.web_search=false on modelID vetoes
// inheritance.
func AntigravityStaticThinkingVariantSupportsWebSearch(group, modelID string, memberLevels ...string) bool {
	return antigravityStaticThinkingVariantSupportsWebSearch(getModels().Antigravity, group, modelID, memberLevels...)
}

func antigravityStaticThinkingVariantSupportsWebSearch(models []*ModelInfo, group, modelID string, memberLevels ...string) bool {
	group = normalizeAntigravityCapabilityModelID(group)
	modelID = normalizeAntigravityCapabilityModelID(modelID)
	if group == "" {
		return false
	}
	var allowedLevels map[string]struct{}
	if len(memberLevels) > 0 {
		allowedLevels = make(map[string]struct{}, len(memberLevels))
		for _, level := range memberLevels {
			if norm := strings.ToLower(strings.TrimSpace(level)); norm != "" {
				allowedLevels[norm] = struct{}{}
			}
		}
	}
	groupPrefix := group + "-"
	groupSupported := false
	for _, model := range models {
		if model == nil {
			continue
		}
		id := normalizeAntigravityCapabilityModelID(model.ID)
		if id == "" {
			continue
		}
		if modelID != "" && id == modelID {
			if model.NativeCapabilities != nil && model.NativeCapabilities.WebSearch != nil {
				return *model.NativeCapabilities.WebSearch
			}
			if model.SupportsWebSearch {
				return true
			}
		}
		if id != group {
			if !strings.HasPrefix(id, groupPrefix) {
				continue
			}
			suffix := id[len(groupPrefix):]
			if !isCanonicalAntigravityThinkingSuffix(suffix) {
				if _, listed := allowedLevels[suffix]; !listed {
					continue
				}
			}
		}
		if antigravityStaticModelAdvertisesWebSearch(model) {
			groupSupported = true
		}
	}
	return groupSupported
}

// AntigravityStaticCatalogVariantSupportsWebSearch reports whether a catalog
// Antigravity thinking variant ID (for example "gemini-4-neon-high") inherits
// native web search support from a static Antigravity model definition in the
// same thinking group.
func AntigravityStaticCatalogVariantSupportsWebSearch(modelID string) bool {
	return antigravityStaticCatalogVariantSupportsWebSearch(getModels().Antigravity, modelID)
}

func antigravityStaticCatalogVariantSupportsWebSearch(models []*ModelInfo, modelID string) bool {
	norm := normalizeAntigravityCapabilityModelID(modelID)
	if norm == "" {
		return false
	}
	sep := strings.LastIndexByte(norm, '-')
	if sep <= 0 || sep >= len(norm)-1 {
		return false
	}
	if !isCanonicalAntigravityThinkingSuffix(norm[sep+1:]) {
		return false
	}
	return antigravityStaticThinkingVariantSupportsWebSearch(models, norm[:sep], norm)
}

// AntigravityStaticModelOrVariantSupportsWebSearch reports whether modelID
// advertises native web search directly in the static Antigravity definitions
// or inherits it as a canonical thinking variant of a web-search-enabled group.
func AntigravityStaticModelOrVariantSupportsWebSearch(modelID string) bool {
	return antigravityStaticModelOrVariantSupportsWebSearch(getModels().Antigravity, modelID)
}

func antigravityStaticModelOrVariantSupportsWebSearch(models []*ModelInfo, modelID string) bool {
	norm := normalizeAntigravityCapabilityModelID(modelID)
	if norm == "" {
		return false
	}
	for _, model := range models {
		if model == nil {
			continue
		}
		if normalizeAntigravityCapabilityModelID(model.ID) == norm {
			return antigravityStaticModelAdvertisesWebSearch(model)
		}
	}
	return antigravityStaticCatalogVariantSupportsWebSearch(models, norm)
}

func isCanonicalAntigravityThinkingSuffix(suffix string) bool {
	return antigravitycatalog.ValidThinkingSuffix(suffix) &&
		antigravitycatalog.NormalizeThinkingLevelString(suffix) == suffix
}

func antigravityStaticModelAdvertisesWebSearch(model *ModelInfo) bool {
	if model == nil {
		return false
	}
	if model.NativeCapabilities != nil && model.NativeCapabilities.WebSearch != nil {
		return *model.NativeCapabilities.WebSearch
	}
	return model.SupportsWebSearch
}

// GetXAIModels returns the standard xAI Grok model definitions.
func GetXAIModels() []*ModelInfo {
	return WithXAIBuiltins(cloneModelInfos(getModels().XAI))
}

// GetMistralModels returns the standard Mistral AI model definitions.
func GetMistralModels() []*ModelInfo {
	return cloneModelInfos(getModels().Mistral)
}

// GetWorkBuddyModels returns the static fallback catalog for WorkBuddy global accounts.
func GetWorkBuddyModels() []*ModelInfo {
	now := int64(1789516800) // 2026-09-16
	ids := []string{
		"default-model", "fast-model", "balanced-model", "primary-model", "hy4-preview",
		"gpt-5.6-sol", "gpt-5.6-terra", "deep-model", "deepseek-v4.1-flash", "deepseek-v4.1-flash-sg", "gpt-6-astra",
		"hy4-preview-f", "hy3", "glm-5.2", "gpt-5.6-luna", "gpt-5.5", "gpt-5.4",
		"gpt-5.3-codex", "gemini-3.5-flash", "glm-5.3", "kimi-k3", "kimi-k2.6",
	}
	models := make([]*ModelInfo, 0, len(ids))
	for _, id := range ids {
		models = append(models, &ModelInfo{
			ID: id, Object: "model", Created: now, OwnedBy: "workbuddy", Type: "workbuddy",
			DisplayName: id, Name: id, ContextLength: 200000, MaxCompletionTokens: 32768,
			SupportedEndpoints: []string{"/chat/completions"},
		})
	}
	return models
}

// GetCodeBuddyModels returns the available models for CodeBuddy (Tencent).
// These models are served through the copilot.tencent.com API.
func GetCodeBuddyModels() []*ModelInfo {
	now := int64(1748044800) // 2025-05-24
	return []*ModelInfo{
		{
			ID:                  "auto",
			Object:              "model",
			Created:             now,
			OwnedBy:             "tencent",
			Type:                "codebuddy",
			DisplayName:         "Auto",
			Description:         "Automatic model selection via CodeBuddy",
			ContextLength:       128000,
			MaxCompletionTokens: 32768,
			SupportedEndpoints:  []string{"/chat/completions"},
		},
		{
			ID:                  "glm-5v-turbo",
			Object:              "model",
			Created:             now,
			OwnedBy:             "tencent",
			Type:                "codebuddy",
			DisplayName:         "GLM-5v Turbo",
			Description:         "GLM-5v Turbo via CodeBuddy",
			ContextLength:       200000,
			MaxCompletionTokens: 32768,
			SupportedEndpoints:  []string{"/chat/completions"},
		},
		{
			ID:                  "glm-5.1",
			Object:              "model",
			Created:             now,
			OwnedBy:             "tencent",
			Type:                "codebuddy",
			DisplayName:         "GLM-5.1",
			Description:         "GLM-5.1 via CodeBuddy",
			ContextLength:       200000,
			MaxCompletionTokens: 32768,
			SupportedEndpoints:  []string{"/chat/completions"},
		},
		{
			ID:                  "glm-5.0-turbo",
			Object:              "model",
			Created:             now,
			OwnedBy:             "tencent",
			Type:                "codebuddy",
			DisplayName:         "GLM-5.0 Turbo",
			Description:         "GLM-5.0 Turbo via CodeBuddy",
			ContextLength:       200000,
			MaxCompletionTokens: 32768,
			SupportedEndpoints:  []string{"/chat/completions"},
		},
		{
			ID:                  "glm-5.0",
			Object:              "model",
			Created:             now,
			OwnedBy:             "tencent",
			Type:                "codebuddy",
			DisplayName:         "GLM-5.0",
			Description:         "GLM-5.0 via CodeBuddy",
			ContextLength:       200000,
			MaxCompletionTokens: 32768,
			SupportedEndpoints:  []string{"/chat/completions"},
		},
		{
			ID:                  "glm-4.7",
			Object:              "model",
			Created:             now,
			OwnedBy:             "tencent",
			Type:                "codebuddy",
			DisplayName:         "GLM-4.7",
			Description:         "GLM-4.7 via CodeBuddy",
			ContextLength:       200000,
			MaxCompletionTokens: 32768,
			SupportedEndpoints:  []string{"/chat/completions"},
		},
		{
			ID:                  "minimax-m2.7",
			Object:              "model",
			Created:             now,
			OwnedBy:             "tencent",
			Type:                "codebuddy",
			DisplayName:         "MiniMax M2.7",
			Description:         "MiniMax M2.7 via CodeBuddy",
			ContextLength:       200000,
			MaxCompletionTokens: 32768,
			SupportedEndpoints:  []string{"/chat/completions"},
		},
		{
			ID:                  "kimi-k2.5",
			Object:              "model",
			Created:             now,
			OwnedBy:             "tencent",
			Type:                "codebuddy",
			DisplayName:         "Kimi K2.5",
			Description:         "Kimi K2.5 via CodeBuddy",
			ContextLength:       256000,
			MaxCompletionTokens: 32768,
			SupportedEndpoints:  []string{"/chat/completions"},
		},
		{
			ID:                  "kimi-k2-thinking",
			Object:              "model",
			Created:             now,
			OwnedBy:             "tencent",
			Type:                "codebuddy",
			DisplayName:         "Kimi K2 Thinking",
			Description:         "Kimi K2 Thinking via CodeBuddy",
			ContextLength:       256000,
			MaxCompletionTokens: 32768,
			Thinking:            &ThinkingSupport{ZeroAllowed: true},
			SupportedEndpoints:  []string{"/chat/completions"},
		},
		{
			ID:                  "deepseek-v3-2-volc",
			Object:              "model",
			Created:             now,
			OwnedBy:             "tencent",
			Type:                "codebuddy",
			DisplayName:         "DeepSeek V3.2 (Volc)",
			Description:         "DeepSeek V3.2 via CodeBuddy",
			ContextLength:       128000,
			MaxCompletionTokens: 32768,
			SupportedEndpoints:  []string{"/chat/completions"},
		},
	}
}

// WithCodexBuiltins injects hard-coded Codex-only model definitions that should
// not depend on remote models.json updates. Built-ins replace any matching IDs
// already present in the provided slice.
func WithCodexBuiltins(models []*ModelInfo) []*ModelInfo {
	return upsertModelInfos(models,
		codexBuiltinImage15ModelInfo(),
		codexBuiltinImageModelInfo(),
		codexBuiltinImage25FlareModelInfo(),
		codexBuiltinImage25SunburstModelInfo(),
		codexBuiltinImage25ModelInfo(),
		codexBuiltinImage26FlareModelInfo(),
		codexBuiltinImage26SunburstModelInfo(),
		codexBuiltinImage26ModelInfo(),
	)
}

// WithCodexPaidBuiltins injects Codex models advertised to paid plans by
// upstream clients newer than the embedded static catalog.
func WithCodexPaidBuiltins(models []*ModelInfo) []*ModelInfo {
	return upsertModelInfos(models,
		codexBuiltinGPT6SolModelInfo(),
		codexBuiltinGPT6LunaModelInfo(),
	)
}

// WithXAIBuiltins injects hard-coded xAI image, video, and speech model definitions
// that should not depend on remote models.json updates.
func WithXAIBuiltins(models []*ModelInfo) []*ModelInfo {
	return upsertModelInfos(models, xaiBuiltinImageModelInfo(), xaiBuiltinImageQualityModelInfo(), xaiBuiltinImage20ModelInfo(), xaiBuiltinVideoModelInfo(), xaiBuiltinVideo15ModelInfo(), xaiBuiltinVideo15PreviewModelInfo(), xaiBuiltinVideo15LiteModelInfo(), xaiBuiltinSpeechModelInfo(), xaiBuiltinSpeechVoiceModelInfo())
}

func normalizeAntigravityCapabilityModelID(modelID string) string {
	modelID = strings.ToLower(strings.TrimSpace(modelID))
	if open := strings.LastIndex(modelID, "("); open >= 0 && strings.HasSuffix(modelID, ")") {
		modelID = strings.TrimSpace(modelID[:open])
	}
	return modelID
}

func codexBuiltinImage15ModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          codexBuiltinImage15ModelID,
		Object:      "model",
		Created:     1704067200, // 2024-01-01
		OwnedBy:     "openai",
		Type:        "openai",
		DisplayName: "GPT Image 1.5",
		Version:     codexBuiltinImage15ModelID,
	}
}

func codexBuiltinGPT6SolModelInfo() *ModelInfo {
	webSearch := true
	return &ModelInfo{
		ID:                  "gpt-6-sol",
		Object:              "model",
		Created:             1783616400,
		OwnedBy:             "openai",
		Type:                "openai",
		DisplayName:         "GPT-6-Sol",
		Version:             "gpt-6",
		Description:         "GPT-6 Sol Codex model.",
		ContextLength:       272000,
		MaxCompletionTokens: 128000,
		SupportedParameters: []string{"tools"},
		Thinking: &ThinkingSupport{
			Levels: []string{"low", "medium", "high", "xhigh", "max", "ultra"},
		},
		SupportedInputModalities:  []string{"text", "image"},
		SupportedOutputModalities: []string{"text"},
		// The embedded/remote catalog marks gpt-6-sol with configuration_update
		// support; the hard-coded paid builtin must not drop that capability.
		SupportConfigurationUpdate: true,
		NativeCapabilities:         &NativeCapabilities{WebSearch: &webSearch},
	}
}

func codexBuiltinGPT6LunaModelInfo() *ModelInfo {
	webSearch := true
	return &ModelInfo{
		ID:                  "gpt-6-luna",
		Object:              "model",
		Created:             1783616400,
		OwnedBy:             "openai",
		Type:                "openai",
		DisplayName:         "GPT-6-Luna",
		Version:             "gpt-6",
		Description:         "GPT-6 Luna Codex model.",
		ContextLength:       272000,
		MaxCompletionTokens: 128000,
		SupportedParameters: []string{"tools"},
		Thinking: &ThinkingSupport{
			Levels: []string{"low", "medium", "high", "xhigh", "max"},
		},
		SupportedInputModalities:  []string{"text", "image"},
		SupportedOutputModalities: []string{"text"},
		// The embedded/remote catalog marks gpt-6-luna with configuration_update
		// support; the hard-coded paid builtin must not drop that capability.
		SupportConfigurationUpdate: true,
		NativeCapabilities:         &NativeCapabilities{WebSearch: &webSearch},
	}
}

func codexBuiltinImageModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          codexBuiltinImageModelID,
		Object:      "model",
		Created:     1704067200, // 2024-01-01
		OwnedBy:     "openai",
		Type:        "openai",
		DisplayName: "GPT Image 2",
		Version:     codexBuiltinImageModelID,
	}
}

func filterModelInfos(models []*ModelInfo, excludedIDs ...string) []*ModelInfo {
	if len(models) == 0 || len(excludedIDs) == 0 {
		return models
	}
	excluded := make(map[string]struct{}, len(excludedIDs))
	for _, id := range excludedIDs {
		id = strings.ToLower(strings.TrimSpace(id))
		if id != "" {
			excluded[id] = struct{}{}
		}
	}
	if len(excluded) == 0 {
		return models
	}
	filtered := models[:0]
	for _, model := range models {
		if model == nil {
			continue
		}
		if _, skip := excluded[strings.ToLower(strings.TrimSpace(model.ID))]; skip {
			continue
		}
		filtered = append(filtered, model)
	}
	return filtered
}
func codexBuiltinImage25FlareModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          codexBuiltinImage25FlareModelID,
		Object:      "model",
		Created:     1704067200, // 2024-01-01
		OwnedBy:     "openai",
		Type:        "openai",
		DisplayName: "GPT Image 2.5 Flare",
		Version:     codexBuiltinImage25FlareModelID,
	}
}

func codexBuiltinImage25SunburstModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          codexBuiltinImage25SunburstModelID,
		Object:      "model",
		Created:     1704067200, // 2024-01-01
		OwnedBy:     "openai",
		Type:        "openai",
		DisplayName: "GPT Image 2.5 Sunburst",
		Version:     codexBuiltinImage25SunburstModelID,
	}
}

func codexBuiltinImage25ModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          codexBuiltinImage25ModelID,
		Object:      "model",
		Created:     1704067200, // 2024-01-01
		OwnedBy:     "openai",
		Type:        "openai",
		DisplayName: "GPT Image 2.5",
		Version:     codexBuiltinImage25ModelID,
	}
}

func codexBuiltinImage26FlareModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          codexBuiltinImage26FlareModelID,
		Object:      "model",
		Created:     1704067200, // 2024-01-01
		OwnedBy:     "openai",
		Type:        "openai",
		DisplayName: "GPT Image 2.6 Flare",
		Version:     codexBuiltinImage26FlareModelID,
	}
}

func codexBuiltinImage26SunburstModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          codexBuiltinImage26SunburstModelID,
		Object:      "model",
		Created:     1704067200, // 2024-01-01
		OwnedBy:     "openai",
		Type:        "openai",
		DisplayName: "GPT Image 2.6 Sunburst",
		Version:     codexBuiltinImage26SunburstModelID,
	}
}

func codexBuiltinImage26ModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          codexBuiltinImage26ModelID,
		Object:      "model",
		Created:     1704067200, // 2024-01-01
		OwnedBy:     "openai",
		Type:        "openai",
		DisplayName: "GPT Image 2.6",
		Version:     codexBuiltinImage26ModelID,
	}
}

func xaiBuiltinImageModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          xaiBuiltinImageModelID,
		Object:      "model",
		Created:     1735689600, // 2025-01-01
		OwnedBy:     "xai",
		Type:        "xai",
		DisplayName: "Grok Imagine Image",
		Name:        xaiBuiltinImageModelID,
		Description: "xAI Grok image generation model.",
	}
}

func xaiBuiltinImageQualityModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          xaiBuiltinImageQualityModelID,
		Object:      "model",
		Created:     1735689600, // 2025-01-01
		OwnedBy:     "xai",
		Type:        "xai",
		DisplayName: "Grok Imagine Image Quality",
		Name:        xaiBuiltinImageQualityModelID,
		Description: "xAI Grok higher-fidelity image generation model.",
	}
}

func xaiBuiltinImage20ModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          xaiBuiltinImage20ModelID,
		Object:      "model",
		Created:     1786060800, // 2026-08-07
		OwnedBy:     "xai",
		Type:        "xai",
		DisplayName: "Grok Imagine Image 2.0",
		Name:        xaiBuiltinImage20ModelID,
		Description: "xAI Grok image generation model.",
	}
}

func xaiBuiltinVideoModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          xaiBuiltinVideoModelID,
		Object:      "model",
		Created:     1735689600, // 2025-01-01
		OwnedBy:     "xai",
		Type:        "xai",
		DisplayName: "Grok Imagine Video",
		Name:        xaiBuiltinVideoModelID,
		Description: "xAI Grok video generation model.",
	}
}

func xaiBuiltinVideo15ModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          xaiBuiltinVideo15ModelID,
		Object:      "model",
		Created:     1735689600, // 2025-01-01
		OwnedBy:     "xai",
		Type:        "xai",
		DisplayName: "Grok Imagine Video 1.5",
		Name:        xaiBuiltinVideo15ModelID,
		Description: "xAI Grok video generation model.",
	}
}

func xaiBuiltinVideo15PreviewModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          xaiBuiltinVideo15PreviewID,
		Object:      "model",
		Created:     1735689600, // 2025-01-01
		OwnedBy:     "xai",
		Type:        "xai",
		DisplayName: "Grok Imagine Video 1.5 Preview",
		Name:        xaiBuiltinVideo15PreviewID,
		Description: "Compatibility alias for the xAI Grok video generation model.",
	}
}

func xaiBuiltinVideo15LiteModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:                        xaiBuiltinVideo15LiteModelID,
		Object:                    "model",
		Created:                   1787702400, // 2026-08-26
		OwnedBy:                   "xai",
		Type:                      "xai",
		DisplayName:               "Grok Imagine Video 1.5 Lite",
		Name:                      xaiBuiltinVideo15LiteModelID,
		Description:               "xAI Grok Imagine Video 1.5 Lite supports text-to-video and image-to-video generation. Output pricing per second: $0.02 at 480p, $0.03 at 720p, and $0.14 at 1080p.",
		SupportedInputModalities:  []string{"text", "image"},
		SupportedOutputModalities: []string{"video"},
	}
}

func xaiBuiltinSpeechModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          xaiBuiltinSpeechModelID,
		Object:      "model",
		Created:     1773619200, // 2026-03-16
		OwnedBy:     "xai",
		Type:        "xai",
		DisplayName: "Grok TTS",
		Name:        xaiBuiltinSpeechModelID,
		Description: "xAI Grok unary text-to-speech model.",
	}
}

func xaiBuiltinSpeechVoiceModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          xaiBuiltinSpeechVoiceModelID,
		Object:      "model",
		Created:     1773619200, // 2026-03-16
		OwnedBy:     "xai",
		Type:        "xai",
		DisplayName: "Grok Voice TTS 1.0",
		Name:        xaiBuiltinSpeechVoiceModelID,
		Description: "xAI Grok unary text-to-speech model.",
	}
}

func upsertModelInfos(models []*ModelInfo, extras ...*ModelInfo) []*ModelInfo {
	if len(extras) == 0 {
		return models
	}

	extraIDs := make(map[string]struct{}, len(extras))
	extraList := make([]*ModelInfo, 0, len(extras))
	for _, extra := range extras {
		if extra == nil {
			continue
		}
		id := strings.TrimSpace(extra.ID)
		if id == "" {
			continue
		}
		key := strings.ToLower(id)
		if _, exists := extraIDs[key]; exists {
			continue
		}
		extraIDs[key] = struct{}{}
		extraList = append(extraList, cloneModelInfo(extra))
	}

	if len(extraList) == 0 {
		return models
	}

	filtered := make([]*ModelInfo, 0, len(models)+len(extraList))
	for _, model := range models {
		if model == nil {
			continue
		}
		id := strings.TrimSpace(model.ID)
		if id == "" {
			continue
		}
		if _, exists := extraIDs[strings.ToLower(id)]; exists {
			continue
		}
		filtered = append(filtered, model)
	}

	filtered = append(filtered, extraList...)
	return filtered
}

// cloneModelInfos returns a shallow copy of the slice with each element deep-cloned.
func cloneModelInfos(models []*ModelInfo) []*ModelInfo {
	if len(models) == 0 {
		return nil
	}
	out := make([]*ModelInfo, len(models))
	for i, m := range models {
		out[i] = cloneModelInfo(m)
	}
	return out
}

// GetStaticModelDefinitionsByChannel returns static model definitions for a given channel/provider.
// It returns nil when the channel is unknown.
//
// Supported channels:
//   - claude
//   - gemini
//   - gemini-cli
//   - gemini-interactions
//   - vertex
//   - aistudio
//   - codex
//   - kimi
//   - kilo
//   - github-copilot
//   - amazonq
//   - kilocode (alias for kilo)
//   - antigravity (returns static overrides only)
//   - xai
//   - devin
//   - copilot
//   - meta
func GetStaticModelDefinitionsByChannel(channel string) []*ModelInfo {
	models := staticModelDefinitionsByChannel(strings.ToLower(strings.TrimSpace(channel)))
	if models != nil && len(models) == 0 {
		// A known channel with an empty static catalog (e.g. Cline) stays non-nil.
		return []*ModelInfo{}
	}
	return cloneModelInfos(models)
}

// staticModelDefinitionsByChannel returns read-only catalog entries for a normalized channel.
func staticModelDefinitionsByChannel(channel string) []*ModelInfo {
	data := getModels()
	if data == nil {
		data = &staticModelsJSON{}
	}
	switch channel {
	case "claude":
		return GetClaudeModels()
	case "gemini":
		return GetGeminiModels()
	case "gemini-cli":
		return GetGeminiCLIModels()
	case "gemini-interactions":
		return GetGeminiModels()
	case "vertex":
		return data.Vertex
	case "aistudio":
		return data.AIStudio
	case "codex":
		return WithCodexBuiltins(data.CodexPro)
	case "kimi", "kimi-ai", "kimi.ai", "kimi.com":
		return GetKimiModels()
	case "github-copilot":
		return GetGitHubCopilotModels()
	case "kiro":
		return GetKiroModels()
	case "kilo", "kilocode":
		return GetKiloModels()
	case "kilo-gateway":
		return GetKiloGatewayModels()
	case "amazonq":
		return GetAmazonQModels()
	case "antigravity":
		return GetAntigravityModels()
	case "codebuddy":
		return GetCodeBuddyModels()
	case "workbuddy":
		return GetWorkBuddyModels()
	case "cursor":
		return GetCursorModels()
	case "cline":
		// Cline is known, but all of its model definitions are fetched live.
		return []*ModelInfo{}
	case "xai", "x-ai", "grok":
		return WithXAIBuiltins(data.XAI)
	case "copilot":
		return data.Copilot
	case "devin":
		return devinModelDefinitions()
	case "mistral":
		return GetMistralModels()
	case "commandcode", "command-code":
		return GetCommandCodeModels()
	case "opencode":
		return GetOpenCodeModels()
	case "mimocode", "mimo-code":
		return GetMimocodeModels()
	case "deepai":
		return GetDeepAIModels()
	case "meta", "muse":
		return data.Meta
	case "google-ultra":
		return GetGoogleUltraModels()
	default:
		return nil
	}
}

// GetCursorModels returns the fallback Cursor model definitions.
func GetCursorModels() []*ModelInfo {
	return []*ModelInfo{
		{ID: "composer-2.5", Object: "model", OwnedBy: "cursor", Type: "cursor", DisplayName: "Composer 2.5", ContextLength: 200000, MaxCompletionTokens: 64000, Thinking: &ThinkingSupport{Max: 50000, DynamicAllowed: true}},
		{ID: "composer-2", Object: "model", OwnedBy: "cursor", Type: "cursor", DisplayName: "Composer 2", ContextLength: 200000, MaxCompletionTokens: 64000, Thinking: &ThinkingSupport{Max: 50000, DynamicAllowed: true}},
		{ID: "grok-4.5-high", Object: "model", OwnedBy: "cursor", Type: "cursor", DisplayName: "Grok 4.5", ContextLength: 200000, MaxCompletionTokens: 64000, Thinking: &ThinkingSupport{Max: 50000, DynamicAllowed: true}},
		{ID: "grok-4.6-xhigh", Object: "model", OwnedBy: "cursor", Type: "cursor", DisplayName: "Grok 4.6", ContextLength: 200000, MaxCompletionTokens: 64000, Thinking: &ThinkingSupport{Max: 50000, DynamicAllowed: true}},
		{ID: "grok-4.5-fast", Object: "model", OwnedBy: "cursor", Type: "cursor", DisplayName: "Grok 4.5 Fast", ContextLength: 200000, MaxCompletionTokens: 64000, Thinking: &ThinkingSupport{Max: 50000, DynamicAllowed: true}},
		{ID: "grok-4.6-fast", Object: "model", OwnedBy: "cursor", Type: "cursor", DisplayName: "Grok 4.6 Fast", ContextLength: 200000, MaxCompletionTokens: 64000, Thinking: &ThinkingSupport{Max: 50000, DynamicAllowed: true}},
		{ID: "claude-4-sonnet", Object: "model", OwnedBy: "cursor", Type: "cursor", DisplayName: "Claude 4 Sonnet", ContextLength: 200000, MaxCompletionTokens: 64000, Thinking: &ThinkingSupport{Max: 50000, DynamicAllowed: true}},
		{ID: "claude-3.5-sonnet", Object: "model", OwnedBy: "cursor", Type: "cursor", DisplayName: "Claude 3.5 Sonnet", ContextLength: 200000, MaxCompletionTokens: 8192},
		{ID: "claude-opus-5", Object: "model", OwnedBy: "cursor", Type: "cursor", DisplayName: "Claude Opus 5", ContextLength: 200000, MaxCompletionTokens: 64000, Thinking: &ThinkingSupport{Max: 50000, DynamicAllowed: true}},
		{ID: "kimi-k3", Object: "model", OwnedBy: "cursor", Type: "cursor", DisplayName: "Kimi K3", ContextLength: 200000, MaxCompletionTokens: 64000, Thinking: &ThinkingSupport{Max: 50000, DynamicAllowed: true}},
		{ID: "gpt-4o", Object: "model", OwnedBy: "cursor", Type: "cursor", DisplayName: "GPT-4o", ContextLength: 128000, MaxCompletionTokens: 16384},
		{ID: "cursor-small", Object: "model", OwnedBy: "cursor", Type: "cursor", DisplayName: "Cursor Small", ContextLength: 200000, MaxCompletionTokens: 64000},
		{ID: "gemini-2.5-pro", Object: "model", OwnedBy: "cursor", Type: "cursor", DisplayName: "Gemini 2.5 Pro", ContextLength: 1000000, MaxCompletionTokens: 65536, Thinking: &ThinkingSupport{Max: 50000, DynamicAllowed: true}},
	}
}

// LookupStaticModelInfoByChannel searches one provider-specific static section.
// A channel-qualified query can also match a bare catalog ID.
// It does not fall back across providers, so callers can preserve provenance.
func LookupStaticModelInfoByChannel(modelID, channel string) *ModelInfo {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return nil
	}
	channel = strings.ToLower(strings.TrimSpace(channel))
	models := staticModelDefinitionsByChannel(channel)
	if model := findStaticModel(models, modelID); model != nil {
		return cloneModelInfo(model)
	}
	if prefix, nativeID, qualified := strings.Cut(modelID, "/"); qualified && nativeID != "" && strings.EqualFold(prefix, channel) {
		model := findStaticModel(models, nativeID)
		if lowerID := strings.ToLower(nativeID); model == nil && lowerID != nativeID {
			model = findStaticModel(models, lowerID)
		}
		if model != nil {
			info := cloneModelInfo(model)
			info.ID = channel + "/" + info.ID
			return info
		}
	}
	if channel == "claude" {
		for _, familyID := range claudeFamilyModelIDs(modelID) {
			if model := findStaticModel(models, familyID); model != nil {
				return cloneModelInfo(model)
			}
		}
	}
	return nil
}

// GetMetaModels returns the standard Meta Muse model definitions.
func GetMetaModels() []*ModelInfo {
	return cloneModelInfos(getModels().Meta)
}

// GetGoogleUltraModels returns the Google AI Ultra plan release model definitions.
// Plan tokens cannot call models.list; if a remote models.json omits google-ultra,
// this falls back to the built-in release catalog.
func GetGoogleUltraModels() []*ModelInfo {
	if models := getModels().GoogleUltra; len(models) > 0 {
		return cloneModelInfos(models)
	}
	return defaultGoogleUltraModels()
}

func defaultGoogleUltraModels() []*ModelInfo {
	return []*ModelInfo{
		{
			ID:                  "gemini-4-hydrogen",
			Object:              "model",
			OwnedBy:             "google",
			Type:                "google-ultra",
			DisplayName:         "Gemini 4 Hydrogen",
			Name:                "models/gemini-4-hydrogen",
			Version:             "4.0",
			Description:         "Gemini 4 Hydrogen (Google AI Ultra plan)",
			ContextLength:       1048576,
			InputTokenLimit:     1048576,
			OutputTokenLimit:    65536,
			MaxCompletionTokens: 65536,
			Thinking: &ThinkingSupport{
				Min:            128,
				Max:            65535,
				DynamicAllowed: true,
				Levels:         []string{"low", "medium", "high", "xhigh"},
			},
			SupportedInputModalities:  []string{"text", "image", "audio", "video"},
			SupportedOutputModalities: []string{"text"},
		},
		{
			ID:                  "gemini-4-neon",
			Object:              "model",
			OwnedBy:             "google",
			Type:                "google-ultra",
			DisplayName:         "Gemini 4 Neon",
			Name:                "models/gemini-4-neon",
			Version:             "4.0",
			Description:         "Gemini 4 Neon (Google AI Ultra plan)",
			ContextLength:       1048576,
			InputTokenLimit:     1048576,
			OutputTokenLimit:    65536,
			MaxCompletionTokens: 65536,
			Thinking: &ThinkingSupport{
				Min:            128,
				Max:            65535,
				DynamicAllowed: true,
				Levels:         []string{"low", "medium", "high", "xhigh"},
			},
			SupportedInputModalities:  []string{"text", "image", "audio", "video"},
			SupportedOutputModalities: []string{"text"},
		},
		{
			ID:                  "gemini-4-carbon",
			Object:              "model",
			OwnedBy:             "google",
			Type:                "google-ultra",
			DisplayName:         "Gemini 4 Carbon",
			Name:                "models/gemini-4-carbon",
			Version:             "4.0",
			Description:         "Gemini 4 Carbon (Google AI Ultra plan)",
			ContextLength:       1048576,
			InputTokenLimit:     1048576,
			OutputTokenLimit:    65536,
			MaxCompletionTokens: 65536,
			Thinking: &ThinkingSupport{
				Min:            128,
				Max:            65535,
				DynamicAllowed: true,
				Levels:         []string{"low", "medium", "high"},
			},
			SupportedInputModalities:  []string{"text", "image", "audio", "video"},
			SupportedOutputModalities: []string{"text"},
		},
		{
			ID:                  "gemini-3.5-flash-lite",
			Object:              "model",
			OwnedBy:             "google",
			Type:                "google-ultra",
			DisplayName:         "Gemini 3.5 Flash Lite",
			Name:                "models/gemini-3.5-flash-lite",
			Version:             "3.5",
			Description:         "Gemini 3.5 Flash Lite (Google AI Ultra plan)",
			ContextLength:       1048576,
			InputTokenLimit:     1048576,
			OutputTokenLimit:    65536,
			MaxCompletionTokens: 65536,
			Thinking: &ThinkingSupport{
				Min:            128,
				Max:            32768,
				DynamicAllowed: true,
				Levels:         []string{"minimal", "low", "medium", "high"},
			},
			SupportedInputModalities:  []string{"text", "image", "audio", "video"},
			SupportedOutputModalities: []string{"text"},
		},
		{
			ID:                  "gemini-flash-lite-latest",
			Object:              "model",
			OwnedBy:             "google",
			Type:                "google-ultra",
			DisplayName:         "Gemini Flash-Lite Latest",
			Name:                "models/gemini-flash-lite-latest",
			Version:             "3.5",
			Description:         "Gemini Flash-Lite Latest (Google AI Ultra plan)",
			ContextLength:       1048576,
			InputTokenLimit:     1048576,
			OutputTokenLimit:    65536,
			MaxCompletionTokens: 65536,
			Thinking: &ThinkingSupport{
				Min:            128,
				Max:            32768,
				DynamicAllowed: true,
				Levels:         []string{"minimal", "low", "medium", "high"},
			},
			SupportedInputModalities:  []string{"text", "image", "audio", "video"},
			SupportedOutputModalities: []string{"text"},
		},
	}
}

// LookupStaticModelInfo searches all static model definitions for a model by ID.
// Returns nil if no matching model is found.
func LookupStaticModelInfo(modelID string) *ModelInfo {
	return lookupStaticModelInfo(modelID, devinModelDefinitions())
}

func lookupStaticModelInfo(modelID string, additionalCatalog []*ModelInfo) *ModelInfo {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return nil
	}
	if channel, _, qualified := strings.Cut(modelID, "/"); qualified {
		if info := LookupStaticModelInfoByChannel(modelID, channel); info != nil {
			return info
		}
	}

	data := getModels()
	if data == nil {
		data = &staticModelsJSON{}
	}
	for _, models := range [][]*ModelInfo{
		data.Claude,
		data.Gemini,
		data.GeminiCLI,
		data.Vertex,
		data.AIStudio,
		data.CodexPro,
		data.Kimi,
		data.Antigravity,
		GetGitHubCopilotModels(),
		GetKiroModels(),
		GetKiloModels(),
		GetAmazonQModels(),
		GetCodeBuddyModels(),
		GetCursorModels(),
		data.XAI,
		data.Mistral,
		data.Meta,
		data.Copilot,
		data.GoogleUltra,
		// Keep the existing lookup order for bare IDs shared with independent catalogs.
		additionalCatalog,
	} {
		if model := findStaticModel(models, modelID); model != nil {
			return cloneModelInfo(model)
		}
	}
	if strings.HasPrefix(modelID, "claude-") {
		return LookupStaticModelInfoByChannel(modelID, "claude")
	}
	return nil
}

func findStaticModel(models []*ModelInfo, modelID string) *ModelInfo {
	for _, model := range models {
		if model != nil && model.ID == modelID {
			return model
		}
	}
	return nil
}

// LookupStaticModelInfoForProvider searches static model definitions for a provider only.
// Returns nil if the provider has no static definitions or no matching model is found.
func LookupStaticModelInfoForProvider(modelID string, provider string) *ModelInfo {
	return LookupStaticModelInfoByChannel(modelID, provider)
}

// defaultCopilotClaudeContextLength is the conservative prompt token limit for
// Claude models accessed via the GitHub Copilot API. Individual accounts are
// capped at 128K; business accounts at 168K. When the dynamic /models API fetch
// succeeds, the real per-account limit overrides this value. This constant is
// only used as a safe fallback.
const defaultCopilotClaudeContextLength = 128000

// GetGitHubCopilotModels returns conservative fallback models for GitHub Copilot.
// Credential-specific availability should come from the Copilot /models API;
// this static fallback intentionally keeps only models we allow advertising.
func GetGitHubCopilotModels() []*ModelInfo {
	now := int64(1732752000) // 2024-11-27
	copilotClaudeEndpoints := []string{"/chat/completions", "/messages"}

	return []*ModelInfo{
		{
			ID:                  "claude-haiku-4.5",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "Claude Haiku 4.5",
			Description:         "Anthropic Claude Haiku 4.5 via GitHub Copilot",
			ContextLength:       defaultCopilotClaudeContextLength,
			MaxCompletionTokens: 64000,
			SupportedEndpoints:  copilotClaudeEndpoints,
		},
		{
			ID:                  "gemini-2.5-pro",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "Gemini 2.5 Pro",
			Description:         "Google Gemini 2.5 Pro via GitHub Copilot",
			ContextLength:       1048576,
			MaxCompletionTokens: 65536,
			SupportedEndpoints:  []string{"/chat/completions"},
		},
		{
			ID:                  "gemini-3-pro-preview",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "Gemini 3 Pro (Preview)",
			Description:         "Google Gemini 3 Pro Preview via GitHub Copilot",
			ContextLength:       1048576,
			MaxCompletionTokens: 65536,
			SupportedEndpoints:  []string{"/chat/completions"},
		},
		{
			ID:                  "gemini-3.1-pro-preview",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "Gemini 3.1 Pro (Preview)",
			Description:         "Google Gemini 3.1 Pro Preview via GitHub Copilot",
			ContextLength:       173000,
			MaxCompletionTokens: 65536,
			SupportedEndpoints:  []string{"/chat/completions"},
		},
		{
			ID:                  "gemini-3-flash-preview",
			Object:              "model",
			Created:             now,
			OwnedBy:             "github-copilot",
			Type:                "github-copilot",
			DisplayName:         "Gemini 3 Flash (Preview)",
			Description:         "Google Gemini 3 Flash Preview via GitHub Copilot",
			ContextLength:       173000,
			MaxCompletionTokens: 65536,
			SupportedEndpoints:  []string{"/chat/completions"},
		},
	}
}

// IsAllowedGitHubCopilotModel reports Copilot models that may be advertised even
// when GitHub's /models endpoint returns additional unsupported models.
func IsAllowedGitHubCopilotModel(modelID string) bool {
	switch strings.ToLower(strings.TrimSpace(modelID)) {
	case "claude-haiku-4.5",
		"gemini-2.5-pro",
		"gemini-3-pro-preview",
		"gemini-3.1-pro-preview",
		"gemini-3-flash-preview":
		return true
	default:
		return false
	}
}

// GetKiroModels returns the Kiro (AWS CodeWhisperer) model definitions
func GetKiroModels() []*ModelInfo {
	return []*ModelInfo{
		// --- Base Models ---
		{
			ID:                  "kiro-auto",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro Auto",
			Description:         "Automatic model selection by Kiro",
			ContextLength:       1000000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-claude-opus-4-6",
			Object:              "model",
			Created:             1736899200, // 2025-01-15
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro Claude Opus 4.6",
			Description:         "Claude Opus 4.6 via Kiro (2.2x credit)",
			ContextLength:       1000000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-claude-opus-4-7",
			Object:              "model",
			Created:             1743465600,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro Claude Opus 4.7",
			Description:         "Claude Opus 4.7 via Kiro (1.5x billing, 666667 effective context)",
			ContextLength:       666667,
			MaxCompletionTokens: 128000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-claude-opus-4-8",
			Object:              "model",
			Created:             1743465600,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro Claude Opus 4.8",
			Description:         "Claude Opus 4.8 via Kiro (1.5x billing, 666667 effective context)",
			ContextLength:       666667,
			MaxCompletionTokens: 128000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-claude-opus-5",
			Object:              "model",
			Created:             1743465600,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro Claude Opus 5",
			Description:         "Claude Opus 5 via Kiro (1.5x billing, 666667 effective context)",
			ContextLength:       666667,
			MaxCompletionTokens: 128000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-claude-sonnet-4-6",
			Object:              "model",
			Created:             1739836800, // 2025-02-18
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro Claude Sonnet 4.6",
			Description:         "Claude Sonnet 4.6 via Kiro (1.3x credit)",
			ContextLength:       1000000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-claude-opus-4-5",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro Claude Opus 4.5",
			Description:         "Claude Opus 4.5 via Kiro (2.2x credit)",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-claude-sonnet-4-5",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro Claude Sonnet 4.5",
			Description:         "Claude Sonnet 4.5 via Kiro (1.3x credit)",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-claude-sonnet-4",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro Claude Sonnet 4",
			Description:         "Claude Sonnet 4 via Kiro (1.3x credit)",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-claude-haiku-4-5",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro Claude Haiku 4.5",
			Description:         "Claude Haiku 4.5 via Kiro (0.4x credit)",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		// --- 第三方模型 (通过 Kiro 接入) ---
		{
			ID:                  "kiro-deepseek-3-2",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro DeepSeek 3.2",
			Description:         "DeepSeek 3.2 via Kiro",
			ContextLength:       164000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-minimax-m2-1",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro MiniMax M2.1",
			Description:         "MiniMax M2.1 via Kiro",
			ContextLength:       196000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-qwen3-coder-next",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro Qwen3 Coder Next",
			Description:         "Qwen3 Coder Next via Kiro",
			ContextLength:       256000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-claude-sonnet-5",
			Object:              "model",
			Created:             1743465600,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro Claude Sonnet 5",
			Description:         "Claude Sonnet 5 via Kiro (adaptive thinking)",
			ContextLength:       666667,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 120000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-claude-sonnet-5-thinking",
			Object:              "model",
			Created:             1743465600,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro Claude Sonnet 5 (Thinking)",
			Description:         "Claude Sonnet 5 via Kiro with adaptive thinking",
			ContextLength:       666667,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 120000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-minimax-m2-5",
			Object:              "model",
			Created:             1743465600,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro MiniMax M2.5",
			Description:         "MiniMax M2.5 via Kiro",
			ContextLength:       196000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-glm-5",
			Object:              "model",
			Created:             1743465600,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro GLM-5",
			Description:         "GLM-5 via Kiro",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-gpt-5-6-sol",
			Object:              "model",
			Created:             1743465600,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro GPT-5.6 Sol",
			Description:         "GPT-5.6 Sol via Kiro (native reasoning)",
			ContextLength:       272000,
			MaxCompletionTokens: 128000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 128000, ZeroAllowed: true, DynamicAllowed: true, Levels: []string{"low", "medium", "high", "xhigh", "max"}},
		},
		{
			ID:                  "kiro-gpt-5-6-terra",
			Object:              "model",
			Created:             1743465600,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro GPT-5.6 Terra",
			Description:         "GPT-5.6 Terra via Kiro (native reasoning)",
			ContextLength:       272000,
			MaxCompletionTokens: 128000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 128000, ZeroAllowed: true, DynamicAllowed: true, Levels: []string{"low", "medium", "high", "xhigh", "max"}},
		},
		{
			ID:                  "kiro-gpt-5-6-luna",
			Object:              "model",
			Created:             1743465600,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro GPT-5.6 Luna",
			Description:         "GPT-5.6 Luna via Kiro (native reasoning)",
			ContextLength:       272000,
			MaxCompletionTokens: 128000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 128000, ZeroAllowed: true, DynamicAllowed: true, Levels: []string{"low", "medium", "high", "xhigh", "max"}},
		},
		{
			ID:                  "kiro-gpt-4o",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro GPT-4o",
			Description:         "OpenAI GPT-4o via Kiro",
			ContextLength:       128000,
			MaxCompletionTokens: 16384,
		},
		{
			ID:                  "kiro-gpt-4",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro GPT-4",
			Description:         "OpenAI GPT-4 via Kiro",
			ContextLength:       128000,
			MaxCompletionTokens: 8192,
		},
		{
			ID:                  "kiro-gpt-4-turbo",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro GPT-4 Turbo",
			Description:         "OpenAI GPT-4 Turbo via Kiro",
			ContextLength:       128000,
			MaxCompletionTokens: 16384,
		},
		{
			ID:                  "kiro-gpt-3-5-turbo",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro GPT-3.5 Turbo",
			Description:         "OpenAI GPT-3.5 Turbo via Kiro",
			ContextLength:       16384,
			MaxCompletionTokens: 4096,
		},
		// --- Agentic Variants (Optimized for coding agents with chunked writes) ---
		{
			ID:                  "kiro-claude-opus-4-6-agentic",
			Object:              "model",
			Created:             1736899200, // 2025-01-15
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro Claude Opus 4.6 (Agentic)",
			Description:         "Claude Opus 4.6 optimized for coding agents (chunked writes)",
			ContextLength:       1000000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-claude-sonnet-4-6-agentic",
			Object:              "model",
			Created:             1739836800, // 2025-02-18
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro Claude Sonnet 4.6 (Agentic)",
			Description:         "Claude Sonnet 4.6 optimized for coding agents (chunked writes)",
			ContextLength:       1000000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-claude-sonnet-5-agentic",
			Object:              "model",
			Created:             1743465600,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro Claude Sonnet 5 (Agentic)",
			Description:         "Claude Sonnet 5 optimized for coding agents (chunked writes)",
			ContextLength:       666667,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 120000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-minimax-m2-5-agentic",
			Object:              "model",
			Created:             1743465600,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro MiniMax M2.5 (Agentic)",
			Description:         "MiniMax M2.5 optimized for coding agents (chunked writes)",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-glm-5-agentic",
			Object:              "model",
			Created:             1743465600,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro GLM-5 (Agentic)",
			Description:         "GLM-5 optimized for coding agents (chunked writes)",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-claude-opus-4-5-agentic",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro Claude Opus 4.5 (Agentic)",
			Description:         "Claude Opus 4.5 optimized for coding agents (chunked writes)",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-claude-sonnet-4-5-agentic",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro Claude Sonnet 4.5 (Agentic)",
			Description:         "Claude Sonnet 4.5 optimized for coding agents (chunked writes)",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-claude-sonnet-4-agentic",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro Claude Sonnet 4 (Agentic)",
			Description:         "Claude Sonnet 4 optimized for coding agents (chunked writes)",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-claude-haiku-4-5-agentic",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro Claude Haiku 4.5 (Agentic)",
			Description:         "Claude Haiku 4.5 optimized for coding agents (chunked writes)",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-deepseek-3-2-agentic",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro DeepSeek 3.2 (Agentic)",
			Description:         "DeepSeek 3.2 optimized for coding agents (chunked writes)",
			ContextLength:       128000,
			MaxCompletionTokens: 32768,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-minimax-m2-1-agentic",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro MiniMax M2.1 (Agentic)",
			Description:         "MiniMax M2.1 optimized for coding agents (chunked writes)",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
		{
			ID:                  "kiro-qwen3-coder-next-agentic",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Kiro Qwen3 Coder Next (Agentic)",
			Description:         "Qwen3 Coder Next optimized for coding agents (chunked writes)",
			ContextLength:       128000,
			MaxCompletionTokens: 32768,
			Thinking:            &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true},
		},
	}
}

// GetAmazonQModels returns the Amazon Q (AWS CodeWhisperer) model definitions.
// These models use the same API as Kiro and share the same executor.
func GetAmazonQModels() []*ModelInfo {
	return []*ModelInfo{
		{
			ID:                  "amazonq-auto",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro", // Uses Kiro executor - same API
			DisplayName:         "Amazon Q Auto",
			Description:         "Automatic model selection by Amazon Q",
			ContextLength:       1000000,
			MaxCompletionTokens: 64000,
		},
		{
			ID:                  "amazonq-claude-opus-4.5",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Amazon Q Claude Opus 4.5",
			Description:         "Claude Opus 4.5 via Amazon Q (2.2x credit)",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
		},
		{
			ID:                  "amazonq-claude-sonnet-4.5",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Amazon Q Claude Sonnet 4.5",
			Description:         "Claude Sonnet 4.5 via Amazon Q (1.3x credit)",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
		},
		{
			ID:                  "amazonq-claude-sonnet-4",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Amazon Q Claude Sonnet 4",
			Description:         "Claude Sonnet 4 via Amazon Q (1.3x credit)",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
		},
		{
			ID:                  "amazonq-claude-haiku-4.5",
			Object:              "model",
			Created:             1732752000,
			OwnedBy:             "aws",
			Type:                "kiro",
			DisplayName:         "Amazon Q Claude Haiku 4.5",
			Description:         "Claude Haiku 4.5 via Amazon Q (0.4x credit)",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
		},
	}
}

// claudeFamilyModelIDs returns the catalog IDs a Claude model variant may belong
// to: without a "[...]" context suffix, then also without a "-YYYYMMDD" date.
func claudeFamilyModelIDs(modelID string) []string {
	if !strings.HasPrefix(modelID, "claude-") {
		return nil
	}
	var ids []string
	base := modelID
	if i := strings.IndexByte(base, '['); i > 0 && strings.HasSuffix(base, "]") {
		base = base[:i]
		ids = append(ids, base)
	}
	if n := len(base); n > 9 && base[n-9] == '-' && isEightDigits(base[n-8:]) {
		ids = append(ids, base[:n-9])
	}
	return ids
}

func isEightDigits(s string) bool {
	if len(s) != 8 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
