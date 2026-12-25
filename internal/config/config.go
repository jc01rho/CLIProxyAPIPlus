// Package config provides configuration management for the CLI Proxy API server.
// It handles loading and parsing YAML configuration files, and provides structured
// access to application settings including server port, authentication directory,
// debug settings, proxy configuration, and API keys.
package config

// ServerResponseCompression mirrors SDKConfig.ResponseCompression on the outer
// Config so JSON and YAML round trips preserve server.response-compression.
// The canonical storage remains SDKConfig.ResponseCompression; read the
// effective value via EffectiveResponseCompression.
type ServerResponseCompression = ResponseCompressionConfig

// Config represents the application's configuration, loaded from a YAML file.
type Config struct {
	// ServerResponseCompression is the JSON-visible mirror of the downstream
	// response compression settings (YAML: server.response-compression).
	ServerResponseCompression ResponseCompressionConfig `yaml:"-" json:"response-compression"`
	// Models selects optional catalog sources independently for each catalog.
	Models ModelCatalogs `yaml:"models" json:"models"`

	SDKConfig `yaml:",inline"`
	// Host is the network host/interface on which the API server will bind.
	// Default is empty ("") to bind all interfaces (IPv4 + IPv6). Use "127.0.0.1" or "localhost" for local-only access.
	Host string `yaml:"host" json:"-"`
	// Port is the network port on which the API server will listen.
	Port int `yaml:"port" json:"-"`

	// ServerID is the stable deployment UUID from server.server-id, or a
	// process-local identity when the file cannot be written. It is not public JSON.
	ServerID string `yaml:"-" json:"-"`

	// GitHubToken is the global token for GitHub requests, taking precedence over GITHUB_TOKEN.
	GitHubToken string `yaml:"github-token" json:"-"`

	// TrustedProxies lists the IPs or CIDRs allowed to provide forwarded client IP headers.
	// The server applies this list at startup; changing it requires a restart.
	TrustedProxies []string `yaml:"trusted-proxies" json:"trusted-proxies"`

	// TLS config controls HTTPS server settings.
	TLS TLSConfig `yaml:"tls" json:"tls"`

	// ShutdownTimeoutSeconds controls how long the API server waits for in-flight
	// requests to finish during shutdown before forcibly closing connections.
	// 0 (the default) keeps the legacy behavior of closing immediately without draining.
	// Values are in seconds.
	ShutdownTimeoutSeconds int `yaml:"shutdown-timeout" json:"shutdown-timeout"`

	// Home config is runtime-only and is populated from -home-jwt.
	Home HomeConfig `yaml:"-" json:"-"`

	// SourceHash is runtime-only: the SHA-256 of the exact config file snapshot after startup
	// rewrites, or empty when the config was not loaded from a file.
	SourceHash string `yaml:"-" json:"-"`

	// CredentialConcurrency contains Home-authoritative credential lifecycle settings.
	CredentialConcurrency CredentialConcurrencyConfig `yaml:"credential-concurrency" json:"credential-concurrency"`

	// CredentialInFlight configures credential observation snapshots.
	CredentialInFlight CredentialInFlightConfig `yaml:"credential-in-flight" json:"credential-in-flight"`

	// RemoteManagement nests management-related options under 'remote-management'.
	RemoteManagement RemoteManagement `yaml:"remote-management" json:"-"`

	// Plugins configures dynamic plugin discovery and per-plugin settings.
	Plugins PluginsConfig `yaml:"plugins" json:"plugins"`

	// AuthDir is the directory where authentication token files are stored.
	AuthDir string `yaml:"auth-dir" json:"-"`

	// Debug enables or disables debug-level logging and other debug features.
	Debug bool `yaml:"debug" json:"debug"`

	// Pprof config controls the optional pprof HTTP debug server.
	Pprof PprofConfig `yaml:"pprof" json:"pprof"`

	// Discovery configures local network mDNS / DNS-SD service advertising.
	Discovery DiscoveryConfig `yaml:"discovery" json:"discovery"`

	// KVStore configures the local bbolt key-value store.
	KVStore KVStoreConfig `yaml:"kv-store" json:"kv-store"`

	// CommercialMode disables high-overhead request logging and HTTP middleware features to minimize per-request memory usage.
	CommercialMode bool `yaml:"commercial-mode" json:"commercial-mode"`

	// LoggingToFile controls whether application logs are written to rotating files or stdout.
	LoggingToFile bool `yaml:"logging-to-file" json:"logging-to-file"`

	// LogsMaxTotalSizeMB limits the total size (in MB) of log files under the logs directory.
	// When exceeded, the oldest log files are deleted until within the limit. Set to 0 to disable.
	LogsMaxTotalSizeMB int `yaml:"logs-max-total-size-mb" json:"logs-max-total-size-mb"`

	// ErrorLogsMaxFiles limits the number of error log files retained when request logging is disabled.
	// When exceeded, the oldest error log files are deleted. Default is 10. Set to 0 to disable cleanup.
	ErrorLogsMaxFiles int `yaml:"error-logs-max-files" json:"error-logs-max-files"`

	// UsageStatisticsEnabled toggles in-memory usage aggregation; when false, usage data is discarded.
	UsageStatisticsEnabled bool `yaml:"usage-statistics-enabled" json:"usage-statistics-enabled"`

	// RedisUsageQueueRetentionSeconds controls how long usage queue items are retained
	// in memory for Management API consumers.
	// Default: 60. Max: 3600.
	RedisUsageQueueRetentionSeconds int `yaml:"redis-usage-queue-retention-seconds" json:"redis-usage-queue-retention-seconds"`

	// UsageExport configures the disabled-by-default durable Keeper usage outbox.
	UsageExport UsageExportConfig `yaml:"usage-export" json:"usage-export"`

	// DisableCooling disables auth/model cooldown scheduling when true unless a credential or provider overrides it.
	DisableCooling bool `yaml:"disable-cooling" json:"disable-cooling"`

	// SaveCooldownStatus persists runtime cooldown status next to auth files when true.
	SaveCooldownStatus bool `yaml:"save-cooldown-status" json:"save-cooldown-status"`

	// TransientErrorCooldownSeconds controls cooldowns for transient upstream errors (408/500/502/503/504/520-526).
	// 0 keeps the legacy default cooldown. Negative values disable these cooldowns.
	TransientErrorCooldownSeconds int `yaml:"transient-error-cooldown-seconds" json:"transient-error-cooldown-seconds"`

	// SlowResponseCooldownEnabled enables the fixed cooldown below for a provider+model
	// whose response took longer than the threshold. Disabled by default.
	SlowResponseCooldownEnabled bool `yaml:"slow-response-cooldown-enabled" json:"slow-response-cooldown-enabled"`

	// SlowResponseCooldownThresholdSeconds is the response time above which the
	// provider+model is cooled. Streamed executions measure the time to the first
	// chunk. Defaults to 100 when unset or not positive.
	SlowResponseCooldownThresholdSeconds int `yaml:"slow-response-cooldown-threshold-seconds" json:"slow-response-cooldown-threshold-seconds"`

	// SlowResponseCooldownSeconds is the fixed cooldown applied to a slow provider+model.
	// Defaults to 60 when unset or not positive.
	SlowResponseCooldownSeconds int `yaml:"slow-response-cooldown-seconds" json:"slow-response-cooldown-seconds"`

	// SlowResponseCooldownSkipSingleCandidate skips the slow-response cooldown when the
	// provider+model has no other available candidate to serve the next request.
	SlowResponseCooldownSkipSingleCandidate bool `yaml:"slow-response-cooldown-skip-single-candidate" json:"slow-response-cooldown-skip-single-candidate"`

	// AuthAutoRefreshWorkers overrides the size of the core auth auto-refresh and manual refresh-all worker pool.
	// When <= 0, the default worker count is used.
	AuthAutoRefreshWorkers int `yaml:"auth-auto-refresh-workers" json:"auth-auto-refresh-workers"`

	// RequestRetry defines the number of additional credential retry rounds after
	// the first round has exhausted its eligible credentials.
	RequestRetry int `yaml:"request-retry" json:"request-retry"`
	// MaxRetryCredentials defines the maximum number of different credentials to
	// try in each credential retry round.
	// Set to 0 or a negative value to keep trying all available credentials (legacy behavior).
	MaxRetryCredentials int `yaml:"max-retry-credentials" json:"max-retry-credentials"`
	// StrictMaxRetryCredentials enforces MaxRetryCredentials across all HTTP
	// failure statuses (including 429, 503, and 504) and across retry rounds
	// for a non-Home route model. In strict mode, the cross-round budget counts
	// cumulative failed attempts across rounds (deduplicated within each round),
	// so retrying the same credential across rounds consumes budget again.
	// Ignored when Home mode is enabled. Default is false (legacy behavior).
	StrictMaxRetryCredentials bool `yaml:"strict-max-retry-credentials" json:"strict-max-retry-credentials"`
	// MaxRetryInterval defines the maximum positive cooldown wait, in seconds,
	// allowed before starting another credential retry round. A non-positive value
	// forbids positive cooldown waits; it does not disable same-round credential
	// failover or immediate additional rounds allowed by RequestRetry.
	MaxRetryInterval int `yaml:"max-retry-interval" json:"max-retry-interval"`

	// QuotaExceeded defines the behavior when a quota is exceeded.
	QuotaExceeded QuotaExceeded `yaml:"quota-exceeded" json:"quota-exceeded"`

	AntigravityPrimaryHandoff bool `yaml:"antigravity-primary-handoff" json:"antigravity-primary-handoff"`

	// Routing controls credential selection behavior.
	Routing RoutingConfig `yaml:"routing" json:"routing"`

	// ClaudeGuard configures the organization and API-key concurrency and
	// request/token rate guard for Claude OAuth traffic.
	ClaudeGuard ClaudeGuardConfig `yaml:"claude-guard" json:"claude-guard"`

	// ClaudeWarmup sends one scheduled minimal request per Claude OAuth credential.
	ClaudeWarmup ClaudeWarmupConfig `yaml:"claude-warmup,omitempty" json:"claude-warmup,omitempty"`

	// ResetCreditAutoUse spends Claude and Codex reset credits about to expire.
	ResetCreditAutoUse ResetCreditAutoUseConfig `yaml:"reset-credit-auto-use,omitempty" json:"reset-credit-auto-use,omitempty"`

	// WebsocketAuth enables or disables authentication for the WebSocket API.
	WebsocketAuth bool `yaml:"ws-auth" json:"ws-auth"`

	APIKeyIPBlacklist APIKeyIPBlacklistConfig `yaml:"api-key-ip-blacklist,omitempty" json:"api-key-ip-blacklist,omitempty"`

	// AntigravitySignatureCacheEnabled controls whether signature cache validation is enabled for thinking blocks.
	// When true (default), cached signatures are preferred and validated.
	// When false, client signatures are used directly after normalization (bypass mode).
	AntigravitySignatureCacheEnabled *bool `yaml:"antigravity-signature-cache-enabled,omitempty" json:"antigravity-signature-cache-enabled,omitempty"`

	AntigravitySignatureBypassStrict *bool `yaml:"antigravity-signature-bypass-strict,omitempty" json:"antigravity-signature-bypass-strict,omitempty"`

	// ProxyPoolPublisher identifies the runtime that published this snapshot, so a
	// reload in one runtime never retires another runtime's snapshots.
	ProxyPoolPublisher uint64 `yaml:"-" json:"-"`

	// ProxyPoolGeneration fences obsolete runtime snapshots from the shared transport cache.
	ProxyPoolGeneration uint64 `yaml:"-" json:"-"`

	// Antigravity configures provider-wide Antigravity request behavior.
	Antigravity AntigravityConfig `yaml:"antigravity" json:"antigravity"`

	// Devin configures provider-wide Devin request behavior.
	Devin DevinConfig `yaml:"devin" json:"devin"`

	// GoogleUltra configures provider-wide Google AI Ultra OAuth credentials and client attribution.
	GoogleUltra GoogleUltraConfig `yaml:"google-ultra" json:"google-ultra"`

	// GeminiKey defines Gemini API key configurations with optional routing overrides.
	GeminiKey []GeminiKey `yaml:"gemini-api-key" json:"gemini-api-key"`

	KiroKey               []KiroKey              `yaml:"kiro" json:"kiro"`
	KiroFingerprint       *KiroFingerprintConfig `yaml:"kiro-fingerprint,omitempty" json:"kiro-fingerprint,omitempty"`
	KiroPreferredEndpoint string                 `yaml:"kiro-preferred-endpoint" json:"kiro-preferred-endpoint"`
	// KiroProxyURLs is an ordered, Kiro-only proxy chain, overridden by request/auth proxy-url.
	KiroProxyURLs []string `yaml:"kiro-proxy-urls,omitempty" json:"kiro-proxy-urls,omitempty"`
	// KiroMaxInflight limits concurrent generations per Kiro account; zero uses four.
	KiroMaxInflight int `yaml:"kiro-max-inflight,omitempty" json:"kiro-max-inflight,omitempty"`

	// InteractionsKey defines native Google Interactions API key configurations.
	InteractionsKey []GeminiKey `yaml:"interactions-api-key" json:"interactions-api-key"`

	// Codex defines a list of Codex API key configurations as specified in the YAML configuration file.
	CodexKey []CodexKey `yaml:"codex-api-key" json:"codex-api-key"`

	// XAIKey defines xAI API key configurations using the same structure as Codex API keys.
	XAIKey []XAIKey `yaml:"xai-api-key" json:"xai-api-key"`

	// MetaKey defines Meta API key configurations using the same structure as Codex API keys.
	MetaKey []MetaKey `yaml:"meta-api-key" json:"meta-api-key"`

	// XAI configures provider-wide xAI request behavior.
	XAI XAIConfig `yaml:"xai" json:"xai"`

	// Meta configures provider-wide Meta (Muse Code) request behavior.
	Meta MetaConfig `yaml:"meta" json:"meta"`

	// Codex configures provider-wide Codex request behavior.
	Codex CodexConfig `yaml:"codex" json:"codex"`

	// CodexHeaderDefaults configures header values for Codex OAuth model requests.
	// UserAgent overrides the built-in cloaking User-Agent while cloaking is enabled and takes
	// precedence over client headers when disabled; BetaFeatures is a websocket fallback.
	CodexHeaderDefaults CodexHeaderDefaults `yaml:"codex-header-defaults" json:"codex-header-defaults"`

	// Claude configures provider-wide Claude request behavior.
	Claude ClaudeConfig `yaml:"claude" json:"claude"`

	// ClaudeKey defines a list of Claude API key configurations as specified in the YAML configuration file.
	ClaudeKey []ClaudeKey `yaml:"claude-api-key" json:"claude-api-key"`

	// ClaudeHeaderDefaults configures default header values for Claude API requests.
	// These are used as fallbacks when the client does not send its own headers.
	ClaudeHeaderDefaults ClaudeHeaderDefaults `yaml:"claude-header-defaults" json:"claude-header-defaults"`

	// DisableClaudeCloakMode globally disables Claude request cloaking when true.
	// Cloaking disguises requests as the official Claude Code CLI and replaces the
	// system prompt. When true, every Claude credential defaults to no cloaking
	// ("never"); a specific credential can still re-enable or override it via its own
	// cloak settings (the per claude-api-key "cloak" block, or a "cloak_mode" value in
	// the auth/OAuth token file). Default false preserves the per-client "auto" behavior.
	DisableClaudeCloakMode bool `yaml:"disable-claude-cloak-mode" json:"disable-claude-cloak-mode"`

	// ClineFreeModelsOnly limits the dynamic Cline catalog to the official
	// recommended-models free feed, zero-price models, and :free IDs.
	ClineFreeModelsOnly bool `yaml:"cline-free-models-only" json:"cline-free-models-only"`

	// OpenAICompatibility defines OpenAI API compatibility configurations for external providers.
	OpenAICompatibility []OpenAICompatibility `yaml:"openai-compatibility" json:"openai-compatibility"`

	// VertexCompatAPIKey defines Vertex AI-compatible API key configurations for third-party providers.
	// Used for services that use Vertex AI-style paths but with simple API key authentication.
	VertexCompatAPIKey []VertexCompatKey `yaml:"vertex-api-key" json:"vertex-api-key"`

	CommandCodeKey []CommandCodeKey `yaml:"commandcode-api-key" json:"commandcode-api-key"`
	MistralKey     []MistralKey     `yaml:"mistral-api-key" json:"mistral-api-key"`
	OpenCodeKey    []OpenCodeKey    `yaml:"opencode-api-key" json:"opencode-api-key"`
	MimocodeKey    []MimocodeKey    `yaml:"mimocode-api-key" json:"mimocode-api-key"`
	DeepAIKey      []DeepAIKey      `yaml:"deepai-api-key" json:"deepai-api-key"`
	MinimaxKey     []MinimaxKey     `yaml:"minimax-api-key" json:"minimax-api-key"`
	AmpCode        AmpCode          `yaml:"ampcode" json:"ampcode"`

	// OAuthExcludedModels defines per-provider global model exclusions applied to OAuth/file-backed auth entries.
	OAuthExcludedModels map[string][]string `yaml:"oauth-excluded-models,omitempty" json:"oauth-excluded-models,omitempty"`

	// OAuthModelAlias defines global model name aliases for OAuth/file-backed auth channels.
	// These aliases affect both model listing and model routing for supported channels,
	// including vertex, aistudio, antigravity, claude, codex, kimi, xai, meta, and copilot.
	//
	// NOTE: This does not apply to existing per-credential model alias features under:
	// gemini-api-key, interactions-api-key, codex-api-key, xai-api-key, meta-api-key, claude-api-key, openai-compatibility, and vertex-api-key.
	OAuthModelAlias map[string][]OAuthModelAlias `yaml:"oauth-model-alias,omitempty" json:"oauth-model-alias,omitempty"`

	OAuthEndpointOverrides map[string]OAuthEndpointConfig `yaml:"oauth-endpoint-overrides,omitempty" json:"oauth-endpoint-overrides,omitempty"`

	// OAuthRequestScopedErrors defines per-provider request-scoped error rules applied to OAuth/file-backed auth entries.
	// Supported channels include vertex, aistudio, antigravity, claude, codex, kimi, xai, meta, copilot, and OAuth plugin provider keys.
	//
	// NOTE: This applies only to OAuth credentials and does not affect per-credential request-scoped-errors under *-api-key.
	OAuthRequestScopedErrors map[string][]RequestScopedErrorRule `yaml:"oauth-request-scoped-errors,omitempty" json:"oauth-request-scoped-errors,omitempty"`

	// OAuthSettings defines per-channel model settings (such as max-context-length) applied to OAuth/file-backed auth entries.
	OAuthSettings map[string][]OAuthModelSetting `yaml:"oauth-settings,omitempty" json:"oauth-settings,omitempty"`

	// Payload defines default and override rules for provider payload parameters.
	Payload PayloadConfig `yaml:"payload" json:"payload"`

	IncognitoBrowser bool `yaml:"incognito-browser" json:"incognito-browser"`
}
