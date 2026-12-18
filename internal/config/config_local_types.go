package config

import (
	"fmt"
	"strings"
)

// APIKeyIPBlacklistConfig configures automatic blocking for repeated invalid API keys.
type APIKeyIPBlacklistConfig struct {
	FailureThreshold int    `yaml:"failure-threshold,omitempty" json:"failure-threshold,omitempty"`
	FailureWindow    string `yaml:"failure-window,omitempty" json:"failure-window,omitempty"`
	BlockDuration    string `yaml:"block-duration,omitempty" json:"block-duration,omitempty"`
}

// OAuthEndpointConfig overrides provider OAuth and API endpoints.
type OAuthEndpointConfig struct {
	ApiBaseURL         string `yaml:"api-base-url,omitempty" json:"api-base-url,omitempty"`
	AuthorizeURL       string `yaml:"authorize-url,omitempty" json:"authorize-url,omitempty"`
	TokenURL           string `yaml:"token-url,omitempty" json:"token-url,omitempty"`
	RefreshURL         string `yaml:"refresh-url,omitempty" json:"refresh-url,omitempty"`
	UserinfoURL        string `yaml:"userinfo-url,omitempty" json:"userinfo-url,omitempty"`
	DeviceAuthorizeURL string `yaml:"device-authorize-url,omitempty" json:"device-authorize-url,omitempty"`
}

func (c *OAuthEndpointConfig) ApplyDefaults(defaults OAuthEndpointConfig) OAuthEndpointConfig {
	result := *c
	if result.ApiBaseURL == "" {
		result.ApiBaseURL = defaults.ApiBaseURL
	}
	if result.AuthorizeURL == "" {
		result.AuthorizeURL = defaults.AuthorizeURL
	}
	if result.TokenURL == "" {
		result.TokenURL = defaults.TokenURL
	}
	if result.RefreshURL == "" {
		result.RefreshURL = defaults.RefreshURL
	}
	if result.UserinfoURL == "" {
		result.UserinfoURL = defaults.UserinfoURL
	}
	if result.DeviceAuthorizeURL == "" {
		result.DeviceAuthorizeURL = defaults.DeviceAuthorizeURL
	}
	return result
}

func (cfg *Config) NormalizeOAuthEndpointOverrides() {
	if cfg == nil || len(cfg.OAuthEndpointOverrides) == 0 {
		return
	}
	normalized := make(map[string]OAuthEndpointConfig, len(cfg.OAuthEndpointOverrides))
	for provider, ep := range cfg.OAuthEndpointOverrides {
		normalizedProvider := strings.ToLower(strings.TrimSpace(provider))
		if normalizedProvider == "" {
			continue
		}
		ep.ApiBaseURL = strings.TrimSpace(ep.ApiBaseURL)
		ep.AuthorizeURL = strings.TrimSpace(ep.AuthorizeURL)
		ep.TokenURL = strings.TrimSpace(ep.TokenURL)
		ep.RefreshURL = strings.TrimSpace(ep.RefreshURL)
		ep.UserinfoURL = strings.TrimSpace(ep.UserinfoURL)
		ep.DeviceAuthorizeURL = strings.TrimSpace(ep.DeviceAuthorizeURL)
		normalized[normalizedProvider] = ep
	}
	cfg.OAuthEndpointOverrides = normalized
}

// AmpModelMapping maps an Amp-requested model to an available model.
type AmpModelMapping struct {
	From  string `yaml:"from" json:"from"`
	To    string `yaml:"to" json:"to"`
	Regex bool   `yaml:"regex,omitempty" json:"regex,omitempty"`
}

// AmpCode groups Amp CLI integration settings.
type AmpCode struct {
	UpstreamURL                   string                   `yaml:"upstream-url" json:"upstream-url"`
	UpstreamAPIKey                string                   `yaml:"upstream-api-key" json:"upstream-api-key"`
	UpstreamAPIKeys               []AmpUpstreamAPIKeyEntry `yaml:"upstream-api-keys,omitempty" json:"upstream-api-keys,omitempty"`
	RestrictManagementToLocalhost bool                     `yaml:"restrict-management-to-localhost" json:"restrict-management-to-localhost"`
	ModelMappings                 []AmpModelMapping        `yaml:"model-mappings" json:"model-mappings"`
	ForceModelMappings            bool                     `yaml:"force-model-mappings" json:"force-model-mappings"`
}

// AmpUpstreamAPIKeyEntry maps client API keys to an Amp upstream key.
type AmpUpstreamAPIKeyEntry struct {
	UpstreamAPIKey string   `yaml:"upstream-api-key" json:"upstream-api-key"`
	APIKeys        []string `yaml:"api-keys" json:"api-keys"`
}

// KiroKey represents Kiro authentication settings.
type KiroKey struct {
	TokenFile         string `yaml:"token-file,omitempty" json:"token-file,omitempty"`
	AccessToken       string `yaml:"access-token,omitempty" json:"access-token,omitempty"`
	Comment           string `yaml:"comment,omitempty" json:"comment,omitempty"`
	RefreshToken      string `yaml:"refresh-token,omitempty" json:"refresh-token,omitempty"`
	ProfileArn        string `yaml:"profile-arn,omitempty" json:"profile-arn,omitempty"`
	Region            string `yaml:"region,omitempty" json:"region,omitempty"`
	APIRegion         string `yaml:"api-region,omitempty" json:"api-region,omitempty"`
	StartURL          string `yaml:"start-url,omitempty" json:"start-url,omitempty"`
	ProxyURL          string `yaml:"proxy-url,omitempty" json:"proxy-url,omitempty"`
	AgentTaskType     string `yaml:"agent-task-type,omitempty" json:"agent-task-type,omitempty"`
	PreferredEndpoint string `yaml:"preferred-endpoint,omitempty" json:"preferred-endpoint,omitempty"`
}

// KiroFingerprintConfig fixes the client fingerprint used for Kiro requests.
type KiroFingerprintConfig struct {
	OIDCSDKVersion      string `yaml:"oidc-sdk-version,omitempty" json:"oidc-sdk-version,omitempty"`
	RuntimeSDKVersion   string `yaml:"runtime-sdk-version,omitempty" json:"runtime-sdk-version,omitempty"`
	StreamingSDKVersion string `yaml:"streaming-sdk-version,omitempty" json:"streaming-sdk-version,omitempty"`
	OSType              string `yaml:"os-type,omitempty" json:"os-type,omitempty"`
	OSVersion           string `yaml:"os-version,omitempty" json:"os-version,omitempty"`
	NodeVersion         string `yaml:"node-version,omitempty" json:"node-version,omitempty"`
	KiroVersion         string `yaml:"kiro-version,omitempty" json:"kiro-version,omitempty"`
	KiroHash            string `yaml:"kiro-hash,omitempty" json:"kiro-hash,omitempty"`
}

func (cfg *Config) GetOAuthEndpointOverride(provider string) OAuthEndpointConfig {
	if cfg == nil {
		return OAuthEndpointConfig{}
	}
	return cfg.OAuthEndpointOverrides[strings.ToLower(strings.TrimSpace(provider))]
}

// FoldCommandCodeLegacyAPIKey makes api-key-entries the single source of truth
// when any nested keys are present. A duplicated top-level api-key is dropped;
// a unique top-level api-key is prepended as an entry so synthesizer does not
// silently ignore it.
func FoldCommandCodeLegacyAPIKey(entry *CommandCodeKey) {
	if entry == nil {
		return
	}
	legacy := strings.TrimSpace(entry.APIKey)
	if legacy == "" || len(entry.APIKeyEntries) == 0 {
		return
	}
	for i := range entry.APIKeyEntries {
		if strings.TrimSpace(entry.APIKeyEntries[i].APIKey) == legacy {
			entry.APIKey = ""
			return
		}
	}
	folded := OpenAICompatibilityAPIKey{
		APIKey:   legacy,
		ProxyURL: strings.TrimSpace(entry.ProxyURL),
	}
	entry.APIKeyEntries = append([]OpenAICompatibilityAPIKey{folded}, entry.APIKeyEntries...)
	entry.APIKey = ""
}

func (cfg *Config) SanitizeCommandCodeKeys() {
	if cfg == nil {
		return
	}
	out := make([]CommandCodeKey, 0, len(cfg.CommandCodeKey))
	for _, entry := range cfg.CommandCodeKey {
		entry.APIKey = strings.TrimSpace(entry.APIKey)
		entry.BaseURL = strings.TrimSpace(entry.BaseURL)
		entry.ProxyURL = strings.TrimSpace(entry.ProxyURL)
		nested := make([]OpenAICompatibilityAPIKey, 0, len(entry.APIKeyEntries))
		for _, apiKeyEntry := range entry.APIKeyEntries {
			apiKeyEntry.APIKey = strings.TrimSpace(apiKeyEntry.APIKey)
			apiKeyEntry.ProxyURL = strings.TrimSpace(apiKeyEntry.ProxyURL)
			apiKeyEntry.Comment = strings.TrimSpace(apiKeyEntry.Comment)
			if apiKeyEntry.APIKey != "" {
				nested = append(nested, apiKeyEntry)
			}
		}
		entry.APIKeyEntries = nested
		FoldCommandCodeLegacyAPIKey(&entry)
		entry.Prefix = normalizeModelPrefix(entry.Prefix)
		entry.BillingClass = normalizeBillingClass(entry.BillingClass)
		entry.Headers = NormalizeHeaders(entry.Headers)
		entry.ExcludedModels = NormalizeExcludedModels(entry.ExcludedModels)
		for i := range entry.Models {
			entry.Models[i].Name = strings.TrimSpace(entry.Models[i].Name)
			entry.Models[i].Alias = strings.TrimSpace(entry.Models[i].Alias)
		}
		if entry.APIKey != "" || len(entry.APIKeyEntries) > 0 {
			out = append(out, entry)
		}
	}
	cfg.CommandCodeKey = out
}

// FoldOpenCodeLegacyAPIKey makes api-key-entries the single source of truth
// when any nested keys are present.
func FoldOpenCodeLegacyAPIKey(entry *OpenCodeKey) {
	if entry == nil {
		return
	}
	legacy := strings.TrimSpace(entry.APIKey)
	if legacy == "" || len(entry.APIKeyEntries) == 0 {
		return
	}
	for i := range entry.APIKeyEntries {
		if strings.TrimSpace(entry.APIKeyEntries[i].APIKey) == legacy {
			entry.APIKey = ""
			return
		}
	}
	entry.APIKeyEntries = append([]OpenAICompatibilityAPIKey{{
		APIKey:   legacy,
		ProxyURL: strings.TrimSpace(entry.ProxyURL),
	}}, entry.APIKeyEntries...)
	entry.APIKey = ""
}

// OpenCodeAnonymousAPIKey is the credential the OpenCode client sends when no
// account is connected. It is what reaches the free tier, so an entry saved
// without a key (the Management Center leaves the field blank for keyless
// providers) is normalized to it instead of being discarded.
const OpenCodeAnonymousAPIKey = "public"

// SanitizeOpenCodeKeys trims OpenCode credential entries and folds legacy keys
// into api-key-entries. An entry with no credential at all is normalized to the
// anonymous "public" key rather than dropped: the free tier needs no key, and
// dropping it silently deleted provider entries saved from the UI.
func (cfg *Config) SanitizeOpenCodeKeys() {
	if cfg == nil {
		return
	}
	out := make([]OpenCodeKey, 0, len(cfg.OpenCodeKey))
	for _, entry := range cfg.OpenCodeKey {
		entry.APIKey = strings.TrimSpace(entry.APIKey)
		entry.BaseURL = strings.TrimSpace(entry.BaseURL)
		entry.ProxyURL = strings.TrimSpace(entry.ProxyURL)
		nested := make([]OpenAICompatibilityAPIKey, 0, len(entry.APIKeyEntries))
		for _, apiKeyEntry := range entry.APIKeyEntries {
			apiKeyEntry.APIKey = strings.TrimSpace(apiKeyEntry.APIKey)
			apiKeyEntry.ProxyURL = strings.TrimSpace(apiKeyEntry.ProxyURL)
			apiKeyEntry.Comment = strings.TrimSpace(apiKeyEntry.Comment)
			if apiKeyEntry.APIKey != "" {
				nested = append(nested, apiKeyEntry)
			}
		}
		entry.APIKeyEntries = nested
		FoldOpenCodeLegacyAPIKey(&entry)
		entry.Prefix = normalizeModelPrefix(entry.Prefix)
		entry.BillingClass = normalizeBillingClass(entry.BillingClass)
		entry.Headers = NormalizeHeaders(entry.Headers)
		entry.ExcludedModels = NormalizeExcludedModels(entry.ExcludedModels)
		for i := range entry.Models {
			entry.Models[i].Name = strings.TrimSpace(entry.Models[i].Name)
			entry.Models[i].Alias = strings.TrimSpace(entry.Models[i].Alias)
		}
		if entry.APIKey == "" && len(entry.APIKeyEntries) == 0 {
			// Keyless entries are the anonymous free tier, not junk.
			entry.APIKey = OpenCodeAnonymousAPIKey
		}
		out = append(out, entry)
	}
	cfg.OpenCodeKey = out
}

// FoldMimocodeLegacyAPIKey makes api-key-entries the single source of truth
// when any nested keys are present.
func FoldMimocodeLegacyAPIKey(entry *MimocodeKey) {
	if entry == nil {
		return
	}
	legacy := strings.TrimSpace(entry.APIKey)
	if legacy == "" || len(entry.APIKeyEntries) == 0 {
		return
	}
	for i := range entry.APIKeyEntries {
		if strings.TrimSpace(entry.APIKeyEntries[i].APIKey) == legacy {
			entry.APIKey = ""
			return
		}
	}
	entry.APIKeyEntries = append([]OpenAICompatibilityAPIKey{{
		APIKey:   legacy,
		ProxyURL: strings.TrimSpace(entry.ProxyURL),
	}}, entry.APIKeyEntries...)
	entry.APIKey = ""
}

// SanitizeMimocodeKeys normalizes MiMo credentials and rejects keyless entries.
func (cfg *Config) SanitizeMimocodeKeys() error {
	if cfg == nil {
		return nil
	}
	out := make([]MimocodeKey, 0, len(cfg.MimocodeKey))
	for providerIndex, entry := range cfg.MimocodeKey {
		entry.APIKey = strings.TrimSpace(entry.APIKey)
		entry.BaseURL = strings.TrimSpace(entry.BaseURL)
		entry.ProxyURL = strings.TrimSpace(entry.ProxyURL)
		for keyIndex := range entry.APIKeyEntries {
			apiKeyEntry := &entry.APIKeyEntries[keyIndex]
			apiKeyEntry.APIKey = strings.TrimSpace(apiKeyEntry.APIKey)
			apiKeyEntry.ProxyURL = strings.TrimSpace(apiKeyEntry.ProxyURL)
			apiKeyEntry.Comment = strings.TrimSpace(apiKeyEntry.Comment)
			if apiKeyEntry.APIKey == "" {
				return fmt.Errorf("mimocode-api-key[%d].api-key-entries[%d].api-key is required", providerIndex, keyIndex)
			}
		}
		FoldMimocodeLegacyAPIKey(&entry)
		if entry.APIKey == "" && len(entry.APIKeyEntries) == 0 {
			return fmt.Errorf("mimocode-api-key[%d].api-key is required", providerIndex)
		}
		entry.Prefix = normalizeModelPrefix(entry.Prefix)
		entry.BillingClass = normalizeBillingClass(entry.BillingClass)
		entry.Headers = NormalizeHeaders(entry.Headers)
		entry.ExcludedModels = NormalizeExcludedModels(entry.ExcludedModels)
		for i := range entry.Models {
			entry.Models[i].Name = strings.TrimSpace(entry.Models[i].Name)
			entry.Models[i].Alias = strings.TrimSpace(entry.Models[i].Alias)
		}
		out = append(out, entry)
	}
	cfg.MimocodeKey = out
	return nil
}

// FoldDeepAILegacyAPIKey makes api-key-entries the single source of truth when
// any nested keys are present.
func FoldDeepAILegacyAPIKey(entry *DeepAIKey) {
	if entry == nil {
		return
	}
	legacy := strings.TrimSpace(entry.APIKey)
	if legacy == "" || len(entry.APIKeyEntries) == 0 {
		return
	}
	for i := range entry.APIKeyEntries {
		if strings.TrimSpace(entry.APIKeyEntries[i].APIKey) == legacy {
			entry.APIKey = ""
			return
		}
	}
	entry.APIKeyEntries = append([]OpenAICompatibilityAPIKey{{
		APIKey:   legacy,
		ProxyURL: strings.TrimSpace(entry.ProxyURL),
	}}, entry.APIKeyEntries...)
	entry.APIKey = ""
}

// SanitizeDeepAIKeys normalizes DeepAI credentials. A keyless entry is the
// anonymous upstream path (the browser mints a single-use tryit key per
// request), so it is kept rather than dropped.
func (cfg *Config) SanitizeDeepAIKeys() {
	if cfg == nil {
		return
	}
	out := make([]DeepAIKey, 0, len(cfg.DeepAIKey))
	for _, entry := range cfg.DeepAIKey {
		entry.APIKey = strings.TrimSpace(entry.APIKey)
		entry.BaseURL = strings.TrimSpace(entry.BaseURL)
		entry.ProxyURL = strings.TrimSpace(entry.ProxyURL)
		nested := make([]OpenAICompatibilityAPIKey, 0, len(entry.APIKeyEntries))
		for _, apiKeyEntry := range entry.APIKeyEntries {
			apiKeyEntry.APIKey = strings.TrimSpace(apiKeyEntry.APIKey)
			apiKeyEntry.ProxyURL = strings.TrimSpace(apiKeyEntry.ProxyURL)
			apiKeyEntry.Comment = strings.TrimSpace(apiKeyEntry.Comment)
			if apiKeyEntry.APIKey != "" {
				nested = append(nested, apiKeyEntry)
			}
		}
		entry.APIKeyEntries = nested
		FoldDeepAILegacyAPIKey(&entry)
		entry.Prefix = normalizeModelPrefix(entry.Prefix)
		entry.BillingClass = normalizeBillingClass(entry.BillingClass)
		entry.Headers = NormalizeHeaders(entry.Headers)
		entry.ExcludedModels = NormalizeExcludedModels(entry.ExcludedModels)
		for i := range entry.Models {
			entry.Models[i].Name = strings.TrimSpace(entry.Models[i].Name)
			entry.Models[i].Alias = strings.TrimSpace(entry.Models[i].Alias)
		}
		out = append(out, entry)
	}
	cfg.DeepAIKey = out
}

// FoldMinimaxLegacyAPIKey makes api-key-entries the single source of truth when
// any nested keys are present.
func FoldMinimaxLegacyAPIKey(entry *MinimaxKey) {
	if entry == nil {
		return
	}
	legacy := strings.TrimSpace(entry.APIKey)
	if legacy == "" || len(entry.APIKeyEntries) == 0 {
		return
	}
	for i := range entry.APIKeyEntries {
		if strings.TrimSpace(entry.APIKeyEntries[i].APIKey) == legacy {
			entry.APIKey = ""
			entry.Weight = nil
			return
		}
	}
	// The folded credential keeps the weight that was set beside the top-level key.
	entry.APIKeyEntries = append([]OpenAICompatibilityAPIKey{{
		APIKey:   legacy,
		Weight:   entry.Weight,
		ProxyURL: strings.TrimSpace(entry.ProxyURL),
	}}, entry.APIKeyEntries...)
	entry.APIKey = ""
	entry.Weight = nil
}

// SanitizeMinimaxKeys normalizes MiniMax credentials and rejects keyless entries.
func (cfg *Config) SanitizeMinimaxKeys() error {
	if cfg == nil {
		return nil
	}
	out := make([]MinimaxKey, 0, len(cfg.MinimaxKey))
	for providerIndex, entry := range cfg.MinimaxKey {
		entry.APIKey = strings.TrimSpace(entry.APIKey)
		entry.BaseURL = strings.TrimSpace(entry.BaseURL)
		entry.ProxyURL = strings.TrimSpace(entry.ProxyURL)
		for keyIndex := range entry.APIKeyEntries {
			apiKeyEntry := &entry.APIKeyEntries[keyIndex]
			apiKeyEntry.APIKey = strings.TrimSpace(apiKeyEntry.APIKey)
			apiKeyEntry.ProxyURL = strings.TrimSpace(apiKeyEntry.ProxyURL)
			apiKeyEntry.Comment = strings.TrimSpace(apiKeyEntry.Comment)
			if apiKeyEntry.APIKey == "" {
				return fmt.Errorf("minimax-api-key[%d].api-key-entries[%d].api-key is required", providerIndex, keyIndex)
			}
		}
		FoldMinimaxLegacyAPIKey(&entry)
		if entry.APIKey == "" && len(entry.APIKeyEntries) == 0 {
			return fmt.Errorf("minimax-api-key[%d].api-key is required", providerIndex)
		}
		// A grouped entry reads weights from api-key-entries only, so a group-level
		// weight would be stored and then ignored.
		if entry.Weight != nil && len(entry.APIKeyEntries) > 0 {
			return fmt.Errorf("minimax-api-key[%d].weight is only valid on a single api-key; set weight on api-key-entries", providerIndex)
		}
		entry.Prefix = normalizeModelPrefix(entry.Prefix)
		entry.BillingClass = normalizeBillingClass(entry.BillingClass)
		entry.Headers = NormalizeHeaders(entry.Headers)
		entry.ExcludedModels = NormalizeExcludedModels(entry.ExcludedModels)
		seenAliases := make(map[string]struct{}, len(entry.Models))
		for i := range entry.Models {
			entry.Models[i].Name = strings.TrimSpace(entry.Models[i].Name)
			entry.Models[i].Alias = strings.TrimSpace(entry.Models[i].Alias)
			// One credential group exposes each client-visible model id once, so a
			// repeated alias would silently hide every model after the first.
			id := entry.Models[i].Alias
			if id == "" {
				id = entry.Models[i].Name
			}
			if id == "" {
				continue
			}
			key := strings.ToLower(id)
			if _, dup := seenAliases[key]; dup {
				return fmt.Errorf("minimax-api-key[%d].models[%d]: duplicate alias %q", providerIndex, i, id)
			}
			seenAliases[key] = struct{}{}
		}
		out = append(out, entry)
	}
	cfg.MinimaxKey = out
	return nil
}

func (cfg *Config) SanitizeMistralKeys() {
	if cfg == nil {
		return
	}
	out := make([]MistralKey, 0, len(cfg.MistralKey))
	for _, entry := range cfg.MistralKey {
		entry.APIKey = strings.TrimSpace(entry.APIKey)
		entry.BaseURL = strings.TrimSpace(entry.BaseURL)
		entry.ProxyURL = strings.TrimSpace(entry.ProxyURL)
		entry.Prefix = normalizeModelPrefix(entry.Prefix)
		entry.BillingClass = normalizeBillingClass(entry.BillingClass)
		entry.Wire = strings.ToLower(strings.TrimSpace(entry.Wire))
		entry.Headers = NormalizeHeaders(entry.Headers)
		entry.ExcludedModels = NormalizeExcludedModels(entry.ExcludedModels)
		if entry.APIKey != "" {
			out = append(out, entry)
		}
	}
	cfg.MistralKey = out
}
