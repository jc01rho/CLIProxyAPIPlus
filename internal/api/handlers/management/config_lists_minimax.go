package management

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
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
			Items *[]config.MinimaxKey `json:"items"`
		}
		if errWrapper := json.Unmarshal(data, &wrapper); errWrapper != nil || wrapper.Items == nil {
			c.JSON(400, gin.H{"error": "invalid body"})
			return
		}
		entries = *wrapper.Items
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for providerIndex := range entries {
		// GET returns masked keys; map an echoed mask back to the stored credential.
		restored, errRestore := restoreMinimaxMaskedKey(h.cfg.MinimaxKey, entries[providerIndex].APIKey, true)
		if errRestore != nil {
			c.JSON(400, gin.H{"error": errRestore.Error()})
			return
		}
		entries[providerIndex].APIKey = restored
		if rejectInvalidCredentialWeight(c, fmt.Sprintf("minimax-api-key[%d].weight", providerIndex), entries[providerIndex].Weight) {
			return
		}
		for keyIndex := range entries[providerIndex].APIKeyEntries {
			restored, errRestore = restoreMinimaxMaskedKey(h.cfg.MinimaxKey, entries[providerIndex].APIKeyEntries[keyIndex].APIKey, true)
			if errRestore != nil {
				c.JSON(400, gin.H{"error": errRestore.Error()})
				return
			}
			entries[providerIndex].APIKeyEntries[keyIndex].APIKey = restored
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
	previous := h.cfg.MinimaxKey
	h.cfg.MinimaxKey = candidate.MinimaxKey
	if !h.persistLocked(c) {
		h.cfg.MinimaxKey = previous
	}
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
		Weight         *int                                `json:"weight"`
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
		match, errRestore := restoreMinimaxMaskedKey(h.cfg.MinimaxKey, *body.Match, false)
		if errRestore != nil {
			c.JSON(400, gin.H{"error": errRestore.Error()})
			return
		}
		for i := 0; match != "" && i < len(h.cfg.MinimaxKey); i++ {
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

	// Work on a copy so a rejected PATCH leaves the live config untouched.
	candidate := append([]config.MinimaxKey(nil), h.cfg.MinimaxKey...)
	entry := candidate[targetIndex]
	entry.Models = append([]config.MinimaxModel(nil), entry.Models...)
	entry.ExcludedModels = append([]string(nil), entry.ExcludedModels...)
	entry.APIKeyEntries = append([]config.OpenAICompatibilityAPIKey(nil), entry.APIKeyEntries...)
	if body.Value.APIKeyEntries != nil {
		for keyIndex := range *body.Value.APIKeyEntries {
			field := fmt.Sprintf("minimax-api-key[%d].api-key-entries[%d].weight", targetIndex, keyIndex)
			if rejectInvalidCredentialWeight(c, field, (*body.Value.APIKeyEntries)[keyIndex].Weight) {
				return
			}
			restored, errRestore := restoreMinimaxMaskedKey(h.cfg.MinimaxKey, (*body.Value.APIKeyEntries)[keyIndex].APIKey, true)
			if errRestore != nil {
				c.JSON(400, gin.H{"error": errRestore.Error()})
				return
			}
			(*body.Value.APIKeyEntries)[keyIndex].APIKey = restored
		}
		entry.APIKeyEntries = append([]config.OpenAICompatibilityAPIKey(nil), (*body.Value.APIKeyEntries)...)
	}
	if body.Value.APIKey != nil {
		trimmed, errRestore := restoreMinimaxMaskedKey(h.cfg.MinimaxKey, *body.Value.APIKey, true)
		if errRestore != nil {
			c.JSON(400, gin.H{"error": errRestore.Error()})
			return
		}
		// A grouped entry routes through api-key-entries; patching its top-level key
		// would only append a legacy credential, so reject the ambiguous request.
		if trimmed != "" && len(entry.APIKeyEntries) > 0 {
			c.JSON(400, gin.H{"error": "minimax-api-key api-key cannot be set on a grouped entry; use api-key-entries"})
			return
		}
		entry.APIKey = trimmed
	}
	if body.Value.Weight != nil {
		if rejectInvalidCredentialWeight(c, fmt.Sprintf("minimax-api-key[%d].weight", targetIndex), body.Value.Weight) {
			return
		}
		entry.Weight = body.Value.Weight
	} else if entry.APIKey == "" && len(entry.APIKeyEntries) > 0 {
		// Converting a single key to a group moves weights into api-key-entries.
		entry.Weight = nil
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
	normalizeMinimaxKey(&entry)
	candidate[targetIndex] = entry
	validated := &config.Config{MinimaxKey: candidate}
	if errSanitize := validated.SanitizeMinimaxKeys(); errSanitize != nil {
		c.JSON(400, gin.H{"error": errSanitize.Error()})
		return
	}
	previous := h.cfg.MinimaxKey
	h.cfg.MinimaxKey = validated.MinimaxKey
	if !h.persistLocked(c) {
		h.cfg.MinimaxKey = previous
	}
}

func (h *Handler) DeleteMinimaxKey(c *gin.Context) {
	h.mu.Lock()
	defer h.mu.Unlock()
	// Delete edits the list in place, so keep a deep copy to restore if saving fails.
	previous := cloneMinimaxKeys(h.cfg.MinimaxKey)
	if raw := strings.TrimSpace(c.Query("api-key")); raw != "" {
		val, errRestore := restoreMinimaxMaskedKey(h.cfg.MinimaxKey, raw, false)
		if errRestore != nil {
			c.JSON(400, gin.H{"error": errRestore.Error()})
			return
		}
		baseFilter := ""
		hasBase := false
		if baseRaw, okBase := c.GetQuery("base-url"); okBase {
			baseFilter = strings.TrimSpace(baseRaw)
			hasBase = true
		}
		targets := minimaxKeyMatches(h.cfg.MinimaxKey, val, baseFilter, hasBase)
		switch len(targets) {
		case 0:
			c.JSON(404, gin.H{"error": "item not found"})
			return
		case 1:
		default:
			c.JSON(409, gin.H{"error": "ambiguous api-key: matches multiple entries"})
			return
		}
		h.cfg.MinimaxKey = removeMinimaxKeyMatch(h.cfg.MinimaxKey, targets[0])
		if !h.persistLocked(c) {
			h.cfg.MinimaxKey = previous
		}
		return
	}
	if idxStr := c.Query("index"); idxStr != "" {
		var idx int
		_, errScan := fmt.Sscanf(idxStr, "%d", &idx)
		if errScan == nil && idx >= 0 && idx < len(h.cfg.MinimaxKey) {
			h.cfg.MinimaxKey = append(h.cfg.MinimaxKey[:idx], h.cfg.MinimaxKey[idx+1:]...)
			if !h.persistLocked(c) {
				h.cfg.MinimaxKey = previous
			}
			return
		}
	}
	c.JSON(400, gin.H{"error": "missing api-key or index"})
}

// cloneMinimaxKeys copies the list and each nested credential slice so in-place
// edits of the live list cannot alter the copy.
func cloneMinimaxKeys(src []config.MinimaxKey) []config.MinimaxKey {
	if src == nil {
		return nil
	}
	out := make([]config.MinimaxKey, len(src))
	for i := range src {
		out[i] = src[i]
		out[i].APIKeyEntries = append([]config.OpenAICompatibilityAPIKey(nil), src[i].APIKeyEntries...)
	}
	return out
}

// restoreMinimaxMaskedKey maps a masked key (the form GET returns) back to the
// stored credential it hides. A mask hiding several different keys is rejected.
// A mask hiding no stored key is returned as typed for lookups (which then find
// nothing) and rejected when requireMatch is set, so a stale mask is never saved
// as a credential.
func restoreMinimaxMaskedKey(entries []config.MinimaxKey, submitted string, requireMatch bool) (string, error) {
	submitted = strings.TrimSpace(submitted)
	if !strings.Contains(submitted, "...") {
		return submitted, nil
	}
	found := ""
	consider := func(stored string) (exact bool, ambiguous bool) {
		stored = strings.TrimSpace(stored)
		if stored == submitted {
			return true, false
		}
		if stored == "" || util.HideAPIKey(stored) != submitted {
			return false, false
		}
		if found != "" && found != stored {
			return false, true
		}
		found = stored
		return false, false
	}
	for i := range entries {
		keys := []string{entries[i].APIKey}
		for j := range entries[i].APIKeyEntries {
			keys = append(keys, entries[i].APIKeyEntries[j].APIKey)
		}
		for _, stored := range keys {
			exact, ambiguous := consider(stored)
			if exact {
				return submitted, nil
			}
			if ambiguous {
				return "", fmt.Errorf("masked api-key %q matches several stored keys; send the full key", submitted)
			}
		}
	}
	if found != "" {
		return found, nil
	}
	if requireMatch {
		return "", fmt.Errorf("masked api-key %q matches no stored key; send the full key", submitted)
	}
	return submitted, nil
}

// minimaxKeyMatch locates one api-key match: either a nested api-key-entries
// element (nestedIndex >= 0) or the top-level line of the group (nestedIndex == -1).
type minimaxKeyMatch struct {
	entryIndex  int
	nestedIndex int
}

// minimaxKeyMatches collects every place apiKey appears in the MiniMax list,
// optionally restricted to one base-url so an explicit base-url disambiguates.
func minimaxKeyMatches(entries []config.MinimaxKey, apiKey, baseURL string, hasBase bool) []minimaxKeyMatch {
	matches := make([]minimaxKeyMatch, 0, 1)
	for i := range entries {
		if hasBase && strings.TrimSpace(entries[i].BaseURL) != baseURL {
			continue
		}
		if strings.TrimSpace(entries[i].APIKey) == apiKey {
			matches = append(matches, minimaxKeyMatch{entryIndex: i, nestedIndex: -1})
		}
		for j := range entries[i].APIKeyEntries {
			if strings.TrimSpace(entries[i].APIKeyEntries[j].APIKey) == apiKey {
				matches = append(matches, minimaxKeyMatch{entryIndex: i, nestedIndex: j})
			}
		}
	}
	return matches
}

// removeMinimaxKeyMatch removes only the matched credential: a nested key drops
// just that element (the group goes when it was the last one), a top-level line
// drops the whole group.
func removeMinimaxKeyMatch(entries []config.MinimaxKey, match minimaxKeyMatch) []config.MinimaxKey {
	if match.entryIndex < 0 || match.entryIndex >= len(entries) {
		return entries
	}
	if match.nestedIndex < 0 {
		return append(entries[:match.entryIndex], entries[match.entryIndex+1:]...)
	}
	if match.nestedIndex >= len(entries[match.entryIndex].APIKeyEntries) {
		return entries
	}
	entry := entries[match.entryIndex]
	entry.APIKeyEntries = append(entry.APIKeyEntries[:match.nestedIndex], entry.APIKeyEntries[match.nestedIndex+1:]...)
	if len(entry.APIKeyEntries) > 0 {
		entries[match.entryIndex] = entry
		return entries
	}
	if strings.TrimSpace(entry.APIKey) != "" {
		entries[match.entryIndex] = entry
		return entries
	}
	return append(entries[:match.entryIndex], entries[match.entryIndex+1:]...)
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
	// Empty nested keys are kept so SanitizeMinimaxKeys rejects them like PUT does.
	for i := range entry.APIKeyEntries {
		entry.APIKeyEntries[i].APIKey = strings.TrimSpace(entry.APIKeyEntries[i].APIKey)
		entry.APIKeyEntries[i].ProxyURL = strings.TrimSpace(entry.APIKeyEntries[i].ProxyURL)
		entry.APIKeyEntries[i].Comment = strings.TrimSpace(entry.APIKeyEntries[i].Comment)
	}
	config.FoldMinimaxLegacyAPIKey(entry)
	entry.BillingClass = config.BillingClass(normalizeBillingClassValue(string(entry.BillingClass)))
	entry.Headers = config.NormalizeHeaders(entry.Headers)
	entry.ExcludedModels = config.NormalizeExcludedModels(entry.ExcludedModels)
	for i := range entry.Models {
		entry.Models[i].Name = strings.TrimSpace(entry.Models[i].Name)
		entry.Models[i].Alias = strings.TrimSpace(entry.Models[i].Alias)
	}
}
