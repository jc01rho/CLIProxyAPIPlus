package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	neturl "net/url"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/klauspost/compress/zstd"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/httpfetch"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

const (
	// codexVersion and codexUserAgent mirror cortexkit/openai-auth
	// packages/opencode/src/codex-request.ts (CODEX_VERSION, CODEX_USER_AGENT).
	// The reference client identifies itself as codex_exec, not codex-tui.
	codexVersion               = "0.166.0"
	codexUserAgent             = "codex_exec/" + codexVersion + " (Debian 12.0.0; aarch64) unknown (codex_exec; " + codexVersion + ")"
	codexOriginator            = "codex_exec"
	codexDefaultImageToolModel = "gpt-image-2"
	codexResponsesLiteHeader   = "X-OpenAI-Internal-Codex-Responses-Lite"
	codexResponsesLiteMetadata = "client_metadata.ws_request_header_x_openai_internal_codex_responses_lite"
	codexWSStreamStartMetadata = "client_metadata.x-codex-ws-stream-request-start-ms"
	// codexBetaFeatures is the constant the reference client sends in
	// x-codex-beta-features (cortexkit/openai-auth codex-request.ts
	// CODEX_BETA_FEATURES); the fork previously forwarded the client value only.
	codexBetaFeatures = "terminal_resize_reflow"
	codexSandbox      = "seccomp"
)

var dataTag = []byte("data:")

// codexBodyKeyOrder mirrors cortexkit/openai-auth ws-pool.ts CODEX_BODY_KEY_ORDER.
// Codex serializes the response.create body in this exact key order; the reference
// client applies it on both the HTTP /responses body and the websocket frame.
var codexBodyKeyOrder = []string{
	"type",
	"model",
	"instructions",
	"previous_response_id",
	"input",
	"tools",
	"tool_choice",
	"parallel_tool_calls",
	"reasoning",
	"store",
	"stream",
	"include",
	"prompt_cache_key",
	"text",
	"generate",
	"client_metadata",
}

// orderCodexBody reorders top-level JSON keys to match codexBodyKeyOrder,
// appending any keys not in the canonical list afterwards (in their original
// order). Mirrors orderCodexBody() in cortexkit/openai-auth. A body already in
// order is returned as is; otherwise it is copied exactly once.
func orderCodexBody(body []byte) []byte {
	if len(body) == 0 || !ojson.ValidBytes(body) {
		return body
	}
	root := util.ParseGJSONBytesNoCopy(body)
	if !root.IsObject() {
		return body
	}

	type member struct {
		rank     int
		key      string
		rawKey   string
		rawValue string
	}
	members := make([]member, 0, len(codexBodyKeyOrder))
	inOrder := true
	root.ForEach(func(k, v ojson.Result) bool {
		key := k.String()
		rank := slices.Index(codexBodyKeyOrder, key)
		if rank < 0 {
			rank = len(codexBodyKeyOrder)
		}
		for i := range members {
			if members[i].key != key {
				continue
			}
			// Canonical keys keep the first duplicate, other keys the last one.
			inOrder = false
			if rank == len(codexBodyKeyOrder) {
				members[i].rawValue = v.Raw
			}
			return true
		}
		if len(members) > 0 && members[len(members)-1].rank > rank {
			inOrder = false
		}
		members = append(members, member{rank: rank, key: key, rawKey: k.Raw, rawValue: v.Raw})
		return true
	})
	if inOrder {
		return body
	}
	slices.SortStableFunc(members, func(a, b member) int { return a.rank - b.rank })

	ordered := make([]byte, 0, len(body))
	ordered = append(ordered, '{')
	for i, m := range members {
		if i > 0 {
			ordered = append(ordered, ',')
		}
		ordered = append(ordered, m.rawKey...)
		ordered = append(ordered, ':')
		ordered = append(ordered, m.rawValue...)
	}
	return append(ordered, '}')
}

func translateCodexRequestPair(from, to sdktranslator.Format, model string, originalPayload, payload []byte, stream bool, preserveEmptyThinkingBlocks ...bool) ([]byte, []byte) {
	original, body, _, _ := translateCodexRequestPairWithUpdateIntent(from, to, model, originalPayload, payload, stream, preserveEmptyThinkingBlocks...)
	return original, body
}

func translateCodexRequestPairWithUpdateIntent(from, to sdktranslator.Format, model string, originalPayload, payload []byte, stream bool, preserveEmptyThinkingBlocks ...bool) ([]byte, []byte, bool, error) {
	return translateCodexRequestPairWithUpdateIntentContext(context.Background(), from, to, model, originalPayload, payload, stream, preserveEmptyThinkingBlocks...)
}

func translateCodexRequestPairWithUpdateIntentContext(ctx context.Context, from, to sdktranslator.Format, model string, originalPayload, payload []byte, stream bool, preserveEmptyThinkingBlocks ...bool) ([]byte, []byte, bool, error) {
	isCompat := len(preserveEmptyThinkingBlocks) > 0 && preserveEmptyThinkingBlocks[0]
	if ctx == nil {
		ctx = context.Background()
	}
	translate := func(raw []byte) ([]byte, bool, error) {
		if isCompat && from == sdktranslator.FormatClaude && to == sdktranslator.FormatCodex {
			body, err := helps.TranslateRequestReturningError(ctx, nil, nil, from, to, model, raw, stream, true)
			return body, false, err
		}
		translated := sdktranslator.TranslateRequestEnvelope(ctx, from, to, sdktranslator.RequestEnvelope{Format: from, Model: model, Stream: stream, Body: raw})
		return translated.Body, translated.ConfigurationUpdatesChanged, translated.Err
	}
	if len(originalPayload) == 0 {
		body, changed, err := translate(payload)
		return nil, body, changed, err
	}
	if bytes.Equal(originalPayload, payload) {
		body, changed, err := translate(payload)
		return body, body, changed, err
	}
	originalTranslated, _, _ := translate(originalPayload)
	body, changed, err := translate(payload)
	return originalTranslated, body, changed, err
}

// prepareCodexOriginalPayloadMode determines whether a Codex request path must
// translate/snapshot originalPayload or can inspect the translated doc directly
// for original tools metadata before auto-injecting image_generation.
func prepareCodexOriginalPayloadMode(cfg *config.Config, executor, model, protocol string, originalPayload, payload []byte, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, auth *cliproxyauth.Auth, autoInjectsImageGen bool) (translateOriginal bool, useDocForOriginalTools bool) {
	needsFullOriginal, needsToolsSnapshot := helps.NeedsOriginalPayloadSnapshot(cfg, executor, model, protocol, req, opts, auth)
	if needsFullOriginal {
		return true, false
	}
	if !needsToolsSnapshot || !autoInjectsImageGen || len(originalPayload) == 0 {
		return false, false
	}
	if bytes.Equal(originalPayload, payload) {
		return false, true
	}
	return true, false
}

func translateCodexRequestPairDocWithUpdateIntentContext(ctx context.Context, from, to sdktranslator.Format, model string, originalPayload, payload []byte, stream bool, preserveEmptyThinkingBlocks ...bool) ([]byte, *ojson.Doc, []ojson.Result, bool, error) {
	isCompat := len(preserveEmptyThinkingBlocks) > 0 && preserveEmptyThinkingBlocks[0]
	if ctx == nil {
		ctx = context.Background()
	}
	translateDoc := func(raw []byte) (*ojson.Doc, []ojson.Result, bool, error) {
		if isCompat && from == sdktranslator.FormatClaude && to == sdktranslator.FormatCodex {
			body, err := helps.TranslateRequestReturningError(ctx, nil, nil, from, to, model, raw, stream, true)
			return ojson.NewDoc(body), nil, false, err
		}
		translated := sdktranslator.TranslateRequestEnvelopeDoc(ctx, from, to, sdktranslator.RequestEnvelope{Format: from, Model: model, Stream: stream, Body: raw})
		return translated.Doc, translated.InputItems, translated.ConfigurationUpdatesChanged, translated.Err
	}
	if len(originalPayload) == 0 {
		doc, inputItems, changed, err := translateDoc(payload)
		return nil, doc, inputItems, changed, err
	}
	if bytes.Equal(originalPayload, payload) {
		doc, inputItems, changed, err := translateDoc(payload)
		if err != nil || doc == nil {
			return nil, doc, inputItems, changed, err
		}
		// Snapshot the translated bytes before subsequent executor mutations alter doc in place.
		return doc.Bytes(), doc, inputItems, changed, nil
	}
	var originalTranslated []byte
	if isCompat && from == sdktranslator.FormatClaude && to == sdktranslator.FormatCodex {
		originalTranslated, _ = helps.TranslateRequestReturningError(ctx, nil, nil, from, to, model, originalPayload, stream, true)
	} else {
		originalEnv := sdktranslator.TranslateRequestEnvelope(ctx, from, to, sdktranslator.RequestEnvelope{Format: from, Model: model, Stream: stream, Body: originalPayload})
		originalTranslated = originalEnv.Body
	}
	doc, inputItems, changed, err := translateDoc(payload)
	return originalTranslated, doc, inputItems, changed, err
}

// codexMinOutputTokens is the smallest integer max_output_tokens value the ChatGPT
// Codex backend accepts; smaller integers are rejected with invalid_request_error.
const codexMinOutputTokens = 16

// shouldPreserveFullCodexOpenAIInclude reports whether the target Codex upstream
// is a non-ChatGPT OpenAI Responses API endpoint (SIWC or custom codex-api-key)
// that should preserve the full official OpenAI ResponseIncludable set in
// addition to Codex's opt-in output.encrypted_content.
func shouldPreserveFullCodexOpenAIInclude(ctx context.Context, auth *cliproxyauth.Auth, baseURL string, headers http.Header) bool {
	return !codexTargetsChatGPTBackend(ctx, auth, baseURL, headers)
}

// Codex OAuth uses the Codex dialect even with a custom proxy. API keys
// and SIWC normally use the public Responses API.
func codexTargetsChatGPTBackend(ctx context.Context, auth *cliproxyauth.Auth, baseURL string, headers http.Header) bool {
	return (!codexUseSIWCForRequest(ctx, auth, headers) && !codexAuthUsesAPIKey(auth)) || helps.IsChatGPTCodexBackendBaseURL(baseURL)
}

// shouldNormalizeCodexInputAudioToDataURL reports whether the target Codex
// upstream is the ChatGPT Codex backend or OpenAI's official Responses API
// (api.openai.com and its regional hosts), which expect input_audio content
// parts to use a sibling audio_url data URL instead of a nested input_audio object.
func shouldNormalizeCodexInputAudioToDataURL(ctx context.Context, auth *cliproxyauth.Auth, baseURL string, headers http.Header) bool {
	return codexTargetsChatGPTBackend(ctx, auth, baseURL, headers) || helps.IsOpenAIAPIBaseURL(baseURL)
}

// normalizeCodexOutputBudgetDoc raises small positive integer output budgets to the
// Codex minimum. It judges the translated payload (max_output_tokens) rather than the
// client payload so every source format and budget field (max_tokens,
// max_completion_tokens, generation_config, ...) is covered uniformly. Budgets that
// are missing, non-numeric, non-integral, or <= 0 are left untouched for the upstream
// to reject. This runs before user payload rules so overrides and filters stay final.
func normalizeCodexOutputBudgetDoc(doc *ojson.Doc) {
	if doc == nil {
		return
	}
	translated := doc.Get("max_output_tokens")
	if translated.Type != ojson.Number {
		return
	}
	tokens, errFloat := strconv.ParseFloat(translated.Raw, 64)
	if errFloat != nil || tokens < 1 || tokens >= codexMinOutputTokens || tokens != math.Trunc(tokens) {
		return
	}
	_ = doc.Set("max_output_tokens", codexMinOutputTokens)
}

// applyCodexOutputBudgetDoc drops max_output_tokens on ChatGPT-backend OAuth
// requests, where cortexkit/openai-auth deletes it because Codex does not accept
// output caps (codex-wire.ts rewriteCodexHttpRequest and rewriteCodexFrame).
// Every other upstream keeps the budget with its minimum normalized.
func applyCodexOutputBudgetDoc(ctx context.Context, auth *cliproxyauth.Auth, headers http.Header, baseURL string, doc *ojson.Doc) {
	if doc != nil && codexUsesReferenceBody(ctx, auth, headers, strings.TrimSuffix(baseURL, "/")+"/responses") {
		_ = doc.Delete("max_output_tokens")
		return
	}
	normalizeCodexOutputBudgetDoc(doc)
}

// PrepareRequest injects Codex credentials into the outgoing HTTP request.
func (e *CodexExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	reqCtx := e.withCodexExtraUserAgents(req.Context())
	apiKey, _ := codexCredsForRequest(reqCtx, auth, req.Header)
	if codexUseSIWCForRequest(reqCtx, auth, req.Header) && req.URL != nil && req.URL.Scheme == "https" &&
		req.URL.Host == "chatgpt.com" && req.URL.Path == "/backend-api/codex/alpha/search" {
		// ChatGPT Alpha Search requires the original OAuth partition, not SIWC.
		apiKey, _ = auth.Metadata["access_token"].(string)
		if strings.TrimSpace(apiKey) == "" {
			return statusErr{code: http.StatusUnauthorized, msg: "codex executor: original OAuth access_token is required for ChatGPT Alpha Search"}
		}
	} else if errSIWC := ensureCodexSIWCCredentialsForRequest(reqCtx, auth, apiKey, req.Header); errSIWC != nil {
		return errSIWC
	}
	if strings.TrimSpace(apiKey) != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	} else {
		req.Header.Del("Authorization")
	}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(req, attrs)
	alignCodexContentEncoding(req)
	return nil
}

// HttpRequest injects Codex credentials into the request and executes it.
func (e *CodexExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("codex executor: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	ctx = e.withCodexExtraUserAgents(ctx)
	httpReq := req.WithContext(ctx)
	if err := e.PrepareRequest(httpReq, auth); err != nil {
		return nil, err
	}
	httpClient := helps.NewUtlsHTTPClient(ctx, e.cfg, auth, 0)
	return httpClient.Do(httpReq)
}

func (e *CodexExecutor) cacheHelper(ctx context.Context, from sdktranslator.Format, url string, req cliproxyexecutor.Request, rawJSON []byte, auth *cliproxyauth.Auth, headerSets ...http.Header) (*http.Request, []byte, error) {
	doc := ojson.NewDoc(rawJSON)
	return e.cacheHelperDoc(ctx, from, url, req, doc, auth, headerSets...)
}

func (e *CodexExecutor) cacheHelperDoc(ctx context.Context, from sdktranslator.Format, url string, req cliproxyexecutor.Request, doc *ojson.Doc, auth *cliproxyauth.Auth, headerSets ...http.Header) (*http.Request, []byte, error) {
	return e.cacheHelperDocMovingInstructions(ctx, from, url, req, doc, nil, auth, false, headerSets...)
}

func codexPromptCacheID(ctx context.Context, from sdktranslator.Format, req cliproxyexecutor.Request, doc *ojson.Doc, headers http.Header) (string, error) {
	isChat := sourceFormatEqual(from, sdktranslator.FormatOpenAI)
	isClaude := sourceFormatEqual(from, sdktranslator.FormatClaude)
	if isClaude {
		modelName := ""
		if doc != nil {
			modelName = strings.TrimSpace(doc.Get("model").String())
		}
		if modelName == "" {
			modelName = thinking.ParseSuffix(req.Model).ModelName
		}
		cached, ok, errCache := helps.ClaudeCodePromptCache(ctx, modelName, req.Payload, headers)
		if errCache != nil {
			return "", errCache
		}
		if ok && cached.ID != "" {
			return cached.ID, nil
		}
	}
	if isChat || isClaude || sourceFormatEqual(from, sdktranslator.FormatOpenAIResponse) {
		key := ojson.GetBytesNoCopy(req.Payload, "prompt_cache_key").String()
		if isChat || isClaude {
			key = strings.TrimSpace(key)
		}
		if key != "" {
			return strings.Clone(key), nil
		}
	}
	if sessionID := helps.ProviderSessionUUID("codex", req.Metadata); sessionID != "" {
		return sessionID, nil
	}
	if isChat || isClaude {
		if sessionID := helps.CodexHeaderSessionUUID(ctx, req.Metadata); sessionID != "" {
			return sessionID, nil
		}
	}
	if isChat {
		if apiKey := strings.TrimSpace(helps.APIKeyFromContext(ctx)); apiKey != "" {
			return uuid.NewSHA1(uuid.NameSpaceOID, []byte("cli-proxy-api:codex:prompt-cache:"+apiKey)).String(), nil
		}
	}
	return "", nil
}

func docBytes(doc *ojson.Doc) []byte {
	if doc == nil {
		return nil
	}
	return doc.Bytes()
}

func docLen(doc *ojson.Doc) int {
	if doc == nil {
		return 0
	}
	return doc.Len()
}

func (e *CodexExecutor) cacheHelperDocWithInputItems(ctx context.Context, from sdktranslator.Format, url string, req cliproxyexecutor.Request, doc *ojson.Doc, inputItems []ojson.Result, auth *cliproxyauth.Auth, headerSets ...http.Header) (*http.Request, []byte, error) {
	httpReq, err := e.prepareCodexHTTPRequestDocWithInputItems(ctx, from, url, req, doc, inputItems, auth, headerSets...)
	if err != nil {
		return nil, nil, err
	}
	return httpReq, docBytes(doc), nil
}

// cacheHelperDocMovingInstructions builds the upstream request. With
// moveInstructions set, a ChatGPT-backend OAuth body that is not Responses Lite
// has its top-level instructions moved into a developer input message the way
// cortexkit/openai-auth moveInstructionsToDeveloperMessage does, after payload
// rules ran so rules on instructions still apply.
func (e *CodexExecutor) cacheHelperDocMovingInstructions(ctx context.Context, from sdktranslator.Format, url string, req cliproxyexecutor.Request, doc *ojson.Doc, inputItems []ojson.Result, auth *cliproxyauth.Auth, moveInstructions bool, headerSets ...http.Header) (*http.Request, []byte, error) {
	httpReq, err := e.prepareCodexHTTPRequestDoc(ctx, from, url, req, doc, inputItems, auth, moveInstructions, headerSets...)
	if err != nil {
		return nil, nil, err
	}
	return httpReq, docBytes(doc), nil
}

func (e *CodexExecutor) prepareCodexHTTPRequestDocWithInputItems(ctx context.Context, from sdktranslator.Format, url string, req cliproxyexecutor.Request, doc *ojson.Doc, inputItems []ojson.Result, auth *cliproxyauth.Auth, headerSets ...http.Header) (*http.Request, error) {
	return e.prepareCodexHTTPRequestDoc(ctx, from, url, req, doc, inputItems, auth, false, headerSets...)
}

func (e *CodexExecutor) prepareCodexHTTPRequestDoc(ctx context.Context, from sdktranslator.Format, url string, req cliproxyexecutor.Request, doc *ojson.Doc, inputItems []ojson.Result, auth *cliproxyauth.Auth, moveInstructions bool, headerSets ...http.Header) (*http.Request, error) {
	var headers http.Header
	if len(headerSets) > 0 {
		headers = headerSets[0]
	}
	cacheID, errCache := codexPromptCacheID(ctx, from, req, doc, headers)
	if errCache != nil {
		return nil, errCache
	}
	if cacheID != "" {
		helps.SetStringIfDifferentDoc(doc, "prompt_cache_key", cacheID)
	}
	referenceBody := codexUsesReferenceBody(ctx, auth, headers, url)
	if referenceBody {
		windowID := ""
		if cacheID != "" {
			windowID = codexWindowIdentity(http.Header{"Session-Id": {cacheID}}, headers, cacheID)
		}
		applyCodexReferenceBodyDoc(doc, codexInstallationID(auth.ID), windowID, isCodexResponsesLiteRequestDoc(doc, headers))
	}
	if inputItems != nil {
		helps.SanitizeCodexInputItemIDsDocWithItems(doc, inputItems)
	} else {
		helps.SanitizeCodexInputItemIDsDoc(doc)
	}
	helps.FinalizePayloadDoc(ctx, doc)
	if moveInstructions && referenceBody && doc != nil && !isCodexResponsesLiteRequestDoc(doc, headers) {
		moveCodexInstructionsToDeveloperMessageDoc(doc)
	}
	if errMarker := helps.ValidateCodexSessionInstructionMarkerDoc(doc, from); errMarker != nil {
		return nil, errMarker
	}
	if errFormat := rejectInvalidCodexRequestFormatDoc(doc); errFormat != nil {
		return nil, errFormat
	}
	responsesLite := normalizeCodexResponsesLiteDoc(doc, headers)
	// The HTTP body streams the finalized doc as-is: canonical top-level key
	// ordering (orderCodexBody) stays on the websocket framing path only, since
	// reordering a streamed doc would force a full-body serialization copy.
	plainLen := docLen(doc)
	var compressedBody []byte
	if e.cfg != nil && e.cfg.Codex.UpstreamRequestCompression && auth != nil &&
		!codexAuthUsesAPIKey(auth) && !codexUseSIWCForRequest(ctx, auth, headers) &&
		plainLen >= e.cfg.Codex.RequestCompressionMinBytes() {
		parsedURL, errParse := neturl.Parse(url)
		if errParse == nil && strings.EqualFold(parsedURL.Hostname(), "chatgpt.com") && strings.HasPrefix(parsedURL.Path, "/backend-api/codex/") {
			var compressedBuf bytes.Buffer
			encoder, errNewWriter := zstd.NewWriter(&compressedBuf, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderConcurrency(1))
			if errNewWriter == nil {
				_, errWrite := doc.WriteTo(encoder)
				errClose := encoder.Close()
				if errClose != nil {
					log.Errorf("codex executor: close request encoder error: %v", errClose)
				} else if errWrite == nil && compressedBuf.Len() < plainLen {
					compressedBody = compressedBuf.Bytes()
				}
			}
		}
	}
	var httpReq *http.Request
	var err error
	if len(compressedBody) > 0 {
		httpReq, err = http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(compressedBody))
		if err != nil {
			return nil, err
		}
		httpReq.Header.Set("Content-Encoding", "zstd")
	} else {
		httpReq, err = http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
		if err != nil {
			return nil, err
		}
		helps.SetOJSONDocRequestBody(httpReq, doc)
	}
	alignCodexContentEncoding(httpReq)
	if responsesLite {
		httpReq.Header.Set(codexResponsesLiteHeader, "true")
	}
	if httpReq.Header.Get("Accept-Encoding") == "" {
		httpReq.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	}
	if cacheID != "" {
		httpReq.Header.Set("Session-Id", cacheID)
	}
	return httpReq, nil
}

// Converted HTTP requests must not turn generate:false into a WebSocket warmup.
func normalizeCodexHTTPOptionsDoc(doc *ojson.Doc, stream bool) {
	_ = doc.Delete("generate")
	_ = doc.Delete("prompt_cache_retention")
	_ = doc.Delete("safety_identifier")
	if stream {
		if delivery := doc.Get("stream_options.reasoning_summary_delivery"); delivery.Exists() {
			value := delivery.Value()
			_ = doc.Delete("stream_options")
			_ = doc.Set("stream_options.reasoning_summary_delivery", value)
			return
		}
	}
	_ = doc.Delete("stream_options")
}

// alignCodexContentEncoding inspects a replay copy without consuming the live request body.
func alignCodexContentEncoding(req *http.Request) {
	if req == nil || req.GetBody == nil {
		return
	}
	body, errGetBody := req.GetBody()
	if errGetBody != nil || body == nil {
		return
	}
	defer func() {
		if errClose := body.Close(); errClose != nil {
			log.Errorf("codex executor: close request body copy error: %v", errClose)
		}
	}()
	prefix, errRead := io.ReadAll(io.LimitReader(body, 512))
	if errRead != nil {
		return
	}
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	plain := bytes.TrimSpace(prefix)
	jsonPlaintext := len(plain) > 0 && (plain[0] == '{' || plain[0] == '[')
	multipartPlaintext := strings.HasPrefix(strings.ToLower(strings.TrimSpace(req.Header.Get("Content-Type"))), "multipart/") && bytes.HasPrefix(plain, []byte("--"))
	if jsonPlaintext || multipartPlaintext {
		req.Header.Del("Content-Encoding")
		return
	}
	encodingCount := 0
	for _, value := range req.Header.Values("Content-Encoding") {
		for _, token := range strings.Split(value, ",") {
			token = strings.TrimSpace(token)
			if token != "" && !strings.EqualFold(token, "identity") {
				encodingCount++
			}
		}
	}
	// Magic identifies only the outermost layer, so trust declared encoding chains.
	if encodingCount > 1 {
		return
	}
	switch {
	case bytes.HasPrefix(prefix, []byte{0x28, 0xb5, 0x2f, 0xfd}):
		req.Header.Set("Content-Encoding", "zstd")
	case bytes.HasPrefix(prefix, []byte{0x1f, 0x8b}):
		req.Header.Set("Content-Encoding", "gzip")
	default:
		// Our zstd encoder always emits its magic; preserve opaque non-zstd encodings.
		var remaining []string
		removedZstd := false
		for _, value := range req.Header.Values("Content-Encoding") {
			for _, token := range strings.Split(value, ",") {
				token = strings.TrimSpace(token)
				if strings.EqualFold(token, "zstd") {
					removedZstd = true
				} else if token != "" {
					remaining = append(remaining, token)
				}
			}
		}
		if removedZstd {
			req.Header.Del("Content-Encoding")
			if len(remaining) > 0 {
				req.Header.Set("Content-Encoding", strings.Join(remaining, ", "))
			}
		}
	}
}

func decodeCodexUpstreamResponse(resp *http.Response) error {
	if resp == nil || resp.Body == nil {
		return nil
	}
	decoded, errDecode := helps.DecodeResponseBody(resp.Body, resp.Header)
	if errDecode != nil {
		return fmt.Errorf("codex executor: decode upstream response: %w", errDecode)
	}
	resp.Body = decoded
	resp.Header.Del("Content-Encoding")
	resp.Header.Del("Content-Length")
	resp.ContentLength = -1
	return nil
}

// doCodexRequest retries a rejected zstd body once without rerunning payload rules.
func doCodexRequest(client httpfetch.Doer, req *http.Request, upstreamBody []byte, prepareHeaders func(*http.Request), responseReady func(*http.Response)) (*http.Response, error) {
	return doCodexRequestWithRetryBuilder(client, req, func(ctx context.Context, method, rawURL string) (*http.Request, error) {
		return http.NewRequestWithContext(ctx, method, rawURL, bytes.NewReader(upstreamBody))
	}, prepareHeaders, responseReady)
}

// doCodexRequestWithDoc retries a rejected zstd body once by streaming plainDoc directly.
func doCodexRequestWithDoc(client httpfetch.Doer, req *http.Request, plainDoc *ojson.Doc, prepareHeaders func(*http.Request), responseReady func(*http.Response)) (*http.Response, error) {
	return doCodexRequestWithRetryBuilder(client, req, func(ctx context.Context, method, rawURL string) (*http.Request, error) {
		plainReq, errNewRequest := http.NewRequestWithContext(ctx, method, rawURL, nil)
		if errNewRequest != nil {
			return nil, errNewRequest
		}
		helps.SetOJSONDocRequestBody(plainReq, plainDoc)
		return plainReq, nil
	}, prepareHeaders, responseReady)
}

func doCodexRequestWithRetryBuilder(client httpfetch.Doer, req *http.Request, buildPlain func(context.Context, string, string) (*http.Request, error), prepareHeaders func(*http.Request), responseReady func(*http.Response)) (*http.Response, error) {
	alignCodexContentEncoding(req)
	compressed := req.Header.Get("Content-Encoding") == "zstd"
	resp, errDo := client.Do(req)
	if errDo != nil {
		return nil, errDo
	}
	if responseReady != nil {
		responseReady(resp)
	}
	if errDecode := decodeCodexUpstreamResponse(resp); errDecode != nil {
		return nil, errDecode
	}
	if !compressed || (resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusUnsupportedMediaType) {
		return resp, nil
	}
	if errClose := resp.Body.Close(); errClose != nil {
		log.Errorf("codex executor: close rejected response body error: %v", errClose)
	}
	plainReq, errNewRequest := buildPlain(req.Context(), req.Method, req.URL.String())
	if errNewRequest != nil {
		return nil, errNewRequest
	}
	plainReq.Header = req.Header.Clone()
	plainReq.Header.Del("Content-Encoding")
	if prepareHeaders != nil {
		prepareHeaders(plainReq)
	}
	alignCodexContentEncoding(plainReq)
	resp, errDo = client.Do(plainReq)
	if errDo != nil {
		return nil, errDo
	}
	if responseReady != nil {
		responseReady(resp)
	}
	if errDecode := decodeCodexUpstreamResponse(resp); errDecode != nil {
		return nil, errDecode
	}
	return resp, nil
}

func applyCodexHeaders(r *http.Request, auth *cliproxyauth.Auth, token string, stream bool, cfg *config.Config, clientHeaders ...http.Header) {
	var ginHeaders http.Header
	if len(clientHeaders) > 0 && clientHeaders[0] != nil {
		ginHeaders = clientHeaders[0]
	} else if ginCtx, ok := r.Context().Value("gin").(*gin.Context); ok && ginCtx != nil && ginCtx.Request != nil {
		ginHeaders = ginCtx.Request.Header
	}
	applyCodexHeadersWithSIWC(r, auth, codexUseSIWCForRequest(r.Context(), auth, ginHeaders), token, stream, cfg, ginHeaders)
}

// codexUserAgentRequestsSessionFallback reports whether a Codex User-Agent
// describes a client that sends a generated session id when the caller supplied
// none. Codex derives that session from the desktop-side OS identity in the
// User-Agent: macOS and Windows clients send one, Linux hosts do not.
func codexUserAgentRequestsSessionFallback(userAgent string) bool {
	return strings.Contains(userAgent, "Mac OS") || strings.Contains(userAgent, "Windows")
}

// applyModelHeaderOverrides forces models.json config.override_header onto upstream headers.
func applyModelHeaderOverrides(headers http.Header, modelName string) {
	if headers == nil {
		return
	}
	overrides := registry.ModelOverrideHeaders(modelName)
	if len(overrides) == 0 {
		return
	}
	for key, value := range overrides {
		headers.Set(key, value)
	}
	if codexUserAgentRequestsSessionFallback(headers.Get("User-Agent")) && codexSessionHeaderValue(headers) == "" {
		headers.Set("Session_id", uuid.NewString())
	}
}

// applyCodexDirectImageHeaders sets Codex upstream headers for direct /images/* calls.
// Downstream client User-Agent values are not forwarded to reduce Cloudflare 1010 blocks.
func applyCodexDirectImageHeaders(r *http.Request, auth *cliproxyauth.Auth, token string, stream bool, cfg *config.Config, clientHeaders ...http.Header) {
	var ginHeaders http.Header
	if len(clientHeaders) > 0 && clientHeaders[0] != nil {
		ginHeaders = clientHeaders[0].Clone()
		ginHeaders.Del("User-Agent")
	} else if ginCtx, ok := r.Context().Value("gin").(*gin.Context); ok && ginCtx != nil && ginCtx.Request != nil {
		ginHeaders = ginCtx.Request.Header.Clone()
		ginHeaders.Del("User-Agent")
	}
	applyCodexHeadersWithSIWC(r, auth, false, token, stream, cfg, ginHeaders)
}

func codexSIWCUserAgent(cfg *config.Config) string {
	agentName := config.DefaultSignInWithChatGPTIdentifier
	if cfg != nil {
		agentName = cfg.Codex.EffectiveSignInWithChatGPTIdentifier()
	}
	return fmt.Sprintf("%s (%s; %s)", agentName, runtime.GOOS, runtime.GOARCH)
}

func applyCodexSIWCRequestBodyRules(body []byte, hasExplicitInstructions bool, opts ...cliproxyexecutor.Options) []byte {
	doc := ojson.NewDoc(body)
	if !applyCodexSIWCRequestBodyRulesDoc(doc, hasExplicitInstructions, opts...) {
		return body
	}
	return doc.Bytes()
}

func applyCodexSIWCRequestBodyRulesDoc(doc *ojson.Doc, hasExplicitInstructions bool, opts ...cliproxyexecutor.Options) bool {
	_, changed := applyCodexSIWCRequestBodyRulesDocWithItems(doc, nil, hasExplicitInstructions, opts...)
	return changed
}

func applyCodexSIWCRequestBodyRulesDocWithItems(doc *ojson.Doc, inputItems []ojson.Result, hasExplicitInstructions bool, opts ...cliproxyexecutor.Options) ([]ojson.Result, bool) {
	if doc == nil {
		return inputItems, false
	}
	changed := helps.SetBoolIfDifferentDoc(doc, "store", false)
	if helps.SetBoolIfDifferentDoc(doc, "stream", true) {
		changed = true
	}
	var stripped bool
	inputItems, stripped = stripCodexSIWCUnsupportedFieldsDocWithItems(doc, inputItems, hasExplicitInstructions, opts...)
	if stripped {
		changed = true
	}
	return inputItems, changed
}

func applyCodexSIWCWebsocketBodyRules(body []byte, hasExplicitInstructions bool, opts ...cliproxyexecutor.Options) []byte {
	doc := ojson.NewDoc(body)
	if !applyCodexSIWCWebsocketBodyRulesDoc(doc, hasExplicitInstructions, opts...) {
		return body
	}
	return doc.Bytes()
}

func applyCodexSIWCWebsocketBodyRulesDoc(doc *ojson.Doc, hasExplicitInstructions bool, opts ...cliproxyexecutor.Options) bool {
	_, changed := applyCodexSIWCWebsocketBodyRulesDocWithItems(doc, nil, hasExplicitInstructions, opts...)
	return changed
}

func applyCodexSIWCWebsocketBodyRulesDocWithItems(doc *ojson.Doc, inputItems []ojson.Result, hasExplicitInstructions bool, opts ...cliproxyexecutor.Options) ([]ojson.Result, bool) {
	if doc == nil {
		return inputItems, false
	}
	changed := helps.SetBoolIfDifferentDoc(doc, "store", false)
	if doc.Delete("stream") == nil {
		changed = true
	}
	if doc.Delete("background") == nil {
		changed = true
	}
	var stripped bool
	inputItems, stripped = stripCodexSIWCUnsupportedFieldsDocWithItems(doc, inputItems, hasExplicitInstructions, opts...)
	if stripped {
		changed = true
	}
	return inputItems, changed
}

func applyCodexSIWCCompactBodyRules(body []byte, hasExplicitInstructions bool, opts ...cliproxyexecutor.Options) []byte {
	doc := ojson.NewDoc(body)
	if !applyCodexSIWCCompactBodyRulesDoc(doc, hasExplicitInstructions, opts...) {
		return body
	}
	return doc.Bytes()
}

func applyCodexSIWCCompactBodyRulesDoc(doc *ojson.Doc, hasExplicitInstructions bool, opts ...cliproxyexecutor.Options) bool {
	_, changed := applyCodexSIWCCompactBodyRulesDocWithItems(doc, nil, hasExplicitInstructions, opts...)
	return changed
}

func applyCodexSIWCCompactBodyRulesDocWithItems(doc *ojson.Doc, inputItems []ojson.Result, hasExplicitInstructions bool, opts ...cliproxyexecutor.Options) ([]ojson.Result, bool) {
	if doc == nil {
		return inputItems, false
	}
	changed := false
	if doc.Delete("stream") == nil {
		changed = true
	}
	if doc.Delete("store") == nil {
		changed = true
	}
	var stripped bool
	inputItems, stripped = stripCodexSIWCUnsupportedFieldsDocWithItems(doc, inputItems, hasExplicitInstructions, opts...)
	if stripped {
		changed = true
	}
	return inputItems, changed
}

func stripCodexSIWCUnsupportedFields(body []byte, hasExplicitInstructions bool, opts ...cliproxyexecutor.Options) []byte {
	doc := ojson.NewDoc(body)
	if !stripCodexSIWCUnsupportedFieldsDoc(doc, hasExplicitInstructions, opts...) {
		return body
	}
	return doc.Bytes()
}

func stripCodexSIWCUnsupportedFieldsDoc(doc *ojson.Doc, hasExplicitInstructions bool, opts ...cliproxyexecutor.Options) bool {
	_, changed := stripCodexSIWCUnsupportedFieldsDocWithItems(doc, nil, hasExplicitInstructions, opts...)
	return changed
}

func stripCodexSIWCUnsupportedFieldsDocWithItems(doc *ojson.Doc, inputItems []ojson.Result, hasExplicitInstructions bool, opts ...cliproxyexecutor.Options) ([]ojson.Result, bool) {
	if doc == nil {
		return inputItems, false
	}
	// SIWC subscriptions reject configuration_update input items, so degrade
	// them to the classic top-level reasoning.effort and accept the cache loss.
	// An explicit model thinking suffix is an operator override: the thinking
	// layer has already resolved it into the top-level effort, so only the
	// unsupported items are removed in that case.
	inputItems = thinking.CollapseConfigurationUpdatesDocWithItems(doc, inputItems, len(opts) > 0 && opts[0].KeepTopLevelEffort)
	_ = doc.Delete("prompt_cache_retention")
	_ = doc.Delete("prompt_cache_options")
	_ = doc.Delete("max_completion_tokens")
	_ = doc.Delete("temperature")
	if !hasExplicitInstructions {
		if inst := doc.Get("instructions"); inst.Exists() && strings.TrimSpace(inst.String()) == "" {
			_ = doc.Delete("instructions")
		}
	}
	return inputItems, true
}

func applyCodexHeadersFromSources(r *http.Request, auth *cliproxyauth.Auth, token string, stream bool, cfg *config.Config, ginHeaders http.Header) {
	applyCodexHeadersWithSIWC(r, auth, codexUseSIWCForRequest(r.Context(), auth, ginHeaders), token, stream, cfg, ginHeaders)
}

func applyCodexHeadersWithSIWC(r *http.Request, auth *cliproxyauth.Auth, useSIWC bool, token string, stream bool, cfg *config.Config, ginHeaders http.Header) {
	r.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(token) != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	} else {
		r.Header.Del("Authorization")
	}

	if useSIWC {
		if sessionID := strings.TrimSpace(r.Header.Get("Session-Id")); sessionID != "" {
			r.Header.Del("Session-Id")
			setHeaderCasePreserved(r.Header, "session_id", sessionID)
			r.Header.Set("X-Client-Request-Id", sessionID)
		}
		r.Header.Set("User-Agent", codexSIWCUserAgent(cfg))
		if stream {
			r.Header.Set("Accept", "text/event-stream")
		} else {
			r.Header.Set("Accept", "application/json")
		}
		r.Header.Set("Connection", "Keep-Alive")
		var attrs map[string]string
		if auth != nil {
			attrs = auth.Attributes
		}
		util.ApplyCustomHeadersFromAttrs(r, attrs, ginHeaders)
		return
	}

	misc.EnsureHeader(r.Header, ginHeaders, "X-Codex-Beta-Features", "")
	// A native Codex client already carries the identity cortexkit/openai-auth
	// builds (codex-request.ts prepareCodexRequest), so its own values are kept;
	// a translated request carries none and gets the reference identity so the
	// upstream sees the same client either way. API-key credentials are not the
	// Codex client at all, so only their caller-supplied values survive.
	threadID := codexThreadIdentity(r.Header, ginHeaders)
	windowID := codexWindowIdentity(r.Header, ginHeaders, threadID)
	r.Header.Del("X-Session-Id")
	r.Header.Del("X-Session-Affinity")
	r.Header.Del("Content-Length")
	misc.EnsureHeader(r.Header, ginHeaders, "X-Codex-Turn-State", "")
	ensureHeaderWithPriority(r.Header, ginHeaders, "X-Client-Request-Id", threadID, "")
	ensureHeaderWithPriority(r.Header, ginHeaders, "X-Codex-Window-Id", windowID, "")
	ensureHeaderWithPriority(r.Header, ginHeaders, "Thread-Id", threadID, "")
	ensureHeaderWithPriority(r.Header, ginHeaders, "Session-Id", threadID, "")
	ensureHeaderWithPriority(r.Header, ginHeaders, "Version", codexVersion, "")
	ensureHeaderWithPriority(r.Header, ginHeaders, "X-Codex-Turn-Metadata", codexTurnMetadata(threadID, windowID), "")
	ensureMultiValueHeader(r.Header, ginHeaders, "X-Codex-Exclude")
	ensureMultiValueHeader(r.Header, ginHeaders, "X-Codex-Exclude-Stream-Fields")
	misc.EnsureHeader(r.Header, ginHeaders, "X-Openai-Internal-Codex-Responses-Lite", "")

	cfgUserAgent, cfgBetaFeatures := codexHeaderDefaults(cfg, auth)
	ensureHeaderWithConfigPrecedence(r.Header, ginHeaders, "User-Agent", cfgUserAgent, codexUserAgent)
	betaFeatures := strings.TrimSpace(cfgBetaFeatures)
	if betaFeatures == "" {
		betaFeatures = codexBetaFeatures
	}
	ensureHeaderWithPriority(r.Header, ginHeaders, "X-Codex-Beta-Features", betaFeatures, "")

	if stream {
		r.Header.Set("Accept", "text/event-stream")
	} else {
		r.Header.Set("Accept", "application/json")
	}
	r.Header.Set("Connection", "Keep-Alive")

	// A caller-supplied Originator wins over a pre-set one, matching the WebSocket path.
	if originator := strings.TrimSpace(ginHeaders.Get("Originator")); originator != "" {
		r.Header.Set("Originator", originator)
	} else if !codexAuthUsesAPIKey(auth) {
		ensureHeaderWithPriority(r.Header, nil, "Originator", codexOriginator, "")
	}
	if !codexAuthUsesAPIKey(auth) {
		if auth != nil && auth.Metadata != nil {
			if accountID, ok := auth.Metadata["account_id"].(string); ok {
				r.Header.Set("Chatgpt-Account-Id", accountID)
			}
		}
	}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(r, attrs, ginHeaders)
	applyCodexCloakingHeaders(r.Header, cfg, auth)
	if attrs != nil && strings.EqualFold(strings.TrimSpace(attrs["gitlab_duo_gateway"]), "true") {
		// GitLab Duo requires its gateway identity after Codex cloaking defaults.
		util.ApplyCustomHeadersFromAttrs(r, attrs)
	}
}

const codexRoutingHintHeader = "X-Codex-Routing-Hint"

// codexThreadIdentity resolves the thread UUID the reference client reuses as
// session-id, thread-id, x-client-request-id and x-codex-window-id
// (cortexkit/openai-auth codex-request.ts:180-186). A caller-supplied thread id
// wins; anything else derives from the session, then from a fresh UUID.
func codexThreadIdentity(target http.Header, client http.Header) string {
	for _, key := range []string{"thread-id", "session-id", "x-client-request-id"} {
		if value := strings.TrimSpace(headerValueCaseInsensitive(target, key)); value != "" {
			return value
		}
		if value := strings.TrimSpace(headerValueCaseInsensitive(client, key)); value != "" {
			return value
		}
	}
	return uuid.NewString()
}

// codexWindowIdentity keeps a caller-supplied window id so a resumed client
// window stays attributable, and otherwise derives one from the thread.
func codexWindowIdentity(target http.Header, client http.Header, threadID string) string {
	for _, source := range []http.Header{target, client} {
		if value := strings.TrimSpace(headerValueCaseInsensitive(source, "x-codex-window-id")); value != "" {
			return value
		}
	}
	cacheID := strings.TrimSpace(headerValueCaseInsensitive(target, "session-id"))
	if cacheID == "" {
		cacheID = threadID
	}
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("cli-proxy-api:codex:window:"+cacheID)).String()
}

// codexTurnMetadata builds the fixed-order JSON the reference attaches to
// every request (cortexkit/openai-auth codex-request.ts:159-172). The key order
// is wire-visible, so the struct fields stay in that exact order.
type codexTurnMetadataPayload struct {
	SessionID          string `json:"session_id"`
	ThreadID           string `json:"thread_id"`
	ThreadSource       string `json:"thread_source"`
	TurnID             string `json:"turn_id"`
	Sandbox            string `json:"sandbox"`
	TurnStartedAtMilli int64  `json:"turn_started_at_unix_ms"`
	RequestKind        string `json:"request_kind"`
	WindowID           string `json:"window_id"`
}

func codexTurnMetadata(threadID, windowID string) string {
	if strings.TrimSpace(threadID) == "" {
		return ""
	}
	startedAt := time.Now().UnixMilli()
	payload := codexTurnMetadataPayload{
		SessionID:          threadID,
		ThreadID:           threadID,
		ThreadSource:       "user",
		TurnID:             uuid.NewString(),
		Sandbox:            codexSandbox,
		TurnStartedAtMilli: startedAt,
		RequestKind:        "turn",
		WindowID:           windowID,
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	return string(encoded)
}

func codexRoutingServiceTierDoc(doc *ojson.Doc) string {
	if doc == nil || doc.Len() == 0 {
		return ""
	}
	if tier := doc.Get("service_tier"); tier.Type == ojson.String {
		if value := strings.TrimSpace(tier.String()); value != "" {
			return strings.Clone(value)
		}
	}
	return ""
}

// applyCodexRoutingHint sends the routing hint native Codex attaches to every
// ChatGPT-backend Responses request: "model=<slug>" plus ";tier=<service_tier>"
// when the body requests a tier (openai/codex rust-v0.155.0,
// codex-rs/core/src/client.rs build_routing_hint_header). Without it, a
// translated request carries service_tier=priority only in the body. Whether
// the backend needs the header to grant priority is undocumented.
//
// The model is the resolved model written to the upstream body, while the tier
// is read from the final body so payload rules cannot make the hint stale. A
// hint forwarded by a native client names its original model and is replaced.
// Operator configuration keeps precedence: when an auth "header:" rule for the
// hint resolves to a value (static, or a "$Header" reference the request
// carries), that value is sent, and callers apply models.json override_header
// afterwards. A rule that resolves to nothing falls back to the derived hint.
// API-key requests are not touched, matching native Codex, which sends no hint
// to API-key providers.
func applyCodexRoutingHint(ctx context.Context, headers http.Header, auth *cliproxyauth.Auth, baseModel string, upstreamBody []byte, clientHeaders http.Header) {
	serviceTier := ""
	if tier := ojson.GetBytesNoCopy(upstreamBody, "service_tier"); tier.Type == ojson.String {
		serviceTier = strings.TrimSpace(tier.String())
	}
	applyCodexRoutingHintWithServiceTier(ctx, headers, auth, baseModel, serviceTier, clientHeaders)
}

func applyCodexRoutingHintWithServiceTier(ctx context.Context, headers http.Header, auth *cliproxyauth.Auth, baseModel, serviceTier string, clientHeaders http.Header) {
	if codexAuthUsesAPIKey(auth) || codexUseSIWCForRequest(ctx, auth, clientHeaders) {
		return
	}
	deleteHeaderCaseInsensitive(headers, codexRoutingHintHeader)
	if operatorHint := codexOperatorHeaderValue(ctx, auth, clientHeaders, codexRoutingHintHeader); operatorHint != "" {
		headers.Set(codexRoutingHintHeader, operatorHint)
		return
	}
	model := strings.TrimSpace(baseModel)
	if model == "" {
		return
	}
	hint := "model=" + model
	if value := strings.TrimSpace(serviceTier); value != "" {
		hint += ";tier=" + value
	}
	headers.Set(codexRoutingHintHeader, hint)
}

// codexOperatorHeaderValue returns the value the auth's "header:" rules
// resolve to for name, using the same resolver that applied them to the
// request, so dynamic references that resolve to nothing report "".
func codexOperatorHeaderValue(ctx context.Context, auth *cliproxyauth.Auth, clientHeaders http.Header, name string) string {
	if auth == nil || len(auth.Attributes) == 0 {
		return ""
	}
	resolved := (&http.Request{Header: http.Header{}}).WithContext(ctx)
	util.ApplyCustomHeadersFromAttrs(resolved, auth.Attributes, clientHeaders)
	return strings.TrimSpace(resolved.Header.Get(name))
}

func isCodexCloakingDisabled(cfg *config.Config, auth *cliproxyauth.Auth) bool {
	if auth != nil && auth.AuthKind() == cliproxyauth.AuthKindAPIKey {
		cfg = cfg.ForAPIKey()
	}
	if auth != nil && len(auth.Attributes) > 0 {
		if val, ok := auth.Attributes[cliproxyauth.AttributeCodexDisableCloaking]; ok {
			if parsed, errParse := strconv.ParseBool(strings.TrimSpace(val)); errParse == nil {
				return parsed
			}
		}
	}
	if entry := resolveCodexKeyConfig(cfg, auth); entry != nil && entry.DisableCodexCloaking != nil {
		return *entry.DisableCodexCloaking
	}
	if cfg != nil && cfg.Codex.DisableCodexCloaking {
		return true
	}
	return false
}

func applyCodexCloakingHeaders(headers http.Header, cfg *config.Config, auth *cliproxyauth.Auth) {
	if headers == nil || cfg == nil || isCodexCloakingDisabled(cfg, auth) {
		return
	}
	userAgent := codexUserAgent
	if cfgUserAgent, _ := codexHeaderDefaults(cfg, auth); cfgUserAgent != "" {
		userAgent = cfgUserAgent
	}
	headers.Set("User-Agent", userAgent)
	headers.Set("Originator", codexOriginator)
}

func normalizeCodexInstructions(body []byte, nativeRequest ...bool) []byte {
	if len(nativeRequest) > 0 && nativeRequest[0] {
		return body
	}
	doc := ojson.NewDoc(body)
	if !normalizeCodexInstructionsDoc(doc, nativeRequest...) {
		return body
	}
	return doc.Bytes()
}

func normalizeCodexInstructionsDoc(doc *ojson.Doc, nativeRequest ...bool) bool {
	if doc == nil || (len(nativeRequest) > 0 && nativeRequest[0]) {
		return false
	}
	instructions := doc.Get("instructions")
	if !instructions.Exists() || instructions.Type == ojson.Null {
		return doc.Set("instructions", "") == nil
	}
	return false
}

func isCodexResponsesLiteRequestDoc(doc *ojson.Doc, headers http.Header) bool {
	return helps.CodexResponsesLiteRequestDoc(doc, headers)
}

func isCodexResponsesLiteModel(model string) bool {
	return helps.CodexModelUsesResponsesLite(model)
}

var imageGenToolJSON = []byte(`{"type":"image_generation","output_format":"png"}`)
var imageGenToolArrayJSON = []byte(`[{"type":"image_generation","output_format":"png"}]`)
var webSearchToolJSON = []byte(`{"type":"web_search"}`)
var webSearchToolArrayJSON = []byte(`[{"type":"web_search"}]`)

func isCodexWebSearchToolType(toolType string) bool {
	switch strings.TrimSpace(toolType) {
	case "web_search", "web_search_preview", "web_search_preview_2025_03_11":
		return true
	default:
		return false
	}
}

// ensureWebSearchToolForHistory reconciles replayed web_search_call input items
// with the request's tool declarations so upstream Codex does not fail with
// "response protection is unavailable". Standard Responses requests receive a
// {"type":"web_search"} tool declaration when missing, while Responses Lite
// requests (which omit top-level hosted tools) strip the replayed search items.
func ensureWebSearchToolForHistory(body []byte, headers http.Header) []byte {
	if !bytes.Contains(body, []byte("web_search_call")) {
		return body
	}
	doc := ojson.NewDoc(body)
	if !ensureWebSearchToolForHistoryDoc(doc, headers) {
		return body
	}
	return doc.Bytes()
}

func ensureWebSearchToolForHistoryDoc(doc *ojson.Doc, headers http.Header) bool {
	_, changed := ensureWebSearchToolForHistoryDocWithItems(doc, nil, headers)
	return changed
}

func ensureWebSearchToolForHistoryDocWithItems(doc *ojson.Doc, inputItems []ojson.Result, headers http.Header) ([]ojson.Result, bool) {
	if doc == nil {
		return inputItems, false
	}
	hasWebSearchCall := false
	var fallbackInput ojson.Result
	if inputItems != nil {
		// Match the uncached path's whole-input literal pre-screen before per-item decoding.
		hasLiteral := false
		for _, item := range inputItems {
			if strings.Contains(item.Raw, "web_search_call") {
				hasLiteral = true
				break
			}
		}
		if !hasLiteral {
			return inputItems, false
		}
		for _, item := range inputItems {
			if strings.TrimSpace(item.Get("type").String()) == "web_search_call" {
				hasWebSearchCall = true
				break
			}
		}
	} else {
		fallbackInput = doc.Get("input")
		if !fallbackInput.IsArray() || !strings.Contains(fallbackInput.Raw, "web_search_call") {
			return nil, false
		}
		fallbackInput.ForEach(func(_, item ojson.Result) bool {
			if strings.TrimSpace(item.Get("type").String()) == "web_search_call" {
				hasWebSearchCall = true
				return false
			}
			return true
		})
	}
	if !hasWebSearchCall {
		return inputItems, false
	}

	tools := doc.Get("tools")
	if tools.IsArray() {
		for _, t := range tools.Array() {
			if isCodexWebSearchToolType(t.Get("type").String()) {
				return inputItems, false
			}
		}
	}

	if isCodexResponsesLiteRequestDoc(doc, headers) {
		items := inputItems
		if items == nil {
			items = fallbackInput.Array()
		}
		var dropIndices []int
		for idx, item := range items {
			if strings.TrimSpace(item.Get("type").String()) == "web_search_call" {
				dropIndices = append(dropIndices, idx)
			}
		}
		if len(dropIndices) == 0 {
			return inputItems, false
		}
		if inputItems == nil {
			inputItems = items
		}
		for i := len(dropIndices) - 1; i >= 0; i-- {
			idx := dropIndices[i]
			if errDel := doc.Delete("input." + strconv.Itoa(idx)); errDel != nil {
				return nil, false
			}
			if idx >= 0 && idx < len(inputItems) {
				inputItems = append(inputItems[:idx], inputItems[idx+1:]...)
			}
		}
		return inputItems, true
	}

	if !tools.Exists() || !tools.IsArray() {
		return inputItems, doc.SetRawBytes("tools", webSearchToolArrayJSON) == nil
	}
	return inputItems, doc.SetRawBytes("tools.-1", webSearchToolJSON) == nil
}

func isCodexFreePlanAuth(auth *cliproxyauth.Auth) bool {
	if auth == nil || auth.Attributes == nil {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(auth.Attributes["plan_type"]), "free")
}

func isImageGenerationFunctionTool(tool ojson.Result) bool {
	switch tool.Get("type").String() {
	case "function":
		return tool.Get("name").String() == "image_gen.imagegen"
	case "namespace":
		if tool.Get("name").String() != "image_gen" {
			return false
		}
		tools := tool.Get("tools")
		if !tools.IsArray() {
			return false
		}
		for _, nestedTool := range tools.Array() {
			if nestedTool.Get("type").String() == "function" && nestedTool.Get("name").String() == "imagegen" {
				return true
			}
		}
	}
	return false
}

func isCodexResponsesLiteRequest(body []byte, headers http.Header) bool {
	if strings.EqualFold(strings.TrimSpace(headers.Get(codexResponsesLiteHeader)), "true") {
		return true
	}
	// Codex Desktop mirrors websocket-only request headers into client_metadata.
	value := ojson.GetBytes(body, codexResponsesLiteMetadata)
	if !value.Exists() {
		return false
	}
	return value.Type == ojson.True || value.Type == ojson.String && strings.EqualFold(strings.TrimSpace(value.String()), "true")
}

// normalizeCodexResponsesLiteHTTP prepares a Codex request for the plain HTTP
// /responses upstream. It reports whether the request is a responses-lite request
// (so the caller sets the real X-OpenAI-Internal-Codex-Responses-Lite header the
// reference client sends on HTTP) and strips the websocket-only client_metadata
// artifacts that Codex mirrors onto the frame — reference prepareCodexRequest adds
// ws_request_header_x_openai_internal_codex_responses_lite and
// x-codex-ws-stream-request-start-ms only `if (input.websocket)`, so they must
// never leak into the HTTP request body. Detection runs before the strip because
// the ws mirror flag is itself a detection signal.
func normalizeCodexResponsesLiteHTTP(body []byte, headers http.Header) ([]byte, bool) {
	responsesLite := isCodexResponsesLiteRequest(body, headers)
	body, _ = ojson.DeleteBytes(body, codexResponsesLiteMetadata)
	body, _ = ojson.DeleteBytes(body, codexWSStreamStartMetadata)
	return body, responsesLite
}

// normalizeCodexResponsesLiteDoc prepares a Codex request for the plain HTTP
// /responses upstream in place. It reports whether the request is a
// responses-lite request (detected before the strip) and removes the
// websocket-only client_metadata artifacts the reference client only adds to
// websocket frames.
func normalizeCodexResponsesLiteDoc(doc *ojson.Doc, headers http.Header) bool {
	responsesLite := isCodexResponsesLiteRequestDoc(doc, headers)
	if doc != nil {
		_ = doc.Delete(codexResponsesLiteMetadata)
		_ = doc.Delete(codexWSStreamStartMetadata)
	}
	return responsesLite
}

// resolveCodexImageGenerationMode returns the disable-image-generation mode in effect
// for this request. Resolution is unified with the payload finalizer and the images
// endpoint via helps.ResolveCodexDisableImageGenerationMode (override -> attribute ->
// codex-api-key entry -> global).
func resolveCodexImageGenerationMode(cfg *config.Config, auth *cliproxyauth.Auth) config.DisableImageGenerationMode {
	return helps.ResolveCodexDisableImageGenerationMode(cfg, auth)
}

// codexPayloadConfigForAuth lets the final payload barrier honor a per-credential
// disable-image-generation override; the barrier otherwise re-applies the global mode
// after ensureImageGenerationTool and would undo a per-credential "off".
func codexPayloadConfigForAuth(cfg *config.Config, auth *cliproxyauth.Auth) *config.Config {
	if cfg == nil {
		return nil
	}
	mode := resolveCodexImageGenerationMode(cfg, auth)
	if mode == cfg.DisableImageGeneration {
		return cfg
	}
	override := *cfg
	override.DisableImageGeneration = mode
	return &override
}

func ensureImageGenerationTool(body []byte, baseModel string, auth *cliproxyauth.Auth, headers http.Header) []byte {
	doc := ojson.NewDoc(body)
	if !ensureImageGenerationToolDoc(doc, baseModel, auth, headers) {
		return body
	}
	return doc.Bytes()
}

func codexRequestHasReasoningForHostedImageDoc(doc *ojson.Doc, model string) bool {
	return helps.CodexRequestHasReasoningForHostedImageDoc(doc, model)
}

func isCodexResponsesLiteRequestForAuthDoc(doc *ojson.Doc, modelName string, auth *cliproxyauth.Auth, headers http.Header) bool {
	return helps.CodexResponsesLiteRequestForAuthDoc(doc, modelName, auth, headers)
}

func codexToolsAlreadyContainImageGenDoc(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	tools := doc.Get("tools")
	if !tools.Exists() || !tools.IsArray() {
		return false
	}
	for _, t := range tools.Array() {
		if t.Get("type").String() == "image_generation" || isImageGenerationFunctionTool(t) {
			return true
		}
	}
	return false
}

func appendImageGenerationToolDoc(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	tools := doc.Get("tools")
	if !tools.Exists() || !tools.IsArray() {
		return doc.SetRawBytes("tools", imageGenToolArrayJSON) == nil
	}
	return doc.SetRawBytes("tools.-1", imageGenToolJSON) == nil
}

func ensureImageGenerationToolDoc(doc *ojson.Doc, baseModel string, auth *cliproxyauth.Auth, headers http.Header) bool {
	return ensureImageGenerationToolDocWithItems(doc, nil, baseModel, auth, headers)
}

func ensureImageGenerationToolDocWithItems(doc *ojson.Doc, inputItems []ojson.Result, baseModel string, auth *cliproxyauth.Auth, headers http.Header) bool {
	if doc == nil || isCodexFreePlanAuth(auth) || codexToolsAlreadyContainImageGenDoc(doc) {
		return false
	}
	modelName := strings.TrimSpace(thinking.ParseSuffix(baseModel).ModelName)
	docModelName := strings.TrimSpace(thinking.ParseSuffix(doc.Get("model").String()).ModelName)
	if modelName == "" {
		modelName = docModelName
	}
	if helps.CodexModelSkipsAutoImageGeneration(modelName) || (docModelName != "" && docModelName != modelName && helps.CodexModelSkipsAutoImageGeneration(docModelName)) {
		return false
	}
	if isCodexResponsesLiteRequestForAuthDoc(doc, modelName, auth, headers) {
		return false
	}
	if isCodexResponsesLiteModel(modelName) && helps.CodexRequestHasReasoningForHostedImageDocWithItems(doc, inputItems, baseModel) {
		return false
	}
	return appendImageGenerationToolDoc(doc)
}

func resolveCodexGPTImage2BaseModel(cfg *config.Config) string {
	if cfg == nil {
		return codexOpenAIImagesMainModel
	}
	model := strings.TrimSpace(cfg.GPTImage2BaseModel)
	if model == "" {
		return codexOpenAIImagesMainModel
	}
	if !strings.HasPrefix(strings.ToLower(model), "gpt-") || isCodexResponsesLiteModel(model) {
		return codexOpenAIImagesMainModel
	}
	return model
}

// normalizeCodexImageGenerationToolsDoc strips parameters rejected by the
// hosted image_generation tool on Codex /responses (which binds to
// gpt-image-2-codex and rejects the complexity parameter).
func normalizeCodexImageGenerationToolsDoc(doc *ojson.Doc) bool {
	_, changed := normalizeCodexImageGenerationToolsDocWithItems(doc, nil)
	return changed
}

func normalizeCodexImageGenerationToolsDocWithItems(doc *ojson.Doc, inputItems []ojson.Result) ([]ojson.Result, bool) {
	if doc == nil {
		return inputItems, false
	}
	changed := false
	stripAtPath := func(toolsPath string) bool {
		tools := doc.Get(toolsPath)
		if !tools.IsArray() {
			return false
		}
		localChanged := false
		for idx, tool := range tools.Array() {
			if strings.TrimSpace(tool.Get("type").String()) != "image_generation" {
				continue
			}
			if tool.Get("complexity").Exists() {
				if doc.Delete(fmt.Sprintf("%s.%d.complexity", toolsPath, idx)) == nil {
					changed = true
					localChanged = true
				}
			}
		}
		return localChanged
	}
	stripAtPath("tools")
	if inputItems != nil {
		for idx, item := range inputItems {
			if !strings.Contains(item.Raw, "additional_tools") && !strings.Contains(item.Raw, "\\u") {
				continue
			}
			if strings.TrimSpace(item.Get("type").String()) != "additional_tools" {
				continue
			}
			if stripAtPath(fmt.Sprintf("input.%d.tools", idx)) {
				inputItems[idx] = doc.Get("input." + strconv.Itoa(idx))
			}
		}
		return inputItems, changed
	}
	input := doc.Get("input")
	if input.IsArray() && (strings.Contains(input.Raw, "additional_tools") || strings.Contains(input.Raw, "\\u")) {
		items := input.Array()
		inputMutated := false
		for idx, item := range items {
			if strings.TrimSpace(item.Get("type").String()) != "additional_tools" {
				continue
			}
			if stripAtPath(fmt.Sprintf("input.%d.tools", idx)) {
				items[idx] = doc.Get("input." + strconv.Itoa(idx))
				inputMutated = true
			}
		}
		if inputMutated {
			return items, changed
		}
	}
	return nil, changed
}

func normalizeCodexParallelToolCalls(body []byte, headers http.Header) []byte {
	doc := ojson.NewDoc(body)
	if !normalizeCodexParallelToolCallsDoc(doc, headers) {
		return body
	}
	return doc.Bytes()
}

func normalizeCodexParallelToolCallsDoc(doc *ojson.Doc, headers http.Header) bool {
	if doc == nil {
		return false
	}
	if isCodexResponsesLiteRequestDoc(doc, headers) {
		return helps.SetBoolIfDifferentDoc(doc, "parallel_tool_calls", false)
	}
	return normalizeCodexParallelToolCallsForToolsDoc(doc)
}

func normalizeCodexParallelToolCallsForTools(body []byte) []byte {
	doc := ojson.NewDoc(body)
	if !normalizeCodexParallelToolCallsForToolsDoc(doc) {
		return body
	}
	return doc.Bytes()
}

func normalizeCodexParallelToolCallsForToolsDoc(doc *ojson.Doc) bool {
	if doc == nil || !doc.Get("parallel_tool_calls").Exists() {
		return false
	}

	tools := doc.Get("tools")
	hasTools := tools.Exists() && tools.IsArray() && len(tools.Array()) > 0
	if hasTools {
		return false
	}

	return doc.Delete("parallel_tool_calls") == nil
}

func publishCodexImageToolUsage(ctx context.Context, reporter *helps.UsageReporter, body []byte, completedData []byte) {
	publishCodexImageToolUsageWithOutputItems(ctx, reporter, body, completedData, nil, nil)
}

func publishCodexImageToolUsageWithOutputItems(ctx context.Context, reporter *helps.UsageReporter, body []byte, completedData []byte, itemsByIndex map[int64][]byte, fallback [][]byte) {
	detail, ok := helps.ParseCodexImageToolUsageWithOutputItems(body, completedData, itemsByIndex, fallback)
	if !ok {
		return
	}
	reporter.EnsurePublished(ctx)
	reporter.PublishAdditionalModel(ctx, codexImageGenerationToolModel(body), detail)
}

func codexImageGenerationToolModel(body []byte) string {
	return codexImageGenerationToolModelFromTools(ojson.GetBytesNoCopy(body, "tools"))
}

func codexImageGenerationToolModelDoc(doc *ojson.Doc) string {
	if doc == nil || doc.Len() == 0 {
		return codexDefaultImageToolModel
	}
	return codexImageGenerationToolModelFromTools(doc.Get("tools"))
}

func codexImageGenerationToolModelFromTools(tools ojson.Result) string {
	if tools.IsArray() {
		for _, tool := range tools.Array() {
			if tool.Get("type").String() != "image_generation" {
				continue
			}
			if model := strings.TrimSpace(tool.Get("model").String()); model != "" {
				return strings.Clone(model)
			}
			break
		}
	}
	return codexDefaultImageToolModel
}
