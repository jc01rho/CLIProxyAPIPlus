package executor

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

const (
	minimaxDefaultBaseURL   = "https://api.minimax.io/anthropic"
	minimaxMessagesPath     = "/v1/messages"
	minimaxUserAgent        = "MiniMaxCode"
	minimaxAnthropicVersion = "2023-06-01"
	minimaxAgentID          = "main"
)

// MinimaxExecutor sends Anthropic Messages requests to the MiniMax API with the
// request shape and client headers of the MiniMax Code CLI.
type MinimaxExecutor struct {
	cfg *config.Config
}

// NewMinimaxExecutor creates a MiniMax executor.
func NewMinimaxExecutor(cfg *config.Config) *MinimaxExecutor {
	return &MinimaxExecutor{cfg: cfg}
}

// Identifier returns the executor identifier.
func (e *MinimaxExecutor) Identifier() string { return "minimax" }

// Refresh is a no-op because MiniMax API keys do not expire.
func (e *MinimaxExecutor) Refresh(_ context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	if auth == nil {
		return nil, statusErr{code: http.StatusUnauthorized, msg: "missing minimax auth"}
	}
	return auth, nil
}

// PrepareRequest injects the MiniMax credential and client headers.
func (e *MinimaxExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	apiKey, _ := minimaxCreds(auth)
	applyMinimaxHeaders(req, apiKey, "")
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(req, attrs)
	return nil
}

// HttpRequest injects credentials into the request and executes it.
func (e *MinimaxExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("minimax executor: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	httpReq := req.WithContext(ctx)
	if err := e.PrepareRequest(httpReq, auth); err != nil {
		return nil, err
	}
	return helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0).Do(httpReq)
}

// Execute performs a non-streaming Messages request.
func (e *MinimaxExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	prepared, err := e.prepare(ctx, auth, req, opts, baseModel, false)
	if err != nil {
		return resp, err
	}
	reporter.SetTranslatedReasoningEffort(prepared.body, prepared.to.String())
	httpResp, err := e.send(ctx, auth, prepared, reporter)
	if err != nil {
		return resp, err
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("minimax executor: close response body error: %v", errClose)
		}
	}()
	data, errRead := io.ReadAll(httpResp.Body)
	if errRead != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errRead)
		return resp, errRead
	}
	helps.AppendAPIResponseChunk(ctx, e.cfg, data)
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		helps.LogWithRequestID(ctx).Debugf("request error, error status: %d, error message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), data))
		return resp, classifyClaudeUpstreamErrorWithCooling(httpResp.StatusCode, httpResp.Header, data, false)
	}
	reporter.ObserveResponseModel(data)
	var param any
	out := sdktranslator.TranslateNonStream(ctx, prepared.to, prepared.responseFormat, req.Model, prepared.originalPayload, prepared.body, data, &param)
	if len(out) == 0 {
		return resp, statusErr{code: http.StatusBadGateway, msg: "minimax: empty translated response"}
	}
	reporter.Publish(ctx, helps.ParseClaudeUsage(data))
	if prepared.responseFormat == sdktranslator.FormatOpenAIResponse {
		out = helps.EnsureResponsesUsageDetails(out)
	}
	return cliproxyexecutor.Response{Payload: out, Headers: httpResp.Header.Clone()}, nil
}

// ExecuteStream performs a streaming Messages request.
func (e *MinimaxExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (_ *cliproxyexecutor.StreamResult, err error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	prepared, err := e.prepare(ctx, auth, req, opts, baseModel, true)
	if err != nil {
		return nil, err
	}
	reporter.SetTranslatedReasoningEffort(prepared.body, prepared.to.String())
	httpResp, err := e.send(ctx, auth, prepared, reporter)
	if err != nil {
		return nil, err
	}
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		data, errRead := io.ReadAll(httpResp.Body)
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("minimax executor: close response body error: %v", errClose)
		}
		helps.AppendAPIResponseChunk(ctx, e.cfg, data)
		if errRead != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errRead)
			if len(data) == 0 {
				data = []byte(fmt.Sprintf("failed to read error response body: %v", errRead))
			}
		}
		helps.LogWithRequestID(ctx).Debugf("request error, error status: %d, error message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), data))
		return nil, classifyClaudeUpstreamErrorWithCooling(httpResp.StatusCode, httpResp.Header, data, false)
	}

	out := make(chan cliproxyexecutor.StreamChunk, 1)
	go func() {
		defer close(out)
		defer func() {
			if errClose := httpResp.Body.Close(); errClose != nil {
				log.Errorf("minimax executor: close response body error: %v", errClose)
			}
		}()
		var streamUsage helps.StreamUsageBuffer
		defer streamUsage.Publish(ctx, reporter)
		fail := func(errStream error) {
			helps.RecordAPIResponseError(ctx, e.cfg, errStream)
			streamUsage.PublishFailure(ctx, reporter, errStream)
			select {
			case out <- cliproxyexecutor.StreamChunk{Err: errStream}:
			case <-ctx.Done():
			}
		}
		e.pumpStream(ctx, httpResp, prepared, req, reporter, &streamUsage, out, fail)
	}()
	return &cliproxyexecutor.StreamResult{Headers: httpResp.Header.Clone(), Chunks: out}, nil
}

// pumpStream reads the upstream SSE stream and forwards it, translating each
// line when the client does not speak the Messages format.
func (e *MinimaxExecutor) pumpStream(ctx context.Context, httpResp *http.Response, prepared *minimaxPreparedRequest, req cliproxyexecutor.Request, reporter *helps.UsageReporter, streamUsage *helps.StreamUsageBuffer, out chan<- cliproxyexecutor.StreamChunk, fail func(error)) {
	scanner := bufio.NewScanner(httpResp.Body)
	scanner.Buffer(nil, 52_428_800)
	passthrough := prepared.responseFormat == prepared.to
	var param any
	var event bytes.Buffer
	var messageID string
	var streamErr error
	completed := false
	forwarded := false
	eventName := ""
	send := func(payload []byte) bool {
		select {
		case out <- cliproxyexecutor.StreamChunk{Payload: payload}:
			return true
		case <-ctx.Done():
			return false
		}
	}
	for scanner.Scan() {
		line := scanner.Bytes()
		helps.AppendAPIResponseChunk(ctx, e.cfg, line)
		reporter.ObserveResponseModel(line)
		streamUsage.ObserveClaudeStream(line)
		event.Write(line)
		event.WriteByte('\n')
		trimmed := bytes.TrimSpace(line)
		if field, value, found := bytes.Cut(trimmed, []byte(":")); found {
			value = bytes.TrimSpace(value)
			switch string(field) {
			case "event":
				eventName = string(value)
			case "data":
				if errEvent := classifyClaudeStreamError(eventName, value, httpResp.Header, false); errEvent != nil {
					if passthrough && forwarded {
						send(bytes.Clone(event.Bytes()))
					}
					fail(errEvent)
					return
				}
			}
		}
		if len(trimmed) == 0 {
			observeClaudeSSEEvent(event.Bytes(), &messageID, &completed, &streamErr)
			streamUsage.ObserveClaudeSSEEvent(event.Bytes())
			if passthrough {
				if !send(bytes.Clone(event.Bytes())) {
					return
				}
				forwarded = true
			}
			event.Reset()
			eventName = ""
			if completed || streamErr != nil {
				break
			}
			continue
		}
		if passthrough {
			continue
		}
		chunks := sdktranslator.TranslateStream(ctx, prepared.to, prepared.responseFormat, req.Model, prepared.originalPayload, prepared.body, bytes.Clone(line), &param)
		for i := range chunks {
			payload := chunks[i]
			if prepared.responseFormat == sdktranslator.FormatOpenAIResponse {
				payload = helps.EnsureResponsesUsageDetails(payload)
			}
			if !send(payload) {
				return
			}
		}
	}
	if event.Len() > 0 {
		observeClaudeSSEEvent(event.Bytes(), &messageID, &completed, &streamErr)
		streamUsage.ObserveClaudeSSEEvent(event.Bytes())
		if passthrough && !send(bytes.Clone(event.Bytes())) {
			return
		}
	}
	if completed && streamErr == nil {
		return
	}
	errStream := scanner.Err()
	if errStream == nil {
		errStream = streamErr
	}
	if errStream == nil && ctx.Err() != nil {
		errStream = ctx.Err()
	}
	if errStream == nil {
		errStream = statusErr{code: http.StatusBadGateway, msg: "upstream stream closed before message_stop"}
	}
	fail(errStream)
}

// CountTokens estimates the input token count locally.
func (e *MinimaxExecutor) CountTokens(ctx context.Context, _ *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to := sdktranslator.FromString("claude")
	originalPayload := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayload = opts.OriginalRequest
	}
	originalTranslated, translated, err := helps.TranslateRequestPairReturningError(ctx, opts.Headers, e.cfg, from, to, baseModel, originalPayload, req.Payload, false, helps.APIKeyModelIsCompat(req))
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	// Count the same payload Execute would send, so configured payload rules apply.
	doc := ojson.NewDoc(translated)
	helps.ApplyPayloadConfigWithRequestDoc(e.cfg, baseModel, to.String(), from.String(), "", doc, originalTranslated, helps.PayloadRequestedModel(opts, req.Model), helps.PayloadRequestPath(opts), opts.Headers)
	translated = doc.Bytes()
	enc, err := helps.TokenizerForModel(baseModel)
	if err != nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("minimax executor: tokenizer init failed: %w", err)
	}
	count, err := helps.CountClaudeChatTokens(enc, translated)
	if err != nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("minimax executor: token counting failed: %w", err)
	}
	usageJSON := []byte(fmt.Sprintf(`{"input_tokens":%d}`, count))
	return cliproxyexecutor.Response{Payload: sdktranslator.TranslateTokenCount(ctx, to, responseFormat, count, usageJSON)}, nil
}

type minimaxPreparedRequest struct {
	httpReq         *http.Request
	body            []byte
	originalPayload []byte
	to              sdktranslator.Format
	responseFormat  sdktranslator.Format
	url             string
}

// prepare builds the upstream request. Payload configuration is applied last so
// that no later step can overwrite configured values.
func (e *MinimaxExecutor) prepare(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, baseModel string, stream bool) (*minimaxPreparedRequest, error) {
	apiKey, baseURL := minimaxCreds(auth)
	from := opts.SourceFormat
	to := sdktranslator.FromString("claude")
	originalPayload := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayload = opts.OriginalRequest
	}
	originalTranslated, translated, err := helps.TranslateRequestPairReturningError(ctx, opts.Headers, e.cfg, from, to, baseModel, originalPayload, req.Payload, stream, helps.APIKeyModelIsCompat(req))
	if err != nil {
		return nil, err
	}
	doc := ojson.NewDoc(translated)
	helps.SetStringIfDifferentDoc(doc, "model", baseModel)
	if err = helps.ApplyRequestThinkingDoc(doc, req, opts, from.String(), to.String(), e.Identifier()); err != nil {
		return nil, err
	}
	normalizeMinimaxRequestDoc(doc, stream)
	helps.ApplyPayloadConfigWithRequestDoc(e.cfg, baseModel, to.String(), from.String(), "", doc, originalTranslated, helps.PayloadRequestedModel(opts, req.Model), helps.PayloadRequestPath(opts), opts.Headers)
	body := doc.Bytes()

	url := baseURL + minimaxMessagesPath
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	applyMinimaxHeaders(httpReq, apiKey, minimaxSessionID(ctx, req, opts))
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(httpReq, attrs, opts.Headers)
	return &minimaxPreparedRequest{
		httpReq:         httpReq,
		body:            body,
		originalPayload: originalPayload,
		to:              to,
		responseFormat:  cliproxyexecutor.ResponseFormatOrSource(opts),
		url:             url,
	}, nil
}

func (e *MinimaxExecutor) send(ctx context.Context, auth *cliproxyauth.Auth, prepared *minimaxPreparedRequest, reporter *helps.UsageReporter) (*http.Response, error) {
	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       prepared.url,
		Method:    http.MethodPost,
		Headers:   prepared.httpReq.Header.Clone(),
		Body:      prepared.body,
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})
	httpClient := reporter.TrackHTTPClient(helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0))
	httpResp, err := httpClient.Do(prepared.httpReq)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return nil, err
	}
	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
	return httpResp, nil
}

// minimaxCreds resolves the API key and the messages base URL of an auth.
func minimaxCreds(auth *cliproxyauth.Auth) (apiKey, baseURL string) {
	if auth != nil && auth.Attributes != nil {
		apiKey = strings.TrimSpace(auth.Attributes["api_key"])
		baseURL = strings.TrimSpace(auth.Attributes["base_url"])
	}
	if baseURL == "" {
		baseURL = minimaxDefaultBaseURL
	}
	return apiKey, strings.TrimSuffix(baseURL, "/")
}

// applyMinimaxHeaders sets the header set MiniMax Code sends for an API-key
// Messages request. The session header is omitted when no session identity is
// known.
func applyMinimaxHeaders(req *http.Request, apiKey, sessionID string) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if apiKey != "" {
		req.Header.Set("X-Api-Key", apiKey)
	}
	req.Header.Set("Anthropic-Version", minimaxAnthropicVersion)
	req.Header.Set("Anthropic-Dangerous-Direct-Browser-Access", "true")
	req.Header.Set("User-Agent", minimaxUserAgent)
	if sessionID != "" {
		req.Header.Set("X-Mavis-Session-Id", sessionID)
	}
	req.Header.Set("X-Mavis-Agent-Id", minimaxAgentID)
	req.Header.Set("X-Mavis-Timezone-Offset", minimaxTimezoneOffset(time.Now()))
}

// minimaxTimezoneOffset is the local UTC offset in seconds east of UTC.
func minimaxTimezoneOffset(now time.Time) string {
	_, offset := now.Zone()
	return strconv.Itoa(offset)
}

// minimaxSessionID derives an opaque per-conversation id from the proxy's
// session identity so the raw downstream id never reaches the provider.
func minimaxSessionID(ctx context.Context, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) string {
	identity := openCodeSessionIdentity(opts.Metadata, req.Metadata)
	if identity == "" {
		if fromCtx := util.SessionIDFromContext(ctx); fromCtx != "" && !isLCPRoutingIdentity(fromCtx, opts.Metadata, req.Metadata) {
			identity = fromCtx
		}
	}
	if identity == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("minimax-session:" + identity))
	hexSum := hex.EncodeToString(sum[:16])
	return hexSum[0:8] + "-" + hexSum[8:12] + "-" + hexSum[12:16] + "-" + hexSum[16:20] + "-" + hexSum[20:32]
}

// normalizeMinimaxRequestDoc reshapes a Messages body to what MiniMax Code
// sends: adaptive or disabled thinking only, and eager tool input streaming on
// custom tools.
func normalizeMinimaxRequestDoc(doc *ojson.Doc, stream bool) {
	if thinkingType := doc.Get("thinking.type").String(); thinkingType == "enabled" || thinkingType == "adaptive" {
		_ = doc.Delete("thinking.budget_tokens")
		_ = doc.Set("thinking.type", "adaptive")
		if !doc.Get("thinking.display").Exists() {
			_ = doc.Set("thinking.display", "summarized")
		}
	}
	for i, tool := range doc.Get("tools").Array() {
		if toolType := tool.Get("type").String(); toolType != "" && toolType != "custom" {
			continue
		}
		_ = doc.Set("tools."+strconv.Itoa(i)+".eager_input_streaming", true)
	}
	helps.SetBoolIfDifferentDoc(doc, "stream", stream)
}
