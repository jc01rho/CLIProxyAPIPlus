// Package management provides the management API handlers and middleware
// for configuring the server and managing auth files.
package management

import (
	"context"
	"crypto/subtle"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/buildinfo"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginstore"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

type attemptInfo struct {
	count        int
	blockedUntil time.Time
	lastActivity time.Time // track last activity for cleanup
}

// attemptCleanupInterval controls how often stale IP entries are purged
const attemptCleanupInterval = 1 * time.Hour

// attemptMaxIdleTime controls how long an IP can be idle before cleanup
const attemptMaxIdleTime = 2 * time.Hour

// Handler aggregates config reference, persistence path and helpers.
type Handler struct {
	cfg                            *config.Config
	configFilePath                 string
	savedConfigData                []byte // bytes of the last management save; guarded by mu
	mu                             sync.Mutex
	authStatusMu                   sync.Mutex
	reloadMu                       sync.Mutex
	reloadGeneration               uint64
	appliedReloadGeneration        uint64
	attemptsMu                     sync.Mutex
	failedAttempts                 map[string]*attemptInfo // keyed by client IP
	authManager                    *coreauth.Manager
	tokenStore                     coreauth.Store
	localPassword                  string
	allowRemoteOverride            bool
	envSecret                      string
	logDir                         string
	postAuthHook                   coreauth.PostAuthHook
	onConfigApplied                func(*config.Config)
	apiKeyIPBlacklist              *APIKeyIPBlacklistStore
	postAuthPersistHook            coreauth.PostAuthHook
	modelRefreshHook               coreauth.PostAuthHook
	pluginHost                     *pluginhost.Host
	configReloadHook               func(context.Context, *config.Config)
	pluginModelRefreshHook         PluginModelRefreshFunc
	enabledPluginsModelRefreshHook EnabledPluginsModelRefreshFunc
	pluginStoreRegistryURL         string
	pluginStoreHTTPClient          pluginstore.HTTPDoer
	usageExportRuntime             usageExportRuntime
	pluginStoreRateLimiter         *pluginstore.GitHubRateLimiter
	pluginReleases                 pluginReleaseCache
	authCache                      managementAuthCache
	siwcOAuthFactory               func(*config.Config, string) siwcOAuthService
	siwcCommitMu                   sync.Mutex
	v8AuthUploadMu                 sync.Mutex
	pluginLoginSaveMu              sync.Mutex
}

// PluginModelRefreshFunc refreshes model registrations for one plugin without
// mutating config.yaml, restarting plugin processes, or forcing OAuth refreshes.
type PluginModelRefreshFunc func(ctx context.Context, pluginID string) (pluginhost.PluginModelRefreshResult, error)

// EnabledPluginsModelRefreshFunc refreshes model registrations for all enabled,
// non-fused plugins.
type EnabledPluginsModelRefreshFunc func(ctx context.Context) ([]pluginhost.PluginModelRefreshResult, error)

type configReloadSnapshot struct {
	cfg        *config.Config
	generation uint64
}

// NewHandler creates a new management handler instance.
func NewHandler(cfg *config.Config, configFilePath string, manager *coreauth.Manager) *Handler {
	envSecret, _ := os.LookupEnv("MANAGEMENT_PASSWORD")
	envSecret = strings.TrimSpace(envSecret)

	h := &Handler{
		cfg:                 cfg.CloneForRuntime(),
		configFilePath:      configFilePath,
		failedAttempts:      make(map[string]*attemptInfo),
		authManager:         manager,
		tokenStore:          sdkAuth.GetTokenStore(),
		allowRemoteOverride: envSecret != "",
		envSecret:           envSecret,
		apiKeyIPBlacklist:   NewAPIKeyIPBlacklistStore(APIKeyIPBlacklistPolicyFromConfig(cfg)),
	}
	h.startAttemptCleanup()
	return h
}

// startAttemptCleanup launches a background goroutine that periodically
// removes stale IP entries from failedAttempts to prevent memory leaks.
func (h *Handler) startAttemptCleanup() {
	go func() {
		ticker := time.NewTicker(attemptCleanupInterval)
		defer ticker.Stop()
		for range ticker.C {
			h.purgeStaleAttempts()
		}
	}()
}

// purgeStaleAttempts removes IP entries that have been idle beyond attemptMaxIdleTime
// and whose ban (if any) has expired.
func (h *Handler) purgeStaleAttempts() {
	now := time.Now()
	h.attemptsMu.Lock()
	defer h.attemptsMu.Unlock()
	for ip, ai := range h.failedAttempts {
		// Skip if still banned
		if !ai.blockedUntil.IsZero() && now.Before(ai.blockedUntil) {
			continue
		}
		// Remove if idle too long
		if now.Sub(ai.lastActivity) > attemptMaxIdleTime {
			delete(h.failedAttempts, ip)
		}
	}
}

// NewHandler creates a new management handler instance.
func NewHandlerWithoutConfigFilePath(cfg *config.Config, manager *coreauth.Manager) *Handler {
	return NewHandler(cfg, "", manager)
}

// SetConfig updates the in-memory config reference when the server hot-reloads.
// A config parsed from an older version of the config file is ignored: a later
// save already changed the file, and the reload for that save publishes it.
func (h *Handler) SetConfig(cfg *config.Config) {
	if h == nil {
		return
	}
	cloned := cfg.CloneForRuntime()
	h.mu.Lock()
	if h.isStaleConfigFileSnapshotLocked(cloned) {
		h.mu.Unlock()
		log.Debug("management: ignoring config reload parsed from an older config file version")
		return
	}
	prevSecretHash := ""
	if h.cfg != nil {
		prevSecretHash = h.cfg.RemoteManagement.SecretKey
	}
	h.cfg = cloned
	nextSecretHash := ""
	if cloned != nil {
		nextSecretHash = cloned.RemoteManagement.SecretKey
	}
	if prevSecretHash != nextSecretHash {
		h.authCache.invalidate()
	}
	manager := h.authManager
	apiKeyIPBlacklist := h.apiKeyIPBlacklist
	h.mu.Unlock()
	applyConfigToRunningComponents(cloned, manager, apiKeyIPBlacklist)
}

// refreshRuntimeFromCurrentConfig pushes the current in-memory config into the
// running components after a management save. It does not replace h.cfg: the
// save already mutated that object, and swapping in a clone would race with the
// next in-place edit and break callers that hold the pointer.
func (h *Handler) refreshRuntimeFromCurrentConfig() {
	if h == nil {
		return
	}
	h.mu.Lock()
	cfg := h.cfg
	manager := h.authManager
	apiKeyIPBlacklist := h.apiKeyIPBlacklist
	onApplied := h.onConfigApplied
	h.mu.Unlock()
	if cfg == nil {
		return
	}
	applyConfigToRunningComponents(cfg, manager, apiKeyIPBlacklist)
	if onApplied != nil {
		onApplied(cfg)
	}
}

// applyConfigToRunningComponents refreshes the auth manager's OAuth aliases,
// fallback routing and the API-key IP policy from cfg. Callers must not hold h.mu.
func applyConfigToRunningComponents(cfg *config.Config, manager *coreauth.Manager, apiKeyIPBlacklist *APIKeyIPBlacklistStore) {
	if cfg == nil {
		return
	}
	if apiKeyIPBlacklist != nil {
		apiKeyIPBlacklist.UpdatePolicy(APIKeyIPBlacklistPolicyFromConfig(cfg))
	}
	if manager == nil {
		return
	}
	manager.SetOAuthModelAlias(cfg.OAuthModelAlias)
	manager.SetFallbackModels(cfg.Routing.FallbackModels)
	manager.SetFallbackChain(cfg.Routing.FallbackChain, cfg.Routing.FallbackMaxDepth)
	manager.SetFallbackAllowedModels(cfg.Routing.FallbackAllowedModels)
}

// configSnapshot returns an independent copy of h.cfg under h.mu, for code that runs outside the request holding it.
func (h *Handler) configSnapshot() *config.Config {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cfg == nil {
		return nil
	}
	if cloned := h.cfg.CloneForRuntime(); cloned != nil {
		return cloned
	}
	copied := *h.cfg
	return &copied
}

// pluginHostSnapshot reads h.pluginHost under h.mu.
func (h *Handler) pluginHostSnapshot() *pluginhost.Host {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.pluginHost
}

// oauthConfigWithProxy returns a configuration snapshot for an OAuth session.
// When proxyURL is non-empty, it returns a cloned config with ProxyURL overridden
// without mutating the shared handler configuration.
func (h *Handler) oauthConfigWithProxy(proxyURL string) *config.Config {
	cfg := h.configSnapshot()
	proxyURL = strings.TrimSpace(proxyURL)
	if proxyURL == "" {
		return cfg
	}
	if cfg == nil {
		return &config.Config{
			SDKConfig: config.SDKConfig{ProxyURL: proxyURL},
		}
	}
	cfg.ProxyURL = proxyURL
	return cfg
}

// isStaleConfigFileSnapshotLocked reports whether cfg was parsed from config file
// bytes that are no longer on disk. Management saves hold h.mu, so none can land
// during the check. Callers must hold h.mu.
func (h *Handler) isStaleConfigFileSnapshotLocked(cfg *config.Config) bool {
	if cfg == nil || cfg.SourceHash == "" || h.configFilePath == "" {
		return false
	}
	data, errRead := config.ReadConfigFile(h.configFilePath)
	if errRead != nil {
		return false
	}
	if config.ComputeSourceHash(data) == cfg.SourceHash {
		return false
	}
	// A startup load may add only its automatic rewrites (server identity, hashed
	// management secret) to the bytes this handler saved. That is not an external
	// edit, and the next save preserves those rewrites.
	saved := h.savedConfigData
	return len(saved) == 0 || config.ComputeSourceHash(saved) != cfg.SourceHash || !config.IsPreparedConfigFromSeed(saved, data)
}

// rejectStaleConfigLocked answers 409 config_conflict and reports true when h.cfg
// was parsed from bytes that are no longer on disk: an external edit has not been
// reloaded yet, and saving h.cfg would overwrite it. Callers must hold h.mu.
func (h *Handler) rejectStaleConfigLocked(c *gin.Context) bool {
	if !h.isStaleConfigFileSnapshotLocked(h.cfg) {
		return false
	}
	c.JSON(http.StatusConflict, gin.H{"error": "config_conflict", "message": "config file changed on disk and has not been reloaded yet; retry after the reload"})
	return true
}

// recordConfigFileSavedLocked marks h.cfg as reflecting the config file bytes
// a management save just wrote, so the stale snapshot check does not mistake
// the handler's own save for an external edit. Callers must hold h.mu.
func (h *Handler) recordConfigFileSavedLocked() {
	if h.cfg == nil || h.configFilePath == "" {
		return
	}
	if data, errRead := os.ReadFile(h.configFilePath); errRead == nil {
		h.cfg.SourceHash = config.ComputeSourceHash(data)
		h.savedConfigData = data
	}
}

// SetAuthManager updates the auth manager reference used by management endpoints.
func (h *Handler) SetAuthManager(manager *coreauth.Manager) {
	if h == nil {
		return
	}
	h.mu.Lock()
	if h.authManager != manager {
		h.authManager = manager
	}
	cfg := h.cfg
	h.mu.Unlock()
	if manager != nil {
		var aliases map[string][]config.OAuthModelAlias
		var fallbackModels map[string]string
		var fallbackChain []string
		var fallbackMaxDepth int
		var fallbackAllowedModels []string
		if cfg != nil {
			aliases = cfg.OAuthModelAlias
			fallbackModels = cfg.Routing.FallbackModels
			fallbackChain = cfg.Routing.FallbackChain
			fallbackMaxDepth = cfg.Routing.FallbackMaxDepth
			fallbackAllowedModels = cfg.Routing.FallbackAllowedModels
		}
		manager.SetOAuthModelAlias(aliases)
		manager.SetFallbackModels(fallbackModels)
		manager.SetFallbackChain(fallbackChain, fallbackMaxDepth)
		manager.SetFallbackAllowedModels(fallbackAllowedModels)
	}
}

// SetPluginHost updates the plugin host used by plugin-backed management endpoints.
func (h *Handler) SetPluginHost(host *pluginhost.Host) {
	if h == nil {
		return
	}
	h.mu.Lock()
	if h.pluginHost != host {
		h.pluginHost = host
	}
	h.mu.Unlock()
}

// SetConfigReloadHook updates the callback used after management saves config changes.
func (h *Handler) SetConfigReloadHook(hook func(context.Context, *config.Config)) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.configReloadHook = hook
	h.mu.Unlock()
}

// SetPluginModelRefreshHook updates the callback used to refresh one plugin's models.
func (h *Handler) SetPluginModelRefreshHook(hook PluginModelRefreshFunc) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.pluginModelRefreshHook = hook
	h.mu.Unlock()
}

// SetEnabledPluginsModelRefreshHook updates the callback used to refresh enabled plugins' models.
func (h *Handler) SetEnabledPluginsModelRefreshHook(hook EnabledPluginsModelRefreshFunc) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.enabledPluginsModelRefreshHook = hook
	h.mu.Unlock()
}

// reloadSnapshotConfigLocked clones the runtime config and assigns a reload generation.
// Callers must hold h.mu.
func (h *Handler) reloadSnapshotConfigLocked() configReloadSnapshot {
	if h == nil || h.cfg == nil {
		return configReloadSnapshot{}
	}
	h.reloadGeneration++
	return configReloadSnapshot{
		cfg:        h.cfg.CloneForRuntime(),
		generation: h.reloadGeneration,
	}
}

// saveConfigAndSnapshotLocked saves h.cfg and returns a full runtime config snapshot.
// Callers must hold h.mu.
func (h *Handler) saveConfigAndSnapshotLocked(c *gin.Context) (configReloadSnapshot, bool) {
	if h.rejectStaleConfigLocked(c) {
		return configReloadSnapshot{}, false
	}
	if errSave := config.SaveConfigPreserveComments(h.configFilePath, h.cfg, c.GetBool(ConfigV8ContextKey)); errSave != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to save config: %v", errSave)})
		return configReloadSnapshot{}, false
	}
	h.recordConfigFileSavedLocked()
	return h.reloadSnapshotConfigLocked(), true
}

// reloadConfigAfterManagementSave reloads from an independent config snapshot.
// Callers must pass a full Config clone captured immediately after a successful save.
func (h *Handler) reloadConfigAfterManagementSave(ctx context.Context, snapshot configReloadSnapshot) {
	if h == nil || snapshot.cfg == nil || snapshot.generation == 0 {
		return
	}
	h.reloadMu.Lock()
	defer h.reloadMu.Unlock()

	h.mu.Lock()
	if snapshot.generation < h.appliedReloadGeneration {
		h.mu.Unlock()
		return
	}
	hook := h.configReloadHook
	host := h.pluginHost
	h.mu.Unlock()
	if hook != nil {
		hook(ctx, snapshot.cfg)
	} else if host != nil {
		host.ApplyConfig(ctx, snapshot.cfg)
	}

	h.mu.Lock()
	if snapshot.generation > h.appliedReloadGeneration {
		h.appliedReloadGeneration = snapshot.generation
	}
	h.mu.Unlock()
	h.refreshRuntimeFromCurrentConfig()
}

// reloadConfigAfterManagementSaveAsync reloads from an independent config snapshot.
// Callers must pass a full Config clone captured immediately after a successful save.
func (h *Handler) reloadConfigAfterManagementSaveAsync(ctx context.Context, snapshot configReloadSnapshot) {
	if h == nil || snapshot.cfg == nil || snapshot.generation == 0 {
		return
	}
	reloadCtx := context.Background()
	if ctx != nil {
		reloadCtx = context.WithoutCancel(ctx)
	}
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				log.WithField("panic", recovered).Error("management: async config reload panicked")
			}
		}()
		h.reloadConfigAfterManagementSave(reloadCtx, snapshot)
	}()
}

// SetLocalPassword configures the runtime-local password accepted for localhost requests.
func (h *Handler) SetLocalPassword(password string) { h.localPassword = password }

// SetLogDirectory updates the directory where main.log should be looked up.
func (h *Handler) SetLogDirectory(dir string) {
	if dir == "" {
		return
	}
	if !filepath.IsAbs(dir) {
		if abs, err := filepath.Abs(dir); err == nil {
			dir = abs
		}
	}
	h.logDir = dir
}

// SetPostAuthHook registers a hook to be called after auth record creation but before persistence.
func (h *Handler) SetPostAuthHook(hook coreauth.PostAuthHook) {
	h.postAuthHook = hook
}

// SetOnConfigApplied registers a callback invoked after config persistence/reload succeeds.
func (h *Handler) SetOnConfigApplied(fn func(*config.Config)) {
	h.onConfigApplied = fn
}

func (h *Handler) applyRuntimeConfig(cfg *config.Config) {
	if h == nil || cfg == nil {
		return
	}
	h.SetConfig(cfg)
	if h.onConfigApplied != nil {
		h.onConfigApplied(cfg)
	}
}

// SetPostAuthPersistHook registers a hook to be called after auth persistence.
func (h *Handler) SetPostAuthPersistHook(hook coreauth.PostAuthHook) {
	h.postAuthPersistHook = hook

}

// SetModelRegistrationRefreshHook registers a hook that refreshes one auth's
// runtime model registration without persisting or mutating the credential.
func (h *Handler) SetModelRegistrationRefreshHook(hook coreauth.PostAuthHook) {
	h.modelRefreshHook = hook
}

// Middleware enforces access control for management endpoints.
// All requests (local and remote) require a valid management key.
// Additionally, remote access requires allow-remote-management=true.
func (h *Handler) Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("X-CPA-VERSION", buildinfo.Version)
		c.Header("X-CPA-COMMIT", buildinfo.Commit)
		c.Header("X-CPA-BUILD-DATE", buildinfo.BuildDate)
		c.Header("X-CPA-SUPPORT-PLUGIN", pluginhost.SupportPluginHeaderValue())

		clientIP := c.ClientIP()
		localClient := clientIP == "127.0.0.1" || clientIP == "::1"

		// Accept either Authorization: Bearer <key> or X-Management-Key
		var provided string
		if ah := c.GetHeader("Authorization"); ah != "" {
			parts := strings.SplitN(ah, " ", 2)
			if len(parts) == 2 && strings.ToLower(parts[0]) == "bearer" {
				provided = parts[1]
			} else {
				provided = ah
			}
		}
		if provided == "" {
			provided = c.GetHeader("X-Management-Key")
		}

		snapshot := h.managementAuthSnapshot()
		allowed, statusCode, errMsg := h.authenticateManagementKey(snapshot, clientIP, localClient, provided)
		if !allowed {
			var secretHash, envSecret string
			if h.cfg != nil {
				secretHash = h.cfg.RemoteManagement.SecretKey
			}
			envSecret = h.envSecret
			log.Debugf("management auth rejected: clientIP=%s localClient=%t allowRemote=%t secretHashSet=%t envSecretSet=%t providedLen=%d status=%d err=%q",
				clientIP, localClient, h.cfg != nil && h.cfg.RemoteManagement.AllowRemote, secretHash != "", envSecret != "", len(provided), statusCode, errMsg)
			c.AbortWithStatusJSON(statusCode, gin.H{"error": errMsg})
			return
		}
		if c.Request.Method != http.MethodOptions {
			setHeader := func(id string) { c.Header(ServerIDHeader, id) }
			setHeader(snapshot.serverID)
			c.Set(managementIdentityKey, managementIdentity{id: snapshot.serverID, setHeader: setHeader})
		}
		c.Next()
	}
}

type managementAuthConfig struct {
	allowRemote bool
	secretHash  string
	serverID    string
}

func (h *Handler) managementAuthSnapshot() managementAuthConfig {
	if h == nil {
		return managementAuthConfig{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cfg == nil {
		return managementAuthConfig{}
	}
	return managementAuthConfig{
		allowRemote: h.cfg.RemoteManagement.AllowRemote,
		secretHash:  h.cfg.RemoteManagement.SecretKey,
		serverID:    h.cfg.ServerID,
	}
}

// AuthenticateManagementKey verifies the provided management key for the given client.
// It mirrors the behaviour of Middleware() so non-HTTP callers can reuse the same logic.
func (h *Handler) AuthenticateManagementKey(clientIP string, localClient bool, provided string) (bool, int, string) {
	return h.authenticateManagementKey(h.managementAuthSnapshot(), clientIP, localClient, provided)
}

func (h *Handler) authenticateManagementKey(cfg managementAuthConfig, clientIP string, localClient bool, provided string) (bool, int, string) {
	const maxFailures = 5
	const banDuration = 30 * time.Minute

	if h == nil {
		return false, http.StatusForbidden, "remote management disabled"
	}
	allowRemote := cfg.allowRemote || h.allowRemoteOverride
	secretHash := cfg.secretHash
	envSecret := h.envSecret

	now := time.Now()
	h.attemptsMu.Lock()
	ai := h.failedAttempts[clientIP]
	if ai != nil && !ai.blockedUntil.IsZero() {
		if now.Before(ai.blockedUntil) {
			remaining := ai.blockedUntil.Sub(now).Round(time.Second)
			h.attemptsMu.Unlock()
			return false, http.StatusForbidden, fmt.Sprintf("IP banned due to too many failed attempts. Try again in %s", remaining)
		}
		// Ban expired, reset state
		ai.blockedUntil = time.Time{}
		ai.count = 0
	}
	h.attemptsMu.Unlock()

	if !localClient && !allowRemote {
		return false, http.StatusForbidden, "remote management disabled"
	}

	fail := func() {
		h.attemptsMu.Lock()
		aip := h.failedAttempts[clientIP]
		if aip == nil {
			aip = &attemptInfo{}
			h.failedAttempts[clientIP] = aip
		}
		aip.count++
		aip.lastActivity = time.Now()
		if aip.count >= maxFailures {
			aip.blockedUntil = time.Now().Add(banDuration)
			aip.count = 0
		}
		h.attemptsMu.Unlock()
	}

	reset := func() {
		h.attemptsMu.Lock()
		if ai := h.failedAttempts[clientIP]; ai != nil {
			ai.count = 0
			ai.blockedUntil = time.Time{}
		}
		h.attemptsMu.Unlock()
	}

	if secretHash == "" && envSecret == "" {
		return false, http.StatusForbidden, "remote management key not set"
	}

	if provided == "" {
		fail()
		return false, http.StatusUnauthorized, "missing management key"
	}

	if localClient {
		if lp := h.localPassword; lp != "" {
			if subtle.ConstantTimeCompare([]byte(provided), []byte(lp)) == 1 {
				reset()
				return true, 0, ""
			}
		}
	}

	if envSecret != "" && subtle.ConstantTimeCompare([]byte(provided), []byte(envSecret)) == 1 {
		reset()
		return true, 0, ""
	}

	if secretHash == "" || !h.authCache.verify(secretHash, provided) {
		fail()
		return false, http.StatusUnauthorized, "invalid management key"
	}

	reset()

	return true, 0, ""
}

// persist saves the current in-memory config to disk.
func (h *Handler) persist(c *gin.Context) bool {
	h.mu.Lock()
	ok := h.persistLocked(c)
	cfg := h.cfg
	h.mu.Unlock()
	if ok {
		h.applyRuntimeConfig(cfg)
	}
	return ok
}

// persistLocked saves the current in-memory config to disk.
// It expects the caller to hold h.mu.
func (h *Handler) persistLocked(c *gin.Context) bool {
	if h.rejectStaleConfigLocked(c) {
		return false
	}
	// Preserve comments when writing
	if err := config.SaveConfigPreserveComments(h.configFilePath, h.cfg, c.GetBool(ConfigV8ContextKey)); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to save config: %v", err)})
		return false
	}
	h.recordConfigFileSavedLocked()
	snapshot := h.reloadSnapshotConfigLocked()
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
	var reqCtx context.Context
	if c != nil && c.Request != nil {
		reqCtx = c.Request.Context()
	}
	h.reloadConfigAfterManagementSaveAsync(reqCtx, snapshot)
	return true
}

// Helper methods for simple types. The setter and the save run under h.mu, so a
// reload publishing h.cfg cannot replace it between the change and the save.
func (h *Handler) updateBoolField(c *gin.Context, set func(bool)) {
	var body struct {
		Value *bool `json:"value"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.Value == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	set(*body.Value)
	h.persistLocked(c)
}

func (h *Handler) updateIntField(c *gin.Context, set func(int)) {
	var body struct {
		Value *int `json:"value"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.Value == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	set(*body.Value)
	h.persistLocked(c)
}

func (h *Handler) updateStringField(c *gin.Context, set func(string)) {
	var body struct {
		Value *string `json:"value"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.Value == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	set(*body.Value)
	h.persistLocked(c)
}
