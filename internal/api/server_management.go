package api

import (
	"context"
	"maps"
	"net/http"
	"os"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/managementasset"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	log "github.com/sirupsen/logrus"
)

func (s *Server) registerManagementRoutes() {
	if s == nil || s.engine == nil || s.mgmt == nil {
		return
	}
	if !s.managementRoutesRegistered.CompareAndSwap(false, true) {
		return
	}

	log.Info("management routes registered after secret key configuration")

	s.registerManagementV8Routes()

	// Only plugin operations remain on the original management prefix; the fork
	// also keeps its own endpoints there (see the fork-only block below).
	mgmt := s.engine.Group("/v0/management", s.managementAvailabilityMiddleware(), s.mgmt.Middleware())
	{
		mgmt.GET("/plugins", s.mgmt.ListPlugins)
		mgmt.GET("/plugin-store", s.mgmt.ListPluginStore)
		mgmt.POST("/plugin-store/:id/install", s.mgmt.InstallPluginFromStore)
		mgmt.DELETE("/plugins/:id", s.mgmt.DeletePlugin)
		mgmt.PATCH("/plugins/:id/enabled", s.mgmt.PatchPluginEnabled)
		mgmt.GET("/plugins/:id/config", s.mgmt.GetPluginConfig)
		mgmt.PUT("/plugins/:id/config", s.mgmt.PutPluginConfig)
		mgmt.PATCH("/plugins/:id/config", s.mgmt.PatchPluginConfig)
		mgmt.GET("/plugins/:id/quota", s.mgmt.GetPluginQuota)
		mgmt.POST("/plugins/:id/quota", s.mgmt.FetchPluginQuota)
		mgmt.DELETE("/plugins/:id/quota", s.mgmt.ResetPluginQuota)
		mgmt.POST("/plugins/:id/quota/reset", s.mgmt.ResetPluginQuota)

		// Fork-only endpoints kept on the v0 management prefix; the Management Center
		// calls them through its legacy v0 path.
		mgmt.GET("/usage-export/settings", s.mgmt.GetUsageExportSettings)
		mgmt.PUT("/usage-export/settings", s.mgmt.PutUsageExportSettings)
		mgmt.POST("/usage-export/test", s.mgmt.TestUsageExportConnection)
		mgmt.GET("/usage-export/status", s.mgmt.GetUsageExportStatus)
		mgmt.POST("/claude-warmup/run", s.mgmt.PostClaudeWarmupRun)
		mgmt.GET("/weight-robin-queue", s.mgmt.GetWeightRobinQueue)
		mgmt.GET("/api-key-ip-blacklist", s.mgmt.GetAPIKeyIPBlacklist)
		mgmt.POST("/api-key-ip-blacklist", s.mgmt.PostAPIKeyIPBlacklist)
		mgmt.DELETE("/api-key-ip-blacklist", s.mgmt.DeleteAPIKeyIPBlacklist)
		mgmt.GET("/request-log-success-body", s.mgmt.GetRequestLogSuccessBody)
		mgmt.PUT("/request-log-success-body", s.mgmt.PutRequestLogSuccessBody)
		mgmt.GET("/detailed-api-error-body-log-format", s.mgmt.GetDetailedAPIErrorBodyLogFormat)
		mgmt.PUT("/detailed-api-error-body-log-format", s.mgmt.PutDetailedAPIErrorBodyLogFormat)
		mgmt.GET("/detailed-api-error-body-log-limit", s.mgmt.GetDetailedAPIErrorBodyLogLimit)
		mgmt.PUT("/detailed-api-error-body-log-limit", s.mgmt.PutDetailedAPIErrorBodyLogLimit)
		mgmt.GET("/routing/mode", s.mgmt.GetRoutingMode)
		mgmt.PUT("/routing/mode", s.mgmt.PutRoutingMode)
		mgmt.GET("/routing/fallback-models", s.mgmt.GetFallbackModels)
		mgmt.PUT("/routing/fallback-models", s.mgmt.PutFallbackModels)
		mgmt.GET("/routing/fallback-chain", s.mgmt.GetFallbackChain)
		mgmt.PUT("/routing/fallback-chain", s.mgmt.PutFallbackChain)
		mgmt.GET("/routing/token-threshold-rules", s.mgmt.GetTokenThresholdRules)
		mgmt.PUT("/routing/token-threshold-rules", s.mgmt.PutTokenThresholdRules)
		mgmt.GET("/routing/model-time-gates", s.mgmt.GetModelTimeGates)
		mgmt.PUT("/routing/model-time-gates", s.mgmt.PutModelTimeGates)
		mgmt.GET("/commandcode-api-key", s.mgmt.GetCommandCodeKeys)
		mgmt.PUT("/commandcode-api-key", s.mgmt.PutCommandCodeKeys)
		mgmt.PATCH("/commandcode-api-key", s.mgmt.PatchCommandCodeKey)
		mgmt.DELETE("/commandcode-api-key", s.mgmt.DeleteCommandCodeKey)
		mgmt.GET("/opencode-api-key", s.mgmt.GetOpenCodeKeys)
		mgmt.PUT("/opencode-api-key", s.mgmt.PutOpenCodeKeys)
		mgmt.PATCH("/opencode-api-key", s.mgmt.PatchOpenCodeKey)
		mgmt.DELETE("/opencode-api-key", s.mgmt.DeleteOpenCodeKey)
		mgmt.GET("/mimocode-api-key", s.mgmt.GetMimocodeKeys)
		mgmt.PUT("/mimocode-api-key", s.mgmt.PutMimocodeKeys)
		mgmt.GET("/minimax-api-key", s.mgmt.GetMinimaxKeys)
		mgmt.PUT("/minimax-api-key", s.mgmt.PutMinimaxKeys)
		mgmt.PATCH("/minimax-api-key", s.mgmt.PatchMinimaxKey)
		mgmt.DELETE("/minimax-api-key", s.mgmt.DeleteMinimaxKey)
		mgmt.GET("/deepai-api-key", s.mgmt.GetDeepAIKeys)
		mgmt.PUT("/deepai-api-key", s.mgmt.PutDeepAIKeys)
		mgmt.PATCH("/deepai-api-key", s.mgmt.PatchDeepAIKey)
		mgmt.DELETE("/deepai-api-key", s.mgmt.DeleteDeepAIKey)
		mgmt.GET("/mistral-api-key", s.mgmt.GetMistralKeys)
		mgmt.PUT("/mistral-api-key", s.mgmt.PutMistralKeys)
		mgmt.PATCH("/mistral-api-key", s.mgmt.PatchMistralKey)
		mgmt.DELETE("/mistral-api-key", s.mgmt.DeleteMistralKey)
		mgmt.GET("/google-ultra-auth-url", s.mgmt.RequestGoogleUltraToken)
		mgmt.GET("/cline-auth-url", s.mgmt.RequestClineToken)
		mgmt.GET("/cursor-auth-url", s.mgmt.RequestCursorToken)
		mgmt.GET("/kilo-auth-url", s.mgmt.RequestKiloToken)
		mgmt.GET("/alysis-auth-url", s.mgmt.RequestAlysisToken)
		mgmt.GET("/kiro-auth-url", s.mgmt.RequestKiroToken)
		mgmt.GET("/zcode-auth-url", s.mgmt.RequestZcodeToken)
		mgmt.GET("/workbuddy-auth-url", s.mgmt.RequestWorkBuddyToken)
		mgmt.GET("/mimocode-auth-url", s.mgmt.RequestMimocodeToken)
		mgmt.POST("/mimocode-auth-callback", s.mgmt.PostMimocodeAuthCallback)
		mgmt.POST("/gitlab-pat", s.mgmt.RequestGitLabPATToken)
		mgmt.GET("/copilot-quota", s.mgmt.GetCopilotQuota)
		mgmt.GET("/zcode-quota", s.mgmt.GetZcodeQuota)
		mgmt.GET("/commandcode-quota", s.mgmt.GetCommandCodeQuota)
		mgmt.GET("/claude-quota", s.mgmt.GetClaudeQuota)
	}
	if s.pluginHost != nil {
		s.pluginHost.UpdateReservedManagementRoutes(s.reservedManagementRouteKeys())
	}
}

func (s *Server) managementAvailabilityMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !s.managementAvailable(c) {
			return
		}
		c.Next()
	}
}

func (s *Server) managementAvailable(c *gin.Context) bool {
	cfg := s.getConfig()
	if s == nil || cfg == nil {
		c.AbortWithStatus(http.StatusNotFound)
		return false
	}
	if cfg.Home.Enabled {
		c.AbortWithStatus(http.StatusNotFound)
		return false
	}
	if !s.managementRoutesEnabled.Load() {
		c.AbortWithStatus(http.StatusNotFound)
		return false
	}
	return true
}

func (s *Server) refreshPluginManagementRoutes() {
	if s == nil || s.pluginHost == nil || s.engine == nil {
		return
	}
	s.pluginHost.RegisterManagementRoutes(context.Background(), s.reservedManagementRouteKeys())
}

// RefreshPluginManagementRoutes rebuilds plugin-owned Management API routes.
func (s *Server) RefreshPluginManagementRoutes() {
	s.refreshPluginManagementRoutes()
}

// Keep retired method/path pairs reserved so old clients cannot send management
// requests to a plugin that happens to declare the same route.
var retiredManagementRoutes = func() map[string]struct{} {
	routes := make(map[string]struct{})
	reserve := func(methods, paths []string) {
		for _, method := range methods {
			for _, path := range paths {
				routes[method+" /v0/management/"+path] = struct{}{}
			}
		}
	}
	reserve([]string{"GET", "PUT", "PATCH"}, []string{
		"debug", "logging-to-file", "logs-max-total-size-mb", "error-logs-max-files", "usage-statistics-enabled",
		"quota-exceeded/switch-project", "quota-exceeded/switch-preview-model", "request-log", "ws-auth",
		"request-retry", "max-retry-credentials", "max-retry-interval", "force-model-prefix", "routing/strategy",
	})
	reserve([]string{"GET", "PUT", "PATCH", "DELETE"}, []string{
		"proxy-url", "api-keys", "gemini-api-key", "interactions-api-key", "claude-api-key", "codex-api-key",
		"xai-api-key", "meta-api-key", "openai-compatibility", "vertex-api-key", "oauth-excluded-models",
		"oauth-model-alias", "oauth-request-scoped-errors",
	})
	reserve([]string{"GET"}, []string{
		"config", "config.yaml", "latest-version", "quota/providers", "api-key-usage", "usage-queue",
		"logs", "request-error-logs", "request-error-logs/:name", "request-log-by-id/:id", "auth-files",
		"auth-files/models", "model-definitions/:channel", "auth-files/download", "oauth-callback",
		"anthropic-auth-url", "codex-auth-url", "antigravity-auth-url", "kimi-auth-url", "kimi-ai-auth-url",
		"xai-auth-url", "devin-auth-url", "meta-auth-url", "get-auth-status",
	})
	reserve([]string{"POST"}, []string{
		"api-call", "reset-quota", "quota/fetch", "quota/reset", "auth-files", "auth-files/refresh",
		"vertex/import", "oauth-callback",
	})
	reserve([]string{"PUT"}, []string{"config.yaml"})
	reserve([]string{"PATCH"}, []string{"auth-files/status", "auth-files/fields"})
	reserve([]string{"DELETE"}, []string{"logs", "auth-files", "oauth-session"})
	return routes
}()

func (s *Server) reservedManagementRouteKeys() map[string]struct{} {
	out := maps.Clone(retiredManagementRoutes)
	if s == nil || s.engine == nil {
		return out
	}
	for _, route := range s.engine.Routes() {
		if strings.HasPrefix(route.Path, "/v0/management/") || route.Path == "/v0/management" {
			out[strings.ToUpper(strings.TrimSpace(route.Method))+" "+route.Path] = struct{}{}
		}
	}
	return out
}

func (s *Server) pluginManagementNoRoute(c *gin.Context) {
	if s == nil || c == nil || c.Request == nil || c.Request.URL == nil {
		if c != nil {
			c.AbortWithStatus(http.StatusNotFound)
		}
		return
	}
	path := c.Request.URL.Path
	if strings.HasPrefix(path, "/v0/resource/plugins/") {
		s.pluginResourceNoRoute(c)
		return
	}
	if path != "/v0/management" && !strings.HasPrefix(path, "/v0/management/") {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	// Return 404 for retired routes before requesting a management key.
	if s.pluginHost == nil || s.mgmt == nil || pluginhost.IsReservedManagementRoute(retiredManagementRoutes, c.Request.Method, path) {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	if !s.managementAvailable(c) {
		return
	}
	s.mgmt.Middleware()(c)
	if c.IsAborted() {
		return
	}
	if s.mgmt.ServePluginAuthURL(c) {
		c.Abort()
		return
	}
	if s.pluginHost.ServeManagementHTTP(c.Writer, c.Request) {
		c.Abort()
		return
	}
	c.AbortWithStatus(http.StatusNotFound)
}

func (s *Server) pluginResourceNoRoute(c *gin.Context) {
	if s == nil || c == nil || c.Request == nil || c.Request.URL == nil {
		if c != nil {
			c.AbortWithStatus(http.StatusNotFound)
		}
		return
	}
	cfg := s.getConfig()
	if cfg == nil || cfg.Home.Enabled || s.pluginHost == nil {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	if s.pluginHost.ServeResourceHTTP(c.Writer, c.Request) {
		c.Abort()
		return
	}
	c.AbortWithStatus(http.StatusNotFound)
}

func (s *Server) serveManagementControlPanel(c *gin.Context) {
	cfg := s.getConfig()
	if cfg == nil || cfg.Home.Enabled || cfg.RemoteManagement.DisableControlPanel {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	filePath := managementasset.FilePath(s.configFilePath)
	if strings.TrimSpace(filePath) == "" {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}

	if _, err := os.Stat(filePath); err != nil {
		if os.IsNotExist(err) {
			// Synchronously ensure management.html is available with a detached context.
			// Control panel bootstrap should not be canceled by client disconnects.
			if !managementasset.EnsureLatestManagementHTML(context.Background(), managementasset.StaticDir(s.configFilePath), cfg.ProxyURL, cfg.RemoteManagement.PanelGitHubRepository) {
				c.AbortWithStatus(http.StatusNotFound)
				return
			}
		} else {
			log.WithError(err).Error("failed to stat management control panel asset")
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		}
	}

	// Always revalidate the control panel so a browser never keeps serving a
	// stale SPA build after the binary (and its embedded panel) is upgraded.
	// 304 responses still apply when Last-Modified is unchanged.
	c.Header("Cache-Control", "no-cache")
	c.File(filePath)
}
