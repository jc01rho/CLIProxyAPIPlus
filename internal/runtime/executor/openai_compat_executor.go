package executor

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

const (
	openAICompatImageHandlerType            = "openai-image"
	openAICompatImagesGenerationsPath       = "/images/generations"
	openAICompatImagesEditsPath             = "/images/edits"
	openAICompatDefaultImageEndpoint        = openAICompatImagesGenerationsPath
	openAICompatMultipartMemory       int64 = 32 << 20
	// openAICompatSystemOneAlt selects TypeSafe SystemOne passthrough
	// execution: the native decision payload is forwarded to
	// POST <baseURL>/v1/systemone without chat translation.
	openAICompatSystemOneAlt      = "systemone"
	openAICompatSystemOneEndpoint = "/v1/systemone"
	openAICompatDefaultUserAgent  = "cli-proxy-openai-compat"
)

func ensureOpenAICompatUserAgent(r *http.Request, clientHeaders ...http.Header) {
	if r == nil {
		return
	}
	misc.EnsureHeader(r.Header, util.ResolveClientHeaders(r, clientHeaders...), "User-Agent", openAICompatDefaultUserAgent)
}

// OpenAICompatExecutor implements a stateless executor for OpenAI-compatible providers.
// It performs request/response translation and executes against the provider base URL
// using per-auth credentials (API key) and per-auth HTTP transport (proxy) from context.
type OpenAICompatExecutor struct {
	provider string
	cfg      *config.Config

	developerRoleCacheMu sync.Mutex
	developerRoleCache   *openAICompatDeveloperRoleCache
	now                  func() time.Time
}

// NewOpenAICompatExecutor creates an executor bound to a provider key (e.g., "openrouter").
func NewOpenAICompatExecutor(provider string, cfg *config.Config) *OpenAICompatExecutor {
	return &OpenAICompatExecutor{provider: provider, cfg: cfg}
}

// Identifier implements cliproxyauth.ProviderExecutor.
func (e *OpenAICompatExecutor) Identifier() string { return e.provider }

// UsesConfig reports whether the executor is bound to the provided config snapshot.
func (e *OpenAICompatExecutor) UsesConfig(cfg *config.Config) bool {
	return e != nil && e.cfg == cfg
}

// PrepareRequest injects OpenAI-compatible credentials into the outgoing HTTP request.
func (e *OpenAICompatExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	_, apiKey := e.resolveCredentials(auth)
	if strings.TrimSpace(apiKey) != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	ensureOpenAICompatUserAgent(req)
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(req, attrs)
	return nil
}

// HttpRequest injects OpenAI-compatible credentials into the request and executes it.
func (e *OpenAICompatExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("openai compat executor: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	httpReq := req.WithContext(ctx)
	if err := e.PrepareRequest(httpReq, auth); err != nil {
		return nil, err
	}
	httpClient := e.newHTTPClient(ctx, auth)
	return httpClient.Do(httpReq)
}

func (e *OpenAICompatExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	if opts.SourceFormat == sdktranslator.FormatOpenAIDecisions {
		return resp, statusErr{code: http.StatusNotFound, msg: "OpenAI-compatible providers do not support Decisions"}
	}
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	if endpointPath := openAICompatImageEndpointPath(opts); endpointPath != "" {
		return e.executeImages(ctx, auth, req, opts, endpointPath)
	}
	if opts.Alt == openAICompatSystemOneAlt {
		return e.executeSystemOne(ctx, auth, req, opts)
	}
	if opts.Alt == "" && e.useNativeResponses(auth, req, opts) {
		return e.executeNativeResponses(ctx, auth, req, opts)
	}
	baseURL, apiKey := e.resolveCredentials(auth)
	compat := e.resolveCompatConfig(auth, req)
	return e.executeWithCredentials(ctx, auth, req, opts, baseURL, apiKey, compat)
}

func (e *OpenAICompatExecutor) executeWithCredentials(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, baseURL, apiKey string, compat *config.OpenAICompatibility) (resp cliproxyexecutor.Response, err error) {
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	summaryState := openAICompatCompactionSummaryStateFromContext(ctx)
	if summaryState != nil {
		ctx = withoutOpenAICompatCompactionSummary(ctx)
	}
	if opts.SourceFormat == sdktranslator.FormatOpenAIResponse {
		if opts.Alt == "responses/compact" {
			if errExpand := helps.ExpandRecognizedResponsesCompactionCapsulesWithContext(ctx, &req, &opts, e.Identifier()); errExpand != nil {
				return resp, compactionExpandError(errExpand)
			}
		} else {
			if errExpand := helps.ExpandResponsesCompactionCapsulesWithContext(ctx, &req, &opts, e.Identifier()); errExpand != nil {
				return resp, compactionExpandError(errExpand)
			}
			if summaryState == nil && helps.HasResponsesCompactionTriggerRequest(req, opts) {
				return e.executeOpenAICompatResponsesCompaction(ctx, auth, req, opts, baseURL, apiKey, compat)
			}
		}
	}

	baseModel := thinking.ParseSuffix(req.Model).ModelName

	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	if baseURL == "" {
		err = statusErr{code: http.StatusUnauthorized, msg: "missing provider baseURL"}
		return
	}

	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to := sdktranslator.FromString("openai")
	endpoint := "/chat/completions"
	if opts.Alt == "responses/compact" {
		to = sdktranslator.FromString("openai-response")
		endpoint = "/responses/compact"
	}
	originalPayloadSource := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayloadSource = opts.OriginalRequest
	}
	originalPayload := originalPayloadSource
	isCompat := helps.APIKeyModelIsCompat(req)
	targetModel := resolveResponsesSignatureTargetModel(baseModel, req, opts)
	originalTranslated, translated, updatesChanged, err := helps.TranslateRequestPairWithAPIKeyModelCompatibilityAndUpdateIntent(ctx, opts.Headers, e.cfg, from, to, targetModel, originalPayload, req.Payload, opts.Stream, isCompat)
	if err != nil {
		return resp, err
	}
	originalTranslated = helps.SetStringIfDifferent(originalTranslated, "model", baseModel)
	doc := ojson.NewDoc(translated)
	helps.SetStringIfDifferentDoc(doc, "model", baseModel)

	if err = helps.ApplyRequestThinkingDocContext(ctx, doc, req, opts, from.String(), to.String(), e.Identifier(), updatesChanged); err != nil {
		return resp, err
	}

	requestedModel := helps.PayloadRequestedModel(opts, req.Model)
	requestPath := helps.PayloadRequestPath(opts)
	if helps.ShouldNormalizeOpenAIToolResultsForModel(compat, baseModel, requestedModel) {
		helps.NormalizeOpenAIToolResultsTextOnlyDoc(doc)
	}
	// Fork-only provider normalizers run on the Doc that is actually sent.
	helps.TransformDocBytes(doc, func(translated []byte) []byte {
		// Provider-specific request transformations
		// Resolve conflicts between "reasoning" object and "reasoning_effort" string
		translated = resolveReasoningEffortConflict(translated)
		translated = normalizeMistralReasoningEffort(baseModel, translated)
		if isMiMoModel(baseModel) {
			translated = applyMiMoReasoningBackfill(translated)
		}
		// Apply reasoning normalization for all providers when reasoning signals are present
		if !isMistralProvider(e.provider) {
			if normalized, _, errNorm := normalizeOpenAIToolCallReasoningContentWithOptions(translated, openAIReasoningNormalizationOptions{
				requireReasoningSignal: true,
			}); errNorm == nil {
				translated = normalized
			}
		}
		if isMistralProvider(e.provider) {
			translated = stripMistralUnsupportedFields(translated)
		}
		// Strip unsupported top-level fields for DeepSeek models
		if isDeepSeekModel(baseModel) {
			translated = stripDeepSeekUnsupportedFields(translated)
		}
		if needsToolCallIDNormalization(baseModel, compat) {
			if normalized, patched, errNorm := normalizeNVIDIAToolCallIDs(translated); patched > 0 && errNorm == nil {
				translated = normalized
			}
		}
		if isNVIDIACompatProvider(compat) {
			translated = applyNVIDIAMaxTokensReduction(translated)
		}
		if isSensenovaCompatProvider(compat) {
			translated = applySensenovaMaxTokensClamp(translated)
			translated = sanitizeSensenovaToolCalls(translated)
		}
		// Empty `tools[].function.name` is rejected with invalid_request_error by
		// every OpenAI-compatible API (e.g. Upstage Solar). Drop the offending
		// entries unconditionally so any openai-compat provider stays usable when
		// upstream clients send malformed tool catalogs.
		translated = sanitizeEmptyToolFunctionNames(translated)
		// Empty/null/missing message content is rejected with 400 invalid_value by
		// strict upstreams; repair it before orphan cleanup.
		translated = sanitizeEmptyMessageContent(translated)
		if looksLikeOpencodeZenBaseURL(baseURL) {
			translated = helps.StripOpenAIToolSchemaTopLevelCombinators(translated)
		}
		// Orphaned tool results (result whose tool_call_id has no matching
		// assistant tool_call) make strict upstreams such as MiniMax reject the
		// request with 400 error 2013. Drop them after all other sanitizers so
		// results orphaned by those sanitizers are covered too.
		translated = dropOrphanOpenAIToolResults(translated)
		translated = stripOpenAICompatProviderUnsupportedFields(e.provider, compat, translated)
		return translated
	})
	if opts.Alt != "responses/compact" {
		useMCT := helps.ShouldUseMaxCompletionTokensForModel(compat, baseModel, requestedModel)
		helps.NormalizeOpenAIMaxTokensDoc(doc, useMCT)
		if err = e.applyPromptCacheKeyWithCompatDoc(ctx, auth, compat, from, baseModel, req, opts, doc); err != nil {
			return resp, err
		}
	}
	if opts.Alt == "responses/compact" {
		_ = doc.Delete("stream")
		sanitizeOpenAIResponsesReasoningEncryptedContentWithCompatModelAndBaseURLDoc(ctx, "openai compat executor", doc, true, resolveResponsesSignatureTargetModel(baseModel, req, opts), baseURL)
	}
	// Ensure all tool-related id fields are JSON strings (some clients send
	// numeric or null ids which upstream providers reject).
	developerRoleKey := e.developerRoleCapabilityKey(auth, baseURL, baseModel, endpoint)
	var errSystemContent error
	helps.TransformDocBytes(doc, func(translated []byte) []byte {
		translated = normalizeToolResultIDsToString(translated)
		if endpoint == "/chat/completions" {
			translated = e.applyKnownDeveloperRoleFallback(developerRoleKey, translated)
			if compat != nil && compat.SystemContentAsString {
				normalized, errNormalize := helps.NormalizeOpenAISystemContentAsString(translated)
				if errNormalize != nil {
					errSystemContent = errNormalize
					return translated
				}
				translated = normalized
			}
		}
		return translated
	})
	if errSystemContent != nil {
		return resp, errSystemContent
	}

	url := strings.TrimSuffix(baseURL, "/") + endpoint
	// A stream-only upstream rejects buffered requests, so a non-streaming client
	// call is sent with stream:true and folded back into one completion body below.
	streamOnly := compat != nil && compat.StreamOnly && opts.Alt != "responses/compact" && endpoint == "/chat/completions"
	if streamOnly {
		helps.SetBoolIfDifferentDoc(doc, "stream", true)
	}
	helps.ApplyPayloadConfigWithRequestDoc(e.cfg, baseModel, to.String(), from.String(), "", doc, originalTranslated, requestedModel, requestPath, opts.Headers)
	translated = doc.Bytes()
	reporter.SetTranslatedReasoningEffort(translated, to.String())
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(translated))
	if err != nil {
		return resp, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	ensureOpenAICompatUserAgent(httpReq, opts.Headers)
	if streamOnly {
		httpReq.Header.Set("Accept", "text/event-stream")
	}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	// attrs intentionally win when header:x-opencode-* is configured —
	// explicit user config overrides the Zen fingerprint (project-wide
	// header: convention).
	applyOpencodeZenFingerprint(httpReq, e.provider, translated, opts.Headers, apiKey, openCodeAffinitySession(ctx, opts.Metadata, req.Metadata))
	util.ApplyCustomHeadersFromAttrs(httpReq, attrs, opts.Headers)
	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       url,
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Body:      translated,
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})

	httpClient := e.newHTTPClient(ctx, auth)
	httpClient = reporter.TrackHTTPClient(httpClient)
	httpResp, err := httpClient.Do(httpReq)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return resp, err
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("openai compat executor: close response body error: %v", errClose)
		}
	}()
	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
	body, errRead := io.ReadAll(httpResp.Body)
	if errRead != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errRead)
		return resp, errRead
	}
	helps.AppendAPIResponseChunk(ctx, e.cfg, body)

	retriedDeveloperRole := false
	if retryPayload, retry := e.developerRoleRetryPayload(developerRoleKey, translated, body, httpResp.StatusCode); retry {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("openai compat executor: close developer-role retry response body error: %v", errClose)
		}
		translated = retryPayload
		if compat != nil && compat.SystemContentAsString {
			translated, err = helps.NormalizeOpenAISystemContentAsString(translated)
			if err != nil {
				return resp, err
			}
		}
		retriedDeveloperRole = true
		retryReq := cloneOpenAICompatRequestWithBody(httpReq, translated)
		helps.LogWithRequestID(ctx).Warnf("openai compat provider %s rejected role developer; retrying with normalized leading instructions", strings.TrimPrefix(e.provider, "openai-compatible-"))
		helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
			URL: url, Method: http.MethodPost, Headers: retryReq.Header.Clone(), Body: translated,
			Provider: e.Identifier(), AuthID: authID, AuthLabel: authLabel, AuthType: authType, AuthValue: authValue,
		})
		httpResp, err = httpClient.Do(retryReq)
		if err != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, err)
			return resp, err
		}
		helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
		body, errRead = io.ReadAll(httpResp.Body)
		if errRead != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errRead)
			return resp, errRead
		}
		helps.AppendAPIResponseChunk(ctx, e.cfg, body)
	}

	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 || openAICompatHasStructuredError(body) || (retriedDeveloperRole && !openAICompatUsableSuccessBody(endpoint, body)) {
		helps.LogWithRequestID(ctx).Debugf("request error, error status: %d, error message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), body))
		code := httpResp.StatusCode
		if httpResp.StatusCode >= 200 && httpResp.StatusCode < 300 && (openAICompatHasStructuredError(body) || (retriedDeveloperRole && !openAICompatUsableSuccessBody(endpoint, body))) {
			code = http.StatusBadGateway // 502
		}
		err = statusErr{code: code, msg: string(body)}
		return resp, err
	}
	if retriedDeveloperRole {
		e.rememberDeveloperRoleFallback(developerRoleKey)
	}
	if streamOnly {
		folded, foldedUsage, errFold := aggregateOpenAIChatCompletionStream(body)
		switch {
		case errFold != nil:
			// An upstream that already answered with a buffered completion body needs no
			// folding; anything else is a real failure.
			if !ojson.ValidBytes(body) || !ojson.NewDoc(body).Get("choices").IsArray() {
				helps.RecordAPIResponseError(ctx, e.cfg, errFold)
				return resp, statusErr{code: http.StatusBadGateway, msg: errFold.Error()}
			}
		case len(folded) > 0:
			body = folded
			reporter.Publish(ctx, foldedUsage)
		}
	}
	reporter.ObserveResponseModel(body)
	// Ensure we at least record the request even if upstream doesn't return usage
	// MiniMax-M3 and Grok use their provider-specific tag protocol, while
	// other OpenAI-compatible upstreams can still emit standard
	// <thinking>...</thinking> blocks in content.
	if isMiniMaxThinkingTagModel(baseModel) {
		body = normalizeMiniMaxThinkingBody(body)
	} else {
		body = normalizeStandardThinkingBody(body)
	}
	// Translate response back to source format when needed
	var param any
	var patch helps.OpenAICompatApplyPatch
	if to == sdktranslator.FormatOpenAI && responseFormat == sdktranslator.FormatOpenAIResponse {
		ctx = context.WithValue(ctx, translatorcommon.ChatApplyPatchKey{}, &patch)
	}
	out := sdktranslator.TranslateNonStream(ctx, to, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), translated, body, &param)
	if helps.ApplyPatchTranslationError(param) != nil || len(out) == 0 {
		patchErr := statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage, diagnostic: patch.Diagnostic}
		if summaryState != nil {
			patchErr.requestScoped = true
			patchErr.requestStop = true
			err = patchErr
			helps.RecordAPIResponseError(ctx, e.cfg, err)
			reporter.PublishFailureWithDetail(ctx, helps.ParseOpenAIUsage(body), err)
			return cliproxyexecutor.Response{}, err
		}
		return cliproxyexecutor.Response{}, patchErr
	}
	if responseFormat == sdktranslator.FormatOpenAIResponse {
		out = helps.EnsureResponsesUsageDetails(out)
	}
	if summaryState != nil {
		var compactedPayload []byte
		var errBuild error
		if to == sdktranslator.FormatOpenAI {
			errBuild = validateOpenAIChatCompactionSummaryBody(body)
		}
		if errBuild == nil {
			compactedPayload, errBuild = helps.BuildResponsesCompactionResponseFromSummaryWithHooks(ctx, summaryState.provider, req.Model, summaryState.baseModel, summaryState.compactionOpts, summaryState.decision, out)
		}
		if errBuild != nil {
			err = statusErr{code: http.StatusBadGateway, msg: errBuild.Error(), requestScoped: true, requestStop: true}
			helps.RecordAPIResponseError(ctx, e.cfg, err)
			reporter.PublishFailureWithDetail(ctx, helps.ParseOpenAIUsage(body), err)
			return cliproxyexecutor.Response{}, err
		}
		reporter.Publish(ctx, helps.ParseOpenAIUsage(body))
		reporter.EnsurePublished(ctx)
		summaryHeaders := httpResp.Header.Clone()
		if streamOnly {
			summaryHeaders = foldedCompatHeaders(summaryHeaders)
		}
		resp = cliproxyexecutor.Response{
			Payload: compactedPayload,
			Headers: helps.MergeCompactionHeaders(summaryHeaders, summaryState.decision.Headers),
		}
		return resp, nil
	}
	reporter.Publish(ctx, helps.ParseOpenAIUsage(body))
	reporter.EnsurePublished(ctx)
	headers := httpResp.Header.Clone()
	if streamOnly {
		headers = foldedCompatHeaders(headers)
	}
	resp = cliproxyexecutor.Response{Payload: out, Headers: headers}
	return resp, nil
}

// foldedCompatHeaders drops the event-stream framing a stream-only upstream
// answers with, so the client sees the buffered completion the folded body is.
func foldedCompatHeaders(headers http.Header) http.Header {
	out := headers.Clone()
	out.Del("Content-Length")
	if strings.Contains(strings.ToLower(out.Get("Content-Type")), "text/event-stream") {
		out.Set("Content-Type", "application/json")
	}
	return out
}

// executeSystemOne forwards a native TypeSafe SystemOne decision payload to
// POST <baseURL>/v1/systemone without chat translation and returns the raw
// upstream JSON (answers + usage) verbatim. Only the model is rewritten to the
// configured upstream name. Usage is published through the
// shared reporter so keeper accounting matches other compat endpoints.
func (e *OpenAICompatExecutor) executeSystemOne(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	baseURL, apiKey := e.resolveCredentials(auth)
	if baseURL == "" {
		err = statusErr{code: http.StatusUnauthorized, msg: "missing provider baseURL"}
		return resp, err
	}

	payload := append([]byte(nil), req.Payload...)
	if ojson.GetBytes(payload, "model").String() != baseModel {
		if next, errSet := ojson.SetBytes(payload, "model", baseModel); errSet == nil {
			payload = next
		}
	}

	url := openAICompatSystemOneURL(baseURL)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return resp, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	httpReq.Header.Set("User-Agent", "cli-proxy-openai-compat")
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	applyOpencodeZenFingerprint(httpReq, e.provider, payload, opts.Headers, apiKey, openCodeAffinitySession(ctx, opts.Metadata, req.Metadata))
	util.ApplyCustomHeadersFromAttrs(httpReq, attrs, opts.Headers)
	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       url,
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Body:      payload,
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})

	httpClient := e.newHTTPClient(ctx, auth)
	httpClient = reporter.TrackHTTPClient(httpClient)
	httpResp, err := httpClient.Do(httpReq)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return resp, err
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("openai compat executor: close response body error: %v", errClose)
		}
	}()
	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())

	body, errRead := io.ReadAll(httpResp.Body)
	if errRead != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errRead)
		err = errRead
		return resp, err
	}
	helps.AppendAPIResponseChunk(ctx, e.cfg, body)

	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		helps.LogWithRequestID(ctx).Debugf("request error, error status: %d, error message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), body))
		err = newOpenAICompatStatusError(httpResp.StatusCode, httpResp.Header, body)
		return resp, err
	}

	reporter.Publish(ctx, helps.ParseOpenAIUsage(body))
	reporter.EnsurePublished(ctx)
	resp = cliproxyexecutor.Response{Payload: body, Headers: httpResp.Header.Clone()}
	return resp, nil
}

// openAICompatSystemOneURL joins a provider base URL with the SystemOne
// endpoint, tolerating a base URL that already ends in /v1.
func openAICompatSystemOneURL(baseURL string) string {
	trimmed := strings.TrimSuffix(strings.TrimSpace(baseURL), "/")
	if strings.HasSuffix(trimmed, "/v1") {
		return strings.TrimSuffix(trimmed, "/v1") + openAICompatSystemOneEndpoint
	}
	return trimmed + openAICompatSystemOneEndpoint
}

func (e *OpenAICompatExecutor) executeImages(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, endpointPath string) (resp cliproxyexecutor.Response, err error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	baseURL, apiKey := e.resolveCredentials(auth)
	if baseURL == "" {
		err = statusErr{code: http.StatusUnauthorized, msg: "missing provider baseURL"}
		return resp, err
	}

	payload, contentType, errPrepare := prepareOpenAICompatImagesPayload(req.Payload, baseModel, opts.Headers.Get("Content-Type"), false)
	if errPrepare != nil {
		err = errPrepare
		return resp, err
	}
	if contentType == "" {
		contentType = "application/json"
	}
	payload, contentType, errPrepare = helps.ApplyMediaPayloadConfig(e.cfg, e.Identifier(), baseModel, "openai", payload, contentType, req, opts)
	if errPrepare != nil {
		return resp, errPrepare
	}
	reporter.SetTranslatedReasoningEffort(payload, "openai")

	url := strings.TrimSuffix(baseURL, "/") + endpointPath
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return resp, err
	}
	httpReq.Header.Set("Content-Type", contentType)
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	ensureOpenAICompatUserAgent(httpReq, opts.Headers)
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	// Images bodies are multipart/form-data: gjson finds no fields, so the
	// fingerprint intentionally degrades to the per-request random UUID
	// fallback (OmniRoute 12719 "no body" branch). attrs still win over the
	// fingerprint when header:x-opencode-* is configured.
	applyOpencodeZenFingerprint(httpReq, e.provider, payload, opts.Headers, apiKey, openCodeAffinitySession(ctx, opts.Metadata, req.Metadata))
	util.ApplyCustomHeadersFromAttrs(httpReq, attrs, opts.Headers)
	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       url,
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Body:      payload,
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})

	httpClient := e.newHTTPClient(ctx, auth)
	httpClient = reporter.TrackHTTPClient(httpClient)
	httpResp, err := httpClient.Do(httpReq)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return resp, err
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("openai compat executor: close response body error: %v", errClose)
		}
	}()
	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())

	body, errRead := io.ReadAll(httpResp.Body)
	helps.AppendAPIResponseChunk(ctx, e.cfg, body)
	if errRead != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errRead)
		err = errRead
		return resp, err
	}

	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		helps.LogWithRequestID(ctx).Debugf("request error, error status: %d, error message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), body))
		err = newOpenAICompatStatusError(httpResp.StatusCode, httpResp.Header, body)
		return resp, err
	}

	reporter.ObserveResponseModel(body)
	reporter.Publish(ctx, helps.ParseOpenAIImageUsage(payload, body, contentType))
	reporter.EnsurePublished(ctx)
	resp = cliproxyexecutor.Response{Payload: body, Headers: httpResp.Header.Clone()}
	return resp, nil
}

func (e *OpenAICompatExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (_ *cliproxyexecutor.StreamResult, err error) {
	if opts.SourceFormat == sdktranslator.FormatOpenAIDecisions {
		return nil, statusErr{code: http.StatusBadRequest, msg: "Decisions does not support streaming"}
	}
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	if endpointPath := openAICompatImageEndpointPath(opts); endpointPath != "" {
		return e.executeImagesStream(ctx, auth, req, opts, endpointPath)
	}
	if opts.Alt == "" && e.useNativeResponses(auth, req, opts) {
		return e.executeNativeResponsesStream(ctx, auth, req, opts)
	}
	baseURL, apiKey := e.resolveCredentials(auth)
	compat := e.resolveCompatConfig(auth, req)
	return e.executeStreamWithCredentials(ctx, auth, req, opts, baseURL, apiKey, compat)
}

func (e *OpenAICompatExecutor) executeStreamWithCredentials(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, baseURL, apiKey string, compat *config.OpenAICompatibility) (_ *cliproxyexecutor.StreamResult, err error) {
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	if opts.SourceFormat == sdktranslator.FormatOpenAIResponse && opts.Alt != "responses/compact" {
		if errExpand := helps.ExpandResponsesCompactionCapsulesWithContext(ctx, &req, &opts, e.Identifier()); errExpand != nil {
			return nil, compactionExpandError(errExpand)
		}
		if helps.HasResponsesCompactionTriggerRequest(req, opts) {
			return e.executeOpenAICompatResponsesCompactionStream(ctx, auth, req, opts, baseURL, apiKey, compat)
		}
	}

	baseModel := thinking.ParseSuffix(req.Model).ModelName

	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	if baseURL == "" {
		err = statusErr{code: http.StatusUnauthorized, msg: "missing provider baseURL"}
		return nil, err
	}

	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to := sdktranslator.FromString("openai")
	originalPayloadSource := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayloadSource = opts.OriginalRequest
	}
	originalPayload := originalPayloadSource
	isCompat := helps.APIKeyModelIsCompat(req)
	targetModel := resolveResponsesSignatureTargetModel(baseModel, req, opts)
	originalTranslated, translated, updatesChanged, err := helps.TranslateRequestPairWithAPIKeyModelCompatibilityAndUpdateIntent(ctx, opts.Headers, e.cfg, from, to, targetModel, originalPayload, req.Payload, true, isCompat)
	if err != nil {
		return nil, err
	}
	originalTranslated = helps.SetStringIfDifferent(originalTranslated, "model", baseModel)
	doc := ojson.NewDoc(translated)
	helps.SetStringIfDifferentDoc(doc, "model", baseModel)

	if err = helps.ApplyRequestThinkingDocContext(ctx, doc, req, opts, from.String(), to.String(), e.Identifier(), updatesChanged); err != nil {
		return nil, err
	}

	requestedModel := helps.PayloadRequestedModel(opts, req.Model)
	requestPath := helps.PayloadRequestPath(opts)
	if helps.ShouldNormalizeOpenAIToolResultsForModel(compat, baseModel, requestedModel) {
		helps.NormalizeOpenAIToolResultsTextOnlyDoc(doc)
	}
	// Fork-only provider normalizers run on the Doc that is actually sent.
	helps.TransformDocBytes(doc, func(translated []byte) []byte {
		// Provider-specific request transformations
		// Resolve conflicts between "reasoning" object and "reasoning_effort" string
		translated = resolveReasoningEffortConflict(translated)
		translated = normalizeMistralReasoningEffort(baseModel, translated)
		if isMiMoModel(baseModel) {
			translated = applyMiMoReasoningBackfill(translated)
		}
		// Apply reasoning normalization for all providers when reasoning signals are present
		if !isMistralProvider(e.provider) {
			if normalized, _, errNorm := normalizeOpenAIToolCallReasoningContentWithOptions(translated, openAIReasoningNormalizationOptions{
				requireReasoningSignal: true,
			}); errNorm == nil {
				translated = normalized
			}
		}
		if isMistralProvider(e.provider) {
			translated = stripMistralUnsupportedFields(translated)
		}
		// Strip unsupported top-level fields for DeepSeek models
		if isDeepSeekModel(baseModel) {
			translated = stripDeepSeekUnsupportedFields(translated)
		}
		if needsToolCallIDNormalization(baseModel, compat) {
			if normalized, patched, errNorm := normalizeNVIDIAToolCallIDs(translated); patched > 0 && errNorm == nil {
				translated = normalized
			}
		}
		if isNVIDIACompatProvider(compat) {
			translated = applyNVIDIAMaxTokensReduction(translated)
		}
		if isSensenovaCompatProvider(compat) {
			translated = applySensenovaMaxTokensClamp(translated)
			translated = sanitizeSensenovaToolCalls(translated)
		}
		// Empty `tools[].function.name` is rejected with invalid_request_error by
		// every OpenAI-compatible API (e.g. Upstage Solar). Drop the offending
		// entries unconditionally so any openai-compat provider stays usable when
		// upstream clients send malformed tool catalogs.
		translated = sanitizeEmptyToolFunctionNames(translated)
		// Empty/null/missing message content is rejected with 400 invalid_value by
		// strict upstreams; repair it before orphan cleanup.
		translated = sanitizeEmptyMessageContent(translated)
		if looksLikeOpencodeZenBaseURL(baseURL) {
			translated = helps.StripOpenAIToolSchemaTopLevelCombinators(translated)
		}
		// Orphaned tool results make strict upstreams such as MiniMax reject the
		// request with 400 error 2013; see dropOrphanOpenAIToolResults.
		translated = dropOrphanOpenAIToolResults(translated)
		translated = stripOpenAICompatProviderUnsupportedFields(e.provider, compat, translated)
		return translated
	})
	if opts.Alt != "responses/compact" {
		useMCT := helps.ShouldUseMaxCompletionTokensForModel(compat, baseModel, requestedModel)
		helps.NormalizeOpenAIMaxTokensDoc(doc, useMCT)
		if err = e.applyPromptCacheKeyWithCompatDoc(ctx, auth, compat, from, baseModel, req, opts, doc); err != nil {
			return nil, err
		}
	}

	// Request usage data in the final streaming chunk so that token statistics
	// are captured even when the upstream is an OpenAI-compatible provider.
	helps.SetBoolIfDifferentDoc(doc, "stream_options.include_usage", true)

	// Ensure all tool-related id fields are JSON strings (some clients send
	// numeric or null ids which upstream providers reject).
	developerRoleKey := e.developerRoleCapabilityKey(auth, baseURL, baseModel, "/chat/completions")
	var errSystemContent error
	helps.TransformDocBytes(doc, func(translated []byte) []byte {
		translated = normalizeToolResultIDsToString(translated)
		translated = e.applyKnownDeveloperRoleFallback(developerRoleKey, translated)
		if compat != nil && compat.SystemContentAsString {
			normalized, errNormalize := helps.NormalizeOpenAISystemContentAsString(translated)
			if errNormalize != nil {
				errSystemContent = errNormalize
				return translated
			}
			translated = normalized
		}
		return translated
	})
	if errSystemContent != nil {
		return nil, errSystemContent
	}

	url := strings.TrimSuffix(baseURL, "/") + "/chat/completions"
	helps.ApplyPayloadConfigWithRequestDoc(e.cfg, baseModel, to.String(), from.String(), "", doc, originalTranslated, requestedModel, requestPath, opts.Headers)
	translated = doc.Bytes()
	reporter.SetTranslatedReasoningEffort(translated, to.String())
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(translated))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	ensureOpenAICompatUserAgent(httpReq, opts.Headers)
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	// attrs intentionally win when header:x-opencode-* is configured —
	// explicit user config overrides the Zen fingerprint (project-wide
	// header: convention).
	applyOpencodeZenFingerprint(httpReq, e.provider, translated, opts.Headers, apiKey, openCodeAffinitySession(ctx, opts.Metadata, req.Metadata))
	util.ApplyCustomHeadersFromAttrs(httpReq, attrs, opts.Headers)
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("Cache-Control", "no-cache")
	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       url,
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Body:      translated,
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})

	httpClient := e.newHTTPClient(ctx, auth)
	// Early role/empty frames are only first-packet fallbacks, not effective tokens.
	httpClient = reporter.TrackHTTPClientRoundTripOnly(httpClient)
	httpResp, err := httpClient.Do(httpReq)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return nil, err
	}
	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
	retriedDeveloperRole := false
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		body, errRead := io.ReadAll(httpResp.Body)
		if errRead != nil {
			_ = httpResp.Body.Close()
			helps.RecordAPIResponseError(ctx, e.cfg, errRead)
			return nil, errRead
		}
		helps.AppendAPIResponseChunk(ctx, e.cfg, body)
		if retryPayload, retry := e.developerRoleRetryPayload(developerRoleKey, translated, body, httpResp.StatusCode); retry {
			if errClose := httpResp.Body.Close(); errClose != nil {
				log.Errorf("openai compat executor: close developer-role retry response body error: %v", errClose)
			}
			translated = retryPayload
			if compat != nil && compat.SystemContentAsString {
				translated, err = helps.NormalizeOpenAISystemContentAsString(translated)
				if err != nil {
					return nil, err
				}
			}
			retriedDeveloperRole = true
			retryReq := cloneOpenAICompatRequestWithBody(httpReq, translated)
			helps.LogWithRequestID(ctx).Warnf("openai compat provider %s rejected role developer; retrying stream with normalized leading instructions", strings.TrimPrefix(e.provider, "openai-compatible-"))
			helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
				URL: url, Method: http.MethodPost, Headers: retryReq.Header.Clone(), Body: translated,
				Provider: e.Identifier(), AuthID: authID, AuthLabel: authLabel, AuthType: authType, AuthValue: authValue,
			})
			httpResp, err = httpClient.Do(retryReq)
			if err != nil {
				helps.RecordAPIResponseError(ctx, e.cfg, err)
				return nil, err
			}
			helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
		} else {
			_ = httpResp.Body.Close()
			err = statusErr{code: httpResp.StatusCode, msg: string(body)}
			return nil, err
		}
	}
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		body, errRead := io.ReadAll(httpResp.Body)
		_ = httpResp.Body.Close()
		if errRead != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errRead)
			return nil, errRead
		}
		helps.AppendAPIResponseChunk(ctx, e.cfg, body)
		err = statusErr{code: httpResp.StatusCode, msg: string(body)}
		return nil, err
	}

	newScanner := func(body io.Reader) *bufio.Scanner {
		next := bufio.NewScanner(body)
		next.Buffer(nil, 52_428_800) // 50MB
		return next
	}
	currentBody := httpResp.Body
	scanner := newScanner(currentBody)
	var bootstrapLines [][]byte
	var bootstrapErr error
	bootstrapControls := 0
	for {
		if !scanner.Scan() {
			if errScan := scanner.Err(); errScan != nil {
				bootstrapErr = errScan
			}
			break
		}
		line := bytes.Clone(scanner.Bytes())
		helps.AppendAPIResponseChunk(ctx, e.cfg, line)
		trimmedLine := bytes.TrimSpace(line)
		if len(trimmedLine) == 0 || bytes.HasPrefix(trimmedLine, []byte(":")) || bytes.HasPrefix(trimmedLine, []byte("event:")) ||
			bytes.HasPrefix(trimmedLine, []byte("id:")) || bytes.HasPrefix(trimmedLine, []byte("retry:")) {
			bootstrapControls++
			if bootstrapControls >= 32 {
				break
			}
			continue
		}
		data := trimmedLine
		isSSEData := bytes.HasPrefix(trimmedLine, []byte("data:"))
		if isSSEData {
			data = bytes.TrimSpace(trimmedLine[len("data:"):])
		}
		if openAICompatHasStructuredError(data) {
			if !retriedDeveloperRole && openAICompatRejectsDeveloperRole(http.StatusOK, data) {
				retryPayload, retry := e.developerRoleRetryPayload(developerRoleKey, translated, data, http.StatusOK)
				if retry {
					if errClose := currentBody.Close(); errClose != nil {
						log.Errorf("openai compat executor: close embedded developer-role retry response body error: %v", errClose)
					}
					translated = retryPayload
					if compat != nil && compat.SystemContentAsString {
						translated, err = helps.NormalizeOpenAISystemContentAsString(translated)
						if err != nil {
							return nil, err
						}
					}
					retriedDeveloperRole = true
					retryReq := cloneOpenAICompatRequestWithBody(httpReq, translated)
					helps.LogWithRequestID(ctx).Warnf("openai compat provider %s returned a streamed developer-role error; retrying with normalized leading instructions", strings.TrimPrefix(e.provider, "openai-compatible-"))
					helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
						URL: url, Method: http.MethodPost, Headers: retryReq.Header.Clone(), Body: translated,
						Provider: e.Identifier(), AuthID: authID, AuthLabel: authLabel, AuthType: authType, AuthValue: authValue,
					})
					httpResp, err = httpClient.Do(retryReq)
					if err != nil {
						helps.RecordAPIResponseError(ctx, e.cfg, err)
						return nil, err
					}
					helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
					currentBody = httpResp.Body
					if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
						body, errRead := io.ReadAll(currentBody)
						_ = currentBody.Close()
						if errRead != nil {
							return nil, errRead
						}
						helps.AppendAPIResponseChunk(ctx, e.cfg, body)
						err = statusErr{code: httpResp.StatusCode, msg: string(body)}
						return nil, err
					}
					scanner = newScanner(currentBody)
					continue
				}
			}
			bootstrapErr = statusErr{code: http.StatusBadGateway, msg: string(data)}
			break
		}
		if !isSSEData {
			if bytes.HasPrefix(trimmedLine, []byte("{")) || bytes.HasPrefix(trimmedLine, []byte("[")) {
				bootstrapErr = statusErr{code: http.StatusBadGateway, msg: string(trimmedLine)}
				break
			}
			continue
		}
		bootstrapLines = append(bootstrapLines, line)
		break
	}

	returnedHeaders := httpResp.Header.Clone()
	out := make(chan cliproxyexecutor.StreamChunk)
	go func() {
		defer close(out)
		defer func() {
			if currentBody != nil {
				if errClose := currentBody.Close(); errClose != nil {
					log.Errorf("openai compat executor: close response body error: %v", errClose)
				}
			}
		}()
		claudeInputTokens := helps.NewClaudeInputTokenState(from, to, responseFormat, originalPayload)
		var param any
		var patch helps.OpenAICompatApplyPatch
		translationCtx := ctx
		if responseFormat == sdktranslator.FormatOpenAIResponse {
			translationCtx = context.WithValue(ctx, translatorcommon.ChatApplyPatchKey{}, &patch)
		}
		helps.InitializeApplyPatchStream(translationCtx, to, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), translated, &param)
		var streamUsage helps.StreamUsageBuffer
		var seenDone bool
		var terminalDelivered bool
		var sawFinishReason bool
		var streamFailed bool
		var streamAborted bool
		var upstreamEvent string
		var frameData [][]byte
		miniMaxStreamState := &minimaxThinkingStreamState{}
		if !isMiniMaxThinkingTagModel(baseModel) {
			miniMaxStreamState.tagPairs = standardThinkingTagPairs[:]
		}
		defer func() {
			if errCtx := ctx.Err(); (streamAborted || errCtx != nil) && !seenDone && !terminalDelivered && !streamFailed {
				if errCtx == nil {
					errCtx = context.Canceled
				}
				if !streamUsage.PublishFailure(ctx, reporter, errCtx) {
					reporter.PublishFailure(ctx, errCtx)
				}
				return
			}
			streamUsage.Publish(ctx, reporter)
		}()

		publishStreamError := func(streamErr statusErr, containsPayload bool) {
			loggedErr := streamErr
			if containsPayload {
				loggedErr = statusErr{code: streamErr.code, msg: "upstream stream returned an error payload"}
			}
			helps.RecordAPIResponseError(ctx, e.cfg, loggedErr)
			if !streamUsage.PublishFailure(ctx, reporter, loggedErr) {
				reporter.PublishFailure(ctx, loggedErr)
			}
			select {
			case out <- cliproxyexecutor.StreamChunk{Err: streamErr}:
			case <-ctx.Done():
			}
			streamFailed = true
		}
		if bootstrapErr != nil {
			if se, ok := bootstrapErr.(statusErr); ok {
				publishStreamError(se, true)
			} else {
				publishStreamError(statusErr{code: http.StatusBadGateway, msg: bootstrapErr.Error()}, false)
			}
			return
		}
		// Transfer the first bootstrapped data frame into the SSE frame buffer so
		// processFrame handles it before subsequent scanLoop iterations.
		for _, line := range bootstrapLines {
			// Bootstrap consumed this frame before the scan loop; observe its usage
			// here so truncated streams still publish buffered usage.
			streamUsage.ObserveOpenAIStream(line)
			trimmed := bytes.TrimSpace(line)
			if bytes.HasPrefix(trimmed, []byte("data:")) {
				frameData = append(frameData, bytes.Clone(bytes.TrimSpace(trimmed[len("data:"):])))
			}
		}

		// EOF can itself fail validation. Read the diagnostic after translation or finalization.
		deliverTranslated := func(chunks [][]byte) bool {
			patchErr := statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage, diagnostic: patch.Diagnostic}
			failed := helps.RecordApplyPatchStreamFailure(ctx, param, reporter, patchErr)
			for i := range chunks {
				select {
				case out <- cliproxyexecutor.StreamChunk{Payload: chunks[i]}:
					if openAICompatChunkIsTerminal(responseFormat, chunks[i]) {
						terminalDelivered = true
					}
				case <-ctx.Done():
					streamAborted = true
					return true
				}
			}
			if failed {
				publishStreamError(patchErr, false)
				return true
			}
			return false
		}

		processFrame := func() bool {
			eventName := upstreamEvent
			upstreamEvent = ""
			dataLines := frameData
			frameData = nil
			if len(dataLines) == 0 {
				if openAICompatErrorEvent(eventName) {
					publishStreamError(statusErr{code: http.StatusBadGateway, msg: "upstream error event ended without data"}, false)
					return true
				}
				return false
			}

			if len(dataLines) > 1 {
				for _, dataLine := range dataLines {
					if bytes.Equal(bytes.TrimSpace(dataLine), []byte("[DONE]")) {
						publishStreamError(statusErr{code: http.StatusBadGateway, msg: "upstream stream ended with incomplete data before [DONE]"}, false)
						return true
					}
				}
			}
			dataPayload := bytes.TrimSpace(bytes.Join(dataLines, []byte("\n")))
			isDone := bytes.Equal(dataPayload, []byte("[DONE]"))
			if isDone && openAICompatErrorEvent(eventName) {
				publishStreamError(statusErr{code: http.StatusBadGateway, msg: "upstream error event ended before [DONE]"}, false)
				return true
			}
			if !isDone && !json.Valid(dataPayload) {
				publishStreamError(statusErr{code: http.StatusBadGateway, msg: "upstream stream ended with incomplete SSE data frame"}, false)
				return true
			}
			if !isDone {
				if streamErr, isError := openAICompatStreamDataError(dataPayload, eventName); isError {
					publishStreamError(streamErr, true)
					return true
				}
				if !sawFinishReason && openAICompatChunkHasFinishReason(dataPayload) {
					sawFinishReason = true
				}
			}

			// Observe complete upstream frames before translation or downstream backpressure.
			if !isDone && len(dataLines) > 1 {
				streamUsage.ObserveOpenAIStream(dataPayload)
			}
			helps.ObserveChatTokenEvent(reporter, dataPayload)
			// MiniMax-M3 embeds reasoning tags in delta content. Split them into
			// reasoning_content before reverse translation.
			if miniMaxStreamState != nil {
				dataPayload = normalizeMiniMaxThinkingStream(miniMaxStreamState, dataPayload)
				if isDone {
					if reasoning, content := miniMaxStreamState.flush(); reasoning != "" || content != "" {
						flushFrame := buildMiniMaxThinkingFlushFrame(dataPayload, reasoning, content)
						flushChunks := helps.TranslateStreamWithClaudeInputTokens(ctx, to, responseFormat, req.Model, opts.OriginalRequest, translated, append([]byte("data: "), flushFrame...), &param, claudeInputTokens)
						for i := range flushChunks {
							select {
							case out <- cliproxyexecutor.StreamChunk{Payload: flushChunks[i]}:
							case <-ctx.Done():
								streamAborted = true
								return true
							}
						}
					}
				}
			}

			streamLine := append([]byte("data: "), dataPayload...)
			chunks := helps.TranslateStreamWithClaudeInputTokens(translationCtx, to, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), translated, streamLine, &param, claudeInputTokens)
			if deliverTranslated(chunks) {
				return true
			}
			if isDone {
				seenDone = true
				terminalDelivered = true
				return true
			}
			return false
		}

	scanLoop:
		for scanner.Scan() {
			line := scanner.Bytes()
			helps.AppendAPIResponseChunk(ctx, e.cfg, line)
			streamUsage.ObserveOpenAIStream(line)
			trimmedLine := bytes.TrimSpace(line)
			if len(trimmedLine) == 0 {
				if processFrame() {
					break scanLoop
				}
				continue
			}
			if bytes.HasPrefix(trimmedLine, []byte("data:")) {
				frameData = append(frameData, bytes.Clone(bytes.TrimSpace(trimmedLine[len("data:"):])))
				continue
			}
			if bytes.HasPrefix(trimmedLine, []byte("event:")) {
				upstreamEvent = strings.TrimSpace(string(trimmedLine[len("event:"):]))
				continue
			}
			if bytes.HasPrefix(trimmedLine, []byte(":")) || bytes.HasPrefix(trimmedLine, []byte("id:")) || bytes.HasPrefix(trimmedLine, []byte("retry:")) {
				continue
			}
			if bytes.HasPrefix(trimmedLine, []byte("{")) || bytes.HasPrefix(trimmedLine, []byte("[")) {
				publishStreamError(statusErr{code: http.StatusBadGateway, msg: string(trimmedLine)}, true)
				break scanLoop
			}
		}
		errScan := scanner.Err()
		if errScan == nil && !seenDone && !streamFailed && !streamAborted && len(frameData) > 0 {
			_ = processFrame()
		}
		if retriedDeveloperRole && seenDone && !streamFailed && !streamAborted {
			e.rememberDeveloperRoleFallback(developerRoleKey)
		}
		if !streamFailed && !streamAborted && deliverTranslated(helps.FinalizeApplyPatchStream(param)) {
			return
		}
		if !streamFailed && !streamAborted && !seenDone && errScan == nil && responseFormat == sdktranslator.FormatOpenAIResponse && ctx.Err() == nil && helps.CanFinalizeResponseStream(param) {
			finalChunks := helps.TranslateStreamWithClaudeInputTokens(translationCtx, to, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), translated, []byte("data: [DONE]"), &param, claudeInputTokens)
			if deliverTranslated(finalChunks) {
				return
			}
			if len(finalChunks) > 0 {
				seenDone = true
			}
		}
		if streamFailed || streamAborted {
			return
		}
		if errScan != nil && !seenDone {
			if terminalDelivered && openAICompatIsContextCancelErr(ctx, errScan) {
				return
			}
			helps.RecordAPIResponseError(ctx, e.cfg, errScan)
			if !streamUsage.PublishFailure(ctx, reporter, errScan) {
				reporter.PublishFailure(ctx, errScan)
			}
			select {
			case out <- cliproxyexecutor.StreamChunk{Err: errScan}:
			case <-ctx.Done():
			}
		} else if !seenDone && !terminalDelivered {
			if ctx.Err() != nil {
				return
			}
			// Without a translator-confirmed terminal state, a clean Responses or Claude EOF
			// without [DONE] remains a failed stream instead of completing it.
			if responseFormat == sdktranslator.FormatOpenAIResponse || (responseFormat == sdktranslator.FormatClaude && !sawFinishReason) {
				streamErr := statusErr{code: http.StatusBadGateway, msg: "upstream stream closed before [DONE]", streamTruncated: true}
				helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
				if !helps.RecordApplyPatchStreamFailureWithUsage(ctx, param, reporter, &streamUsage, streamErr) {
					if !streamUsage.PublishFailure(ctx, reporter, streamErr) {
						reporter.PublishFailure(ctx, streamErr)
					}
				}
				select {
				case out <- cliproxyexecutor.StreamChunk{Err: streamErr}:
				case <-ctx.Done():
				}
				return
			}

			// Other protocols retain compatibility with providers that omit [DONE].
			chunks := helps.TranslateStreamWithClaudeInputTokens(ctx, to, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), translated, []byte("data: [DONE]"), &param, claudeInputTokens)
			helps.RecordApplyPatchStreamFailure(ctx, param, reporter, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage})
			for i := range chunks {
				select {
				case out <- cliproxyexecutor.StreamChunk{Payload: chunks[i]}:
				case <-ctx.Done():
					streamAborted = true
					return
				}
			}
		}
		streamUsage.Publish(ctx, reporter)
		reporter.EnsurePublished(ctx)
	}()
	return &cliproxyexecutor.StreamResult{Headers: returnedHeaders, Chunks: out}, nil
}

func (e *OpenAICompatExecutor) executeImagesStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, endpointPath string) (_ *cliproxyexecutor.StreamResult, err error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	baseURL, apiKey := e.resolveCredentials(auth)
	if baseURL == "" {
		err = statusErr{code: http.StatusUnauthorized, msg: "missing provider baseURL"}
		return nil, err
	}

	payload, contentType, errPrepare := prepareOpenAICompatImagesPayload(req.Payload, baseModel, opts.Headers.Get("Content-Type"), true)
	if errPrepare != nil {
		err = errPrepare
		return nil, err
	}
	if contentType == "" {
		contentType = "application/json"
	}
	payload, contentType, errPrepare = helps.ApplyMediaPayloadConfig(e.cfg, e.Identifier(), baseModel, "openai", payload, contentType, req, opts)
	if errPrepare != nil {
		return nil, errPrepare
	}
	reporter.SetTranslatedReasoningEffort(payload, "openai")

	url := strings.TrimSuffix(baseURL, "/") + endpointPath
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", contentType)
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("Cache-Control", "no-cache")
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	ensureOpenAICompatUserAgent(httpReq, opts.Headers)
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	// Images bodies are multipart/form-data: gjson finds no fields, so the
	// fingerprint intentionally degrades to the per-request random UUID
	// fallback (OmniRoute 12719 "no body" branch). attrs still win over the
	// fingerprint when header:x-opencode-* is configured.
	applyOpencodeZenFingerprint(httpReq, e.provider, payload, opts.Headers, apiKey, openCodeAffinitySession(ctx, opts.Metadata, req.Metadata))
	util.ApplyCustomHeadersFromAttrs(httpReq, attrs, opts.Headers)
	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       url,
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Body:      payload,
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})

	httpClient := e.newHTTPClient(ctx, auth)
	httpClient = reporter.TrackHTTPClient(httpClient)
	httpResp, err := httpClient.Do(httpReq)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return nil, err
	}
	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())

	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		body, errRead := io.ReadAll(httpResp.Body)
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("openai compat executor: close response body error: %v", errClose)
		}
		helps.AppendAPIResponseChunk(ctx, e.cfg, body)
		if errRead != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errRead)
			return nil, errRead
		}
		helps.LogWithRequestID(ctx).Debugf("request error, error status: %d, error message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), body))
		return nil, statusErr{code: httpResp.StatusCode, msg: string(body)}
	}

	out := make(chan cliproxyexecutor.StreamChunk)
	go func() {
		defer close(out)
		var streamUsage helps.StreamUsageBuffer
		streamUsage.SetRequestPayload(payload, contentType)
		usageObserver := helps.NewOpenAIStreamUsageObserver(&streamUsage, streamScannerBuffer)
		observer := helps.NewStreamResponseModelObserver(reporter)
		requestedImages := openAICompatRequestedImageCount(payload, contentType)
		var streamCompleted bool
		var streamFailed bool
		defer func() {
			observer.Finish()
			if errClose := httpResp.Body.Close(); errClose != nil {
				log.Errorf("openai compat executor: close response body error: %v", errClose)
			}
			usageObserver.Finish()
			if errCtx := ctx.Err(); errCtx != nil && !streamCompleted && !streamFailed {
				if !streamUsage.PublishFailure(ctx, reporter, errCtx) {
					reporter.PublishFailure(ctx, errCtx)
				}
				return
			}
			streamUsage.Publish(ctx, reporter)
			reporter.EnsurePublished(ctx)
		}()
		buffer := make([]byte, 32*1024)
		for {
			n, errRead := httpResp.Body.Read(buffer)
			if n > 0 {
				chunk := bytes.Clone(buffer[:n])
				helps.AppendAPIResponseChunk(ctx, e.cfg, chunk)
				observer.Feed(chunk)
				usageObserver.Feed(chunk)
				select {
				case out <- cliproxyexecutor.StreamChunk{Payload: chunk}:
					if detail, okDetail := streamUsage.Detail(); okDetail && detail.ImageCount != nil && *detail.ImageCount >= requestedImages {
						streamCompleted = true
					}
				case <-ctx.Done():
					return
				}
			}
			if errRead != nil {
				if errRead != io.EOF {
					if streamCompleted && openAICompatIsContextCancelErr(ctx, errRead) {
						return
					}
					streamFailed = true
					helps.RecordAPIResponseError(ctx, e.cfg, errRead)
					observer.Finish()
					usageObserver.Finish()
					if !streamUsage.PublishFailure(ctx, reporter, errRead) {
						reporter.PublishFailure(ctx, errRead)
					}
					select {
					case out <- cliproxyexecutor.StreamChunk{Err: errRead}:
					case <-ctx.Done():
					}
				} else if ctx.Err() == nil {
					streamCompleted = true
				}
				return
			}
		}
	}()
	return &cliproxyexecutor.StreamResult{Headers: httpResp.Header.Clone(), Chunks: out}, nil
}

func (e *OpenAICompatExecutor) executeOpenAICompatResponsesCompaction(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, baseURL, apiKey string, compat *config.OpenAICompatibility) (cliproxyexecutor.Response, error) {
	var resp cliproxyexecutor.Response
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	sourcePayload := helps.ResponsesCompactionSourcePayload(req, opts)
	decision := helps.EvaluatePluginCompaction(ctx, e.Identifier(), req, opts, baseModel, sourcePayload)
	if errReject := helps.PluginCompactionRejectionError(decision); errReject != nil {
		return resp, errReject
	}
	if helps.PluginCompactionHasTakeover(decision) {
		return helps.BuildPluginCompactionResponse(ctx, nil, auth, e.Identifier(), req, opts, baseModel, decision)
	}

	summaryPayload, errPrep := helps.PreparePluginOrDefaultCompactionSummaryPayload(sourcePayload, baseModel, decision, false)
	if errPrep != nil {
		return resp, statusErr{code: http.StatusBadRequest, msg: errPrep.Error()}
	}
	summaryReq := req
	summaryReq.Payload = summaryPayload
	summaryOpts := opts
	summaryOpts.Alt = ""
	summaryOpts.Stream = false
	summaryOpts.OriginalRequest = nil
	summaryOpts.SourceFormat = sdktranslator.FormatOpenAIResponse
	summaryOpts.ResponseFormat = sdktranslator.FormatOpenAIResponse
	summaryOpts.CompactionHooks = nil

	return e.executeWithCredentials(withOpenAICompatCompactionSummary(ctx, e.Identifier(), baseModel, opts, decision), auth, summaryReq, summaryOpts, baseURL, apiKey, compat)
}

type openAICompatCompactionSummaryContextKey struct{}

type openAICompatCompactionSummaryState struct {
	provider       string
	baseModel      string
	compactionOpts cliproxyexecutor.Options
	decision       cliproxyexecutor.CompactionHookResponse
}

func withOpenAICompatCompactionSummary(ctx context.Context, provider, baseModel string, compactionOpts cliproxyexecutor.Options, decision cliproxyexecutor.CompactionHookResponse) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	decisionCopy := decision
	decisionCopy.Headers = decision.Headers.Clone()
	return context.WithValue(ctx, openAICompatCompactionSummaryContextKey{}, &openAICompatCompactionSummaryState{
		provider:       provider,
		baseModel:      baseModel,
		compactionOpts: compactionOpts,
		decision:       decisionCopy,
	})
}

func withoutOpenAICompatCompactionSummary(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, openAICompatCompactionSummaryContextKey{}, (*openAICompatCompactionSummaryState)(nil))
}

func openAICompatCompactionSummaryStateFromContext(ctx context.Context) *openAICompatCompactionSummaryState {
	if ctx == nil {
		return nil
	}
	state, _ := ctx.Value(openAICompatCompactionSummaryContextKey{}).(*openAICompatCompactionSummaryState)
	return state
}

func validateOpenAIChatCompactionSummaryBody(body []byte) error {
	choices := ojson.GetBytesNoCopy(body, "choices")
	if !choices.IsArray() {
		return nil
	}
	for _, choice := range choices.Array() {
		finishNode := choice.Get("finish_reason")
		if finishNode.Exists() {
			if finishNode.Type != ojson.String {
				return fmt.Errorf("compaction summary finish_reason is %q, want \"stop\"", strings.TrimSpace(finishNode.Raw))
			}
			switch strings.ToLower(strings.TrimSpace(finishNode.String())) {
			case "stop", "end_turn", "stop_sequence":
			default:
				return fmt.Errorf("compaction summary finish_reason is %q, want \"stop\"", strings.TrimSpace(finishNode.String()))
			}
		}
		msgContent := choice.Get("message.content")
		if !msgContent.Exists() {
			continue
		}
		if msgContent.Type == ojson.Null {
			return fmt.Errorf("compaction summary message content is null")
		}
		if msgContent.Type == ojson.String {
			continue
		}
		if !msgContent.IsArray() {
			return fmt.Errorf("compaction summary message content has non-string type")
		}
		for _, part := range msgContent.Array() {
			if part.Type == ojson.String {
				continue
			}
			if !part.IsObject() {
				return fmt.Errorf("compaction summary content part has invalid type")
			}
			typeNode := part.Get("type")
			partType := ""
			if typeNode.Type == ojson.String {
				partType = typeNode.String()
			}
			switch partType {
			case "text", "output_text":
				textNode := part.Get("text")
				if textNode.Type != ojson.String {
					return fmt.Errorf("compaction summary content part has non-string text")
				}
			case "thinking", "reasoning", "thought", "reasoning.text", "reasoning_text":
			default:
				if partType == "" {
					partType = "missing"
				}
				return fmt.Errorf("compaction summary content part type is %q, want \"text\" or reasoning", partType)
			}
		}
	}
	return nil
}

func (e *OpenAICompatExecutor) executeOpenAICompatResponsesCompactionStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, baseURL, apiKey string, compat *config.OpenAICompatibility) (*cliproxyexecutor.StreamResult, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	summaryResp, errSummary := e.executeOpenAICompatResponsesCompaction(ctx, auth, req, opts, baseURL, apiKey, compat)
	if errSummary != nil {
		return nil, errSummary
	}
	chunks, errChunks := helps.BuildResponsesCompactionStreamChunksFromResponse(baseModel, summaryResp.Payload)
	if errChunks != nil {
		return nil, statusErr{code: http.StatusBadGateway, msg: errChunks.Error(), requestScoped: true, requestStop: true}
	}
	out := make(chan cliproxyexecutor.StreamChunk, len(chunks))
	for _, chunk := range chunks {
		out <- cliproxyexecutor.StreamChunk{Payload: chunk}
	}
	close(out)

	headers := summaryResp.Headers.Clone()
	if headers == nil {
		headers = make(http.Header)
	}
	headers.Set("Content-Type", "text/event-stream")
	return &cliproxyexecutor.StreamResult{Headers: headers, Chunks: out}, nil
}

func (e *OpenAICompatExecutor) CountTokens(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if opts.SourceFormat == sdktranslator.FormatOpenAIDecisions {
		return cliproxyexecutor.Response{}, statusErr{code: http.StatusBadRequest, msg: "Decisions does not support token counting"}
	}
	if opts.SourceFormat == sdktranslator.FormatOpenAIResponse && opts.Alt != "responses/compact" {
		if errExpand := helps.ExpandResponsesCompactionCapsulesWithContext(ctx, &req, &opts, e.Identifier()); errExpand != nil {
			return cliproxyexecutor.Response{}, compactionExpandError(errExpand)
		}
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to := sdktranslator.FromString("openai")
	isCompat := helps.APIKeyModelIsCompat(req)
	translated, updatesChanged, err := helps.TranslateRequestWithAPIKeyModelCompatibilityAndUpdateIntent(ctx, opts.Headers, e.cfg, from, to, baseModel, req.Payload, false, isCompat)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	originalTranslatedForPayload := append([]byte(nil), translated...)
	if len(opts.OriginalRequest) > 0 {
		originalTranslatedForPayload, _, _ = helps.TranslateRequestWithAPIKeyModelCompatibilityAndUpdateIntent(ctx, opts.Headers, e.cfg, from, to, baseModel, opts.OriginalRequest, false, isCompat)
	}

	modelForCounting := baseModel

	doc := ojson.NewDoc(translated)
	if err = helps.ApplyRequestThinkingDocContext(ctx, doc, req, opts, from.String(), to.String(), e.Identifier(), updatesChanged); err != nil {
		return cliproxyexecutor.Response{}, err
	}

	ctxWithFinalizer := helps.WithPayloadFinalizer(ctx, helps.NewPayloadFinalizer(e.cfg, e.Identifier(), baseModel, to.String(), "", originalTranslatedForPayload, req, opts))
	helps.FinalizePayloadDoc(ctxWithFinalizer, doc)
	translated = doc.Bytes()
	enc, err := helps.TokenizerForModel(modelForCounting)
	if err != nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("openai compat executor: tokenizer init failed: %w", err)
	}

	count, err := helps.CountOpenAIChatTokens(enc, translated)
	if err != nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("openai compat executor: token counting failed: %w", err)
	}

	usageJSON := helps.BuildOpenAIUsageJSON(count)
	translatedUsage := sdktranslator.TranslateTokenCount(ctx, to, responseFormat, count, usageJSON)
	return cliproxyexecutor.Response{Payload: translatedUsage}, nil
}

// Refresh is a no-op for API-key based compatibility providers.
// OAuth-style credentials with a refresh token cannot be rotated here; callers
// that need plugin/Home refresh must bind a refresh-capable executor instead.
func (e *OpenAICompatExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	log.Debugf("openai compat executor: refresh called")
	if refreshed, handled, err := helps.RefreshAuthViaHome(ctx, e.cfg, auth); handled {
		return refreshed, err
	}
	if openAICompatAuthHasRefreshToken(auth) {
		provider := ""
		if e != nil {
			provider = e.Identifier()
		}
		if provider == "" && auth != nil {
			provider = strings.TrimSpace(auth.Provider)
		}
		return nil, fmt.Errorf("openai compat executor cannot refresh oauth credentials for provider %s", provider)
	}
	return auth, nil
}

func openAICompatAuthHasRefreshToken(auth *cliproxyauth.Auth) bool {
	if auth == nil || auth.Metadata == nil {
		return false
	}
	if token, _ := auth.Metadata["refresh_token"].(string); strings.TrimSpace(token) != "" {
		return true
	}
	if token, _ := auth.Metadata["refreshToken"].(string); strings.TrimSpace(token) != "" {
		return true
	}
	return false
}

func openAICompatIsContextCancelErr(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return true
	}
	if ctx != nil && errors.Is(ctx.Err(), context.Canceled) {
		if cause := context.Cause(ctx); cause != nil && errors.Is(err, cause) {
			return true
		}
	}
	return false
}

func openAICompatChunkIsTerminal(responseFormat sdktranslator.Format, chunk []byte) bool {
	switch responseFormat {
	case sdktranslator.FormatClaude:
		return bytes.Contains(chunk, []byte(`"type":"message_stop"`))
	case sdktranslator.FormatOpenAIResponse:
		return bytes.Contains(chunk, []byte(`"type":"response.completed"`)) || bytes.Contains(chunk, []byte(`"type":"response.incomplete"`))
	default:
		return false
	}
}

func openAICompatRequestedImageCount(payload []byte, contentType string) int64 {
	if len(payload) == 0 {
		return 1
	}
	if json.Valid(payload) {
		if n := ojson.GetBytesNoCopy(payload, "n").Int(); n > 1 {
			return n
		}
		return 1
	}
	mediaType, params, errParse := mime.ParseMediaType(contentType)
	if errParse != nil || !strings.HasPrefix(strings.ToLower(strings.TrimSpace(mediaType)), "multipart/") {
		return 1
	}
	boundary := strings.TrimSpace(params["boundary"])
	if boundary == "" {
		return 1
	}
	reader := multipart.NewReader(bytes.NewReader(payload), boundary)
	for {
		part, errNext := reader.NextPart()
		if errNext != nil {
			break
		}
		if part.FormName() == "n" {
			raw, errRead := io.ReadAll(io.LimitReader(part, 32))
			_ = part.Close()
			if errRead == nil {
				if n, errConv := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64); errConv == nil && n > 1 {
					return n
				}
			}
			return 1
		}
		_ = part.Close()
	}
	return 1
}

func openAICompatImageEndpointPath(opts cliproxyexecutor.Options) string {
	if opts.SourceFormat.String() != openAICompatImageHandlerType {
		return ""
	}
	path := helps.PayloadRequestPath(opts)
	if strings.HasSuffix(path, "/images/edits") {
		return openAICompatImagesEditsPath
	}
	if strings.HasSuffix(path, "/images/generations") {
		return openAICompatImagesGenerationsPath
	}
	return openAICompatDefaultImageEndpoint
}

func prepareOpenAICompatImagesPayload(payload []byte, model string, contentType string, stream bool) ([]byte, string, error) {
	model = strings.TrimSpace(model)
	contentType = strings.TrimSpace(contentType)
	if json.Valid(payload) {
		doc := ojson.NewDoc(payload)
		if model != "" {
			helps.SetStringIfDifferentDoc(doc, "model", model)
		}
		if stream {
			helps.SetBoolIfDifferentDoc(doc, "stream", true)
		} else {
			_ = doc.Delete("stream")
		}
		return doc.Bytes(), "application/json", nil
	}

	mediaType, params, errParse := mime.ParseMediaType(contentType)
	if errParse != nil || !strings.HasPrefix(strings.ToLower(strings.TrimSpace(mediaType)), "multipart/") {
		return payload, contentType, nil
	}
	boundary := strings.TrimSpace(params["boundary"])
	if boundary == "" {
		return nil, "", fmt.Errorf("multipart boundary is missing")
	}
	return rewriteOpenAICompatImagesMultipartPayload(payload, model, boundary, stream)
}

func cloneOpenAICompatMIMEHeader(src textproto.MIMEHeader) textproto.MIMEHeader {
	dst := make(textproto.MIMEHeader, len(src))
	for key, values := range src {
		dst[key] = append([]string(nil), values...)
	}
	return dst
}

func rewriteOpenAICompatImagesMultipartPayload(payload []byte, model string, boundary string, stream bool) ([]byte, string, error) {
	reader := multipart.NewReader(bytes.NewReader(payload), boundary)
	form, errRead := reader.ReadForm(openAICompatMultipartMemory)
	if errRead != nil {
		return nil, "", fmt.Errorf("read multipart form failed: %w", errRead)
	}
	defer func() {
		if errRemove := form.RemoveAll(); errRemove != nil {
			log.Errorf("openai compat executor: remove multipart form files error: %v", errRemove)
		}
	}()

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if model != "" {
		if errWrite := writer.WriteField("model", model); errWrite != nil {
			return nil, "", fmt.Errorf("write model field failed: %w", errWrite)
		}
	}
	if stream {
		if errWrite := writer.WriteField("stream", "true"); errWrite != nil {
			return nil, "", fmt.Errorf("write stream field failed: %w", errWrite)
		}
	}
	for key, values := range form.Value {
		if key == "model" || key == "stream" {
			continue
		}
		for _, value := range values {
			if errWrite := writer.WriteField(key, value); errWrite != nil {
				return nil, "", fmt.Errorf("write form field %s failed: %w", key, errWrite)
			}
		}
	}
	for key, files := range form.File {
		for _, fileHeader := range files {
			if fileHeader == nil {
				continue
			}
			header := cloneOpenAICompatMIMEHeader(fileHeader.Header)
			header.Set("Content-Disposition", multipart.FileContentDisposition(key, fileHeader.Filename))
			if header.Get("Content-Type") == "" {
				header.Set("Content-Type", "application/octet-stream")
			}
			part, errCreate := writer.CreatePart(header)
			if errCreate != nil {
				return nil, "", fmt.Errorf("create file field %s failed: %w", key, errCreate)
			}
			src, errOpen := fileHeader.Open()
			if errOpen != nil {
				return nil, "", fmt.Errorf("open upload file failed: %w", errOpen)
			}
			_, errCopy := io.Copy(part, src)
			if errClose := src.Close(); errClose != nil {
				log.Errorf("openai compat executor: close upload file error: %v", errClose)
				if errCopy == nil {
					errCopy = errClose
				}
			}
			if errCopy != nil {
				return nil, "", fmt.Errorf("copy upload file failed: %w", errCopy)
			}
		}
	}
	if errClose := writer.Close(); errClose != nil {
		return nil, "", fmt.Errorf("close multipart writer failed: %w", errClose)
	}
	return body.Bytes(), writer.FormDataContentType(), nil
}

func (e *OpenAICompatExecutor) applyPromptCacheKey(ctx context.Context, auth *cliproxyauth.Auth, from sdktranslator.Format, baseModel string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, translated []byte) ([]byte, error) {
	return e.applyPromptCacheKeyWithCompat(ctx, auth, e.resolveCompatConfig(auth, req), from, baseModel, req, opts, translated)
}

func (e *OpenAICompatExecutor) applyPromptCacheKeyWithCompat(ctx context.Context, auth *cliproxyauth.Auth, compat *config.OpenAICompatibility, from sdktranslator.Format, baseModel string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, translated []byte) ([]byte, error) {
	if compat == nil || !compat.SupportPromptCacheKey {
		return translated, nil
	}
	doc := ojson.NewDoc(translated)
	if errCacheKey := e.applyPromptCacheKeyWithCompatDoc(ctx, auth, compat, from, baseModel, req, opts, doc); errCacheKey != nil {
		return translated, errCacheKey
	}
	return doc.Bytes(), nil
}

func (e *OpenAICompatExecutor) applyPromptCacheKeyWithCompatDoc(ctx context.Context, auth *cliproxyauth.Auth, compat *config.OpenAICompatibility, from sdktranslator.Format, baseModel string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, doc *ojson.Doc) error {
	if doc == nil || compat == nil || !compat.SupportPromptCacheKey {
		return nil
	}

	for _, payload := range [][]byte{req.Payload, opts.OriginalRequest} {
		if promptCacheKey := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "prompt_cache_key").String()); promptCacheKey != "" {
			helps.SetStringIfDifferentDoc(doc, "prompt_cache_key", promptCacheKey)
			return nil
		}
	}
	if promptCacheKey := strings.TrimSpace(doc.Get("prompt_cache_key").String()); promptCacheKey != "" {
		helps.SetStringIfDifferentDoc(doc, "prompt_cache_key", promptCacheKey)
		return nil
	}

	modelName := strings.TrimSpace(doc.Get("model").String())
	if modelName == "" {
		modelName = baseModel
	}
	if sourceFormatEqual(from, sdktranslator.FormatClaude) {
		cached, ok, errCache := helps.ClaudeCodePromptCache(ctx, modelName, req.Payload, opts.Headers)
		if errCache != nil {
			return errCache
		}
		if ok {
			helps.SetStringIfDifferentDoc(doc, "prompt_cache_key", cached.ID)
			return nil
		}
	}

	sessionID := helps.ProviderSessionUUID(e.provider, opts.Metadata, req.Metadata)
	if sessionID == "" {
		return nil
	}
	provider := strings.TrimSpace(e.provider)
	if provider == "" {
		provider = strings.TrimSpace(compat.Name)
	}
	identity := strings.Join([]string{
		"cli-proxy-api:openai-compat:prompt-cache",
		strings.ToLower(provider),
		strings.ToLower(modelName),
		strings.ToLower(strings.TrimSpace(from.String())),
		sessionID,
	}, "\x00")
	promptCacheKey := uuid.NewSHA1(uuid.NameSpaceOID, []byte(identity)).String()
	helps.SetStringIfDifferentDoc(doc, "prompt_cache_key", promptCacheKey)
	return nil
}

func (e *OpenAICompatExecutor) resolveCredentials(auth *cliproxyauth.Auth) (baseURL, apiKey string) {
	if auth == nil {
		return "", ""
	}
	if auth.Attributes != nil {
		baseURL = strings.TrimSpace(auth.Attributes["base_url"])
		apiKey = strings.TrimSpace(auth.Attributes["api_key"])
	}
	return
}

func (e *OpenAICompatExecutor) resolveCompatConfig(auth *cliproxyauth.Auth, req cliproxyexecutor.Request) *config.OpenAICompatibility {
	if auth == nil || e.cfg == nil {
		return nil
	}
	if e.cfg.Home.Enabled {
		// Home excludes provider credentials from the global configuration. These
		// non-secret options belong to the credential selected for this attempt.
		var options struct {
			SupportPromptCacheKey bool                              `json:"support-prompt-cache-key"`
			Models                []config.OpenAICompatibilityModel `json:"models"`
		}
		present := false
		if rawOptions, exists := auth.Metadata["credential_options"]; exists {
			if data, errMarshal := json.Marshal(rawOptions); errMarshal == nil {
				present = json.Unmarshal(data, &options) == nil
			}
		}
		if raw, exists := auth.Attributes["support_prompt_cache_key"]; exists {
			if value, errParse := strconv.ParseBool(raw); errParse == nil {
				options.SupportPromptCacheKey = value
				present = true
			}
		}
		if model, ok := cliproxyauth.ResolvedHomeModelOptions(req); ok {
			options.Models = []config.OpenAICompatibilityModel{model}
			present = true
		}
		if present {
			return &config.OpenAICompatibility{
				Name:                  auth.Attributes["compat_name"],
				SupportPromptCacheKey: options.SupportPromptCacheKey,
				Models:                options.Models,
			}
		}
	}
	if auth.AuthSourceKind() == cliproxyauth.AuthSourceConfig && auth.Attributes != nil {
		if rawIndex := strings.TrimSpace(auth.Attributes["config_index"]); rawIndex != "" {
			configIndex, errIndex := strconv.Atoi(rawIndex)
			if errIndex == nil && configIndex >= 0 && configIndex < len(e.cfg.OpenAICompatibility) {
				compat := &e.cfg.OpenAICompatibility[configIndex]
				if !compat.Disabled {
					return compat
				}
			}
		}
	}
	candidates := make([]string, 0, 3)
	if auth.Attributes != nil {
		if v := strings.TrimSpace(auth.Attributes["compat_name"]); v != "" {
			candidates = append(candidates, v)
		}
		if v := strings.TrimSpace(auth.Attributes["provider_key"]); v != "" {
			candidates = append(candidates, v)
		}
	}
	if v := strings.TrimSpace(auth.Provider); v != "" {
		candidates = append(candidates, v)
	}
	for i := range e.cfg.OpenAICompatibility {
		compat := &e.cfg.OpenAICompatibility[i]
		if compat.Disabled {
			continue
		}
		for _, candidate := range candidates {
			if candidate != "" && strings.EqualFold(strings.TrimSpace(candidate), compat.Name) {
				return compat
			}
		}
	}
	return nil
}

func stripOpenAICompatProviderUnsupportedFields(provider string, compat *config.OpenAICompatibility, payload []byte) []byte {
	if isKimiOpenAICompatProvider(provider, compat) {
		payload = normalizeKimiMessageRoles(stripKimiUnsupportedFields(payload))
		return stripKimiFixedSamplingFields(payload, ojson.GetBytes(payload, "model").String())
	}
	return payload
}

func isKimiOpenAICompatProvider(provider string, compat *config.OpenAICompatibility) bool {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if strings.Contains(provider, "kimi") || strings.Contains(provider, "moonshot") {
		return true
	}
	if compat == nil {
		return false
	}
	name := strings.ToLower(strings.TrimSpace(compat.Name))
	if strings.Contains(name, "kimi") || strings.Contains(name, "moonshot") {
		return true
	}
	baseURL := strings.ToLower(strings.TrimSpace(compat.BaseURL))
	return strings.Contains(baseURL, "moonshot") || strings.Contains(baseURL, "kimi")
}

func (e *OpenAICompatExecutor) overrideModel(payload []byte, model string) []byte {
	if len(payload) == 0 || model == "" {
		return payload
	}
	return helps.SetStringIfDifferent(payload, "model", model)
}

// Xiaomi MiMo-V series model that requires reasoning_content preservation in
// multi-turn tool-call conversations.
// Matching pattern: model name contains "mimo-v" (case-insensitive).
func isMiMoModel(model string) bool {
	return strings.Contains(strings.ToLower(model), "mimo-v")
}

// isDeepSeekModel reports whether the model name refers to a DeepSeek model.
func isDeepSeekModel(model string) bool {
	return strings.Contains(strings.ToLower(strings.TrimSpace(model)), "deepseek")
}

// stripDeepSeekUnsupportedFields removes DeepSeek-specific top-level fields that are
// not supported by generic OpenAI-compatible providers.
// Fields removed: reasoning, reasoningSummary, include, verbosity, interleaved, reasoning_effort
// The "thinking" field is preserved as it's used by the thinking system.
func stripDeepSeekUnsupportedFields(body []byte) []byte {
	if len(body) == 0 || !ojson.ValidBytes(body) {
		return body
	}
	fields := []string{"reasoning", "reasoningSummary", "include", "verbosity", "interleaved", "reasoning_effort"}
	out := body
	for _, field := range fields {
		if ojson.GetBytes(out, field).Exists() {
			updated, err := ojson.DeleteBytes(out, field)
			if err == nil {
				out = updated
			}
		}
	}
	return out
}

// isMistralProvider reports whether the provider identifier corresponds to Mistral.
func isMistralProvider(provider string) bool {
	p := strings.ToLower(strings.TrimSpace(provider))
	return p == "mistral" || p == "mistral.ai"
}

// normalizeMistralReasoningEffort forces reasoning_effort to "high" for models
// whose name contains "mistral". Mistral models only accept "high" or "none"
// and reject values like "medium" or "low".
func normalizeMistralReasoningEffort(model string, body []byte) []byte {
	if !strings.Contains(strings.ToLower(strings.TrimSpace(model)), "mistral") {
		return body
	}
	if len(body) == 0 || !ojson.ValidBytes(body) {
		return body
	}
	effort := ojson.GetBytes(body, "reasoning_effort")
	if !effort.Exists() || effort.String() == "high" {
		return body
	}
	if updated, err := ojson.SetBytes(body, "reasoning_effort", "high"); err == nil {
		return updated
	}
	return body
}

// resolveReasoningEffortConflict resolves conflicts between the "reasoning" object
// and the "reasoning_effort" string field. When both exist, "reasoning" is removed
// to avoid sending conflicting signals to the upstream provider.
func resolveReasoningEffortConflict(body []byte) []byte {
	if len(body) == 0 || !ojson.ValidBytes(body) {
		return body
	}
	hasReasoning := ojson.GetBytes(body, "reasoning").Exists()
	hasReasoningEffort := ojson.GetBytes(body, "reasoning_effort").Exists()
	if hasReasoning && hasReasoningEffort {
		updated, err := ojson.DeleteBytes(body, "reasoning")
		if err == nil {
			return updated
		}
	}
	return body
}

// isOpenCodeZenProvider reports whether the base URL points to the
// opencode.ai/zen/ gateway. The Zen gateway routes to upstream providers
// (e.g. MiniMax) that only accept "adaptive" or "disabled" for thinking.type
// and reject "enabled".
func isOpenCodeZenProvider(baseURL string) bool {
	lower := strings.ToLower(strings.TrimSpace(baseURL))
	return strings.Contains(lower, "opencode.ai/zen/")
}

// needsToolCallIDNormalization reports whether the model requires 9-char alphanumeric
// tool call ID normalization (NVIDIA, Mistral-Medium-3.5).
func needsToolCallIDNormalization(model string, compat *config.OpenAICompatibility) bool {
	lower := strings.ToLower(strings.TrimSpace(model))
	if strings.Contains(lower, "mistral-medium-3.5") || strings.Contains(lower, "mistralai/") {
		return true
	}
	if compat != nil {
		name := strings.ToLower(compat.Name)
		if strings.Contains(name, "nvidia") || strings.Contains(name, "nvapi") {
			return true
		}
	}
	return false
}

// isNVIDIACompatProvider reports whether the provider is an NVIDIA endpoint.
func isNVIDIACompatProvider(compat *config.OpenAICompatibility) bool {
	if compat == nil {
		return false
	}
	name := strings.ToLower(compat.Name)
	return strings.Contains(name, "nvidia") || strings.Contains(name, "nvapi")
}

// applyNVIDIAMaxTokensReduction reduces max_tokens by 2 for NVIDIA endpoints.
// NVIDIA reserves 2 tokens for internal use.
func applyNVIDIAMaxTokensReduction(body []byte) []byte {
	if !ojson.ValidBytes(body) {
		return body
	}
	mt := ojson.GetBytes(body, "max_tokens")
	if !mt.Exists() || mt.Int() < 3 {
		return body
	}
	next, err := ojson.SetBytes(body, "max_tokens", mt.Int()-2)
	if err != nil {
		return body
	}
	return next
}

// SenseNova rejects the whole request with 400 when max_tokens falls outside this range.
const (
	sensenovaMinMaxTokens int64 = 1
	sensenovaMaxMaxTokens int64 = 65536
)

// isSensenovaCompatProvider reports whether the provider is a SenseNova endpoint.
func isSensenovaCompatProvider(compat *config.OpenAICompatibility) bool {
	if compat == nil {
		return false
	}
	return strings.Contains(strings.ToLower(compat.Name), "sensenova")
}

// applySensenovaMaxTokensClamp clamps max_tokens into the range SenseNova accepts.
// A non-numeric or absent max_tokens is left untouched so the upstream default applies.
func applySensenovaMaxTokensClamp(body []byte) []byte {
	if !ojson.ValidBytes(body) {
		return body
	}
	mt := ojson.GetBytes(body, "max_tokens")
	if mt.Type != ojson.Number {
		return body
	}
	requested := mt.Int()
	clamped := requested
	if clamped < sensenovaMinMaxTokens {
		clamped = sensenovaMinMaxTokens
	}
	if clamped > sensenovaMaxMaxTokens {
		clamped = sensenovaMaxMaxTokens
	}
	if clamped == requested {
		return body
	}
	next, err := ojson.SetBytes(body, "max_tokens", clamped)
	if err != nil {
		return body
	}
	return next
}

// sanitizeEmptyToolFunctionNames drops malformed tool declarations and tool-call
// references across every wire shape this executor can emit to an
// OpenAI-compatible upstream:
//
//   - tools[].function.name (Chat Completions), tools[].name (flat/Responses-style),
//     and tools[].custom.name (Responses "custom" tool variant). The effective name is
//     the first non-empty of function.name / name / custom.name; entries whose effective
//     name is empty or whitespace are dropped. Named declarations are preserved without
//     adding call-only fields such as function.arguments. If no tools remain the tools
//     field is removed entirely.
//   - messages[].tool_calls[].function.name (Chat Completions assistant replay): entries
//     with an empty/whitespace function name are dropped, mirroring sanitizeSensenovaToolCalls
//     but applied unconditionally so every openai-compatible provider is protected.
//   - input[] items shaped like the Responses API (type function_call / custom_tool_call)
//     whose name is empty or whitespace are dropped.
//
// Some OpenAI-compatible routers (e.g. Upstage Solar and other gateways behind the
// minpeter proxy) reject such requests with `Invalid function name: ”` or “ `name`
// must be non-empty “, which silently breaks otherwise valid tool calls/tool catalogs.
func sanitizeEmptyToolFunctionNames(body []byte) []byte {
	if !ojson.ValidBytes(body) {
		return body
	}
	body = sanitizeEmptyToolDeclarations(body)
	body = sanitizeEmptyToolCallMessages(body)
	body = sanitizeEmptyResponsesFunctionCallItems(body)
	return body
}

// toolEffectiveName resolves a tool declaration's name across every wire shape:
// the nested Chat Completions form (function.name), the flat Responses-style form
// (name), and the Responses "custom" tool form (custom.name). The first non-empty
// candidate wins.
func toolEffectiveName(tool ojson.Result) string {
	if name := strings.TrimSpace(tool.Get("function.name").String()); name != "" {
		return name
	}
	if name := strings.TrimSpace(tool.Get("name").String()); name != "" {
		return name
	}
	return strings.TrimSpace(tool.Get("custom.name").String())
}

// sanitizeEmptyToolDeclarations drops tools[] entries whose effective name (see
// toolEffectiveName) is empty or whitespace. If every entry is dropped, the tools
// field itself is removed.
func sanitizeEmptyToolDeclarations(body []byte) []byte {
	if !ojson.ValidBytes(body) {
		return body
	}
	tools := ojson.GetBytes(body, "tools")
	if !tools.IsArray() {
		return body
	}

	out := body
	kept := make([]string, 0, len(tools.Array()))
	changed := false
	for _, tool := range tools.Array() {
		if toolEffectiveName(tool) == "" {
			changed = true
			continue
		}
		kept = append(kept, tool.Raw)
	}
	if !changed {
		return body
	}
	if len(kept) == 0 {
		next, err := ojson.DeleteBytes(out, "tools")
		if err != nil {
			return body
		}
		return next
	}
	next, err := ojson.SetRawBytes(out, "tools", []byte("["+strings.Join(kept, ",")+"]"))
	if err != nil {
		return body
	}
	return next
}

// sanitizeEmptyToolCallMessages drops messages[].tool_calls[] entries whose
// function.name is empty or whitespace. Unlike sanitizeSensenovaToolCalls, it does
// not attempt orphaned tool-result cleanup and applies unconditionally to every
// openai-compatible provider, not just SenseNova.
func sanitizeEmptyToolCallMessages(body []byte) []byte {
	if !ojson.ValidBytes(body) {
		return body
	}
	messages := ojson.GetBytes(body, "messages")
	if !messages.IsArray() {
		return body
	}

	out := body
	for msgIdx, msg := range messages.Array() {
		toolCalls := msg.Get("tool_calls")
		if !toolCalls.IsArray() {
			continue
		}
		calls := toolCalls.Array()
		kept := make([]string, 0, len(calls))
		changed := false
		for _, call := range calls {
			if strings.TrimSpace(call.Get("function.name").String()) == "" {
				changed = true
				continue
			}
			kept = append(kept, call.Raw)
		}
		if !changed {
			continue
		}
		path := fmt.Sprintf("messages.%d.tool_calls", msgIdx)
		var next []byte
		var err error
		if len(kept) == 0 {
			next, err = ojson.DeleteBytes(out, path)
		} else {
			next, err = ojson.SetRawBytes(out, path, []byte("["+strings.Join(kept, ",")+"]"))
		}
		if err != nil {
			return body
		}
		out = next
	}
	return out
}

// sanitizeEmptyMessageContent repairs messages[].content values that strict
// OpenAI-compatible upstreams reject with 400 invalid_value ("either a string
// or a non-empty array of text parts, or null on an assistant message only").
// Such values appear when a translator drops every part of a message (for
// example a Responses input message whose only parts are unsupported) and
// leaves `content: []`, or when a client sends null/missing content.
//   - assistant with tool_calls: an empty array becomes null (null/missing is valid).
//   - assistant with reasoning_content only: content becomes an empty string.
//   - assistant with neither: the message is dropped.
//   - tool: content becomes an empty string so the result keeps its pairing.
//   - any other role: the message is dropped.
//
// Valid values, including empty strings, are left untouched.
func sanitizeEmptyMessageContent(body []byte) []byte {
	if !ojson.ValidBytes(body) {
		return body
	}
	messages := ojson.GetBytes(body, "messages")
	if !messages.IsArray() {
		return body
	}

	msgs := messages.Array()
	out := body
	for i := len(msgs) - 1; i >= 0; i-- {
		msg := msgs[i]
		content := msg.Get("content")
		if content.Exists() && content.Type != ojson.Null && (!content.IsArray() || len(content.Array()) > 0) {
			continue
		}
		role := strings.ToLower(strings.TrimSpace(msg.Get("role").String()))
		contentPath := fmt.Sprintf("messages.%d.content", i)
		toolCalls := msg.Get("tool_calls")
		var next []byte
		var err error
		switch {
		case role == "assistant" && toolCalls.IsArray() && len(toolCalls.Array()) > 0:
			if !content.IsArray() {
				// Missing or null content is valid next to tool_calls.
				continue
			}
			next, err = ojson.SetRawBytes(out, contentPath, []byte("null"))
		case role == "assistant" && strings.TrimSpace(msg.Get("reasoning_content").String()) != "":
			next, err = ojson.SetBytes(out, contentPath, "")
		case role == "tool":
			next, err = ojson.SetBytes(out, contentPath, "")
		default:
			next, err = ojson.DeleteBytes(out, fmt.Sprintf("messages.%d", i))
		}
		if err != nil {
			return body
		}
		out = next
	}
	return out
}

// dropOrphanOpenAIToolResults removes `role:"tool"` messages whose tool_call_id
// has no matching tool_calls[].id in any assistant message. Strict upstreams
// (e.g. MiniMax) reject the whole request with 400 error 2013 — "tool result's
// tool id ... not found" — when the replayed history contains such an orphan,
// typically produced when a sanitizer drops a tool call while its paired
// result message survives, or when history is replayed across a provider
// switch. Orphans are removed in place; paired results are untouched. Results
// with an empty tool_call_id are kept because some clients legitimately omit
// the id and upstreams tolerate it.
func dropOrphanOpenAIToolResults(body []byte) []byte {
	if !ojson.ValidBytes(body) {
		return body
	}
	messages := ojson.GetBytes(body, "messages")
	if !messages.IsArray() {
		return body
	}

	msgs := messages.Array()
	known := make(map[string]struct{})
	for _, msg := range msgs {
		toolCalls := msg.Get("tool_calls")
		if !toolCalls.IsArray() {
			continue
		}
		for _, call := range toolCalls.Array() {
			if id := strings.TrimSpace(call.Get("id").String()); id != "" {
				known[id] = struct{}{}
			}
		}
	}

	out := body
	for i := len(msgs) - 1; i >= 0; i-- {
		msg := msgs[i]
		if !strings.EqualFold(msg.Get("role").String(), "tool") {
			continue
		}
		id := strings.TrimSpace(msg.Get("tool_call_id").String())
		if id == "" {
			continue
		}
		if _, ok := known[id]; ok {
			continue
		}
		next, err := ojson.DeleteBytes(out, fmt.Sprintf("messages.%d", i))
		if err != nil {
			return body
		}
		out = next
	}
	return out
}

// sanitizeEmptyResponsesFunctionCallItems drops input[] items shaped like the
// Responses API function-call replay (type function_call / custom_tool_call) whose
// name is empty or whitespace. Other input item types are left untouched.
func sanitizeEmptyResponsesFunctionCallItems(body []byte) []byte {
	if !ojson.ValidBytes(body) {
		return body
	}
	input := ojson.GetBytes(body, "input")
	if !input.IsArray() {
		return body
	}

	items := input.Array()
	kept := make([]string, 0, len(items))
	changed := false
	for _, item := range items {
		itemType := strings.TrimSpace(item.Get("type").String())
		if (itemType == "function_call" || itemType == "custom_tool_call") && strings.TrimSpace(item.Get("name").String()) == "" {
			changed = true
			continue
		}
		kept = append(kept, item.Raw)
	}
	if !changed {
		return body
	}
	if len(kept) == 0 {
		next, err := ojson.DeleteBytes(body, "input")
		if err != nil {
			return body
		}
		return next
	}
	next, err := ojson.SetRawBytes(body, "input", []byte("["+strings.Join(kept, ",")+"]"))
	if err != nil {
		return body
	}
	return next
}

// sanitizeSensenovaToolCalls repairs the tool_calls SenseNova rejects with 400: an entry
// without a function name is dropped, and empty or missing arguments become "{}". A message
// left without any tool call loses the field entirely. Every other field is preserved.
func sanitizeSensenovaToolCalls(body []byte) []byte {
	if !ojson.ValidBytes(body) {
		return body
	}
	messages := ojson.GetBytes(body, "messages")
	if !messages.IsArray() {
		return body
	}

	// Pass 1: drop tool calls with an empty/whitespace function name and
	// remember their ids so the orphaned tool result messages can be removed.
	droppedIDs := map[string]bool{}
	out := body
	for msgIdx, msg := range messages.Array() {
		toolCalls := msg.Get("tool_calls")
		if !toolCalls.IsArray() {
			continue
		}
		calls := toolCalls.Array()
		kept := make([]string, 0, len(calls))
		changed := false
		for _, call := range calls {
			if strings.TrimSpace(call.Get("function.name").String()) == "" {
				if id := call.Get("id").String(); id != "" {
					droppedIDs[id] = true
				}
				changed = true
				continue
			}
			raw := call.Raw
			if args := call.Get("function.arguments"); !args.Exists() || strings.TrimSpace(args.String()) == "" {
				repaired, errSet := ojson.Set(raw, "function.arguments", "{}")
				if errSet != nil {
					return body
				}
				raw = repaired
				changed = true
			}
			kept = append(kept, raw)
		}
		if !changed {
			continue
		}
		path := fmt.Sprintf("messages.%d.tool_calls", msgIdx)
		var next []byte
		var err error
		if len(kept) == 0 {
			next, err = ojson.DeleteBytes(out, path)
		} else {
			next, err = ojson.SetRawBytes(out, path, []byte("["+strings.Join(kept, ",")+"]"))
		}
		if err != nil {
			return body
		}
		out = next
	}

	// Pass 2: drop tool result messages whose tool_call_id references a dropped
	// tool call. Otherwise the upstream rejects the orphaned output with
	// "No function call found for function call output with call_id ...".
	if len(droppedIDs) == 0 {
		return out
	}
	updated := ojson.GetBytes(out, "messages")
	if !updated.IsArray() {
		return out
	}
	msgs := updated.Array()
	removed := false
	for i := len(msgs) - 1; i >= 0; i-- {
		msg := msgs[i]
		if !strings.EqualFold(msg.Get("role").String(), "tool") {
			continue
		}
		if !droppedIDs[msg.Get("tool_call_id").String()] {
			continue
		}
		var err error
		out, err = ojson.DeleteBytes(out, fmt.Sprintf("messages.%d", i))
		if err != nil {
			return body
		}
		removed = true
	}
	if !removed {
		return out
	}
	return out
}

// applyMiMoReasoningBackfill ensures reasoning_content is preserved or backfilled
// for assistant messages that contain tool_calls, as required by Xiaomi MiMo-V models.
// See: https://platform.xiaomimimo.com/docs/en-US/usage-guide/passing-back-reasoning_content
func applyMiMoReasoningBackfill(body []byte) []byte {
	out, _, err := normalizeOpenAIToolCallReasoningContentWithOptions(body, openAIReasoningNormalizationOptions{
		forceForProvider:     true,
		requireExistingChain: false,
	})
	if err != nil {
		log.Debugf("openai compat executor: mimo reasoning backfill error: %v", err)
		return body
	}
	return out
}

// normalizeDeltaContentArray normalizes SSE streaming delta content.
// When delta.content is an array (e.g., from providers that send content parts),
// extracts only "text" type parts and joins them into a single string,
// stripping "thinking" and other non-text parts.
func normalizeDeltaContentArray(line []byte) []byte {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return line
	}
	// Leave non-data lines unchanged
	if !bytes.HasPrefix(trimmed, []byte("data:")) {
		return line
	}
	jsonPart := trimmed[len("data:"):]
	jsonTrimmed := bytes.TrimSpace(jsonPart)
	// Leave [DONE] unchanged
	if string(jsonTrimmed) == "[DONE]" {
		return line
	}
	if !ojson.ValidBytes(jsonTrimmed) {
		return line
	}
	choices := ojson.GetBytes(jsonTrimmed, "choices")
	if !choices.Exists() || !choices.IsArray() || len(choices.Array()) == 0 {
		return line
	}

	modified := false
	out := jsonTrimmed
	for ci, choice := range choices.Array() {
		content := choice.Get("delta.content")
		if !content.Exists() {
			continue
		}
		// String content: leave as-is
		if content.Type == ojson.String {
			continue
		}
		// Array content: normalize
		if !content.IsArray() {
			continue
		}
		var textParts []string
		for _, item := range content.Array() {
			itemType := item.Get("type").String()
			if itemType == "text" {
				t := item.Get("text").String()
				if t != "" {
					textParts = append(textParts, t)
				}
			}
			// Skip "thinking" and other non-text types
		}
		combined := strings.Join(textParts, "")
		next, err := ojson.SetBytes(out, fmt.Sprintf("choices.%d.delta.content", ci), combined)
		if err != nil {
			continue
		}
		out = next
		modified = true
	}
	if !modified {
		return line
	}
	prefix := "data: "
	return append([]byte(prefix), out...)
}

// fixMistralMessageOrder ensures the last message before a new user turn
// has proper Mistral prefix semantics:
//   - If the last message is assistant without a prefix field → add prefix=true
//   - If the last message is assistant with prefix=false → append a placeholder user message
//   - Otherwise → leave unchanged
func (e *OpenAICompatExecutor) fixMistralMessageOrder(payload []byte) []byte {
	if len(payload) == 0 || !ojson.ValidBytes(payload) {
		return payload
	}
	messages := ojson.GetBytes(payload, "messages")
	if !messages.Exists() || !messages.IsArray() || len(messages.Array()) == 0 {
		return payload
	}
	msgs := messages.Array()
	lastMsg := msgs[len(msgs)-1]
	lastRole := strings.TrimSpace(lastMsg.Get("role").String())
	if lastRole != "assistant" {
		return payload
	}
	prefix := lastMsg.Get("prefix")
	if prefix.Exists() {
		if prefix.Type == ojson.True {
			// Already has prefix=true
			return payload
		}
		// prefix=false: append placeholder user message
		placeholder := []byte(`{"role":"user","content":"."}`)
		existing := messages.Raw
		newMessages := existing[:len(existing)-1] + "," + string(placeholder) + "]"
		next, err := ojson.SetRawBytes(payload, "messages", []byte(newMessages))
		if err != nil {
			return payload
		}
		return next
	}
	// No prefix field: add prefix=true to last assistant message
	next, err := ojson.SetBytes(payload, fmt.Sprintf("messages.%d.prefix", len(msgs)-1), true)
	if err != nil {
		return payload
	}
	return next
}

// normalizeToolResultIDsToString ensures all tool-related id fields in the
// request payload are JSON strings.  Some clients send numeric or null id
// values which upstream providers (e.g. north-mini-code-free) reject with
// "A tool result's output's id field must be a string".
//
// The function inspects both the chat-completions format (messages array)
// and the responses format (input array) and coerces non-string id/call_id/
// tool_call_id fields to their string representation via ojson.
func normalizeToolResultIDsToString(body []byte) []byte {
	if len(body) == 0 || !ojson.ValidBytes(body) {
		return body
	}
	out := body

	// --- Chat completions format: messages array ---
	messages := ojson.GetBytes(out, "messages")
	if messages.Exists() && messages.IsArray() {
		for msgIdx, msg := range messages.Array() {
			// tool role messages: ensure tool_call_id is a string
			if msg.Get("role").String() == "tool" {
				tcID := msg.Get("tool_call_id")
				if tcID.Exists() && tcID.Type != ojson.String {
					path := fmt.Sprintf("messages.%d.tool_call_id", msgIdx)
					out, _ = ojson.SetBytes(out, path, tcID.String())
				}
			}
			// assistant messages with tool_calls: ensure each tool call id is a string
			toolCalls := msg.Get("tool_calls")
			if toolCalls.Exists() && toolCalls.IsArray() {
				for callIdx, call := range toolCalls.Array() {
					idVal := call.Get("id")
					if idVal.Exists() && idVal.Type != ojson.String {
						path := fmt.Sprintf("messages.%d.tool_calls.%d.id", msgIdx, callIdx)
						out, _ = ojson.SetBytes(out, path, idVal.String())
					}
				}
			}
		}
	}

	// --- Responses format: input array ---
	input := ojson.GetBytes(out, "input")
	if input.Exists() && input.IsArray() {
		for itemIdx, item := range input.Array() {
			itemType := item.Get("type").String()
			if itemType == "function_call" || itemType == "function_call_output" {
				for _, field := range []string{"id", "call_id"} {
					val := item.Get(field)
					if val.Exists() && val.Type != ojson.String {
						path := fmt.Sprintf("input.%d.%s", itemIdx, field)
						out, _ = ojson.SetBytes(out, path, val.String())
					}
				}
			}
		}
	}

	return out
}

func openAICompatErrorEvent(eventName string) bool {

	return strings.EqualFold(eventName, "error") || strings.EqualFold(eventName, "response.error") || strings.EqualFold(eventName, "response.failed")
}

var openAICompatBracketedStatusRe = regexp.MustCompile(`\[(4[0-9]{2}|5[0-9]{2})\]`)

// openAICompatEmbeddedStatusFromMessage recovers an upstream status embedded in the
// error message text (e.g. "Streaming response failed: [504] Upstream idle timeout
// exceeded"). Gateways that surface upstream failures as in-stream error events often
// omit a machine-readable status field; without this recovery the conductor only sees
// the 502 fallback guess and consumes the retry budget instead of retrying same-model
// credentials first for budget-preserving statuses (429/503/504).
func openAICompatEmbeddedStatusFromMessage(payload []byte) int {
	for _, path := range []string{"error.message", "response.error.message", "message"} {
		message := ojson.GetBytes(payload, path).String()
		if message == "" {
			continue
		}
		for _, match := range openAICompatBracketedStatusRe.FindAllString(message, -1) {
			status, errConv := strconv.Atoi(strings.Trim(match, "[]"))
			if errConv == nil && status >= http.StatusBadRequest && status <= 599 {
				return status
			}
		}
	}
	return 0
}

func openAICompatChunkHasFinishReason(payload []byte) bool {
	for _, choice := range ojson.GetBytesNoCopy(payload, "choices").Array() {
		if reason := choice.Get("finish_reason"); reason.Exists() && reason.Type != ojson.Null && strings.TrimSpace(reason.String()) != "" {
			return true
		}
	}
	return false
}

func openAICompatStreamDataError(payload []byte, eventName string) (statusErr, bool) {
	if len(payload) == 0 || !json.Valid(payload) {
		return statusErr{}, false
	}
	payloadType := ojson.GetBytesNoCopy(payload, "type").String()
	hasError := false
	for _, path := range []string{"error", "response.error"} {
		errorNode := ojson.GetBytesNoCopy(payload, path)
		if errorNode.Exists() && errorNode.Raw != "null" {
			hasError = true
			break
		}
	}
	hasTopLevelErrorFields := ojson.GetBytesNoCopy(payload, "code").Exists() && ojson.GetBytesNoCopy(payload, "message").Exists()
	if !hasError && !strings.EqualFold(payloadType, "error") && !strings.EqualFold(payloadType, "response.error") && !strings.EqualFold(payloadType, "response.failed") &&
		!openAICompatErrorEvent(eventName) && !hasTopLevelErrorFields {
		return statusErr{}, false
	}

	status := 0
	for _, path := range []string{"status", "status_code", "error.status", "error.status_code", "response.error.status", "response.error.status_code"} {
		status = int(ojson.GetBytesNoCopy(payload, path).Int())
		if status >= http.StatusBadRequest && status <= 599 {
			break
		}
	}
	if status < http.StatusBadRequest || status > 599 {
		status = openAICompatEmbeddedStatusFromMessage(payload)
	}
	if status < http.StatusBadRequest || status > 599 {
		status = http.StatusBadGateway
	}
	return statusErr{code: status, msg: string(payload)}, true
}

func compactionExpandError(err error) error {
	if err == nil {
		return nil
	}
	var hookErr *helps.CompactionHookError
	if errors.As(err, &hookErr) {
		return hookErr
	}
	return statusErr{code: http.StatusBadRequest, msg: err.Error()}
}

type statusErr struct {
	code                         int
	msg                          string
	cause                        error
	retryAfter                   *time.Duration
	requestScoped                bool
	requestStop                  bool
	credentialScoped             bool
	unauthorizedRefreshAttempted bool
	alternateTokenUnauthorized   bool
	unclassifiedUnauthorized     bool
	terminalUnauthorized         bool
	streamTruncated              bool
	transientRateLimit           bool
	transientTransport           bool
	tosViolation                 bool
	validationRequired           bool
	tosPoolPaused                bool
	aicodeScopeMissing           bool
	tosAppealURL                 string
	tosAppealURLText             string
	// diagnostic is a content-free detail for logs only; it never reaches clients.
	diagnostic string
}

func (e statusErr) Error() string {
	if e.msg != "" {
		return e.msg
	}
	return fmt.Sprintf("status %d", e.code)
}
func (e statusErr) Unwrap() error                        { return e.cause }
func (e statusErr) StatusCode() int                      { return e.code }
func (e statusErr) Body() []byte                         { return []byte(e.msg) }
func (e statusErr) RetryAfter() *time.Duration           { return e.retryAfter }
func (e statusErr) IsRequestScoped() bool                { return e.requestScoped }
func (e statusErr) IsRequestStop() bool                  { return e.requestStop }
func (e statusErr) IsCredentialScoped() bool             { return e.credentialScoped }
func (e statusErr) IsUnauthorizedRefreshAttempted() bool { return e.unauthorizedRefreshAttempted }
func (e statusErr) IsAlternateTokenUnauthorized() bool   { return e.alternateTokenUnauthorized }
func (e statusErr) IsUnclassifiedUnauthorized() bool     { return e.unclassifiedUnauthorized }
func (e statusErr) IsTerminalUnauthorized() bool         { return e.terminalUnauthorized }

// LogDiagnostic lets upstream failure logs explain a sanitized client message.
func (e statusErr) LogDiagnostic() string { return e.diagnostic }

// IsStreamTruncated marks a locally synthesized failure for an accepted
// upstream stream that ended without its terminal frame.
func (e statusErr) IsStreamTruncated() bool { return e.streamTruncated }

// IsTransientRateLimit marks a transient per-model capacity/admission 429
// that must not be recorded as credential quota exhaustion.
func (e statusErr) IsTransientRateLimit() bool { return e.transientRateLimit }

// IsTerminalTOSViolation marks a 403 PERMISSION_DENIED carrying an ErrorInfo
// reason=TOS_VIOLATION. The conductor must deactivate the credential rather
// than cool it, so sibling credentials are not hammered during a sweep.
func (e statusErr) IsTerminalTOSViolation() bool { return e.tosViolation }

// IsAntigravityTOSPoolPaused marks the local protective 503 error returned
// while the Antigravity pool is paused after a TOS_VIOLATION.
func (e statusErr) IsAntigravityTOSPoolPaused() bool { return e.tosPoolPaused }

// TOSAppealMetadata exposes the operator-facing appeal detail extracted from
// the ErrorInfo metadata so the conductor can persist it on the auth record.
func (e statusErr) TOSAppealMetadata() map[string]string {
	if !e.tosViolation || (e.tosAppealURL == "" && e.tosAppealURLText == "") {
		return nil
	}
	meta := map[string]string{
		"tos_appeal_url":      e.tosAppealURL,
		"tos_appeal_url_text": e.tosAppealURLText,
	}
	return meta
}

// ErrorCode exposes the machine-readable classification for terminal TOS
// violations or transient non-credential failures so MarkResult routes them
// to the appropriate credential state handler.
func (e statusErr) ErrorCode() string {
	if e.tosViolation {
		return "tos_violation"
	}
	if e.validationRequired {
		return "validation_required"
	}
	if e.tosPoolPaused {
		return cliproxyauth.ErrorCodeAntigravityTOSPoolPaused
	}
	if e.aicodeScopeMissing {
		return cliproxyauth.ErrorCodeAntigravityAICodeScopeMissing
	}
	if e.transientTransport {
		return cliproxyauth.ErrorCodeTransientTransport
	}
	return ""
}

// newGeminiZeroOutputStatusErr builds a 502 error tagged with
// ErrorCodeTransientTransport so Gemini-family zero-output failures allow
// per-request rotation and failover without cooling healthy credentials.
func newGeminiZeroOutputStatusErr(msg string) statusErr {
	return statusErr{
		code:               http.StatusBadGateway,
		msg:                msg,
		transientTransport: true,
	}
}

// newGeminiTranslatedClaudeErrorStatusErr preserves ErrorCodeTransientTransport
// when a translated Claude error payload originates from zero-output
// MALFORMED_FUNCTION_CALL (for instance when groundingChunks bypassed the
// executor zero-output guard), while leaving all other errors coolable.
func newGeminiTranslatedClaudeErrorStatusErr(msg string) statusErr {
	if strings.EqualFold(strings.TrimSpace(ojson.Get(msg, "type").String()), "error") &&
		strings.Contains(ojson.Get(msg, "error.message").String(), "MALFORMED_FUNCTION_CALL") {
		return newGeminiZeroOutputStatusErr(msg)
	}
	return statusErr{code: http.StatusBadGateway, msg: msg}
}

const openAICompatTPMFallbackRetryAfter = time.Minute

// openAICompatBusyRetryAfterLimit bounds how long a 503 retry hint is honored.
// Short hints (e.g. proxy_memory_busy retry_after=5) allow one in-place retry;
// hints at or above this limit keep the default transient cooldown instead.
const openAICompatBusyRetryAfterLimit = 20 * time.Second

func newOpenAICompatStatusError(status int, headers http.Header, body []byte) statusErr {
	return statusErr{
		code:       status,
		msg:        string(body),
		retryAfter: openAICompatRetryAfter(status, headers, body, time.Now()),
	}
}

// openAICompatRetryAfter preserves the provider's standard Retry-After signal.
// Some OpenAI-compatible providers omit that header for explicit per-minute
// token limits; in that narrow case a one-minute fallback prevents immediate
// replay of the same large request while keeping the retry wait bounded.
// parseRetryAfterHeader parses an HTTP Retry-After header in either the
// delay-seconds or HTTP-date form. A present, valid value always yields a
// non-nil result so that an explicit immediate retry (0 seconds or a past
// date) stays distinguishable from an absent hint; missing or malformed
// values yield nil and let body-derived hints apply.
func parseRetryAfterHeader(headers http.Header, now time.Time) *time.Duration {
	if headers == nil {
		return nil
	}
	raw := strings.TrimSpace(headers.Get("Retry-After"))
	if raw == "" {
		return nil
	}
	if seconds, errParse := strconv.ParseInt(raw, 10, 64); errParse == nil && seconds >= 0 {
		if seconds > int64(math.MaxInt64)/int64(time.Second) {
			// Out of representable range: clamp to the largest duration so
			// far-future deadlines only ever over-report recovery.
			delay := time.Duration(math.MaxInt64)
			return &delay
		}
		delay := time.Duration(seconds) * time.Second
		return &delay
	}
	if deadline, errParse := http.ParseTime(raw); errParse == nil {
		delay := deadline.Sub(now)
		if delay < 0 {
			delay = 0
		}
		return &delay
	}
	return nil
}

func openAICompatRetryAfter(status int, headers http.Header, body []byte, now time.Time) *time.Duration {
	if status == http.StatusServiceUnavailable {
		return openAICompatBusyRetryAfter(headers, body, now)
	}
	if status != http.StatusTooManyRequests {
		return nil
	}
	if delay := openAICompatRetryAfterHeader(headers, now); delay != nil {
		return delay
	}
	if delay := openAICompatRateLimitBodyRetryAfter(body); delay != nil {
		return delay
	}

	code := strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(body, "error.code").String()))
	message := strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(body, "error.message").String()))
	if strings.Contains(code, "tpmratelimitexceeded") ||
		(strings.Contains(message, "tokens per minute") && strings.Contains(message, "limit") && strings.Contains(message, "exceeded")) {
		delay := openAICompatTPMFallbackRetryAfter
		return &delay
	}
	return nil
}

// openAICompatRateLimitBodyRetryAfter reads the body's error.retry_after seconds for
// gateways that send a 429 hint only in the JSON body. retryable=false suppresses it.
func openAICompatRateLimitBodyRetryAfter(body []byte) *time.Duration {
	if retryable := ojson.GetBytes(body, "error.retryable"); retryable.Exists() && retryable.Type == ojson.False {
		return nil
	}
	hint := ojson.GetBytes(body, "error.retry_after")
	if hint.Type != ojson.Number || hint.Float() <= 0 {
		return nil
	}
	delay := time.Duration(hint.Float() * float64(time.Second))
	return &delay
}

// openAICompatBusyRetryAfter honors a short 503 retry hint from the Retry-After
// header or the body's error.retry_after seconds. retryable=false suppresses the
// hint, and hints of openAICompatBusyRetryAfterLimit or more are ignored so the
// request never waits that long for the same credential.
func openAICompatBusyRetryAfter(headers http.Header, body []byte, now time.Time) *time.Duration {
	if retryable := ojson.GetBytes(body, "error.retryable"); retryable.Exists() && retryable.Type == ojson.False {
		return nil
	}
	delay := openAICompatRetryAfterHeader(headers, now)
	if delay == nil {
		hint := ojson.GetBytes(body, "error.retry_after")
		if hint.Type != ojson.Number || hint.Float() >= openAICompatBusyRetryAfterLimit.Seconds() {
			return nil
		}
		value := time.Duration(hint.Float() * float64(time.Second))
		delay = &value
	}
	if *delay <= 0 || *delay >= openAICompatBusyRetryAfterLimit {
		return nil
	}
	return delay
}

func openAICompatRetryAfterHeader(headers http.Header, now time.Time) *time.Duration {
	return parseRetryAfterHeader(headers, now)
}

// SupportsApplyPatch reports the actual executor contract, independent of its provider name.
func (e *OpenAICompatExecutor) SupportsApplyPatch() bool { return e != nil }

// newHTTPClient returns the upstream client for this credential: a Chrome TLS
// fingerprint when the provider sets tls-fingerprint: chrome, the standard
// proxy-aware client otherwise.
func (e *OpenAICompatExecutor) newHTTPClient(ctx context.Context, auth *cliproxyauth.Auth) *http.Client {
	if compat := e.resolveCompatConfig(auth, cliproxyexecutor.Request{}); compat != nil && strings.EqualFold(strings.TrimSpace(compat.TLSFingerprint), "chrome") {
		return helps.NewChromeHTTPClient(ctx, e.cfg, auth, 0)
	}
	return helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0)
}
