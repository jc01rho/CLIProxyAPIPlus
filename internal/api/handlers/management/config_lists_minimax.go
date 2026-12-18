package management

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// minimax-api-key: []MinimaxKey
func (h *Handler) GetMinimaxKeys(c *gin.Context) {
	c.JSON(200, gin.H{"minimax-api-key": h.minimaxKeysWithAuthIndex()})
}

func (h *Handler) PutMinimaxKeys(c *gin.Context) {
	data, errRead := c.GetRawData()
	if errRead != nil {
		c.JSON(400, gin.H{"error": "failed to read body"})
		return
	}
	var entries []config.MinimaxKey
	if errUnmarshal := json.Unmarshal(data, &entries); errUnmarshal != nil {
		var wrapper struct {
			Items []config.MinimaxKey `json:"items"`
		}
		if errWrapper := json.Unmarshal(data, &wrapper); errWrapper != nil {
			c.JSON(400, gin.H{"error": "invalid body"})
			return
		}
		entries = wrapper.Items
	}
	for providerIndex := range entries {
		for keyIndex := range entries[providerIndex].APIKeyEntries {
			field := fmt.Sprintf("minimax-api-key[%d].api-key-entries[%d].weight", providerIndex, keyIndex)
			if rejectInvalidCredentialWeight(c, field, entries[providerIndex].APIKeyEntries[keyIndex].Weight) {
				return
			}
		}
	}
	candidate := &config.Config{MinimaxKey: append([]config.MinimaxKey(nil), entries...)}
	if errSanitize := candidate.SanitizeMinimaxKeys(); errSanitize != nil {
		c.JSON(400, gin.H{"error": errSanitize.Error()})
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cfg.MinimaxKey = candidate.MinimaxKey
	h.persistLocked(c)
}

func (h *Handler) PatchMinimaxKey(c *gin.Context) {
	type minimaxKeyPatch struct {
		APIKey         *string                             `json:"api-key"`
		Comment        *string                             `json:"comment"`
		Priority       *int                                `json:"priority"`
		Prefix         *string                             `json:"prefix"`
		BaseURL        *string                             `json:"base-url"`
		ProxyURL       *string                             `json:"proxy-url"`
		BillingClass   *string                             `json:"billing-class"`
		Models         *[]config.MinimaxModel              `json:"models"`
		Headers        *map[string]string                  `json:"headers"`
		ExcludedModels *[]string                           `json:"excluded-models"`
		DisableCooling *bool                               `json:"disable-cooling"`
		APIKeyEntries  *[]config.OpenAICompatibilityAPIKey `json:"api-key-entries"`
	}
	var body struct {
		Index *int             `json:"index"`
		Match *string          `json:"match"`
		Value *minimaxKeyPatch `json:"value"`
	}
	if errBind := c.ShouldBindJSON(&body); errBind != nil || body.Value == nil {
		c.JSON(400, gin.H{"error": "invalid body"})
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	targetIndex := -1
	if body.Index != nil && *body.Index >= 0 && *body.Index < len(h.cfg.MinimaxKey) {
		targetIndex = *body.Index
	}
	if targetIndex == -1 && body.Match != nil {
		match := strings.TrimSpace(*body.Match)
		for i := range h.cfg.MinimaxKey {
			if h.cfg.MinimaxKey[i].ContainsAPIKey(match) || strings.TrimSpace(h.cfg.MinimaxKey[i].Comment) == match {
				targetIndex = i
				break
			}
		}
	}
	if targetIndex == -1 {
		c.JSON(404, gin.H{"error": "item not found"})
		return
	}

	entry := h.cfg.MinimaxKey[targetIndex]
	if body.Value.APIKey != nil {
		entry.APIKey = strings.TrimSpace(*body.Value.APIKey)
	}
	if body.Value.Comment != nil {
		entry.Comment = strings.TrimSpace(*body.Value.Comment)
	}
	if body.Value.Priority != nil {
		entry.Priority = *body.Value.Priority
	}
	if body.Value.Prefix != nil {
		entry.Prefix = strings.TrimSpace(*body.Value.Prefix)
	}
	if body.Value.BaseURL != nil {
		entry.BaseURL = strings.TrimSpace(*body.Value.BaseURL)
	}
	if body.Value.ProxyURL != nil {
		entry.ProxyURL = strings.TrimSpace(*body.Value.ProxyURL)
	}
	if body.Value.BillingClass != nil {
		entry.BillingClass = config.BillingClass(normalizeBillingClassValue(*body.Value.BillingClass))
	}
	if body.Value.Models != nil {
		entry.Models = append([]config.MinimaxModel(nil), (*body.Value.Models)...)
	}
	if body.Value.Headers != nil {
		entry.Headers = config.NormalizeHeaders(*body.Value.Headers)
	}
	if body.Value.ExcludedModels != nil {
		entry.ExcludedModels = config.NormalizeExcludedModels(*body.Value.ExcludedModels)
	}
	if body.Value.DisableCooling != nil {
		entry.DisableCooling = *body.Value.DisableCooling
	}
	if body.Value.APIKeyEntries != nil {
		entry.APIKeyEntries = append([]config.OpenAICompatibilityAPIKey(nil), (*body.Value.APIKeyEntries)...)
	}
	normalizeMinimaxKey(&entry)
	h.cfg.MinimaxKey[targetIndex] = entry
	if errSanitize := h.cfg.SanitizeMinimaxKeys(); errSanitize != nil {
		c.JSON(400, gin.H{"error": errSanitize.Error()})
		return
	}
	h.persistLocked(c)
}

func (h *Handler) DeleteMinimaxKey(c *gin.Context) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if val := strings.TrimSpace(c.Query("api-key")); val != "" {
		if baseRaw, okBase := c.GetQuery("base-url"); okBase {
			base := strings.TrimSpace(baseRaw)
			out := make([]config.MinimaxKey, 0, len(h.cfg.MinimaxKey))
			for _, entry := range h.cfg.MinimaxKey {
				if entry.ContainsAPIKey(val) && strings.TrimSpace(entry.BaseURL) == base {
					continue
				}
				out = append(out, entry)
			}
			h.cfg.MinimaxKey = out
			h.persistLocked(c)
			return
		}

		matchIndex := -1
		matchCount := 0
		for i := range h.cfg.MinimaxKey {
			if h.cfg.MinimaxKey[i].ContainsAPIKey(val) {
				matchCount++
			}
		}
		if matchCount == 1 {
			for i := range h.cfg.MinimaxKey {
				if h.cfg.MinimaxKey[i].ContainsAPIKey(val) {
					matchIndex = i
					break
				}
			}
		}
		if matchIndex != -1 {
			h.cfg.MinimaxKey = append(h.cfg.MinimaxKey[:matchIndex], h.cfg.MinimaxKey[matchIndex+1:]...)
		}
		h.persistLocked(c)
		return
	}
	if idxStr := c.Query("index"); idxStr != "" {
		var idx int
		_, errScan := fmt.Sscanf(idxStr, "%d", &idx)
		if errScan == nil && idx >= 0 && idx < len(h.cfg.MinimaxKey) {
			h.cfg.MinimaxKey = append(h.cfg.MinimaxKey[:idx], h.cfg.MinimaxKey[idx+1:]...)
			h.persistLocked(c)
			return
		}
	}
	c.JSON(400, gin.H{"error": "missing api-key or index"})
}

// normalizeMinimaxKey trims a MiniMax config entry before it is persisted.
func normalizeMinimaxKey(entry *config.MinimaxKey) {
	if entry == nil {
		return
	}
	entry.APIKey = strings.TrimSpace(entry.APIKey)
	entry.Comment = strings.TrimSpace(entry.Comment)
	entry.Prefix = strings.TrimSpace(entry.Prefix)
	entry.BaseURL = strings.TrimSpace(entry.BaseURL)
	entry.ProxyURL = strings.TrimSpace(entry.ProxyURL)
	nested := make([]config.OpenAICompatibilityAPIKey, 0, len(entry.APIKeyEntries))
	for _, apiKeyEntry := range entry.APIKeyEntries {
		apiKeyEntry.APIKey = strings.TrimSpace(apiKeyEntry.APIKey)
		apiKeyEntry.ProxyURL = strings.TrimSpace(apiKeyEntry.ProxyURL)
		apiKeyEntry.Comment = strings.TrimSpace(apiKeyEntry.Comment)
		if apiKeyEntry.APIKey != "" {
			nested = append(nested, apiKeyEntry)
		}
	}
	entry.APIKeyEntries = nested
	config.FoldMinimaxLegacyAPIKey(entry)
	entry.BillingClass = config.BillingClass(normalizeBillingClassValue(string(entry.BillingClass)))
	entry.Headers = config.NormalizeHeaders(entry.Headers)
	entry.ExcludedModels = config.NormalizeExcludedModels(entry.ExcludedModels)
	for i := range entry.Models {
		entry.Models[i].Name = strings.TrimSpace(entry.Models[i].Name)
		entry.Models[i].Alias = strings.TrimSpace(entry.Models[i].Alias)
	}
}
