package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// openAICompatModelSubstitutionRetries is how many extra attempts follow a response
// whose model differs from the requested one.
const openAICompatModelSubstitutionRetries = 2

// rejectModelSubstitution reports whether this credential's provider asked for
// substituted responses to be discarded.
func (e *OpenAICompatExecutor) rejectModelSubstitution(auth *cliproxyauth.Auth, req cliproxyexecutor.Request) bool {
	compat := e.resolveCompatConfig(auth, req)
	return compat != nil && compat.RejectModelSubstitution
}

func newModelSubstitutionError(requested, served string) statusErr {
	return statusErr{code: http.StatusBadGateway, msg: fmt.Sprintf("upstream served model %q for requested model %q", served, requested)}
}

// openAICompatEmptyCompletionError marks a completed upstream response that carries no
// output tokens and no usable output. It is a dead generation, so the attempt fails and the
// conductor moves on to another provider.
//
// The status is 503, not 502 and not a transient_transport code. The conductor keeps the
// credential attempt budget (max-retry-credentials) only for 429, 503 and 504, so those
// failures walk on to the next untried provider. A 502 consumes the budget even while other
// providers remain: the two top-priority credentials of the failing provider use it up, and
// that provider's own request-retry then repeats them every round (one request kept calling an
// upstream that answered empty each time, observed on 2026-12-15 with request-retry 60). A
// transient_transport code additionally skips credential cooling, which keeps those keys
// eligible for those rounds. A 503 cools the credential like any transient upstream error;
// that is intended: a key that answers empty is unhealthy for a short while.
type openAICompatEmptyCompletionError struct {
	statusErr
}

func newOpenAICompatEmptyCompletionError(provider string) openAICompatEmptyCompletionError {
	return openAICompatEmptyCompletionError{statusErr: statusErr{
		code: http.StatusServiceUnavailable,
		msg:  provider + " upstream returned an empty completion (0 output tokens)",
	}}
}

func logEmptyCompletion(ctx context.Context, provider, model string) {
	helps.LogWithRequestID(ctx).Warnf("%s: upstream returned an empty completion for model %q; failing the attempt so another credential can answer", provider, model)
}

func logModelSubstitutionRetry(ctx context.Context, provider, requested, served string, attempt int) {
	helps.LogWithRequestID(ctx).Warnf("%s: upstream served model %q for requested model %q; discarding response (attempt %d/%d)", provider, served, requested, attempt, openAICompatModelSubstitutionRetries+1)
}

func (e *OpenAICompatExecutor) useNativeResponses(auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) bool {
	compat := e.resolveCompatConfig(auth, req)
	if compat == nil {
		return false
	}
	return helps.CompatModelResponsesOnly(compat, thinking.ParseSuffix(req.Model).ModelName, thinking.ParseSuffix(helps.PayloadRequestedModel(opts, req.Model)).ModelName, opencodeDefaultsToNativeResponses(compat.BaseURL))
}

// streamOnlyProvider reports whether the credential's provider serves every
// model exclusively over SSE.
func (e *OpenAICompatExecutor) streamOnlyProvider(auth *cliproxyauth.Auth, req cliproxyexecutor.Request) bool {
	compat := e.resolveCompatConfig(auth, req)
	return compat != nil && compat.StreamOnly
}

// readCompatResponsesStream folds a Responses event stream into the single
// response object carried by its terminal event. The returned body is what a
// buffered upstream would have answered, so the caller needs no other change.
// A body that is not an event stream is returned untouched.
func readCompatResponsesStream(body io.Reader) ([]byte, error) {
	raw, errRead := io.ReadAll(body)
	if errRead != nil {
		return nil, errRead
	}
	reader := helps.NewResponsesEventReader(bytes.NewReader(raw))
	for {
		event, data, errNext := reader.Next()
		if errNext != nil {
			return raw, nil
		}
		switch event {
		case "response.completed", "response.incomplete", "response.failed":
			if response := gjson.GetBytes(data, "response"); response.IsObject() {
				return []byte(response.Raw), nil
			}
		case "error":
			return data, nil
		}
	}
}

// openNativeResponses shares request preparation and transport for both modes,
// without running chat sanitizers or Codex native request normalization.
// When relaxToolChoice is set, a forced tool_choice is downgraded to "auto".
// The translated body is returned even on upstream errors so callers can
// inspect the tool_choice that was actually sent.
func (e *OpenAICompatExecutor) openNativeResponses(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, stream bool, reporter *helps.UsageReporter, relaxToolChoice bool) (*http.Response, []byte, error) {
	baseURL, apiKey := e.resolveCredentials(auth)
	if baseURL == "" {
		return nil, nil, statusErr{code: http.StatusUnauthorized, msg: "missing provider baseURL"}
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	cfg := e.cfg.ForAPIKey()
	original := opts.OriginalRequest
	if len(original) == 0 {
		original = req.Payload
	}
	baseline, body, changed, err := helps.TranslateCompatResponsesRequest(ctx, opts.Headers, cfg, opts.SourceFormat, baseModel, original, req.Payload, stream, helps.APIKeyModelIsCompat(req))
	if err != nil {
		return nil, nil, err
	}
	if opts.SourceFormat != sdktranslator.FormatOpenAIResponse || thinking.ParseSuffix(req.Model).HasSuffix || changed {
		body, err = helps.ApplyRequestThinkingWithContext(ctx, body, req, opts, opts.SourceFormat.String(), "openai-response", e.Identifier(), changed)
		if err != nil {
			return nil, nil, err
		}
	}
	if compat := e.resolveCompatConfig(auth, req); compat != nil && compat.StreamOnly {
		// A stream-only upstream rejects buffered requests; the non-streaming caller
		// folds the event stream back into one response object.
		stream = true
	}
	body = helps.ApplyPayloadConfigWithRequest(cfg, baseModel, "openai-response", opts.SourceFormat.String(), "", body, baseline, helps.PayloadRequestedModel(opts, req.Model), helps.PayloadRequestPath(opts), opts.Headers)
	body, err = e.applyPromptCacheKey(ctx, auth, opts.SourceFormat, baseModel, req, opts, body)
	if err != nil {
		return nil, nil, err
	}
	body = helps.SetStringIfDifferent(body, "model", baseModel)
	body = helps.SetBoolIfDifferent(body, "stream", stream)
	if relaxToolChoice && nativeResponsesForcedToolChoice(body) {
		body, _ = sjson.SetBytes(body, "tool_choice", "auto")
	}
	reporter.SetTranslatedReasoningEffort(body, "openai-response")
	url := strings.TrimRight(baseURL, "/") + "/responses"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("User-Agent", "cli-proxy-openai-compat")
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	if stream {
		httpReq.Header.Set("Accept", "text/event-stream")
		httpReq.Header.Set("Cache-Control", "no-cache")
	}
	var attrs map[string]string
	var authID, authLabel, authType, authValue string
	if auth != nil {
		attrs = auth.Attributes
		authID, authLabel = auth.ID, auth.Label
		authType, authValue = auth.AccountInfo()
	}
	applyOpencodeZenFingerprint(httpReq, e.provider, body, opts.Headers, apiKey, openCodeAffinitySession(ctx, opts.Metadata, req.Metadata))
	util.ApplyCustomHeadersFromAttrs(httpReq, attrs, opts.Headers)
	helps.RecordAPIRequest(ctx, cfg, helps.UpstreamRequestLog{URL: url, Method: http.MethodPost, Headers: httpReq.Header.Clone(), Body: body, Provider: e.Identifier(), AuthID: authID, AuthLabel: authLabel, AuthType: authType, AuthValue: authValue})
	client := reporter.TrackHTTPClient(e.newHTTPClient(ctx, auth))
	httpResp, err := client.Do(httpReq)
	if err != nil {
		helps.RecordAPIResponseError(ctx, cfg, err)
		return nil, nil, err
	}
	helps.RecordAPIResponseMetadata(ctx, cfg, httpResp.StatusCode, httpResp.Header.Clone())
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		defer closeCompatResponsesBody(httpResp.Body)
		data, errRead := io.ReadAll(httpResp.Body)
		if errRead != nil {
			return nil, nil, errRead
		}
		helps.AppendAPIResponseChunk(ctx, cfg, data)
		return nil, body, newNativeResponsesError(httpResp.StatusCode, httpResp.Header, data)
	}
	return httpResp, body, nil
}

func (e *OpenAICompatExecutor) executeNativeResponses(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (_ cliproxyexecutor.Response, err error) {
	reporter := helps.NewExecutorUsageReporter(ctx, e, thinking.ParseSuffix(req.Model).ModelName, auth)
	defer reporter.TrackFailure(ctx, &err)
	var (
		httpResp *http.Response
		body     []byte
		data     []byte
		status   string
	)
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	rejectSubstitution := e.rejectModelSubstitution(auth, req)
	streamOnly := e.streamOnlyProvider(auth, req)
	substitutions := 0
	relax := false
	for {
		httpResp, body, err = e.openNativeResponses(ctx, auth, req, opts, false, reporter, relax)
		if err != nil {
			if !relax && nativeResponsesForcedToolChoiceRejected(body, err) {
				logForcedToolChoiceRelax(req.Model, err)
				relax = true
				continue
			}
			return cliproxyexecutor.Response{}, err
		}
		if streamOnly {
			data, err = readCompatResponsesStream(httpResp.Body)
		} else {
			data, err = io.ReadAll(httpResp.Body)
		}
		closeCompatResponsesBody(httpResp.Body)
		if err != nil {
			return cliproxyexecutor.Response{}, err
		}
		helps.AppendAPIResponseChunk(ctx, e.cfg, data)
		status = gjson.GetBytes(data, "status").String()
		if !gjson.ValidBytes(data) || openAICompatHasStructuredError(data) || status == "failed" || status == "cancelled" {
			err = newNativeResponsesError(httpResp.StatusCode, httpResp.Header, data)
			if !relax && nativeResponsesForcedToolChoiceRejected(body, err) {
				logForcedToolChoiceRelax(req.Model, err)
				relax = true
				continue
			}
			reporter.ObserveResponseModel(data)
			reporter.PublishFailureWithDetail(ctx, helps.ParseOpenAIUsage(data), err)
			return cliproxyexecutor.Response{}, err
		}
		if helps.ResponsesResponseIsEmpty(gjson.ParseBytes(data)) {
			logEmptyCompletion(ctx, e.provider, baseModel)
			err = newOpenAICompatEmptyCompletionError(e.provider)
			reporter.ObserveResponseModel(data)
			reporter.PublishFailureWithDetail(ctx, helps.ParseOpenAIUsage(data), err)
			return cliproxyexecutor.Response{}, err
		}
		if rejectSubstitution {
			if served := helps.ServedModelFromPayload(data, ""); served != "" && helps.IsMaterialModelSubstitution(baseModel, served) {
				substitutions++
				logModelSubstitutionRetry(ctx, e.provider, baseModel, served, substitutions)
				if substitutions > openAICompatModelSubstitutionRetries {
					err = newModelSubstitutionError(baseModel, served)
					return cliproxyexecutor.Response{}, err
				}
				continue
			}
		}
		break
	}
	reporter.ObserveResponseModel(data)
	reporter.Publish(ctx, helps.ParseOpenAIUsage(data))
	reporter.EnsurePublished(ctx)
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to := helps.CompatResponsesTranslationFormat(responseFormat)
	if to == sdktranslator.FormatCodex {
		event := "response.completed"
		if status == "incomplete" {
			event = "response.incomplete"
		}
		data = append([]byte(`{"type":"`+event+`","response":`), append(data, '}')...)
	}
	var param any
	out := sdktranslator.TranslateNonStream(ctx, to, responseFormat, req.Model, opts.OriginalRequest, body, data, &param)
	if responseFormat == sdktranslator.FormatOpenAIResponse {
		out = helps.EnsureResponsesUsageDetails(out)
	}
	headers := httpResp.Header.Clone()
	if streamOnly {
		headers = foldedCompatHeaders(headers)
	}
	return cliproxyexecutor.Response{Payload: out, Headers: headers}, nil
}

// frameEntry preserves upstream order for replay after buffering.
type frameEntry struct {
	event string
	data  []byte
}

func (e *OpenAICompatExecutor) executeNativeResponsesStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (_ *cliproxyexecutor.StreamResult, err error) {
	reporter := helps.NewExecutorUsageReporter(ctx, e, thinking.ParseSuffix(req.Model).ModelName, auth)
	defer reporter.TrackFailure(ctx, &err)
	relaxed := false
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	rejectSubstitution := e.rejectModelSubstitution(auth, req)
	substitutions := 0
	httpResp, body, err := e.openNativeResponses(ctx, auth, req, opts, true, reporter, false)
	if err != nil && nativeResponsesForcedToolChoiceRejected(body, err) {
		logForcedToolChoiceRelax(req.Model, err)
		relaxed = true
		httpResp, body, err = e.openNativeResponses(ctx, auth, req, opts, true, reporter, true)
	}
	if err != nil {
		return nil, err
	}
	headers := httpResp.Header.Clone()
	out := make(chan cliproxyexecutor.StreamChunk)
	go func() {
		defer close(out)
		defer func() { closeCompatResponsesBody(httpResp.Body) }()
		send := func(chunk cliproxyexecutor.StreamChunk) bool {
			select {
			case out <- chunk:
				return true
			case <-ctx.Done():
				return false
			}
		}
		var usage helps.StreamUsageBuffer
		fail := func(err error) {
			helps.RecordAPIResponseError(ctx, e.cfg, err)
			usage.PublishFailure(ctx, reporter, err)
			send(cliproxyexecutor.StreamChunk{Err: err})
		}
		reader := helps.NewResponsesEventReader(httpResp.Body)
		responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
		to := helps.CompatResponsesTranslationFormat(responseFormat)
		inputTokens := helps.NewClaudeInputTokenState(opts.SourceFormat, to, responseFormat, opts.OriginalRequest)
		var param any

		// Bootstrap buffer: hold lifecycle frames until first meaningful
		// output (text/reasoning delta, or a function/custom tool call with
		// id+name), then flush in original order. Bounded by a byte cap so
		// memory cannot grow unbounded. Upstreams echo the full request
		// (instructions, tools) in response.created/in_progress, so the cap must
		// comfortably hold those echoes: a failure before any output must stay
		// pre-stream so conductor retry/fallback can still handle it. Hitting
		// the cap releases the stream (flush and pass through) instead of
		// failing it. Failures after release are delivered in-stream, not retried.
		const bootstrapByteCap = 8 << 20
		var buffered []frameEntry
		bufferedBytes := 0
		var meaningful bool
		var sawSubstantiveItem bool
		emit := func(event string, data []byte) bool {
			compact := new(bytes.Buffer)
			if errCompact := json.Compact(compact, data); errCompact != nil {
				fail(errCompact)
				return false
			}
			frame := append([]byte("data: "), compact.Bytes()...)
			if responseFormat == sdktranslator.FormatOpenAIResponse {
				frame = append([]byte("event: "+event+"\n"), frame...)
				frame = append(frame, '\n', '\n')
			}
			for _, chunk := range helps.TranslateStreamWithClaudeInputTokens(ctx, to, responseFormat, req.Model, opts.OriginalRequest, body, frame, &param, inputTokens) {
				if !send(cliproxyexecutor.StreamChunk{Payload: chunk}) {
					fail(ctx.Err())
					return false
				}
			}
			return true
		}

		for {
			event, data, errRead := reader.Next()
			if errRead != nil {
				if ctx.Err() != nil {
					errRead = ctx.Err()
				} else if errRead == io.EOF {
					errRead = fmt.Errorf("Responses stream ended without a terminal event: %w", io.ErrUnexpectedEOF)
				}
				fail(errRead)
				return
			}
			helps.AppendAPIResponseChunk(ctx, e.cfg, data)
			if !json.Valid(data) {
				fail(statusErr{code: http.StatusBadGateway, msg: "invalid Responses event JSON"})
				return
			}
			if typ := gjson.GetBytes(data, "type").String(); typ != "" {
				event = typ
			} else if event != "" {
				data, _ = sjson.SetBytes(data, "type", event)
			}
			// Nothing has been emitted yet, so a response from a substituted model can
			// still be discarded and the request reopened; the events are never observed.
			if rejectSubstitution && !meaningful {
				if served := helps.ServedModelFromPayload(data, ""); served != "" && helps.IsMaterialModelSubstitution(baseModel, served) {
					substitutions++
					logModelSubstitutionRetry(ctx, e.provider, baseModel, served, substitutions)
					if substitutions > openAICompatModelSubstitutionRetries {
						fail(newModelSubstitutionError(baseModel, served))
						return
					}
					closeCompatResponsesBody(httpResp.Body)
					retryResp, retryBody, errRetry := e.openNativeResponses(ctx, auth, req, opts, true, reporter, relaxed)
					if errRetry != nil {
						httpResp = &http.Response{Body: http.NoBody}
						fail(errRetry)
						return
					}
					httpResp, body = retryResp, retryBody
					reader = helps.NewResponsesEventReader(httpResp.Body)
					inputTokens = helps.NewClaudeInputTokenState(opts.SourceFormat, to, responseFormat, opts.OriginalRequest)
					param = nil
					usage = helps.StreamUsageBuffer{}
					buffered = nil
					bufferedBytes = 0
					sawSubstantiveItem = false
					continue
				}
			}
			reporter.ObserveResponseModel(data)
			helps.ObserveResponsesTokenEvent(reporter, data)
			detail, ok := helps.ParseCodexUsage(data)
			usage.Observe(detail, ok)

			isErrorEvent := event == "error" || event == "response.failed" || openAICompatHasStructuredError(data) || gjson.GetBytes(data, "response.status").String() == "failed"
			if isErrorEvent {
				errEvent := newNativeResponsesError(httpResp.StatusCode, httpResp.Header, data)
				// Nothing has been emitted yet, so a rejected forced tool_choice
				// can be retried once with "auto" transparently.
				if !meaningful && !relaxed && nativeResponsesForcedToolChoiceRejected(body, errEvent) {
					logForcedToolChoiceRelax(req.Model, errEvent)
					relaxed = true
					closeCompatResponsesBody(httpResp.Body)
					retryResp, retryBody, errRetry := e.openNativeResponses(ctx, auth, req, opts, true, reporter, true)
					if errRetry != nil {
						httpResp = &http.Response{Body: http.NoBody}
						fail(errRetry)
						return
					}
					httpResp, body = retryResp, retryBody
					reader = helps.NewResponsesEventReader(httpResp.Body)
					inputTokens = helps.NewClaudeInputTokenState(opts.SourceFormat, to, responseFormat, opts.OriginalRequest)
					param = nil
					usage = helps.StreamUsageBuffer{}
					buffered = nil
					bufferedBytes = 0
					sawSubstantiveItem = false
					continue
				}
				fail(errEvent)
				return
			}
			terminal := event == "response.completed" || event == "response.incomplete"

			// An item that carries content this bootstrap does not treat as meaningful output
			// (a server-side tool, an image part, encrypted reasoning) means the terminal event
			// is not an empty completion, even if it echoes no output.
			if event == "response.output_item.added" || event == "response.output_item.done" {
				if helps.ResponsesOutputItemHasSubstance(gjson.GetBytes(data, "item")) {
					sawSubstantiveItem = true
				}
			}
			// Nothing has been emitted yet, so a completion without output tokens or output
			// can still fail before the client sees any frame and let the conductor fail over.
			if terminal && !meaningful && !sawSubstantiveItem && helps.ResponsesResponseIsEmpty(gjson.GetBytes(data, "response")) {
				logEmptyCompletion(ctx, e.provider, baseModel)
				fail(newOpenAICompatEmptyCompletionError(e.provider))
				return
			}

			frameBytes := len(event) + len(data) + 32
			if !meaningful && (terminal || helps.IsResponsesMeaningfulOutputEvent(event, data) || bufferedBytes+frameBytes > bootstrapByteCap) {
				meaningful = true
				for _, pending := range buffered {
					if !emit(pending.event, pending.data) {
						return
					}
				}
				buffered = nil
			}

			if !meaningful {
				copyData := append([]byte{}, data...)
				buffered = append(buffered, frameEntry{event: event, data: copyData})
				bufferedBytes += frameBytes
				continue
			}

			if !emit(event, data) {
				return
			}
			if terminal {
				usage.Publish(ctx, reporter)
				reporter.EnsurePublished(ctx)
				return
			}
		}
	}()
	return &cliproxyexecutor.StreamResult{Headers: headers, Chunks: out}, nil
}

// nativeResponsesForcedToolChoice reports whether tool_choice forces a tool call
// ("required" or an object naming a tool/function/allowed set).
func nativeResponsesForcedToolChoice(body []byte) bool {
	tc := gjson.GetBytes(body, "tool_choice")
	switch {
	case tc.Type == gjson.String:
		return tc.String() == "required"
	case tc.IsObject():
		typ := tc.Get("type").String()
		if typ == "allowed_tools" {
			return tc.Get("mode").String() == "required"
		}
		return typ != "" && typ != "auto" && typ != "none"
	default:
		return false
	}
}

// Some Responses upstreams (e.g. Claude behind maxrouter) reject any forced
// tool_choice with HTTP 400 while accepting the same request with "auto".
func nativeResponsesForcedToolChoiceRejected(body []byte, err error) bool {
	var nativeErr nativeResponsesError
	if !errors.As(err, &nativeErr) || nativeErr.code != http.StatusBadRequest {
		return false
	}
	return nativeResponsesForcedToolChoice(body)
}

func logForcedToolChoiceRelax(model string, err error) {
	log.WithField("model", model).Warnf("openai compat responses: forced tool_choice rejected with 400, retrying once with tool_choice=auto: %v", err)
}

func closeCompatResponsesBody(body io.Closer) {
	if err := body.Close(); err != nil {
		log.Errorf("openai compat responses: close response body: %v", err)
	}
}
