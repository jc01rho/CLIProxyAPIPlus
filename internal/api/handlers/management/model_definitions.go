package management

import (
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

// RefreshModelDefinitions triggers an immediate on-demand refresh of the model catalogs.
// Optional JSON body fields allow refreshing plugin model registrations alongside built-in catalogs:
// {"include_plugins": true} or {"plugin_id": "<id>"}.
func (h *Handler) RefreshModelDefinitions(c *gin.Context) {
	var req struct {
		IncludePlugins bool   `json:"include_plugins"`
		PluginID       string `json:"plugin_id"`
	}
	if c.Request != nil && c.Request.Body != nil && c.Request.ContentLength != 0 {
		if errBind := c.ShouldBindJSON(&req); errBind != nil && !errors.Is(errBind, io.EOF) {
			c.JSON(clienterror.HTTPStatusFromErrorOr(errBind, http.StatusBadRequest), gin.H{
				"ok":    false,
				"error": "invalid request body: " + errBind.Error(),
			})
			return
		}
	}

	pluginID := strings.TrimSpace(req.PluginID)
	if pluginID != "" {
		if !pluginhost.ValidatePluginID(pluginID) {
			c.JSON(http.StatusBadRequest, gin.H{
				"ok":      false,
				"error":   "invalid_plugin_id",
				"message": "invalid plugin id",
			})
			return
		}
		if _, statusCode, errCode, errMsg := h.validatePluginForModelRefresh(pluginID); statusCode != http.StatusOK {
			c.JSON(statusCode, gin.H{
				"ok":      false,
				"error":   errCode,
				"message": errMsg,
			})
			return
		}
	}

	var sources registry.CatalogSources
	home := false
	proxyURL := ""
	pluginsEnabled := false
	var enabledPluginsHook EnabledPluginsModelRefreshFunc
	if h != nil {
		h.mu.Lock()
		if h.cfg != nil {
			sources = h.cfg.Models
			home = h.cfg.Home.Enabled
			proxyURL = h.cfg.ProxyURL
			pluginsEnabled = h.cfg.Plugins.Enabled
		}
		enabledPluginsHook = h.enabledPluginsModelRefreshHook
		h.mu.Unlock()
	}

	if errValidate := sources.Validate(); errValidate != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"ok":    false,
			"error": errValidate.Error(),
		})
		return
	}

	result, errRefresh := registry.RefreshModelCatalogsWithPolicyAndProxy(c.Request.Context(), sources, home, proxyURL)
	if errRefresh != nil {
		c.JSON(http.StatusBadGateway, gin.H{
			"ok":                false,
			"error":             errRefresh.Error(),
			"catalog":           result.Catalog,
			"codex_catalog":     result.CodexCatalog,
			"devin_catalog":     result.DevinCatalog,
			"sources":           result.Sources,
			"catalogs":          result.Catalogs,
			"changed_providers": result.ChangedProviders,
		})
		return
	}

	resp := gin.H{
		"ok":                true,
		"status":            "ok",
		"catalog":           result.Catalog,
		"codex_catalog":     result.CodexCatalog,
		"devin_catalog":     result.DevinCatalog,
		"sources":           result.Sources,
		"catalogs":          result.Catalogs,
		"changed_providers": result.ChangedProviders,
	}

	if pluginID != "" {
		pluginRes, statusCode, errCode, errMsg := h.refreshSinglePluginModels(c, pluginID)
		if statusCode != http.StatusOK {
			resp["ok"] = false
			resp["status"] = "error"
			resp["error"] = errCode
			resp["message"] = errMsg
			c.JSON(statusCode, resp)
			return
		}
		resp["plugins"] = []pluginhost.PluginModelRefreshResult{pluginRes}
	} else if req.IncludePlugins {
		if !pluginsEnabled || enabledPluginsHook == nil {
			resp["plugins"] = []pluginhost.PluginModelRefreshResult{}
		} else {
			pluginResults, errPlugins := enabledPluginsHook(c.Request.Context())
			if pluginResults == nil {
				pluginResults = []pluginhost.PluginModelRefreshResult{}
			}
			resp["plugins"] = pluginResults
			if errPlugins != nil {
				resp["ok"] = false
				resp["status"] = "error"
				resp["error"] = "plugin_model_refresh_failed"
				resp["message"] = errPlugins.Error()
				c.JSON(clienterror.HTTPStatusFromErrorOr(errPlugins, http.StatusBadGateway), resp)
				return
			}
		}
	}

	c.JSON(http.StatusOK, resp)
}

// GetStaticModelDefinitions returns runtime model metadata for a given channel,
// falling back to the static catalog when no active client has registered models.
// Channel is provided via path param (:channel) or query param (?channel=...).
func (h *Handler) GetStaticModelDefinitions(c *gin.Context) {
	channel := strings.TrimSpace(c.Param("channel"))
	if channel == "" {
		channel = strings.TrimSpace(c.Query("channel"))
	}
	if channel == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "channel is required"})
		return
	}

	normalizedChannel := strings.ToLower(strings.TrimSpace(channel))
	isV8 := c.GetBool(ConfigV8ContextKey)
	staticModels := registry.GetStaticModelDefinitionsByChannel(normalizedChannel)
	var candidates []*registry.ModelInfo
	if isV8 && (normalizedChannel == "antigravity" || len(staticModels) == 0 || h.hasAuthModelProvider(normalizedChannel)) {
		candidates = registry.GetGlobalRegistry().GetModelCandidatesByProvider(normalizedChannel)
	}
	var models []*registry.ModelInfo
	fromPluginStatic := false
	fromStatic := false
	if len(candidates) > 0 {
		// Upstream #8839: a v8 query answers with the native pre-exclusion
		// candidates on top of the static catalog (or plugin-declared static models),
		// never with the post-alias runtime registry view.
		models = staticModels
		fromStatic = len(models) > 0
		if !fromStatic {
			models = h.pluginStaticModelDefinitionsByChannel(normalizedChannel)
			fromPluginStatic = len(models) > 0
		}
	} else {
		// Plugin-declared static models win for plugin channels; otherwise the fork
		// prefers runtime registry models over the static catalog.
		models = h.pluginStaticModelDefinitionsByChannel(normalizedChannel)
		fromPluginStatic = len(models) > 0
		if len(models) == 0 {
			models = sortedRegistryModelDefinitions(normalizedChannel)
		}
		if len(models) == 0 {
			models = staticModels
			fromStatic = len(models) > 0
		}
	}
	if (fromStatic || fromPluginStatic) && isV8 && (normalizedChannel == "copilot" || normalizedChannel == "devin") {
		// Expose the same IDs used for OAuth rules before aliases and credential prefixes.
		prefix := normalizedChannel + "/"
		for _, model := range models {
			if model == nil {
				continue
			}
			id := strings.TrimSpace(model.ID)
			if id != "" && !strings.HasPrefix(id, prefix) {
				model.ID = prefix + id
			}
		}
	}
	if isV8 && len(candidates) > 0 {
		models = mergeModelDefinitionCandidates(models, candidates)
	}
	if len(models) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "unknown channel", "channel": channel})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"channel": normalizedChannel,
		"models":  models,
	})
}

func (h *Handler) pluginStaticModelDefinitionsByChannel(channel string) []*registry.ModelInfo {
	var host *pluginhost.Host
	if h != nil {
		h.mu.Lock()
		host = h.pluginHost
		h.mu.Unlock()
	}
	if host == nil {
		return nil
	}
	return host.ModelsForProvider(channel)
}

func mergeModelDefinitionCandidates(base, candidates []*registry.ModelInfo) []*registry.ModelInfo {
	if len(candidates) == 0 {
		return base
	}
	seen := make(map[string]struct{}, len(base)+len(candidates))
	for _, model := range base {
		if model == nil {
			continue
		}
		if key := strings.ToLower(strings.TrimSpace(model.ID)); key != "" {
			seen[key] = struct{}{}
		}
	}
	merged := append([]*registry.ModelInfo(nil), base...)
	for _, candidate := range candidates {
		if candidate == nil {
			continue
		}
		id := strings.TrimSpace(candidate.ID)
		if id == "" {
			continue
		}
		key := strings.ToLower(id)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		candidate.ID = id
		merged = append(merged, candidate)
	}
	return merged
}

func (h *Handler) hasAuthModelProvider(channel string) bool {
	var host *pluginhost.Host
	if h != nil {
		h.mu.Lock()
		host = h.pluginHost
		h.mu.Unlock()
	}
	return host != nil && host.HasAuthModelProvider(channel)
}

func sortedRegistryModelDefinitions(channel string) []*registry.ModelInfo {
	models := registry.GetGlobalRegistry().GetAvailableModelsByProvider(channel)
	if len(models) > 1 {
		sort.Slice(models, func(i, j int) bool {
			if models[i] == nil {
				return models[j] != nil
			}
			if models[j] == nil {
				return false
			}
			return models[i].ID < models[j].ID
		})
	}
	return models
}
