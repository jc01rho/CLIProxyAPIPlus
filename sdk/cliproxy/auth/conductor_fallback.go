package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	sdkaccess "github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
)

// GetSelector returns the active credential selector.
func (m *Manager) GetSelector() Selector {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.selector
}

func (m *Manager) SetFallbackModels(models map[string]string) {
	if m == nil {
		return
	}
	if models == nil {
		models = map[string]string{}
	}
	m.fallbackModels.Store(models)
}

func (m *Manager) getFallbackModel(originalModel string) (string, bool) {
	if m == nil {
		return "", false
	}
	models, ok := m.fallbackModels.Load().(map[string]string)
	if !ok || models == nil {
		return "", false
	}
	fallback, exists := models[originalModel]
	return fallback, exists && fallback != ""
}

// fallbackDenyMarker reports whether a fallback-models mapping value explicitly
// disables fallback for the requested model. Configuring the mapping value to
// "none" (or "-") denies both post-error credential retry and the fallback
// chain for that model; the original upstream error is returned to the client
// unchanged.
func fallbackDenyMarker(fallback string) bool {
	trimmed := strings.TrimSpace(fallback)
	return trimmed == "none" || trimmed == "-"
}

// fallbackDeniedForModel reports whether the requested model has an explicit
// fallback-models deny marker configured.
func (m *Manager) fallbackDeniedForModel(originalModel string) bool {
	if m == nil {
		return false
	}
	models, ok := m.fallbackModels.Load().(map[string]string)
	if !ok || models == nil {
		return false
	}
	return fallbackDenyMarker(models[originalModel])
}

func (m *Manager) SetFallbackChain(chain []string, maxDepth int) {
	if m == nil {
		return
	}
	if chain == nil {
		chain = []string{}
	}
	if maxDepth <= 0 {
		maxDepth = 3
	}
	m.fallbackChain.Store(chain)
	m.fallbackMaxDepth.Store(int32(maxDepth))
}

func (m *Manager) getFallbackChain() []string {
	if m == nil {
		return nil
	}
	chain, ok := m.fallbackChain.Load().([]string)
	if !ok {
		return nil
	}
	return chain
}

// FallbackChain returns the current fallback chain for logging and diagnostics.
func (m *Manager) FallbackChain() []string {
	return m.getFallbackChain()
}

// FallbackModels returns the current fallback-model mapping for logging and diagnostics.
func (m *Manager) FallbackModels() map[string]string {
	if m == nil {
		return nil
	}
	models, _ := m.fallbackModels.Load().(map[string]string)
	return models
}

func (m *Manager) getFallbackMaxDepth() int {
	if m == nil {
		return 3
	}
	depth := m.fallbackMaxDepth.Load()
	if depth <= 0 {
		return 3
	}
	return int(depth)
}

// modelAccessPatternsFromContext recovers the authenticated API key's model
// whitelist from the request-scoped gin context. Route fallback runs deep inside
// the auth manager, long after the HTTP middleware that enforced the whitelist on
// the originally requested model, so the policy has to be re-read here.
func modelAccessPatternsFromContext(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	ginCtx, ok := ctx.Value("gin").(*gin.Context)
	if !ok || ginCtx == nil {
		return nil
	}
	return sdkaccess.ModelAccessPatterns(ginCtx)
}

// fallbackModelAllowed reports whether a fallback target may be served to the
// caller. A downstream API key restricted to a set of models must not reach an
// unlisted model just because the requested one failed.
func fallbackModelAllowed(patterns []string, fallbackModel string) bool {
	if len(patterns) == 0 {
		return true
	}
	if sdkaccess.ModelAllowed(fallbackModel, patterns) {
		return true
	}
	// Fallback entries may be registry aliases while the whitelist names the
	// upstream model (or the reverse), so both identities are checked.
	if resolved := resolveActualModelName(fallbackModel); resolved.isAlias && resolved.actual != "" {
		return sdkaccess.ModelAllowed(resolved.actual, patterns)
	}
	return false
}

// systemOneExecutionAlt is the executor Alt the /v1/systemone handler sets.
// System One requests carry a native decision payload that only System One
// models (TypeSafe jev and the jev-compatible clef) can serve.
const systemOneExecutionAlt = "systemone"

// isSystemOneModelName reports whether a model name belongs to a System One
// family (jev*, clef*), ignoring any provider path prefix such as
// "typesafe-ai/jev".
func isSystemOneModelName(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	if idx := strings.LastIndex(name, "/"); idx >= 0 {
		name = name[idx+1:]
	}
	return strings.HasPrefix(name, "jev") || strings.HasPrefix(name, "clef")
}

// isSystemOneModel reports whether a route model is a System One model,
// directly or through the upstream model its registry alias resolves to.
func isSystemOneModel(model string) bool {
	if isSystemOneModelName(model) {
		return true
	}
	actual := resolvePolicyModelActual(model)
	return actual != "" && isSystemOneModelName(actual)
}

// systemOneFallbackRequest reports whether a request must stay within System
// One models when falling back.
func systemOneFallbackRequest(model, alt string) bool {
	return alt == systemOneExecutionAlt || isSystemOneModel(model)
}

// resolveFallbackModels returns the fallback models to try after originalModel
// failed. System One and ordinary requests never cross: a System One request
// (jev/clef) only falls back to other System One models - configured entries
// first, then every other registered System One model - and an ordinary
// request never falls back to a System One model, which cannot serve it.
func (m *Manager) resolveFallbackModels(ctx context.Context, originalModel string, systemOne bool) []string {
	if util.IsAudioTranscriptionOnlyModel(originalModel) || m.fallbackDeniedForModel(originalModel) {
		return nil
	}
	candidates := make([]string, 0)
	seen := map[string]struct{}{originalModel: {}}
	patterns := modelAccessPatternsFromContext(ctx)
	appendCandidate := func(model string) {
		if fallbackDenyMarker(model) || util.IsAudioTranscriptionOnlyModel(model) {
			return
		}
		if _, duplicate := seen[model]; duplicate {
			return
		}
		seen[model] = struct{}{}
		if isSystemOneModel(model) != systemOne {
			logEntryWithRequestID(ctx).WithFields(log.Fields{
				"requested_model": strings.TrimSpace(originalModel),
				"fallback_model":  strings.TrimSpace(model),
			}).Debug("fallback candidate skipped: System One and other models do not fall back to each other")
			return
		}
		if !fallbackModelAllowed(patterns, model) {
			logEntryWithRequestID(ctx).WithFields(log.Fields{
				"requested_model": strings.TrimSpace(originalModel),
				"fallback_model":  strings.TrimSpace(model),
			}).Debug("fallback candidate skipped: model not allowed for this API key")
			return
		}
		candidates = append(candidates, model)
	}
	if fallback, ok := m.getFallbackModel(originalModel); ok {
		appendCandidate(fallback)
	}
	for _, chainModel := range m.getFallbackChain() {
		appendCandidate(chainModel)
	}
	if systemOne {
		for _, info := range registry.GetGlobalRegistry().GetAvailableModelInfos() {
			if info != nil && isSystemOneModel(info.ID) {
				appendCandidate(strings.TrimSpace(info.ID))
			}
		}
	}
	if maxDepth := m.getFallbackMaxDepth(); len(candidates) > maxDepth {
		candidates = candidates[:maxDepth]
	}
	return candidates
}

// ResolveProvidersForFallback returns the first fallback model with an available provider.
func (m *Manager) ResolveProvidersForFallback(ctx context.Context, originalModel string) ([]string, string) {
	if m == nil {
		return nil, ""
	}
	for _, fallbackModel := range m.resolveFallbackModels(ctx, originalModel, isSystemOneModel(originalModel)) {
		providers := m.ProvidersForRouteModel(fallbackModel)
		if len(providers) > 0 {
			return providers, fallbackModel
		}
		providers = m.ProvidersForOAuthAliasWithoutRegisteredModels(fallbackModel)
		if len(providers) > 0 {
			return providers, fallbackModel
		}
	}
	return nil, ""
}

func (m *Manager) fallbackSourceForModel(originalModel, fallbackModel string) string {
	if fallback, ok := m.getFallbackModel(originalModel); ok && fallback == fallbackModel {
		return "fallback-models"
	}
	return "fallback-chain"
}

func (m *Manager) ProvidersForRouteModel(routeModel string) []string {
	if m == nil {
		return nil
	}
	auths := m.List()
	providers := make([]string, 0, len(auths))
	seen := make(map[string]struct{}, len(auths))
	for _, auth := range auths {
		if auth == nil || auth.Disabled || auth.Status == StatusDisabled || !m.AuthSupportsRouteModel(auth, routeModel) {
			continue
		}
		providerKey := effectiveProviderKey(auth)
		if providerKey == "" {
			continue
		}
		if _, exists := seen[providerKey]; exists {
			continue
		}
		seen[providerKey] = struct{}{}
		providers = append(providers, providerKey)
	}
	return providers
}

func (m *Manager) AuthSupportsRouteModel(auth *Auth, routeModel string) bool {
	if m == nil || auth == nil {
		return false
	}
	return m.authSupportsRouteModel(registry.GetGlobalRegistry(), auth, routeModel)
}

func (m *Manager) ProvidersForOAuthAliasWithoutRegisteredModels(routeModel string) []string {
	if m == nil {
		return nil
	}
	routeModel = strings.TrimSpace(routeModel)
	if routeModel == "" {
		return nil
	}
	reg := registry.GetGlobalRegistry()
	providers := make([]string, 0)
	seen := make(map[string]struct{})
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, auth := range m.auths {
		if auth == nil || auth.Disabled || auth.Status == StatusDisabled {
			continue
		}
		providerKey := effectiveProviderKey(auth)
		if providerKey == "" {
			continue
		}
		kind, _ := auth.AccountInfo()
		if kind == "" && auth.Attributes != nil {
			kind = strings.TrimSpace(auth.Attributes["auth_kind"])
		}
		if strings.EqualFold(strings.TrimSpace(kind), "api_key") || strings.EqualFold(strings.TrimSpace(kind), "apikey") {
			continue
		}
		if strings.TrimSpace(modelAliasChannel(auth)) == "" {
			continue
		}
		if reg != nil && len(reg.GetModelsForClient(strings.TrimSpace(auth.ID))) > 0 {
			continue
		}
		resolved := strings.TrimSpace(m.resolveOAuthUpstreamModel(auth, routeModel))
		if resolved == "" || canonicalModelKey(resolved) == canonicalModelKey(routeModel) {
			continue
		}
		resolvedBaseModel := strings.TrimSpace(thinking.ParseSuffix(resolved).ModelName)
		resolvedProviders := inferProvidersForUnregisteredOAuthAlias(resolvedBaseModel)
		if len(resolvedProviders) == 0 && resolvedBaseModel != resolved {
			resolvedProviders = inferProvidersForUnregisteredOAuthAlias(resolved)
		}
		if len(resolvedProviders) > 0 {
			matched := false
			for _, resolvedProvider := range resolvedProviders {
				if strings.EqualFold(strings.TrimSpace(resolvedProvider), providerKey) {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		if _, exists := seen[providerKey]; exists {
			continue
		}
		seen[providerKey] = struct{}{}
		providers = append(providers, providerKey)
	}
	return providers
}

func inferProvidersForUnregisteredOAuthAlias(modelName string) []string {
	modelName = strings.TrimSpace(modelName)
	if modelName == "" {
		return nil
	}
	if info := registry.LookupModelInfo(modelName); info != nil {
		if providerType := strings.ToLower(strings.TrimSpace(info.Type)); providerType != "" {
			return []string{providerType}
		}
	}
	return util.GetProviderName(modelName)
}

type resolvedModelInfo struct {
	actual  string
	isAlias bool
}

// resolveActualModelName reports whether the supplied model name is an alias
// registered through the global model registry, and if so returns the upstream
// model that the alias resolves to. The (actual, isAlias=false) result means
// the supplied name is a real upstream model rather than an alias, while the
// empty (actual, isAlias=false) result means the model is unknown.
func resolveActualModelName(modelName string) resolvedModelInfo {
	trimmed := strings.TrimSpace(modelName)
	if trimmed == "" {
		return resolvedModelInfo{}
	}
	info := registry.LookupModelInfo(trimmed)
	if info == nil {
		return resolvedModelInfo{}
	}
	if alias := strings.TrimSpace(info.Alias); alias != "" && !strings.EqualFold(alias, trimmed) {
		target := strings.TrimSpace(info.ExecutionTarget)
		if target == "" {
			target = strings.TrimSpace(info.ID)
		}
		if target == "" {
			target = alias
		}
		return resolvedModelInfo{actual: target, isAlias: true}
	}
	return resolvedModelInfo{actual: trimmed, isAlias: false}
}

func routeFallbackErrorSummary(err error) string {
	var nested *errorWithCause
	if errors.As(err, &nested) && nested.base != nil && nested.cause != nil {
		// A delimiter keeps credential masking in the base error from consuming
		// the separately sanitized upstream cause appended by WithCause.
		return SanitizeUpstreamErrorSummary(routeFallbackErrorSummary(nested.base) + "; last upstream error: " + routeFallbackErrorSummary(nested.cause))
	}
	raw := strings.TrimSpace(err.Error())
	payload := raw
	if start := strings.Index(raw, "{"); start >= 0 {
		payload = raw[start:]
	}
	for _, prefix := range []string{": [", ": <"} {
		if start := strings.Index(raw, prefix); start >= 0 {
			payload = raw[start+2:]
			break
		}
	}
	if strings.HasPrefix(payload, "{") || strings.HasPrefix(payload, "[") || strings.HasPrefix(payload, "<") {
		// The existing extractor falls back to raw text for unknown payloads.
		// Only scalar diagnostic fields may enter ordinary fallback logs.
		if !gjson.Valid(payload) {
			return SanitizeUpstreamErrorSummary(logging.SafeErrorDiagnostic(err))
		}
		parsed := gjson.Parse(payload)
		hasSummary := false
		for _, path := range []string{"error.code", "error.type", "error.message", "code", "type", "message", "error"} {
			value := parsed.Get(path)
			if path == "error" && value.IsObject() {
				continue
			}
			if value.IsObject() || value.IsArray() {
				return SanitizeUpstreamErrorSummary(logging.SafeErrorDiagnostic(err))
			}
			hasSummary = hasSummary || (value.Type == gjson.String && strings.TrimSpace(value.String()) != "")
		}
		if !hasSummary {
			return SanitizeUpstreamErrorSummary(logging.SafeErrorDiagnostic(err))
		}
		raw = payload
	}
	return ExtractUpstreamErrorSummary(raw)
}

type timeGateExclusionError interface {
	TimeGateExcluded() bool
}

func errorHasTimeGateExclusion(err error) bool {
	var marker timeGateExclusionError
	return errors.As(err, &marker) && marker.TimeGateExcluded()
}

func routeModelFallbackLogFields(originalModel, triggerModel, fallbackModel, source string, triggerErr error) log.Fields {
	fields := log.Fields{
		"requested_model":         strings.TrimSpace(originalModel),
		"fallback_trigger_model":  strings.TrimSpace(triggerModel),
		"selected_fallback_model": strings.TrimSpace(fallbackModel),
		"fallback_source":         strings.TrimSpace(source),
	}
	if status := statusCodeFromError(triggerErr); status > 0 {
		fields["fallback_trigger_status"] = status
	}
	if triggerErr != nil {
		fields["fallback_trigger_error"] = routeFallbackErrorSummary(triggerErr)
	}
	if errorHasTimeGateExclusion(triggerErr) {
		fields["time_gate_excluded"] = "true"
	}
	return fields
}

func logRouteModelFallbackResult(ctx context.Context, originalModel, triggerModel, fallbackModel, source string, triggerErr, resultErr error, startedAt time.Time) {
	fields := routeModelFallbackLogFields(originalModel, triggerModel, fallbackModel, source, triggerErr)
	if !startedAt.IsZero() {
		fields["elapsed_ms"] = time.Since(startedAt).Milliseconds()
	}
	provider, authID, authLabel := GetProviderAuthFromContext(ctx)
	if provider = strings.TrimSpace(provider); provider != "" {
		fields["selected_provider"] = provider
	}
	if authID = strings.TrimSpace(authID); authID != "" {
		fields["selected_auth_id"] = authID
	}
	if authLabel = strings.TrimSpace(authLabel); authLabel != "" {
		fields["selected_auth_label"] = authLabel
	}
	if resultErr != nil {
		fields["outcome"] = "error"
		if status := statusCodeFromError(resultErr); status > 0 {
			fields["fallback_result_status"] = status
		}
		fields["fallback_result_error"] = routeFallbackErrorSummary(resultErr)
		logEntryWithRequestID(ctx).WithFields(fields).Debug("fallback model finished")
		return
	}
	fields["outcome"] = "success"
	logEntryWithRequestID(ctx).WithFields(fields).Info("fallback model finished")
}

func (m *Manager) executeWithRouteFallback(
	ctx context.Context,
	providers []string,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	execOnce func(context.Context, []string, cliproxyexecutor.Request, cliproxyexecutor.Options, int, int, int) (cliproxyexecutor.Response, error),
) (cliproxyexecutor.Response, error) {
	defaultRequestRetry, maxRetryCredentials, maxWait := m.retrySettings()
	originalModel := req.Model
	attempted := map[string]struct{}{originalModel: {}}
	fallbackAllowed := m.fallbackRetryAllowedForModel(originalModel) && !m.fallbackDeniedForModel(originalModel)
	// The requested model's allowlist state gates the retry loop itself (via
	// fallbackAllowed passed into executeWithRetry below), not
	// maxRetryCredentials: request-level retry rounds are controlled by
	// defaultRequestRetry independently of the per-round credential limit, so
	// zeroing maxRetryCredentials alone cannot stop a denied model from
	// retrying when request-retry is configured. The initial attempt always
	// runs with the real configured maxRetryCredentials.
	resp, lastErr := m.executeWithRetry(ctx, providers, req, opts, maxRetryCredentials, defaultRequestRetry, maxWait, fallbackAllowed, execOnce)
	if lastErr == nil {
		return resp, nil
	}
	var claudeGuardRejection error
	if isClaudeGuardError(lastErr) {
		lastErr = wrapRequestStopError(finalizeClaudeGuardError(lastErr))
		if fallbackAllowed && m.claudeGuardFallbackEligible(req, opts) {
			claudeGuardRejection = lastErr
			opts = claudeGuardFallbackOptions(opts)
			logEntryWithRequestID(ctx).WithField("requested_model", originalModel).Info("claude guard limit exceeded; serving this request through the fallback chain")
		}
	}
	if !fallbackAllowed {
		return cliproxyexecutor.Response{}, lastErr
	}
	if claudeGuardRejection == nil && (!m.shouldAllowRouteModelFallback(lastErr) || retryContinuityTerminated(ctx)) {
		return cliproxyexecutor.Response{}, lastErr
	}
	triggerModel := originalModel
	for _, fallbackModel := range m.resolveFallbackModels(ctx, originalModel, systemOneFallbackRequest(originalModel, opts.Alt)) {
		if _, duplicate := attempted[fallbackModel]; duplicate {
			continue
		}
		attempted[fallbackModel] = struct{}{}
		source := m.fallbackSourceForModel(originalModel, fallbackModel)
		startedAt := time.Now()
		fallbackReq := req
		fallbackReq.Model = fallbackModel
		ctx = SetFallbackInfoInContext(ctx, originalModel, fallbackModel)
		fallbackProviders := m.ProvidersForRouteModel(fallbackModel)
		if len(fallbackProviders) == 0 {
			fallbackProviders = m.ProvidersForOAuthAliasWithoutRegisteredModels(fallbackModel)
		}
		if len(fallbackProviders) == 0 {
			fallbackProviders = providers
		}
		logEntryWithRequestID(ctx).WithFields(routeModelFallbackLogFields(originalModel, triggerModel, fallbackModel, source, lastErr)).
			WithField("outcome", "attempt").Debug("fallback chain activated")
		resp, errFallback := m.executeWithRetry(ctx, fallbackProviders, fallbackReq, opts, maxRetryCredentials, defaultRequestRetry, maxWait, true, execOnce)
		if errFallback == nil {
			logRouteModelFallbackResult(ctx, originalModel, triggerModel, fallbackModel, source, lastErr, nil, startedAt)
			return resp, nil
		}
		logRouteModelFallbackResult(ctx, originalModel, triggerModel, fallbackModel, source, lastErr, errFallback, startedAt)
		lastErr = errFallback
		triggerModel = fallbackModel
		if !m.shouldAllowRouteModelFallback(lastErr) || retryContinuityTerminated(ctx) {
			break
		}
	}
	if claudeGuardRejection != nil && ctx.Err() == nil {
		// No fallback served the request: the client gets the guard's 429 and Retry-After.
		return cliproxyexecutor.Response{}, claudeGuardRejection
	}
	return cliproxyexecutor.Response{}, lastErr
}

func (m *Manager) executeStreamWithRouteFallback(
	ctx context.Context,
	providers []string,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	execOnce func(context.Context, []string, cliproxyexecutor.Request, cliproxyexecutor.Options, int, *int, int, int) (*cliproxyexecutor.StreamResult, error),
) (*cliproxyexecutor.StreamResult, error) {
	defaultRequestRetry, maxRetryCredentials, maxWait := m.retrySettings()
	originalModel := req.Model
	attempted := map[string]struct{}{originalModel: {}}
	fallbackAllowed := m.fallbackRetryAllowedForModel(originalModel) && !m.fallbackDeniedForModel(originalModel)
	// See the equivalent comment in executeWithRouteFallback: the allowlist
	// state gates the retry loop itself (fallbackAllowed passed into
	// executeStreamWithRetry below), not maxRetryCredentials, since request-
	// level retry rounds run independently of the per-round credential limit.
	result, lastErr := m.executeStreamWithRetry(ctx, providers, req, opts, maxRetryCredentials, defaultRequestRetry, maxWait, fallbackAllowed, execOnce)
	if lastErr == nil {
		return result, nil
	}
	var claudeGuardRejection error
	if isClaudeGuardError(lastErr) {
		lastErr = wrapRequestStopError(finalizeClaudeGuardError(lastErr))
		if fallbackAllowed && m.claudeGuardFallbackEligible(req, opts) {
			claudeGuardRejection = lastErr
			opts = claudeGuardFallbackOptions(opts)
			logEntryWithRequestID(ctx).WithField("requested_model", originalModel).Info("claude guard limit exceeded; serving this request through the fallback chain")
		}
	}
	if !fallbackAllowed {
		return nil, lastErr
	}
	if claudeGuardRejection == nil && (!m.shouldAllowRouteModelFallback(lastErr) || retryContinuityTerminated(ctx)) {
		return nil, lastErr
	}
	triggerModel := originalModel
	for _, fallbackModel := range m.resolveFallbackModels(ctx, originalModel, systemOneFallbackRequest(originalModel, opts.Alt)) {
		if _, duplicate := attempted[fallbackModel]; duplicate {
			continue
		}
		attempted[fallbackModel] = struct{}{}
		source := m.fallbackSourceForModel(originalModel, fallbackModel)
		startedAt := time.Now()
		fallbackReq := req
		fallbackReq.Model = fallbackModel
		ctx = SetFallbackInfoInContext(ctx, originalModel, fallbackModel)
		fallbackProviders := m.ProvidersForRouteModel(fallbackModel)
		if len(fallbackProviders) == 0 {
			fallbackProviders = m.ProvidersForOAuthAliasWithoutRegisteredModels(fallbackModel)
		}
		if len(fallbackProviders) == 0 {
			fallbackProviders = providers
		}
		logEntryWithRequestID(ctx).WithFields(routeModelFallbackLogFields(originalModel, triggerModel, fallbackModel, source, lastErr)).
			WithField("outcome", "attempt").Debug("fallback chain activated")
		result, errFallback := m.executeStreamWithRetry(ctx, fallbackProviders, fallbackReq, opts, maxRetryCredentials, defaultRequestRetry, maxWait, true, execOnce)
		if errFallback == nil {
			logRouteModelFallbackResult(ctx, originalModel, triggerModel, fallbackModel, source, lastErr, nil, startedAt)
			return result, nil
		}
		logRouteModelFallbackResult(ctx, originalModel, triggerModel, fallbackModel, source, lastErr, errFallback, startedAt)
		lastErr = errFallback
		triggerModel = fallbackModel
		if !m.shouldAllowRouteModelFallback(lastErr) || retryContinuityTerminated(ctx) {
			break
		}
	}
	if claudeGuardRejection != nil && ctx.Err() == nil {
		// No fallback served the request: the client gets the guard's 429 and Retry-After.
		return nil, claudeGuardRejection
	}
	return nil, lastErr
}

func (m *Manager) shouldAllowRouteModelFallback(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if isClaudeGuardError(err) {
		return false
	}
	switch statusCodeFromError(err) {
	case http.StatusBadRequest:
		return true
	case http.StatusUnprocessableEntity:
		// Local: 422 activates route/model fallback and cools the failing auth
		// instead of stopping as a request-shape fault.
		return true
	case http.StatusNotFound:
		return isModelSupportErrorMessage(err.Error())
	default:
		return true
	}
}

func (m *Manager) executeWithRetry(
	ctx context.Context,
	providers []string,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	maxRetryCredentials int,
	defaultRequestRetry int,
	maxWait time.Duration,
	fallbackAllowed bool,
	execOnce func(context.Context, []string, cliproxyexecutor.Request, cliproxyexecutor.Options, int, int, int) (cliproxyexecutor.Response, error),
) (cliproxyexecutor.Response, error) {
	var lastErr error
	var preferredUpstreamErr error
	var selectionCooldownDeadline time.Time
	attemptedAuths := make(map[string]struct{})
	retryModel := authSelectionModelFromOptions(opts, req.Model)
	opts = withCloudflareBlockedAuthTracker(opts)
	continuity := retryContinuitySessionFromContext(ctx)
	outcome := retryLoopOutcomeFromContext(ctx)
	outcome.terminalRoundRejectedByScheduler = false
	roundCtx := withoutStrictRoundExecutions(ctx)
	strictBudgetActive := m.StrictMaxRetryCredentials() && !m.HomeEnabled() && maxRetryCredentials > 0
	remainingBudget := maxRetryCredentials
	for attempt := 0; ; attempt++ {
		if m.continuityDeadlineExceeded(continuity) {
			continuity.budgetExhausted = true
			continuity.terminated = true
			break
		}
		roundAttempted := make(map[string]struct{})
		roundOpts := withAttemptedAuthTracker(opts, roundAttempted)
		attemptCtx := roundCtx
		roundMaxCredentials := maxRetryCredentials
		var roundExecCount *atomic.Int32
		if strictBudgetActive {
			if remainingBudget <= 0 {
				break
			}
			roundMaxCredentials = remainingBudget
			attemptCtx, roundExecCount = withStrictRoundExecutions(roundCtx)
		}
		resp, errExec := execOnce(attemptCtx, providers, req, roundOpts, roundMaxCredentials, attempt, defaultRequestRetry)
		if strictBudgetActive && roundExecCount != nil {
			remainingBudget -= int(roundExecCount.Load())
		}
		for authID := range roundAttempted {
			attemptedAuths[authID] = struct{}{}
		}
		if continuity != nil && (errExec == nil || len(roundAttempted) > 0) {
			continuity.priorAttemptSeen = true
		}
		if errExec == nil {
			return resp, nil
		}
		if isTerminalRequestStopError(errExec) {
			// Upstream keeps a later-round Antigravity replay stop from masking the
			// upstream failure an earlier round already produced (#8745). Upstream
			// applies this inside Execute/ExecuteCount; this fork's retry loop lives
			// here, so the same preference is applied at this boundary.
			if isAntigravityCredentialReplayError(errExec) && (lastErr != nil || preferredUpstreamErr != nil) {
				return cliproxyexecutor.Response{}, unwrapExecutionBoundaryError(preferredExecutionAttemptError(lastErr, preferredUpstreamErr))
			}
			return cliproxyexecutor.Response{}, errExec
		}
		if isCredentialTerminatedError(errExec) {
			if preferredUpstreamErr == nil {
				return cliproxyexecutor.Response{}, unwrapExecutionBoundaryError(errExec)
			}
			break
		}
		upstreamAttempted := hasUpstreamExecutionAttempt(errExec)
		if continuity != nil && !continuity.priorAttemptSeen && lastErr == nil && preferredUpstreamErr == nil && !upstreamAttempted && isPreAdmissionContinuityError(errExec) {
			outcome, errContinuity := m.runCodexContinuityGate(ctx, continuity, "pre_admission", providers, retryModel, opts, attempt, false, defaultRequestRetry)
			if errContinuity != nil {
				return cliproxyexecutor.Response{}, errContinuity
			}
			if outcome == continuityOutcomeReady {
				if continuity.waitedLastGate {
					continuity.immediateReadyRetries = 0
					attempt--
					continue
				}
				continuity.immediateReadyRetries++
				if continuity.immediateReadyRetries <= 1 {
					attempt--
					continue
				}
			}
		}
		observeSelectionCooldownDeadline(&selectionCooldownDeadline, errExec, time.Now())
		if isSchedulerRejectError(errExec) {
			if lastErr == nil && preferredUpstreamErr == nil {
				return cliproxyexecutor.Response{}, errExec
			}
			outcome.terminalRoundRejectedByScheduler = true
			break
		}
		outcome.terminalRoundRejectedByScheduler = hasRoundEndedBySchedulerReject(errExec)
		if continuity != nil {
			continuity.priorAttemptSeen = true
		}
		if upstreamAttempted {
			preferredUpstreamErr = errExec
		}
		lastErr = keepPreferredCandidateError(lastErr, errExec)
		if !fallbackAllowed {
			// The requested model is not on the fallback allowlist: the initial
			// attempt above already ran, but no post-error retry round may
			// follow it, regardless of request-retry or credential-retry
			// configuration.
			break
		}
		if strictBudgetActive && remainingBudget <= 0 {
			break
		}
		if continuity != nil && upstreamAttempted && m.isCodexAttemptFailure(errExec, roundAttempted) {
			if _, okContinuity := m.canRunCodexContinuity(ctx, providers); okContinuity && isPositiveQuotaRejectionError(errExec) {
				eligibility := authSelectionEligibilityForRequest(ctx, opts)
				pinnedAuthID := pinnedAuthIDFromMetadata(opts.Metadata)
				if !m.retryAllowedForRequest(ctx, attempt, providers, retryModel, eligibility, pinnedAuthID, defaultRequestRetry, opts.Headers) {
					continuity.terminated = true
					break
				}
				outcome, errContinuity := m.runCodexContinuityGate(ctx, continuity, "pre_output_429", providers, retryModel, opts, attempt+1, true, defaultRequestRetry)
				if errContinuity != nil {
					return cliproxyexecutor.Response{}, errContinuity
				}
				if outcome == continuityOutcomeReady {
					continuity.immediateReadyRetries = 0
					continue
				}
				break
			}
		}
		if continuity != nil && (continuity.terminated || continuity.budgetExhausted) {
			break
		}
		wait, shouldRetry := m.shouldRetryAfterErrorWithAttempted(ctx, opts, errExec, attempt, providers, retryModel, maxWait, -1, defaultRequestRetry, roundAttempted)
		if !shouldRetry {
			break
		}
		exceeded, errWait := m.waitForContinuityBoundedCooldown(ctx, continuity, wait, maxWait)
		if errWait != nil {
			return cliproxyexecutor.Response{}, errWait
		}
		if exceeded {
			break
		}
	}
	if lastErr == nil {
		if continuity != nil && continuity.terminated {
			return cliproxyexecutor.Response{}, continuityTerminatedRetryError(continuity)
		}
		return cliproxyexecutor.Response{}, nil
	}
	if preferredUpstreamErr != nil {
		lastErr = preferredExecutionAttemptError(lastErr, preferredUpstreamErr)
	}
	lastErr = m.annotatePoolCooldownTerminalErrorWithAttempted(ctx, providers, retryModel, opts, lastErr, selectionCooldownDeadline, attemptedAuths)
	return cliproxyexecutor.Response{}, lastErr
}

func (m *Manager) executeStreamWithRetry(
	ctx context.Context,
	providers []string,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	maxRetryCredentials int,
	defaultRequestRetry int,
	maxWait time.Duration,
	fallbackAllowed bool,
	execOnce func(context.Context, []string, cliproxyexecutor.Request, cliproxyexecutor.Options, int, *int, int, int) (*cliproxyexecutor.StreamResult, error),
) (*cliproxyexecutor.StreamResult, error) {
	var lastErr error
	var preferredUpstreamErr error
	var selectionCooldownDeadline time.Time
	homeRetryLimit := -1
	attemptedAuths := make(map[string]struct{})
	retryModel := authSelectionModelFromOptions(opts, req.Model)
	opts = withCloudflareBlockedAuthTracker(opts)
	continuity := retryContinuitySessionFromContext(ctx)
	outcome := retryLoopOutcomeFromContext(ctx)
	outcome.terminalRoundRejectedByScheduler = false
	shareStreamAttempts := false
	if continuity != nil {
		_, shareStreamAttempts = m.canRunCodexContinuity(ctx, providers)
	}
	attempt := 0
	if shareStreamAttempts {
		attempt = continuity.codexAttemptsUsed
	}
	retryRoundPending := false
	retryRoundWaited := false
	roundCtx := withoutStrictRoundExecutions(ctx)
	strictBudgetActive := m.StrictMaxRetryCredentials() && !m.HomeEnabled() && maxRetryCredentials > 0
	remainingBudget := maxRetryCredentials
	for {
		if m.continuityDeadlineExceeded(continuity) {
			continuity.budgetExhausted = true
			continuity.terminated = true
			break
		}
		roundAttempted := make(map[string]struct{})
		roundOpts := withAttemptedAuthTracker(opts, roundAttempted)
		if continuity != nil {
			continuity.setLastStreamContext(providers, req.Model, opts)
			continuity.setLastStreamProvider("")
		}
		attemptCtx := roundCtx
		roundMaxCredentials := maxRetryCredentials
		var roundExecCount *atomic.Int32
		if strictBudgetActive {
			if remainingBudget <= 0 {
				break
			}
			roundMaxCredentials = remainingBudget
			attemptCtx, roundExecCount = withStrictRoundExecutions(roundCtx)
		}
		result, errStream := execOnce(attemptCtx, providers, req, roundOpts, roundMaxCredentials, &homeRetryLimit, attempt, defaultRequestRetry)
		if strictBudgetActive && roundExecCount != nil {
			remainingBudget -= int(roundExecCount.Load())
		}
		for authID := range roundAttempted {
			attemptedAuths[authID] = struct{}{}
		}
		if continuity != nil && (errStream == nil || len(roundAttempted) > 0) {
			continuity.priorAttemptSeen = true
		}
		if errStream == nil {
			return result, nil
		}
		if isTerminalRequestStopError(errStream) {
			// See executeWithRetry: a later-round Antigravity replay stop must not
			// mask the earlier round's upstream failure (#8745).
			if isAntigravityCredentialReplayError(errStream) && (lastErr != nil || preferredUpstreamErr != nil) {
				preferredErr := unwrapExecutionBoundaryError(preferredExecutionAttemptError(lastErr, preferredUpstreamErr))
				var bootstrapErr *streamBootstrapError
				if errors.As(preferredErr, &bootstrapErr) && bootstrapErr != nil {
					return streamErrorResult(bootstrapErr.Headers(), preferredErr), nil
				}
				return nil, preferredErr
			}
			// Return the stop still marked so route fallback and ExecuteStream see
			// it; ExecuteStream converts it with unwrapStoppedStreamError.
			return nil, errStream
		}
		if !m.HomeEnabled() {
			observeSelectionCooldownDeadline(&selectionCooldownDeadline, errStream, time.Now())
		}
		upstreamAttempted := hasUpstreamExecutionAttempt(errStream)
		if upstreamAttempted {
			if isDirectStreamTerminalError(errStream) {
				preferredUpstreamErr = errStream
			} else {
				syncPreferredUpstreamError(&preferredUpstreamErr, errStream)
			}
		}
		if !fallbackAllowed {
			// The requested model is not on the fallback allowlist: the initial
			// attempt above already ran, but no post-error retry round may
			// follow it, regardless of home-retry, request-retry, or
			// credential-retry configuration.
			if isRequestTerminatedError(errStream) || isRequestStopError(errStream) {
				return nil, errStream
			}
			return nil, errStream
		}
		if m.HomeEnabled() && retryRoundPending {
			if wait, okWait := pendingHomeRetryRoundDelay(errStream, maxWait, &homeRetryLimit, pinnedAuthIDFromMetadata(opts.Metadata) == ""); okWait && m.homeRetryAllowed(attempt-1, homeRetryLimit) {
				if retryRoundWaited {
					// Upstream #8745: a Home retry round that cannot reach the
					// committed Antigravity credential must surface the upstream
					// failure of the earlier round, not its own admission error.
					if priorErr := preferredExecutionAttemptError(lastErr, preferredUpstreamErr); priorErr != nil && (isHomeRetryRoundExhausted(errStream) || (!upstreamAttempted && committedAntigravityCredentialID(ctx) != "")) {
						errStream = preferredExecutionAttemptError(errStream, priorErr)
					}
					return nil, errStream
				}
				if errWait := waitForCooldown(ctx, wait, maxWait); errWait != nil {
					return nil, errWait
				}
				retryRoundWaited = true
				continue
			}
		}
		retryRoundPending = false
		retryRoundWaited = false
		if isCredentialTerminatedError(errStream) {
			if preferredUpstreamErr == nil {
				return nil, unwrapExecutionBoundaryError(errStream)
			}
			break
		}
		if continuity != nil && !continuity.priorAttemptSeen && lastErr == nil && preferredUpstreamErr == nil && !upstreamAttempted && isPreAdmissionContinuityError(errStream) {
			outcome, errContinuity := m.runCodexContinuityGate(ctx, continuity, "pre_admission", providers, retryModel, opts, attempt, false, defaultRequestRetry)
			if errContinuity != nil {
				return nil, errContinuity
			}
			if outcome == continuityOutcomeReady {
				if continuity.waitedLastGate {
					continuity.immediateReadyRetries = 0
					continue
				}
				continuity.immediateReadyRetries++
				if continuity.immediateReadyRetries <= 1 {
					continue
				}
			}
		}
		if isSchedulerRejectError(errStream) {
			if lastErr == nil && preferredUpstreamErr == nil {
				return nil, unwrapExecutionBoundaryError(errStream)
			}
			outcome.terminalRoundRejectedByScheduler = true
			break
		}
		if continuity != nil {
			continuity.priorAttemptSeen = true
		}
		outcome.terminalRoundRejectedByScheduler = hasRoundEndedBySchedulerReject(errStream)
		// Upstream #8745: once a Home round is pinned to the committed Antigravity
		// credential, an admission-only failure must not displace the upstream error
		// an earlier round already recorded.
		if !(m.HomeEnabled() && lastErr != nil && !upstreamAttempted && committedAntigravityCredentialID(ctx) != "" && !errors.Is(errStream, context.Canceled) && !errors.Is(errStream, context.DeadlineExceeded)) {
			lastErr = keepPreferredCandidateError(lastErr, errStream)
		}
		if strictBudgetActive && remainingBudget <= 0 {
			break
		}
		if continuity != nil && upstreamAttempted && m.isCodexAttemptFailure(errStream, roundAttempted) {
			if _, okContinuity := m.canRunCodexContinuity(ctx, providers); okContinuity && isPositiveQuotaRejectionError(errStream) {
				eligibility := authSelectionEligibilityForRequest(ctx, opts)
				pinnedAuthID := pinnedAuthIDFromMetadata(opts.Metadata)
				var retryAllowed bool
				if m.HomeEnabled() {
					retryAllowed = m.homeRetryAllowed(attempt, homeRetryLimit)
				} else {
					retryAllowed = m.retryAllowedForRequest(ctx, attempt, providers, retryModel, eligibility, pinnedAuthID, defaultRequestRetry, opts.Headers)
				}
				if !retryAllowed {
					continuity.terminated = true
					break
				}
				outcome, errContinuity := m.runCodexContinuityGate(ctx, continuity, "pre_output_429", providers, retryModel, opts, attempt+1, true, defaultRequestRetry)
				if errContinuity != nil {
					return nil, errContinuity
				}
				if outcome == continuityOutcomeReady {
					continuity.immediateReadyRetries = 0
					attempt++
					continuity.codexAttemptsUsed++
					continue
				}
				break
			}
		}
		if continuity != nil && (continuity.terminated || continuity.budgetExhausted) {
			break
		}
		wait, shouldRetry := m.shouldRetryAfterErrorWithAttempted(ctx, opts, errStream, attempt, providers, retryModel, maxWait, homeRetryLimit, defaultRequestRetry, roundAttempted)
		if !shouldRetry {
			break
		}
		exceeded, errWait := m.waitForContinuityBoundedCooldown(ctx, continuity, wait, maxWait)
		if errWait != nil {
			return nil, errWait
		}
		if exceeded {
			break
		}
		attempt++
		if shareStreamAttempts && m.isCodexAttemptFailure(errStream, roundAttempted) {
			continuity.codexAttemptsUsed++
		}
		retryRoundPending = m.HomeEnabled()
		retryRoundWaited = false
	}
	if lastErr == nil {
		if continuity != nil && continuity.terminated {
			return nil, continuityTerminatedRetryError(continuity)
		}
		return nil, nil
	}
	// Home retry-round exhaustion swaps the pre-upstream terminal failure for
	// the earlier upstream error as the visible cause (upstream
	// preferredUpstreamErr semantics preserved through the route-fallback
	// wrapper).
	if preferredUpstreamErr != nil && !isDirectStreamTerminalError(lastErr) && (!m.HomeEnabled() || isHomeRetryRoundExhausted(lastErr) || (!hasUpstreamExecutionAttempt(lastErr) && committedAntigravityCredentialID(ctx) != "")) {
		lastErr = preferredExecutionAttemptError(lastErr, preferredUpstreamErr)
	}
	if !m.HomeEnabled() {
		lastErr = m.annotatePoolCooldownTerminalErrorWithAttempted(ctx, providers, retryModel, opts, lastErr, selectionCooldownDeadline, attemptedAuths)
	}
	return nil, lastErr
}

// withoutPoolCooldownAnnotation returns the failure underneath the pool
// cooldown annotation. Upstream decides the Antigravity credits fallback before
// it annotates the terminal error; this fork annotates inside the route-fallback
// retry loop, so the credits decision must look past that annotation (its
// Retry-After would otherwise read as a short rate-limit hint).
func withoutPoolCooldownAnnotation(err error) error {
	var annotated *poolCooldownTerminalError
	if errors.As(err, &annotated) && annotated != nil && annotated.cause != nil {
		return annotated.cause
	}
	return err
}

type retryContinuitySessionKey struct{}

type retryLoopOutcomeKey struct{}

// retryLoopOutcome reports how the last retry loop ended to the caller that owns
// the post-loop Antigravity credits decision. Upstream keeps the loop inline in
// Execute/ExecuteStream and reads terminalRoundRejectedByScheduler directly; this
// fork's loop lives in executeWithRetry/executeStreamWithRetry behind the route
// fallback, so the final round's verdict travels back through this holder.
type retryLoopOutcome struct {
	terminalRoundRejectedByScheduler bool
}

func withRetryLoopOutcome(ctx context.Context) (context.Context, *retryLoopOutcome) {
	if ctx == nil {
		ctx = context.Background()
	}
	outcome := &retryLoopOutcome{}
	return context.WithValue(ctx, retryLoopOutcomeKey{}, outcome), outcome
}

// retryLoopOutcomeFromContext returns the caller's outcome holder, or a throwaway
// one when the caller does not read the outcome (ExecuteCount has no credits path).
func retryLoopOutcomeFromContext(ctx context.Context) *retryLoopOutcome {
	if ctx != nil {
		if outcome, ok := ctx.Value(retryLoopOutcomeKey{}).(*retryLoopOutcome); ok && outcome != nil {
			return outcome
		}
	}
	return &retryLoopOutcome{}
}

// withRetryContinuitySession hands the request continuity session to the
// route-fallback retry loops without binding it as the request-scoped session
// that other execution paths read from the context.
func withRetryContinuitySession(ctx context.Context, session *continuitySession) context.Context {
	if session == nil {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, retryContinuitySessionKey{}, session)
}

func retryContinuitySessionFromContext(ctx context.Context) *continuitySession {
	if ctx == nil {
		return nil
	}
	session, _ := ctx.Value(retryContinuitySessionKey{}).(*continuitySession)
	return session
}

// retryContinuityTerminated reports whether the continuity budget ended the
// request, so no fallback model may start another attempt.
func retryContinuityTerminated(ctx context.Context) bool {
	session := retryContinuitySessionFromContext(ctx)
	return session != nil && session.terminated
}

func continuityTerminatedRetryError(session *continuitySession) error {
	termErr := session.terminalErr
	if termErr == nil {
		termErr = &Error{Code: "continuity_terminated", Message: "continuity terminated"}
	}
	return markContinuityTerminatedError(termErr)
}

type strictRoundExecutionsKey struct{}

func withStrictRoundExecutions(ctx context.Context) (context.Context, *atomic.Int32) {
	if ctx == nil {
		ctx = context.Background()
	}
	count := &atomic.Int32{}
	return context.WithValue(ctx, strictRoundExecutionsKey{}, count), count
}

func strictRoundBudgetActive(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	count, ok := ctx.Value(strictRoundExecutionsKey{}).(*atomic.Int32)
	return ok && count != nil
}

func withoutStrictRoundExecutions(ctx context.Context) context.Context {
	if !strictRoundBudgetActive(ctx) {
		return ctx
	}
	return context.WithValue(ctx, strictRoundExecutionsKey{}, (*atomic.Int32)(nil))
}

func recordStrictRoundExecution(ctx context.Context, executed map[string]struct{}, authID string) {
	if ctx == nil || executed == nil || authID == "" {
		return
	}
	count, ok := ctx.Value(strictRoundExecutionsKey{}).(*atomic.Int32)
	if !ok || count == nil {
		return
	}
	if _, exists := executed[authID]; exists {
		return
	}
	executed[authID] = struct{}{}
	count.Add(1)
}
