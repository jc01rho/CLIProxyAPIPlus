package diff

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

type GeminiModelsSummary struct {
	hash  string
	count int
}

type ClaudeModelsSummary struct {
	hash  string
	count int
}

type CodexModelsSummary struct {
	hash  string
	count int
}

type VertexModelsSummary struct {
	hash  string
	count int
}

type CommandCodeModelsSummary struct {
	hash  string
	count int
}

type MistralModelsSummary struct {
	hash  string
	count int
}

type OpenCodeModelsSummary struct {
	hash  string
	count int
}

type DeepAIModelsSummary struct {
	hash  string
	count int
}

type MinimaxModelsSummary struct {
	hash  string
	count int
}

type MimocodeModelsSummary struct {
	hash  string
	count int
}

// SummarizeGeminiModels hashes Gemini model aliases for change detection.
func SummarizeGeminiModels(models []config.GeminiModel) GeminiModelsSummary {
	if len(models) == 0 {
		return GeminiModelsSummary{}
	}
	keys := normalizeModelPairs(func(out func(key string)) {
		for _, model := range models {
			name := strings.TrimSpace(model.Name)
			alias := strings.TrimSpace(model.Alias)
			if name == "" && alias == "" {
				continue
			}
			isCompat := "false"
			if model.IsCompat {
				isCompat = "true"
			}
			out(strings.ToLower(name) + "|" + strings.ToLower(alias) + "|" + strings.TrimSpace(model.DisplayName) + "|is-compat=" + isCompat + thinkingHashSuffix(model.Thinking))
		}
	})
	return GeminiModelsSummary{
		hash:  hashJoined(keys),
		count: len(keys),
	}
}

// SummarizeClaudeModels hashes Claude model aliases for change detection.
func SummarizeClaudeModels(models []config.ClaudeModel) ClaudeModelsSummary {
	if len(models) == 0 {
		return ClaudeModelsSummary{}
	}
	keys := normalizeModelPairs(func(out func(key string)) {
		for _, model := range models {
			name := strings.TrimSpace(model.Name)
			alias := strings.TrimSpace(model.Alias)
			if name == "" && alias == "" {
				continue
			}
			isCompat := "false"
			if model.IsCompat {
				isCompat = "true"
			}
			out(strings.ToLower(name) + "|" + strings.ToLower(alias) + "|" + strings.TrimSpace(model.DisplayName) + "|is-compat=" + isCompat + thinkingHashSuffix(model.Thinking))
		}
	})
	return ClaudeModelsSummary{
		hash:  hashJoined(keys),
		count: len(keys),
	}
}

// SummarizeCodexModels hashes Codex model aliases for change detection.
func SummarizeCodexModels(models []config.CodexModel) CodexModelsSummary {
	if len(models) == 0 {
		return CodexModelsSummary{}
	}
	keys := normalizeModelPairs(func(out func(key string)) {
		for _, model := range models {
			name := strings.TrimSpace(model.Name)
			alias := strings.TrimSpace(model.Alias)
			if name == "" && alias == "" {
				continue
			}
			forceMapping := "false"
			if model.ForceMapping {
				forceMapping = "true"
			}
			isCompat := "false"
			if model.IsCompat {
				isCompat = "true"
			}
			out(strings.ToLower(name) + "|" + strings.ToLower(alias) + "|" + strings.TrimSpace(model.DisplayName) + "|force-mapping=" + forceMapping + "|is-compat=" + isCompat + thinkingHashSuffix(model.Thinking))
		}
	})
	return CodexModelsSummary{
		hash:  hashJoined(keys),
		count: len(keys),
	}
}

// SummarizeVertexModels hashes Vertex-compatible model aliases for change detection.
func SummarizeVertexModels(models []config.VertexCompatModel) VertexModelsSummary {
	if len(models) == 0 {
		return VertexModelsSummary{}
	}
	names := make([]string, 0, len(models))
	for _, model := range models {
		name := strings.TrimSpace(model.Name)
		alias := strings.TrimSpace(model.Alias)
		if name == "" && alias == "" {
			continue
		}
		if alias != "" {
			name = alias
		}
		key := name + "|" + strings.TrimSpace(model.DisplayName)
		if model.OpenAPI != nil {
			key += fmt.Sprintf("|openapi=%t", *model.OpenAPI)
		}
		names = append(names, key+thinkingHashSuffix(model.Thinking))
	}
	if len(names) == 0 {
		return VertexModelsSummary{}
	}
	sort.Strings(names)
	sum := sha256.Sum256([]byte(strings.Join(names, "|")))
	return VertexModelsSummary{
		hash:  hex.EncodeToString(sum[:]),
		count: len(names),
	}
}

// SummarizeOpenCodeModels hashes OpenCode model aliases for change detection.
func SummarizeOpenCodeModels(models []config.OpenCodeModel) OpenCodeModelsSummary {
	if len(models) == 0 {
		return OpenCodeModelsSummary{}
	}
	keys := normalizeModelPairs(func(out func(key string)) {
		for _, model := range models {
			name := strings.TrimSpace(model.Name)
			alias := strings.TrimSpace(model.Alias)
			if name == "" && alias == "" {
				continue
			}
			out(strings.ToLower(name) + "|" + strings.ToLower(alias))
		}
	})
	return OpenCodeModelsSummary{
		hash:  hashJoined(keys),
		count: len(keys),
	}
}

// SummarizeMimocodeModels hashes MiMo model aliases for change detection.
func SummarizeMimocodeModels(models []config.MimocodeModel) MimocodeModelsSummary {
	if len(models) == 0 {
		return MimocodeModelsSummary{}
	}
	keys := normalizeModelPairs(func(out func(key string)) {
		for _, model := range models {
			name := strings.TrimSpace(model.Name)
			alias := strings.TrimSpace(model.Alias)
			if name == "" && alias == "" {
				continue
			}
			out(strings.ToLower(name) + "|" + strings.ToLower(alias))
		}
	})
	return MimocodeModelsSummary{hash: hashJoined(keys), count: len(keys)}
}

// SummarizeCommandCodeModels hashes CommandCode model aliases for change detection.
func SummarizeCommandCodeModels(models []config.CommandCodeModel) CommandCodeModelsSummary {
	if len(models) == 0 {
		return CommandCodeModelsSummary{}
	}
	keys := normalizeModelPairs(func(out func(key string)) {
		for _, model := range models {
			name := strings.TrimSpace(model.Name)
			alias := strings.TrimSpace(model.Alias)
			if name == "" && alias == "" {
				continue
			}
			out(strings.ToLower(name) + "|" + strings.ToLower(alias))
		}
	})
	return CommandCodeModelsSummary{
		hash:  hashJoined(keys),
		count: len(keys),
	}
}

// SummarizeDeepAIModels hashes DeepAI model aliases for change detection.
func SummarizeDeepAIModels(models []config.DeepAIModel) DeepAIModelsSummary {
	if len(models) == 0 {
		return DeepAIModelsSummary{}
	}
	keys := normalizeModelPairs(func(out func(key string)) {
		for _, model := range models {
			name := strings.TrimSpace(model.Name)
			alias := strings.TrimSpace(model.Alias)
			if name == "" && alias == "" {
				continue
			}
			out(strings.ToLower(name) + "|" + strings.ToLower(alias))
		}
	})
	return DeepAIModelsSummary{hash: hashJoined(keys), count: len(keys)}
}

// SummarizeMinimaxModels hashes Minimax model aliases for change detection.
func SummarizeMinimaxModels(models []config.MinimaxModel) MinimaxModelsSummary {
	if len(models) == 0 {
		return MinimaxModelsSummary{}
	}
	keys := normalizeModelPairs(func(out func(key string)) {
		for _, model := range models {
			name := strings.TrimSpace(model.Name)
			alias := strings.TrimSpace(model.Alias)
			if name == "" && alias == "" {
				continue
			}
			out(strings.ToLower(name) + "|" + strings.ToLower(alias))
		}
	})
	return MinimaxModelsSummary{hash: hashJoined(keys), count: len(keys)}
}

type MinimaxCredentialEntriesSummary struct {
	hash  string
	count int
}

// SummarizeMinimaxCredentialEntries hashes nested api-key-entries for change
// detection without exposing key material.
func SummarizeMinimaxCredentialEntries(entries []config.OpenAICompatibilityAPIKey) MinimaxCredentialEntriesSummary {
	if len(entries) == 0 {
		return MinimaxCredentialEntriesSummary{}
	}
	keys := make([]string, 0, len(entries))
	for _, entry := range entries {
		weight := ""
		if entry.Weight != nil {
			weight = strconv.Itoa(*entry.Weight)
		}
		pool := config.FormatConnectionPoolDedupID(entry.ConnectionPool)
		keys = append(keys, strings.Join([]string{
			strings.TrimSpace(entry.APIKey),
			strings.TrimSpace(entry.ProxyURL),
			weight,
			strings.TrimSpace(entry.Comment),
			pool,
		}, "\x00"))
	}
	return MinimaxCredentialEntriesSummary{hash: hashJoined(keys), count: len(keys)}
}
