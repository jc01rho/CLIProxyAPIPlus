// Package logging provides Gin middleware for HTTP request logging and panic recovery.
// It integrates Gin web framework with logrus for structured logging of HTTP requests,
// responses, and error handling with panic recovery capabilities.
package logging

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// aiAPIPrefixes defines path prefixes for AI API requests that should have request ID tracking.
var aiAPIPrefixes = []string{
	"/v1",
	"/v1beta",
	"/openai/v1",
	"/backend-api/codex",
	"/muse-code",
}

const (
	skipGinLogKey                    = "__gin_skip_request_logging__"
	requestBodyKey                   = "__gin_request_body__"
	creditsUsedKey                   = "__antigravity_credits_used__"
	providerAuthContextKey           = "cliproxy.provider_auth"
	ginProviderAuthKey               = "providerAuth"
	fallbackInfoContextKey           = "cliproxy.fallback_info"
	ginFallbackInfoKey               = "fallbackInfo"
	billingDecisionContextKey        = "cliproxy.billing_decision"
	ginBillingDecisionKey            = "billingClassDecision"
	ginAPIRequestSummaryKey          = "API_REQUEST_SUMMARY"
	defaultDetailedAPILogBodyLimit   = 4096
	maxGinCapturedAIRequestBodyBytes = 32 << 20
)

func detailedAPILogBodyLimit(cfg *config.Config) int {
	if cfg == nil || cfg.DetailedAPIErrorBodyLogLimit == 0 {
		return defaultDetailedAPILogBodyLimit
	}
	return cfg.DetailedAPIErrorBodyLogLimit
}

func truncateDetailedAPILogBody(body string, limit int) string {
	if limit < 0 || len(body) <= limit {
		return body
	}
	if limit == 0 {
		return "...[truncated]"
	}
	if !utf8.ValidString(body[:limit]) {
		for limit > 0 && !utf8.ValidString(body[:limit]) {
			limit--
		}
	}
	return body[:limit] + "...[truncated]"
}

func formatDetailedLogBody(cfg *config.Config, body []byte) string {
	if len(body) == 0 {
		return "\"\""
	}
	formatted := strings.ToValidUTF8(string(body), "�")
	formatted = truncateDetailedAPILogBody(formatted, detailedAPILogBodyLimit(cfg))
	return strconv.QuoteToASCII(formatted)
}

func formatDetailedRequestLogBody(cfg *config.Config, path string, body []byte) string {
	return formatDetailedLogBody(cfg, redactAccessLogRequestBody(path, body))
}

func redactAccessLogRequestBody(path string, body []byte) []byte {
	if len(body) == 0 {
		return body
	}

	var fields []string
	switch {
	case strings.HasPrefix(path, "/v1/chat/completions"):
		fields = []string{"messages"}
	case strings.HasPrefix(path, "/v1/responses"):
		fields = []string{"instructions"}
	default:
		return body
	}

	redacted := body
	for _, field := range fields {
		next, errDelete := sjson.DeleteBytes(redacted, field)
		if errDelete != nil {
			return body
		}
		redacted = next
	}
	return redacted
}

func getProviderAuthFromContext(c *gin.Context) (provider, authID, authLabel string) {
	if c == nil {
		return "", "", ""
	}

	// First try to get from Gin context (set by conductor.go)
	if v, exists := c.Get(ginProviderAuthKey); exists {
		if authInfo, ok := v.(map[string]string); ok {
			return authInfo["provider"], authInfo["auth_id"], authInfo["auth_label"]
		}
	}

	// Fallback to request context
	if c.Request == nil {
		return "", "", ""
	}
	ctx := c.Request.Context()
	if ctx == nil {
		return "", "", ""
	}
	if v, ok := ctx.Value(providerAuthContextKey).(map[string]string); ok {
		return v["provider"], v["auth_id"], v["auth_label"]
	}
	return "", "", ""
}

func getFallbackInfoFromContext(c *gin.Context) (requestedModel, actualModel string) {
	if c == nil {
		return "", ""
	}

	if v, exists := c.Get(ginFallbackInfoKey); exists {
		if info, ok := v.(map[string]string); ok {
			return info["requested_model"], info["actual_model"]
		}
	}

	if c.Request == nil {
		return "", ""
	}
	ctx := c.Request.Context()
	if ctx == nil {
		return "", ""
	}
	if v, ok := ctx.Value(fallbackInfoContextKey).(map[string]string); ok {
		return v["requested_model"], v["actual_model"]
	}
	return "", ""
}

func getUsageDetailFromContext(c *gin.Context) *usage.Detail {
	if c == nil {
		return nil
	}

	if v, exists := c.Get("usageDetail"); exists {
		if detail, ok := v.(*usage.Detail); ok {
			return detail
		}
		if detail, ok := v.(usage.Detail); ok {
			return &detail
		}
	}
	return nil
}

func getBillingDecisionFromContext(c *gin.Context) (billingClass, reason string) {
	if c == nil {
		return "", ""
	}

	if v, exists := c.Get(ginBillingDecisionKey); exists {
		if info, ok := v.(map[string]string); ok {
			return info["billing_class"], info["reason"]
		}
	}

	if c.Request == nil {
		return "", ""
	}
	ctx := c.Request.Context()
	if ctx == nil {
		return "", ""
	}
	if v, ok := ctx.Value(billingDecisionContextKey).(map[string]string); ok {
		return v["billing_class"], v["reason"]
	}
	return "", ""
}

func getUpstreamRequestInfoFromContext(c *gin.Context) (url, model string) {
	if c == nil {
		return "", ""
	}
	if v, exists := c.Get(ginAPIRequestSummaryKey); exists {
		switch summary := v.(type) {
		case map[string]string:
			return strings.TrimSpace(summary["url"]), strings.TrimSpace(summary["model"])
		}
	}

	if apiRequest, exists := c.Get("API_REQUEST"); exists {
		if bodyBytes, ok := apiRequest.([]byte); ok && len(bodyBytes) > 0 {
			text := string(bodyBytes)
			if idx := strings.LastIndex(text, "Upstream URL: "); idx >= 0 {
				line := text[idx+len("Upstream URL: "):]
				if end := strings.IndexByte(line, '\n'); end >= 0 {
					url = strings.TrimSpace(line[:end])
				} else {
					url = strings.TrimSpace(line)
				}
			}
		}
	}
	return url, ""
}

// GinLogrusLogger returns a Gin middleware handler that logs HTTP requests and responses
// using logrus. It captures request details including method, path, status code, latency,
// client IP, model name, and auth key name. Request ID is only added for AI API requests.
//
// Output format (AI API): [2025-12-23 20:14:10] [info ] | a1b2c3d4 | 200 |       23.559s | ... | model (auth)
// Output format (others): [2025-12-23 20:14:10] [info ] | -------- | 200 |       23.559s | ...
//
// Returns:
//   - gin.HandlerFunc: A middleware handler for request logging
func GinLogrusLogger(configs ...*config.Config) gin.HandlerFunc {
	var cfg *config.Config
	if len(configs) > 0 {
		cfg = configs[0]
	}
	return func(c *gin.Context) {
		start := time.Now()
		path := c.Request.URL.Path
		raw := util.MaskSensitiveQuery(c.Request.URL.RawQuery)
		// OAuth state is a callback capability; authorization codes and issued
		// client IDs must not be included in management access logs either.
		if strings.HasPrefix(path, "/v8/management/oauth/") || path == "/google-ultra/callback" {
			raw = ""
		}

		// Copy the AI request body as the handler reads it instead of reading it up
		// front, so a request rejected before its handler (authentication, CORS
		// preflight) is answered without consuming its body (upstream 477605dc6).
		// The handler still sees at most limit+1 bytes, as before.
		var requestBody []byte
		var bodyCopy *ginCapturedRequestBody
		if isAIAPIPath(path) && c.Request.Body != nil && c.Request.Body != http.NoBody {
			limit := int64(maxGinCapturedAIRequestBodyBytes)
			if configured := c.GetInt64("maxRequestBodyBytes"); configured > 0 {
				limit = configured
			}
			bodyCopy = &ginCapturedRequestBody{original: c.Request.Body, limit: limit}
			c.Request.Body = bodyCopy
			defer func() { _ = bodyCopy.original.Close() }()
		}

		// Only generate request ID for AI API paths
		var requestID string
		if isAIAPIPath(path) {
			generatedID, errGenerate := GenerateRequestID()
			if errGenerate != nil {
				log.WithError(errGenerate).Error("failed to generate request ID")
			} else {
				requestID = generatedID
				SetGinRequestID(c, requestID)
				ctx := WithRequestID(c.Request.Context(), requestID)
				ctx = context.WithValue(ctx, "gin", c)
				c.Request = c.Request.WithContext(ctx)
			}
		}

		c.Next()

		// Keep failed health probes visible, including responses from global middleware.
		if path == "/healthz" && (c.Request.Method == http.MethodGet || c.Request.Method == http.MethodHead) &&
			c.Writer.Status() >= http.StatusOK && c.Writer.Status() < http.StatusMultipleChoices {
			return
		}

		if shouldSkipGinRequestLogging(c) {
			return
		}

		if raw != "" {
			path = path + "?" + raw
		}

		latency := time.Since(start)
		if latency > time.Minute {
			latency = latency.Truncate(time.Second)
		} else {
			latency = latency.Truncate(time.Millisecond)
		}

		statusCode := c.Writer.Status()
		clientIP := c.ClientIP()
		method := c.Request.Method
		errorMessage := strings.TrimSpace(c.Errors.ByType(gin.ErrorTypePrivate).String())

		modelName := ""
		if len(requestBody) == 0 {
			if storedBody, exists := c.Get(requestBodyKey); exists {
				if bodyBytes, ok := storedBody.([]byte); ok {
					requestBody = bodyBytes
				}
			}
		}
		if len(requestBody) == 0 && bodyCopy != nil {
			if bodyCopy.shouldDrainAfterHandler(c.Request.Method, statusCode) {
				bodyCopy.drain()
			}
			requestBody = bodyCopy.buf.Bytes()
		}
		if len(requestBody) > 0 {
			modelName = gjson.GetBytes(requestBody, "model").String()
			modelName = strings.TrimSpace(modelName)
		}

		authKeyName := ""
		if apiKey, exists := c.Get("apiKey"); exists {
			if keyStr, ok := apiKey.(string); ok {
				authKeyName = keyStr
			}
		}

		provider, authID, authLabel := getProviderAuthFromContext(c)
		requestedModel, actualModel := getFallbackInfoFromContext(c)
		billingClass, billingReason := getBillingDecisionFromContext(c)
		upstreamURL, upstreamModel := getUpstreamRequestInfoFromContext(c)
		providerInfo := ""
		if provider != "" {
			displayAuth := authLabel
			if displayAuth == "" {
				displayAuth = authID
			}
			if displayAuth != "" {
				providerInfo = fmt.Sprintf("%s:%s", provider, displayAuth)
			} else {
				providerInfo = provider
			}
		}

		if requestID == "" {
			requestID = "--------"
		}

		logLine := fmt.Sprintf("%3d | %13v | %15s | %-7s %q", statusCode, latency, clientIP, method, path)

		if isAIAPIPath(path) && (modelName != "" || providerInfo != "" || authKeyName != "") {
			displayModelName := modelName
			if requestedModel != "" && actualModel != "" && requestedModel != actualModel && modelName != actualModel {
				shownRequested := requestedModel
				// Body model is the client's original id. After time-gate
				// route fallback, alias mapping may overwrite fallback info to
				// (alias, upstream); keep the original id on the 200 line.
				if modelName != "" && modelName != requestedModel {
					shownRequested = modelName
				}
				displayModelName = fmt.Sprintf("%s (%s)", actualModel, shownRequested)
				if upstreamModel != "" && actualModel != upstreamModel && modelName != upstreamModel {
					displayModelName = fmt.Sprintf("%s → %s", displayModelName, upstreamModel)
				}
			} else if displayModelName != "" && upstreamModel != "" && displayModelName != upstreamModel {
				displayModelName = fmt.Sprintf("%s → %s", displayModelName, upstreamModel)
			} else if displayModelName == "" && upstreamModel != "" {
				displayModelName = upstreamModel
			}

			if displayModelName != "" && providerInfo != "" {
				logLine = logLine + " | " + fmt.Sprintf("%s | %s", displayModelName, providerInfo)
			} else if displayModelName != "" && authKeyName != "" {
				logLine = logLine + " | " + fmt.Sprintf("%s | %s", displayModelName, authKeyName)
			} else if displayModelName != "" {
				logLine = logLine + " | " + displayModelName
			} else if providerInfo != "" {
				logLine = logLine + " | " + providerInfo
			} else if authKeyName != "" {
				logLine = logLine + " | " + authKeyName
			}
		}

		if isAIAPIPath(path) && (billingClass != "" || billingReason != "") {
			billingSegment := ""
			if billingClass != "" {
				billingSegment = fmt.Sprintf("billing class=%s", billingClass)
			}
			if billingReason != "" {
				if billingSegment != "" {
					billingSegment = billingSegment + " "
				}
				billingSegment = billingSegment + fmt.Sprintf("reason=%s", billingReason)
			}
			if billingSegment != "" {
				logLine = logLine + " | " + billingSegment
			}
		}

		if isAIAPIPath(path) && upstreamURL != "" {
			logLine = logLine + " | upstream=" + upstreamURL
		}

		// tokensLogged tracks whether we successfully appended a tokens segment
		// in this iteration. When streaming requests cannot extract usage from
		// the response body, we still want to flag the request as streamed so
		// operators can tell why tokens are missing. The flag is computed before
		// the (streamed) segment so we only emit "(streamed)" when no token
		// detail is available.
		tokensLogged := false

		// Append token usage if available
		if isAIAPIPath(path) {
			detail := getUsageDetailFromContext(c)
			if detail == nil {
				detail = extractUsageFromAPIResponse(c)
			}
			if detail != nil {
				var parts []string
				if detail.InputTokens > 0 {
					parts = append(parts, fmt.Sprintf("in=%d", detail.InputTokens))
				}
				if detail.OutputTokens > 0 {
					parts = append(parts, fmt.Sprintf("out=%d", detail.OutputTokens))
				}
				if detail.CachedTokens > 0 {
					parts = append(parts, fmt.Sprintf("cached=%d", detail.CachedTokens))
					freshTokens := detail.InputTokens - detail.CachedTokens
					if freshTokens > 0 {
						parts = append(parts, fmt.Sprintf("fresh=%d", freshTokens))
					}
				}
				if len(parts) > 0 {
					logLine = logLine + " | tokens " + strings.Join(parts, " ")
					// Mark that gin_logger already included usage in this log line
					// so that publishRecord doesn't emit a duplicate completion log.
					c.Set("__usage_logged__", true)
					tokensLogged = true
				}
			}
		}

		if isAIAPIPath(path) && len(requestBody) > 0 && gjson.GetBytes(requestBody, "stream").Bool() && !tokensLogged {
			logLine = logLine + " | (streamed)"
		}

		if creditsUsed(c) {
			logLine += " [credits]"
		}
		if errorMessage != "" {
			logLine = logLine + " | " + truncateDetailedAPILogBody(strings.ToValidUTF8(errorMessage, "�"), detailedAPILogBodyLimit(cfg))
		}

		logBodies := isAIAPIPath(path) && (statusCode >= http.StatusBadRequest || (cfg != nil && cfg.RequestLogSuccessBody))
		if logBodies {
			if len(requestBody) > 0 {
				logLine = logLine + " | request=" + formatDetailedRequestLogBody(cfg, path, requestBody)
			}
			if apiResponse, exists := c.Get("API_RESPONSE"); exists {
				if bodyBytes, ok := apiResponse.([]byte); ok && len(bodyBytes) > 0 {
					logLine = logLine + " | response=" + formatDetailedLogBody(cfg, bodyBytes)
				}
			}
		}

		// Identify callers on successful AI requests as well as failures.
		// Read request headers because routing may not have populated apiKey
		// on errors. Successful non-AI requests keep credentials out of the log.
		if (isAIAPIPath(path) || statusCode >= http.StatusBadRequest) && c.Request != nil {
			if apiKeyValue := extractDownstreamAPIKeyFromRequest(c.Request); apiKeyValue != "" {
				logLine = logLine + " | downstream_api_key=" + apiKeyValue
			}
		}

		// Correlate the access log line with the X-CPA-TRACE-ID response header and the replica.
		if isAIAPIPath(path) {
			if traceID := GetGinCPATraceID(c); traceID != "" {
				logLine = logLine + " | trace_id=" + traceID
				serverID := GetGinCPAServerID(c)
				if serverID == "" && cfg != nil {
					serverID = strings.TrimSpace(cfg.ServerID)
				}
				if serverID != "" {
					logLine = logLine + " | server_id=" + serverID
				}
			}
		}

		entry := log.WithField("request_id", requestID)
		switch {
		case statusCode >= http.StatusInternalServerError:
			entry.Error(logLine)
		case statusCode >= http.StatusBadRequest:
			entry.Warn(logLine)
		default:
			entry.Info(logLine)
		}
	}
}

// isAIAPIPath checks if the given path is an AI API endpoint that should have request ID tracking.
// ginCapturedRequestBody passes at most limit+1 bytes of the request body to
// the handler and keeps a copy of them for the access log.
type ginCapturedRequestBody struct {
	original io.ReadCloser
	buf      bytes.Buffer
	limit    int64
	done     bool
}

func (b *ginCapturedRequestBody) Read(p []byte) (int, error) {
	allowed := b.limit
	if allowed < math.MaxInt64 {
		allowed++
	}
	remaining := allowed - int64(b.buf.Len())
	if b.done || remaining <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > remaining {
		p = p[:remaining]
	}
	n, err := b.original.Read(p)
	b.buf.Write(p[:n])
	if err != nil {
		b.done = true
	}
	return n, err
}

func (b *ginCapturedRequestBody) Close() error { return b.original.Close() }

// shouldDrainAfterHandler reports whether the unread rest of the body may be
// read for the log: never for a request rejected as unauthenticated or
// forbidden, a redirect, or a method that carries no request payload.
func (b *ginCapturedRequestBody) shouldDrainAfterHandler(method string, status int) bool {
	if b.done {
		return false
	}
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch:
	default:
		return false
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return false
	}
	return status < http.StatusMultipleChoices || status >= http.StatusBadRequest
}

func (b *ginCapturedRequestBody) drain() {
	_, _ = io.Copy(io.Discard, b)
}

func isAIAPIPath(path string) bool {
	for _, prefix := range aiAPIPrefixes {
		if path == prefix || strings.HasPrefix(path, prefix+"/") {
			return true
		}
	}
	return false
}

// GinLogrusRecovery returns a Gin middleware handler that recovers from panics and logs
// them using logrus. When a panic occurs, it captures the panic value, stack trace,
// and request path, then returns a 500 Internal Server Error response to the client.
//
// Returns:
//   - gin.HandlerFunc: A middleware handler for panic recovery
func GinLogrusRecovery() gin.HandlerFunc {
	return gin.CustomRecovery(func(c *gin.Context, recovered interface{}) {
		if err, ok := recovered.(error); ok && errors.Is(err, http.ErrAbortHandler) {
			// Let net/http handle ErrAbortHandler so the connection is aborted without noisy stack logs.
			panic(http.ErrAbortHandler)
		}

		log.WithFields(log.Fields{
			"panic": recovered,
			"stack": string(debug.Stack()),
			"path":  c.Request.URL.Path,
		}).Error("recovered from panic")

		c.AbortWithStatus(http.StatusInternalServerError)
	})
}

// SkipGinRequestLogging marks the provided Gin context so that GinLogrusLogger
// will skip emitting a log line for the associated request.
func SkipGinRequestLogging(c *gin.Context) {
	if c == nil {
		return
	}
	c.Set(skipGinLogKey, true)
}

func shouldSkipGinRequestLogging(c *gin.Context) bool {
	if c == nil {
		return false
	}
	val, exists := c.Get(skipGinLogKey)
	if !exists {
		return false
	}
	flag, ok := val.(bool)
	return ok && flag
}

// GetRequestBody retrieves the request body from context or reads it from the request.
// This allows handlers to read the body multiple times.
func GetRequestBody(c *gin.Context) []byte {
	if c == nil {
		return nil
	}
	if body, exists := c.Get(requestBodyKey); exists {
		if bodyBytes, ok := body.([]byte); ok {
			return bodyBytes
		}
	}
	if c.Request.Body != nil {
		body, _ := io.ReadAll(c.Request.Body)
		c.Request.Body = io.NopCloser(bytes.NewReader(body))
		c.Set(requestBodyKey, body)
		return body
	}
	return nil
}

// creditsUsed reports whether the request consumed Antigravity credits.
func creditsUsed(c *gin.Context) bool {
	if c == nil {
		return false
	}
	val, exists := c.Get(creditsUsedKey)
	if !exists {
		return false
	}
	flag, ok := val.(bool)
	return ok && flag
}

// extractDownstreamAPIKey returns the original downstream client's API key so
// operators can identify the exact configured credential that triggered a
// WARN/ERROR access log.
func extractDownstreamAPIKey(header http.Header) string {
	return util.ExtractDownstreamAPIKey(header)
}

// extractDownstreamAPIKeyFromRequest falls back to the query credentials the access
// provider also accepts (?key= and ?auth_token=), so a rejected request is still
// attributable when the caller sent no credential header.
func extractDownstreamAPIKeyFromRequest(r *http.Request) string {
	if r == nil {
		return ""
	}
	if value := extractDownstreamAPIKey(r.Header); value != "" {
		return value
	}
	if r.URL == nil {
		return ""
	}
	query := r.URL.Query()
	for _, name := range []string{"key", "auth_token"} {
		if secret := strings.TrimSpace(query.Get(name)); secret != "" {
			return secret
		}
	}
	return ""
}

// extractUsageFromAPIResponse parses usage information from the API_RESPONSE body
// stored in gin context. Handles OpenAI and Claude response formats.
func extractUsageFromAPIResponse(c *gin.Context) *usage.Detail {
	if c == nil {
		return nil
	}

	apiResp, exists := c.Get("API_RESPONSE")
	if !exists {
		return nil
	}
	bodyBytes, ok := apiResp.([]byte)
	if !ok || len(bodyBytes) == 0 {
		return nil
	}

	body := string(bodyBytes)
	detail := &usage.Detail{}

	// OpenAI format: {"usage": {"prompt_tokens": N, "completion_tokens": M, "total_tokens": T, "prompt_tokens_details": {"cached_tokens": C}}}
	usageResult := gjson.Get(body, "usage")
	if usageResult.Exists() && usageResult.IsObject() {
		detail.InputTokens = usageResult.Get("prompt_tokens").Int()
		detail.OutputTokens = usageResult.Get("completion_tokens").Int()
		detail.TotalTokens = usageResult.Get("total_tokens").Int()
		detail.CachedTokens = usageResult.Get("prompt_tokens_details.cached_tokens").Int()
		detail.ReasoningTokens = usageResult.Get("completion_tokens_details.reasoning_tokens").Int()
		return detail
	}

	// Claude format: {"usage": {"input_tokens": N, "output_tokens": M, "cache_creation_input_tokens": C1, "cache_read_input_tokens": C2}}
	if detail.InputTokens == 0 && detail.OutputTokens == 0 {
		detail.InputTokens = usageResult.Get("input_tokens").Int()
		detail.OutputTokens = usageResult.Get("output_tokens").Int()
		detail.CachedTokens = usageResult.Get("cache_read_input_tokens").Int()
		if detail.InputTokens > 0 || detail.OutputTokens > 0 {
			return detail
		}
	}

	// Gemini format: {"usageMetadata": {"promptTokenCount": N, "candidatesTokenCount": M, "cachedContentTokenCount": C}}
	geminiUsage := gjson.Get(body, "usageMetadata")
	if geminiUsage.Exists() && geminiUsage.IsObject() {
		detail.InputTokens = geminiUsage.Get("promptTokenCount").Int()
		detail.OutputTokens = geminiUsage.Get("candidatesTokenCount").Int()
		detail.CachedTokens = geminiUsage.Get("cachedContentTokenCount").Int()
		if detail.InputTokens > 0 || detail.OutputTokens > 0 {
			return detail
		}
	}

	// No usage found
	return nil
}
