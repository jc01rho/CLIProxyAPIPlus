package executor

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

// antigravityEmptyStreamRetries is how many extra upstream attempts ExecuteStream makes when Google
// closes the stream cleanly without emitting any output or finish reason. Nothing has reached the
// client at that point, so the retry is invisible to it.
const antigravityEmptyStreamRetries = 2

// antigravityEmptyStreamError marks an upstream stream that ended with no content and no terminal
// candidate. It is retried before the client sees a byte, and surfaced as a transient 502 when
// every attempt came back empty.
type antigravityEmptyStreamError struct{}

func (antigravityEmptyStreamError) Error() string {
	return "antigravity stream ended without a terminal candidate response"
}

func (antigravityEmptyStreamError) StatusCode() int { return http.StatusBadGateway }

func (antigravityEmptyStreamError) ErrorCode() string {
	return cliproxyauth.ErrorCodeTransientTransport
}

// ExecuteStream performs a streaming request to the Antigravity API. An upstream stream that ends
// empty (no emitted output, no finishReason) is retried before the client has seen any byte of it.
func (e *AntigravityExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	for attempt := 0; ; attempt++ {
		allowEmptyRetry := attempt < antigravityEmptyStreamRetries
		result, err := e.executeStreamOnce(ctx, auth, req, opts, allowEmptyRetry)
		if err != nil || result == nil || result.Chunks == nil {
			return result, err
		}
		var first cliproxyexecutor.StreamChunk
		var ok bool
		select {
		case first, ok = <-result.Chunks:
		case <-ctx.Done():
			// The inner stream may already have produced its first chunk (for example
			// the terminal candidate of a turn that completed just before the caller
			// disconnected). A bare ctx.Done select would drop it and surface
			// context.Canceled for a turn that was fully delivered (upstream issue 7881),
			// so a canceled context still gets the same short grace period the relay
			// uses below.
			timer := time.NewTimer(antigravityStreamRelayGrace)
			select {
			case first, ok = <-result.Chunks:
			case <-timer.C:
				timer.Stop()
				return nil, ctx.Err()
			}
			timer.Stop()
		}
		if !ok {
			return result, nil
		}
		var empty antigravityEmptyStreamError
		if allowEmptyRetry && errors.As(first.Err, &empty) && ctx.Err() == nil {
			log.Warnf("antigravity executor: auth %s model %s stream ended empty, retrying upstream (attempt %d/%d)", auth.ID, req.Model, attempt+1, antigravityEmptyStreamRetries)
			continue
		}
		out := make(chan cliproxyexecutor.StreamChunk)
		go func(in <-chan cliproxyexecutor.StreamChunk) {
			defer close(out)
			if !relayAntigravityStreamChunk(ctx, out, first) {
				for range in {
				}
				return
			}
			for chunk := range in {
				if !relayAntigravityStreamChunk(ctx, out, chunk) {
					for range in {
					}
					return
				}
			}
		}(result.Chunks)
		return &cliproxyexecutor.StreamResult{Headers: result.Headers, Chunks: out}, nil
	}
}

// antigravityStreamRelayGrace bounds how long the empty-stream retry relay keeps
// offering an already produced chunk after the client context ended.
const antigravityStreamRelayGrace = 250 * time.Millisecond

// relayAntigravityStreamChunk forwards one chunk produced by the inner stream. A
// select on ctx.Done alone would drop chunks at random once the context is
// canceled, including the terminal chunk the inner stream already delivered
// before the disconnect (upstream issue 7881), so a canceled context still gets a
// short grace period before the relay gives up.
func relayAntigravityStreamChunk(ctx context.Context, out chan<- cliproxyexecutor.StreamChunk, chunk cliproxyexecutor.StreamChunk) bool {
	select {
	case out <- chunk:
		return true
	case <-ctx.Done():
	}
	timer := time.NewTimer(antigravityStreamRelayGrace)
	defer timer.Stop()
	select {
	case out <- chunk:
		return true
	case <-timer.C:
		return false
	}
}

func (e *AntigravityExecutor) executeStreamOnce(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, allowEmptyRetry bool) (_ *cliproxyexecutor.StreamResult, err error) {
	if opts.Alt == "responses/compact" {
		return nil, statusErr{code: http.StatusBadRequest, msg: "streaming not supported for /responses/compact"}
	}
	if helps.HasResponsesCompactionItem(req.Payload) || helps.HasResponsesCompactionItem(opts.OriginalRequest) {
		if errExpand := helps.ExpandResponsesCompactionCapsulesWithContext(ctx, &req, &opts, e.Identifier()); errExpand != nil {
			return nil, compactionExpandError(errExpand)
		}
	}
	if helps.HasResponsesCompactionTrigger(req.Payload) || helps.HasResponsesCompactionTrigger(opts.OriginalRequest) {
		return e.executeCompactionStream(ctx, auth, req, opts)
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	if antigravityInTOSPause(e.cfg, auth) {
		return nil, newAntigravityTOSPauseStatusErr()
	}
	ctx = context.WithValue(ctx, "alt", "")

	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)

	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to := sdktranslator.FromString("antigravity")

	prepared, errPrepare := e.prepareAntigravityRequest(ctx, auth, req, opts, baseModel, true, false)
	if !prepared.cooldownRejected {
		defer reporter.TrackFailure(ctx, &err)
	}
	if errPrepare != nil {
		return nil, errPrepare
	}
	if prepared.auth != auth {
		auth = prepared.auth
		reporter.UpdateAccessTokenFingerprint(auth)
	}
	ctx = cache.WithSignatureCacheScope(ctx, antigravitySignatureCacheScope(auth))
	originalPayload, translated := prepared.originalPayload, prepared.translated
	req.Payload = originalPayload
	selection := prepared.model
	if selection.ID != baseModel {
		reporter.SetAttemptModel(selection.ID)
	}
	doc := ojson.NewDoc(translated)
	incomingContToken := helps.ExtractAntigravityRequestContinuationTokenDoc(doc)
	isContinuationReq := incomingContToken != ""
	continuationCallerScope := cliproxysession.AntigravityContinuationCallerScope(helps.APIKeyFromContext(ctx), opts.Metadata, req.Metadata)
	if !isContinuationReq {
		if errThinking := helps.ApplyAntigravityRequestThinkingDoc(doc, req, opts, selection); errThinking != nil {
			return nil, errThinking
		}
	}

	finalize := helps.NewPayloadFinalizerWithSourceModels(e.cfg, e.Identifier(), selection.ID, "antigravity", "request", prepared.originalTranslated, req, opts, baseModel)
	ctx = helps.WithPayloadFinalizer(ctx, finalize)
	e.obfuscateSensitiveWordsDoc(doc)
	scrubAntigravityThoughtSignaturesDoc(ctx, doc, auth, selection.ID, opts, req)
	sanitizeAntigravityGeminiRequestSignaturesDoc(selection.ID, doc)

	useCredits := cliproxyauth.AntigravityCreditsRequested(ctx) && antigravityCreditsRetryEnabled(e.cfg)

	baseURL := resolveAntigravityRequestBaseURL(auth)
	httpClient, releaseTurn := newAntigravityTurnClient(ctx, e.cfg, auth)
	handedOff := false
	defer func() {
		if !handedOff {
			releaseTurn()
		}
	}()
	httpClient = reporter.TrackHTTPClient(httpClient)
	httpClient = withAntigravityUserProjectRedirectGuard(httpClient, auth)

	// Credential retry rounds are owned by the conductor. Perform one upstream
	// request per credential so request-retry is not consumed twice.
	if useCredits {
		if injectEnabledCreditTypesDoc(doc) {
			helps.MarkCreditsUsed(ctx)
		}
	}
	isKeepalive := isAntigravityPromptCacheKeepaliveDoc(doc) || isAntigravityPromptCacheKeepalivePayload(originalPayload)
	replayScope := antigravityReasoningReplayScope{}
	if !isKeepalive && !isContinuationReq && antigravityUsesReasoningReplayCache(selection.ID) {
		if isAntigravityPublicCompaction(ctx) {
			if _, errReplay := prepareAntigravityGeminiCompactionReasoningReplayPayloadDoc(ctx, selection.ID, req, opts, doc); errReplay != nil {
				err = errReplay
				return nil, err
			}
		} else {
			var errReplay error
			replayScope, _, errReplay = prepareAntigravityGeminiReasoningReplayPayloadDoc(ctx, selection.ID, req, opts, doc)
			if errReplay != nil {
				err = errReplay
				return nil, err
			}
		}
		// Scrub again after reasoning replay in case a cached replay entry restored a
		// thoughtSignature whose ownership lease has expired or was never recorded.
		scrubAntigravityThoughtSignaturesDoc(ctx, doc, auth, selection.ID, opts, req)
	}
	ensureAntigravityGeminiBoundaryUserContentDoc(selection.ID, doc)
	if errTokens := antigravityEnsureRequestTokens(e.cfg, auth, doc.Bytes(), e.configGen); errTokens != nil {
		err = errTokens
		// A local refusal never reached Google: it must not count against the credential's health.
		return nil, err
	}
	var replayRequestPayload []byte
	if replayScope.valid() {
		replayRequestPayload, _ = antigravityReplayRequestEnvelopeFromDoc(doc)
	}
	isNativePassthrough := helps.IsAntigravityNativeContinuationPassthrough(responseFormat)
	// captureUnfinalizedBase is always true here: the thinking-only resend leg
	// rebuilds its payload from this base so payload rules run after the answer
	// instruction (issue #103 #2). The flag only controls capturing the base
	// snapshot; it does not change routing, framing, or credits behaviour.
	reqCtx := withAntigravityRequestOptions(ctx, opts, req)
	built, errReq := e.buildRequestForModelDocRouted(reqCtx, auth, prepared.token, selection.AntigravityModelSelection, doc, true, opts.Alt, baseURL, true, helps.AntigravitySessionIDForAuth(antigravityAuthID(auth), opts.Metadata, req.Metadata))
	if errReq != nil {
		err = errReq
		return nil, err
	}
	httpReq := built.httpReq
	requestPayload := built.payload
	leg1UnfinalizedBase := built.unfinalizedBase
	canonicalTranslated := built.canonicalPayload()
	usingAICode := built.usingAICode
	aicodeFallbackUsed := false
	translated = canonicalTranslated
	reporter.SetTranslatedRequestMetadata(requestPayload, to.String())
	tracedClient := helps.WithAntigravityHTTPClientTrace(httpClient, auth, "generate_stream")
	sleepFn := antigravityTPURetrySleep
	var httpResp *http.Response
	attemptCount := 0
	retried401 := false
	aicodeLocGen := uint64(0)
	for attempt := 0; ; attempt++ {
		if usingAICode {
			aicodeLocGen = e.aicodeLocationBlockedGeneration(auth)
		}
		attemptCount = attempt
		attemptReq := httpReq
		if attempt > 0 {
			var errClone error
			attemptReq, errClone = helps.CloneAntigravityAttemptRequest(reqCtx, httpReq, requestPayload)
			if errClone != nil {
				err = errClone
				return nil, err
			}
		}
		cliproxyauth.RecordAntigravityBusinessExecutionAttempt(ctx, antigravityAuthID(auth))
		var errDo error
		httpResp, errDo = tracedClient.Do(attemptReq)
		if errDo != nil {
			if attempt < helps.AntigravityMaxTPURetries && ctx.Err() == nil && !errors.Is(errDo, context.Canceled) && !errors.Is(errDo, context.DeadlineExceeded) && helps.IsAntigravityTPURetryableError(nil, errDo) {
				backoff := helps.AntigravityTPURetryBackoff(attempt, nil)
				log.Debugf("antigravity executor: same-auth TPU micro-retry %d/%d after stream transport error (backoff=%s)", attempt+1, helps.AntigravityMaxTPURetries, backoff)
				if errSleep := sleepFn(ctx, backoff); errSleep != nil {
					helps.RecordAPIResponseError(ctx, e.cfg, errSleep)
					if errors.Is(errSleep, context.Canceled) || errors.Is(errSleep, context.DeadlineExceeded) {
						return nil, errSleep
					}
					err = errSleep
					return nil, err
				}
				continue
			}
			helps.RecordAPIResponseError(ctx, e.cfg, errDo)
			if errors.Is(errDo, context.Canceled) || errors.Is(errDo, context.DeadlineExceeded) {
				return nil, errDo
			}
			antigravityRecordRequestOutcome(auth, 0, nil, errDo)
			err = errDo
			return nil, err
		}
		if httpResp.StatusCode < http.StatusOK || httpResp.StatusCode >= http.StatusMultipleChoices {
			bodyBytes, bodyTruncated, errRead := readAntigravityErrorResponseBody(httpResp)
			if errRead == nil {
				rememberAntigravityAICodeWireDenial(auth, usingAICode, httpResp.StatusCode, bodyBytes, bodyTruncated)
			}
			if errRead != nil {
				if ctx.Err() == nil && e.matchesRequestScopedStopRule(ctx, auth, httpResp.StatusCode, bodyBytes) {
					helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
					helps.AppendAPIResponseChunk(ctx, e.cfg, bodyBytes)
					err = e.applyAntigravityUpstreamStopError(ctx, auth, selection.ID, useCredits, replayScope, httpResp.StatusCode, httpResp.Header, bodyBytes, antigravityFailedAICodeToken(usingAICode, attemptReq))
					helps.RecordAPIResponseError(ctx, e.cfg, err)
					return nil, err
				}
				if ctx.Err() == nil && !errors.Is(errRead, context.Canceled) && !errors.Is(errRead, context.DeadlineExceeded) && antigravityReadErrorRetryBlocked(httpResp.StatusCode, httpResp.Header, bodyBytes) {
					helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
					helps.AppendAPIResponseChunk(ctx, e.cfg, bodyBytes)
					err = e.applyAntigravityUpstreamError(ctx, auth, selection.ID, useCredits, replayScope, httpResp.StatusCode, httpResp.Header, antigravityReadErrFallbackBody(bodyBytes, errRead), antigravityFailedAICodeToken(usingAICode, attemptReq))
					if httpResp.StatusCode == http.StatusUnauthorized {
						err = annotateAntigravityUnauthorizedError(err, httpResp.StatusCode, retried401, usingAICode, httpResp.Header.Get("Content-Type"), bodyBytes, true)
					}
					helps.RecordAPIResponseError(ctx, e.cfg, err)
					return nil, err
				}
				if attempt < helps.AntigravityMaxTPURetries && ctx.Err() == nil && !errors.Is(errRead, context.Canceled) && !errors.Is(errRead, context.DeadlineExceeded) && !antigravityReadErrorRetryBlocked(httpResp.StatusCode, httpResp.Header, bodyBytes) && helps.IsAntigravityTPURetryableError(nil, errRead) {
					backoff := helps.AntigravityTPURetryBackoff(attempt, nil)
					log.Debugf("antigravity executor: same-auth TPU micro-retry %d/%d after stream error body read failure (backoff=%s)", attempt+1, helps.AntigravityMaxTPURetries, backoff)
					if errSleep := sleepFn(ctx, backoff); errSleep != nil {
						helps.RecordAPIResponseError(ctx, e.cfg, errSleep)
						if errors.Is(errSleep, context.Canceled) || errors.Is(errSleep, context.DeadlineExceeded) {
							return nil, errSleep
						}
						err = errSleep
						return nil, err
					}
					continue
				}
				helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
				helps.AppendAPIResponseChunk(ctx, e.cfg, bodyBytes)
				helps.RecordAPIResponseError(ctx, e.cfg, errRead)
				if errors.Is(errRead, context.Canceled) || errors.Is(errRead, context.DeadlineExceeded) {
					err = errRead
					return nil, err
				}
				if errCtx := ctx.Err(); errCtx != nil {
					err = errCtx
					return nil, err
				}
				err = errRead
				return nil, err
			}
			antigravityAttemptSessionRecovery(ctx, auth, bodyBytes)
			if usingAICode && !aicodeFallbackUsed {
				if fbReason, okFB := e.shouldFallbackAICodeToV1InternalWithFlags(reqCtx, auth, built.aicodeExperimentFlags, httpResp.StatusCode, httpResp.StatusCode, bodyBytes); okFB {
					log.Debugf("antigravity executor: aicode stream returned %d %s for %s, falling back to v1internal", httpResp.StatusCode, fbReason, antigravityAuthID(auth))
					fbReq, fbPayload, fbUnfinalized, errFB := e.buildFallbackV1InternalRequest(reqCtx, auth, built)
					if errFB != nil {
						err = errFB
						return nil, err
					}
					httpReq = fbReq
					requestPayload = fbPayload
					canonicalTranslated = fbPayload
					translated = fbPayload
					if len(fbUnfinalized) > 0 {
						leg1UnfinalizedBase = fbUnfinalized
					}
					usingAICode = false
					aicodeFallbackUsed = true
					retried401 = false
					reporter.SetTranslatedRequestMetadata(requestPayload, to.String())
					attempt = -1
					continue
				}
			}
			if httpResp.StatusCode == http.StatusUnauthorized && e.shouldAttemptAntigravity401RefreshRetry(ctx, auth, httpResp.Header.Get("Content-Type"), bodyBytes, bodyTruncated) {
				rejectedToken := antigravityBearerTokenFromRequest(attemptReq)
				if !retried401 {
					retried401 = true
					newToken, updatedAuth, errRefresh401 := e.forceRefreshAntigravityTokenOn401(ctx, auth, usingAICode, rejectedToken)
					if !usingAICode && updatedAuth != nil {
						auth = updatedAuth
						reporter.UpdateAccessTokenFingerprint(auth)
					}
					if errRefresh401 == nil && newToken != "" {
						if !usingAICode {
							prepared.token = newToken
						}
						refreshedReq, errClone := helps.CloneAntigravityAttemptRequest(reqCtx, httpReq, requestPayload)
						if errClone != nil {
							err = errClone
							return nil, err
						}
						refreshedReq.Header.Set("Authorization", "Bearer "+newToken)
						httpReq = refreshedReq
						attempt--
						continue
					}
					if ctx.Err() != nil && (errors.Is(errRefresh401, context.Canceled) || errors.Is(errRefresh401, context.DeadlineExceeded)) {
						err = errRefresh401
						helps.RecordAPIResponseError(ctx, e.cfg, err)
						return nil, err
					}
					if refreshErr, okReturn := antigravity401RefreshErrorToReturn(errRefresh401); okReturn {
						log.Warnf("antigravity executor: token refresh error after stream HTTP 401: %v", refreshErr)
						err = refreshErr
						helps.RecordAPIResponseError(ctx, e.cfg, err)
						return nil, err
					}
					log.Warnf("antigravity executor: token refresh after stream HTTP 401 failed: %v", errRefresh401)
				} else if usingAICode {
					e.evictRejectedAICodeAccessToken(auth, rejectedToken)
				}
			}
			if retryable, retryAfter := e.shouldAntigravitySameAuthMicroRetry(ctx, auth, httpResp.StatusCode, httpResp.Header, bodyBytes); retryable && attempt < helps.AntigravityMaxTPURetries {
				backoff := helps.AntigravityTPURetryBackoff(attempt, retryAfter)
				log.Debugf("antigravity executor: same-auth TPU micro-retry %d/%d on stream status %d (backoff=%s)", attempt+1, helps.AntigravityMaxTPURetries, httpResp.StatusCode, backoff)
				if errSleep := sleepFn(ctx, backoff); errSleep != nil {
					helps.RecordAPIResponseError(ctx, e.cfg, errSleep)
					if errors.Is(errSleep, context.Canceled) || errors.Is(errSleep, context.DeadlineExceeded) {
						return nil, errSleep
					}
					err = errSleep
					return nil, err
				}
				continue
			}
			helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
			helps.AppendAPIResponseChunk(ctx, e.cfg, bodyBytes)
			err = e.applyAntigravityUpstreamError(ctx, auth, selection.ID, useCredits, replayScope, httpResp.StatusCode, httpResp.Header, bodyBytes, antigravityFailedAICodeToken(usingAICode, attemptReq))
			err = annotateAntigravityUnauthorizedError(err, httpResp.StatusCode, retried401, usingAICode, httpResp.Header.Get("Content-Type"), bodyBytes, bodyTruncated)
			antigravityRecordRequestOutcome(auth, httpResp.StatusCode, bodyBytes, nil)
			return nil, err
		}
		helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
		break
	}

	// Stream success
	antigravityRecordRequestOutcome(auth, httpResp.StatusCode, nil, nil)
	antigravityConsumeRequestTokens(e.cfg, auth, requestPayload, e.configGen)
	if len(replayRequestPayload) == 0 && replayScope.valid() {
		replayRequestPayload = canonicalTranslated
	}
	sigOwnershipScope := antigravitySignatureOwnershipScope(auth)
	var resumedReplayAcc *antigravityReasoningReplayAccumulator
	if isContinuationReq && incomingContToken != "" {
		resumedReplayAcc = peekAntigravityPendingContinuationReplay(sigOwnershipScope, incomingContToken)
	}
	out := make(chan cliproxyexecutor.StreamChunk, 1)
	headersReady := make(chan http.Header, 1)
	stopDeliverySupport := usage.SupportStreamDelivery(ctx)
	handedOff = true
	go func(initialResp *http.Response, initialAttempt int) {
		defer releaseTurn()
		resp := initialResp
		attempt := initialAttempt
		activeHeaders := initialResp.Header.Clone()
		publishedHeaders := false
		publishHeaders := func(h http.Header) {
			if publishedHeaders {
				return
			}
			publishedHeaders = true
			var cloned http.Header
			if h != nil {
				cloned = h.Clone()
			}
			headersReady <- cloned
		}
		emitChunk := func(chunk cliproxyexecutor.StreamChunk) bool {
			publishHeaders(activeHeaders)
			if chunk.Err != nil {
				queueErrorChunk := func() bool {
					select {
					case out <- chunk:
						return true
					default:
					}
					// When ctx is already canceled and an unread non-error payload
					// chunk occupies the single buffer slot, evict it so the
					// classified upstream error reaches the conductor drain without
					// blocking.
					select {
					case stale := <-out:
						if stale.Err != nil {
							select {
							case out <- stale:
							default:
							}
							return false
						}
					default:
					}
					select {
					case out <- chunk:
						return true
					default:
						return false
					}
				}
				if ctx.Err() != nil {
					return queueErrorChunk()
				}
				select {
				case out <- chunk:
					return true
				case <-ctx.Done():
					return queueErrorChunk()
				}
			}
			select {
			case out <- chunk:
				return true
			case <-ctx.Done():
				return false
			}
		}
		closeActiveResp := func() {
			if resp != nil && resp.Body != nil {
				if errClose := resp.Body.Close(); errClose != nil {
					log.Errorf("antigravity executor: close response line error: %v", errClose)
				}
			}
			resp = nil
		}
		defer closeActiveResp()

		var replayAccumulator *antigravityReasoningReplayAccumulator
		if resumedReplayAcc != nil {
			replayAccumulator = resumedReplayAcc.Clone()
		} else {
			replayAccumulator = newAntigravityReasoningReplayAccumulator(replayScope, replayRequestPayload)
		}
		var streamUsage helps.StreamUsageBuffer
		streamUsage.SetRequestPayload(canonicalTranslated)
		var streamErr error
		var translatedClaudeErr error
		var translatedErrorStopped bool
		var replayCommitted bool
		var terminalDelivered bool
		var nativeContinuationDelivered bool
		var keepaliveUsageDelivered bool
		var emittedToClient bool
		var param any
		var lastContToken string
		terminalSeen := false
		contentSeen := false
		terminalFinishReason := ""
		emptyAbandoned := false
		thinkingResendDone := false
		thinkingResendBudgetUsed := false
		var pendingThinkingResendFrame []byte
		commitReplay := func() {
			streamOK := streamErr == nil || (terminalDelivered && errors.Is(streamErr, context.Canceled) && errors.Is(ctx.Err(), context.Canceled))
			if !replayCommitted && replayAccumulator != nil && replayAccumulator.terminal && streamOK && !translatedErrorStopped && translatedClaudeErr == nil && helps.ApplyPatchTranslationError(param) == nil {
				if replayAccumulator.Commit(ctx) {
					clearAntigravityPendingContinuationReplays(sigOwnershipScope, replayAccumulator, incomingContToken, lastContToken)
				}
				replayCommitted = true
			}
		}
		defer func() {
			publishHeaders(activeHeaders)
			defer stopDeliverySupport()
			if helps.ApplyPatchTranslationError(param) != nil {
				streamErr = statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}
				stopDeliverySupport()
			}
			// Replay is settled before forwarding completion; accounting still waits
			// for the HTTP consumer, which may need EOF to acknowledge delivery.
			if terminalDelivered {
				commitReplay()
				if useCredits && !translatedErrorStopped && translatedClaudeErr == nil && helps.ApplyPatchTranslationError(param) == nil && (streamErr == nil || errors.Is(streamErr, context.Canceled)) {
					clearAntigravityCreditsFailureState(auth)
				}
			}
			close(out)
			if emptyAbandoned || translatedErrorStopped {
				return
			}
			if streamErr == nil {
				streamErr = ctx.Err()
			}
			if deliveryErr, tracked := usage.WaitStreamDelivery(ctx); tracked {
				if streamErr == nil || errors.Is(streamErr, context.Canceled) {
					streamErr = deliveryErr
				}
			}
			if streamErr != nil {
				if (terminalDelivered || nativeContinuationDelivered || (isKeepalive && keepaliveUsageDelivered)) && errors.Is(streamErr, context.Canceled) {
					streamUsage.Publish(ctx, reporter)
					reporter.EnsurePublished(ctx)
					return
				}
				if !streamUsage.PublishFailure(ctx, reporter, streamErr) {
					reporter.PublishFailure(ctx, streamErr)
				}
				return
			}

			streamUsage.Publish(ctx, reporter)
			reporter.EnsurePublished(ctx)
		}()

		var leg1BaseDoc *ojson.Doc
		if len(leg1UnfinalizedBase) > 0 {
			leg1BaseDoc = ojson.NewDoc(leg1UnfinalizedBase)
		}
		var (
			claudeInputTokens  *helps.ClaudeInputTokenState
			zeroOutputGuard    *helps.GeminiZeroOutputStreamGuard
			sawUpstreamJSON    bool
			priorLegsUsage     []byte
			lastValidPayload   []byte
			legBudgetExhausted bool
			currentLeg         = 1
			currentLegPayload  = requestPayload
			legAttempt         = 0
			leg401Retried      = retried401
			resetLogicalState  = true
		)

		// dialStreamLeg dials a same-auth upstream stream for the given leg payload.
		// isRetry explicitly controls whether the retry counter is incremented so
		// zero-delay retries (e.g. RetryInfo.retryDelay == "0s") still consume the
		// retry budget. leg401Retried is preserved across pre-first-byte TPU redials
		// of the same logical leg and reset only on continuation leg advance or
		// aicode -> v1internal protocol fallback.
		dialStreamLeg := func(legPayload []byte, isContinuationLeg, isRetry bool, retryAttempt *int, auth401Retried *bool, initialBackoff time.Duration) bool {
			closeActiveResp()
			maxRetries := helps.AntigravityMaxTPURetries
			if isContinuationLeg {
				maxRetries = helps.AntigravityMaxContinuationRetriesPerLeg
			}
			if isRetry {
				if initialBackoff > 0 {
					if errSleep := sleepFn(ctx, initialBackoff); errSleep != nil {
						streamErr = errSleep
						stopDeliverySupport()
						helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
						emitChunk(cliproxyexecutor.StreamChunk{Err: streamErr})
						return false
					}
				}
				*retryAttempt++
			}
			for {
				if usingAICode {
					aicodeLocGen = e.aicodeLocationBlockedGeneration(auth)
				}
				nextReq, errClone := helps.CloneAntigravityAttemptRequest(reqCtx, httpReq, legPayload)
				if errClone != nil {
					streamErr = errClone
					stopDeliverySupport()
					helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
					emitChunk(cliproxyexecutor.StreamChunk{Err: streamErr})
					return false
				}
				nextResp, errDo := tracedClient.Do(nextReq)
				if errDo != nil {
					if *retryAttempt < maxRetries && ctx.Err() == nil && !errors.Is(errDo, context.Canceled) && !errors.Is(errDo, context.DeadlineExceeded) && helps.IsAntigravityTPURetryableError(nil, errDo) {
						backoff := helps.AntigravityTPURetryBackoff(*retryAttempt, nil)
						if isContinuationLeg {
							backoff = helps.AntigravityContinuationRetryBackoff(*retryAttempt, nil)
						}
						log.Debugf("antigravity executor: same-auth retry %d/%d after stream reconnect error (continuation=%t, backoff=%s)", *retryAttempt+1, maxRetries, isContinuationLeg, backoff)
						if errSleep := sleepFn(ctx, backoff); errSleep != nil {
							streamErr = errSleep
							stopDeliverySupport()
							helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
							emitChunk(cliproxyexecutor.StreamChunk{Err: streamErr})
							return false
						}
						*retryAttempt++
						continue
					}
					streamErr = errDo
					stopDeliverySupport()
					helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
					emitChunk(cliproxyexecutor.StreamChunk{Err: streamErr})
					return false
				}
				if nextResp.StatusCode < http.StatusOK || nextResp.StatusCode >= http.StatusMultipleChoices {
					canRetryLeg401 := !*auth401Retried && (isContinuationLeg || (!emittedToClient && (zeroOutputGuard == nil || !zeroOutputGuard.Emitted())))
					bodyBytes, bodyTruncated, errRead := readAntigravityErrorResponseBody(nextResp)
					if errRead == nil {
						rememberAntigravityAICodeWireDenial(auth, usingAICode, nextResp.StatusCode, bodyBytes, bodyTruncated)
					}
					if errRead != nil {
						if ctx.Err() == nil && e.matchesRequestScopedStopRule(ctx, auth, nextResp.StatusCode, bodyBytes) {
							activeHeaders = nextResp.Header.Clone()
							helps.RecordAPIResponseMetadata(ctx, e.cfg, nextResp.StatusCode, nextResp.Header.Clone())
							helps.AppendAPIResponseChunk(ctx, e.cfg, bodyBytes)
							streamErr = e.applyAntigravityUpstreamStopError(ctx, auth, selection.ID, useCredits, replayScope, nextResp.StatusCode, nextResp.Header, bodyBytes, antigravityFailedAICodeToken(usingAICode, nextReq))
							stopDeliverySupport()
							helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
							emitChunk(cliproxyexecutor.StreamChunk{Err: streamErr})
							return false
						}
						readBlocked := antigravityReadErrorRetryBlocked(nextResp.StatusCode, nextResp.Header, bodyBytes)
						if isContinuationLeg {
							readBlocked = antigravityContinuationReadErrorRetryBlocked(nextResp.StatusCode, nextResp.Header, bodyBytes)
						}
						if ctx.Err() == nil && !errors.Is(errRead, context.Canceled) && !errors.Is(errRead, context.DeadlineExceeded) && readBlocked {
							activeHeaders = nextResp.Header.Clone()
							helps.RecordAPIResponseMetadata(ctx, e.cfg, nextResp.StatusCode, nextResp.Header.Clone())
							helps.AppendAPIResponseChunk(ctx, e.cfg, bodyBytes)
							streamErr = e.applyAntigravityUpstreamError(ctx, auth, selection.ID, useCredits, replayScope, nextResp.StatusCode, nextResp.Header, antigravityReadErrFallbackBody(bodyBytes, errRead), antigravityFailedAICodeToken(usingAICode, nextReq))
							if nextResp.StatusCode == http.StatusUnauthorized {
								streamErr = annotateAntigravityUnauthorizedError(streamErr, nextResp.StatusCode, *auth401Retried, usingAICode, nextResp.Header.Get("Content-Type"), bodyBytes, true)
							}
							stopDeliverySupport()
							helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
							emitChunk(cliproxyexecutor.StreamChunk{Err: streamErr})
							return false
						}
						if *retryAttempt < maxRetries && ctx.Err() == nil && !errors.Is(errRead, context.Canceled) && !errors.Is(errRead, context.DeadlineExceeded) && !readBlocked {
							var canRetryRead bool
							var backoff time.Duration
							if isContinuationLeg {
								var retryAfter *time.Duration
								canRetryRead, retryAfter = e.shouldAntigravityContinuationLegRetryWithErr(ctx, auth, nextResp.StatusCode, nextResp.Header, bodyBytes, errRead)
								if canRetryRead {
									backoff = helps.AntigravityContinuationRetryBackoff(*retryAttempt, retryAfter)
								}
							} else if helps.IsAntigravityTPURetryableError(nil, errRead) {
								canRetryRead = true
								backoff = helps.AntigravityTPURetryBackoff(*retryAttempt, nil)
							}
							if canRetryRead {
								if errSleep := sleepFn(ctx, backoff); errSleep != nil {
									streamErr = errSleep
									stopDeliverySupport()
									helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
									emitChunk(cliproxyexecutor.StreamChunk{Err: streamErr})
									return false
								}
								*retryAttempt++
								continue
							}
						}
						activeHeaders = nextResp.Header.Clone()
						streamErr = errRead
						stopDeliverySupport()
						helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
						emitChunk(cliproxyexecutor.StreamChunk{Err: streamErr})
						return false
					}
					if !isContinuationLeg && usingAICode && !aicodeFallbackUsed && !emittedToClient && (zeroOutputGuard == nil || !zeroOutputGuard.Emitted()) {
						if fbReason, okFB := e.shouldFallbackAICodeToV1InternalWithFlags(reqCtx, auth, built.aicodeExperimentFlags, nextResp.StatusCode, nextResp.StatusCode, bodyBytes); okFB {
							log.Debugf("antigravity executor: aicode stream reconnect returned %d %s for %s, falling back to v1internal", nextResp.StatusCode, fbReason, antigravityAuthID(auth))
							fbReq, fbPayload, fbUnfinalized, errFB := e.buildFallbackV1InternalRequest(reqCtx, auth, built)
							if errFB != nil {
								activeHeaders = nextResp.Header.Clone()
								streamErr = errFB
								stopDeliverySupport()
								helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
								emitChunk(cliproxyexecutor.StreamChunk{Err: streamErr})
								return false
							}
							httpReq = fbReq
							requestPayload = fbPayload
							legPayload = fbPayload
							currentLegPayload = fbPayload
							canonicalTranslated = fbPayload
							translated = fbPayload
							if len(fbUnfinalized) > 0 {
								leg1BaseDoc = ojson.NewDoc(fbUnfinalized)
							}
							usingAICode = false
							aicodeFallbackUsed = true
							*retryAttempt = 0
							*auth401Retried = false
							streamUsage.SetRequestPayload(canonicalTranslated)
							reporter.SetTranslatedRequestMetadata(requestPayload, to.String())
							continue
						}
					}
					if nextResp.StatusCode == http.StatusUnauthorized && e.shouldAttemptAntigravity401RefreshRetry(ctx, auth, nextResp.Header.Get("Content-Type"), bodyBytes, bodyTruncated) {
						rejectedToken := antigravityBearerTokenFromRequest(nextReq)
						if canRetryLeg401 {
							*auth401Retried = true
							newToken, updatedAuth, errRefresh401 := e.forceRefreshAntigravityTokenOn401(ctx, auth, usingAICode, rejectedToken)
							if !usingAICode && updatedAuth != nil {
								auth = updatedAuth
								reporter.UpdateAccessTokenFingerprint(auth)
							}
							if errRefresh401 == nil && newToken != "" {
								if !usingAICode {
									prepared.token = newToken
								}
								httpReq.Header.Set("Authorization", "Bearer "+newToken)
								continue
							}
							if ctx.Err() != nil && (errors.Is(errRefresh401, context.Canceled) || errors.Is(errRefresh401, context.DeadlineExceeded)) {
								streamErr = errRefresh401
								stopDeliverySupport()
								helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
								emitChunk(cliproxyexecutor.StreamChunk{Err: streamErr})
								return false
							}
							if refreshErr, okReturn := antigravity401RefreshErrorToReturn(errRefresh401); okReturn {
								log.Warnf("antigravity executor: token refresh error after stream leg HTTP 401 (continuation=%t): %v", isContinuationLeg, refreshErr)
								streamErr = refreshErr
								stopDeliverySupport()
								helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
								emitChunk(cliproxyexecutor.StreamChunk{Err: streamErr})
								return false
							}
							log.Warnf("antigravity executor: token refresh after stream leg HTTP 401 failed (continuation=%t): %v", isContinuationLeg, errRefresh401)
						} else if usingAICode {
							e.evictRejectedAICodeAccessToken(auth, rejectedToken)
						}
					}
					if isContinuationLeg && !isNativePassthrough && !e.matchesRequestScopedStopRule(ctx, auth, nextResp.StatusCode, bodyBytes) && helps.IsAntigravityContinuationBudgetExhaustedError(nextResp.StatusCode, bodyBytes) {
						log.Debugf("antigravity executor: continuation leg %d hit budget exhaustion (status=%d), converting to synthetic MAX_TOKENS", currentLeg, nextResp.StatusCode)
						legBudgetExhausted = true
						return false
					}
					var retryable bool
					var retryAfter *time.Duration
					if isContinuationLeg {
						retryable, retryAfter = e.shouldAntigravityContinuationLegRetry(ctx, auth, nextResp.StatusCode, nextResp.Header, bodyBytes)
					} else {
						retryable, retryAfter = e.shouldAntigravitySameAuthMicroRetry(ctx, auth, nextResp.StatusCode, nextResp.Header, bodyBytes)
					}
					if retryable && *retryAttempt < maxRetries {
						backoff := helps.AntigravityTPURetryBackoff(*retryAttempt, retryAfter)
						if isContinuationLeg {
							backoff = helps.AntigravityContinuationRetryBackoff(*retryAttempt, retryAfter)
						}
						log.Debugf("antigravity executor: same-auth retry %d/%d on reconnect status %d (continuation=%t, backoff=%s)", *retryAttempt+1, maxRetries, nextResp.StatusCode, isContinuationLeg, backoff)
						if errSleep := sleepFn(ctx, backoff); errSleep != nil {
							streamErr = errSleep
							stopDeliverySupport()
							helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
							emitChunk(cliproxyexecutor.StreamChunk{Err: streamErr})
							return false
						}
						*retryAttempt++
						continue
					}
					activeHeaders = nextResp.Header.Clone()
					helps.RecordAPIResponseMetadata(ctx, e.cfg, nextResp.StatusCode, nextResp.Header.Clone())
					helps.AppendAPIResponseChunk(ctx, e.cfg, bodyBytes)
					streamErr = e.applyAntigravityUpstreamError(ctx, auth, selection.ID, useCredits, replayScope, nextResp.StatusCode, nextResp.Header, bodyBytes, antigravityFailedAICodeToken(usingAICode, nextReq))
					streamErr = annotateAntigravityUnauthorizedError(streamErr, nextResp.StatusCode, *auth401Retried, usingAICode, nextResp.Header.Get("Content-Type"), bodyBytes, bodyTruncated)
					stopDeliverySupport()
					helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
					emitChunk(cliproxyexecutor.StreamChunk{Err: streamErr})
					return false
				}
				activeHeaders = nextResp.Header.Clone()
				helps.RecordAPIResponseMetadata(ctx, e.cfg, nextResp.StatusCode, nextResp.Header.Clone())
				resp = nextResp
				return true
			}
		}

	streamAttemptLoop:
		for {
			if resetLogicalState {
				claudeInputTokens = helps.NewClaudeInputTokenState(from, to, responseFormat, originalPayload)
				streamUsage = helps.StreamUsageBuffer{}
				streamUsage.SetRequestPayload(canonicalTranslated)
				if resumedReplayAcc != nil {
					replayAccumulator = resumedReplayAcc.Clone()
				} else {
					replayAccumulator = newAntigravityReasoningReplayAccumulator(replayScope, replayRequestPayload)
				}
				streamErr = nil
				translatedClaudeErr = nil
				translatedErrorStopped = false
				param = nil
				sawUpstreamJSON = false
				emittedToClient = false
				priorLegsUsage = nil
				lastValidPayload = nil
				legBudgetExhausted = false
				currentLeg = 1
				currentLegPayload = requestPayload
				legAttempt = 0
				pendingThinkingResendFrame = nil
				thinkingResendDone = false
				zeroOutputGuard = helps.NewGeminiZeroOutputStreamGuard(true, responseFormat)
				if e.cfg != nil && e.cfg.Antigravity.ResendThinkingOnlyStops && !thinkingResendBudgetUsed {
					zeroOutputGuard.EnableThinkingOnlyResend()
				}
				terminalSeen = false
				contentSeen = false
				terminalFinishReason = ""
				helps.InitializeApplyPatchStream(ctx, to, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), translated, &param)
				resetLogicalState = false
			}

			scanner := bufio.NewScanner(resp.Body)
			scanner.Buffer(nil, streamScannerBuffer)
			sseJSON := helps.NewSSEJSONAssembler(streamScannerBuffer)
			var pendingFilterPayload []byte
			var pendingFilterMsg string
			var legEmittedToClient bool
			var legObservedPayload bool
			var legSawUpstreamJSON bool
			var legUsageRaw []byte
			var legContinuationToken string
			var legSawContinuation bool
			var legLastPayload []byte

			failZeroOutput := func(finishReason string) bool {
				translatedClaudeErr = nil
				streamErr = newGeminiZeroOutputStatusErr(helps.GeminiZeroOutputErrorMessage(responseFormat, finishReason))
				stopDeliverySupport()
				helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
				if !streamUsage.PublishFailure(ctx, reporter, streamErr) {
					reporter.PublishFailure(ctx, streamErr)
				}
				emitChunk(cliproxyexecutor.StreamChunk{Err: streamErr})
				return false
			}
			// failEmptyUpstreamStream reports a stream that ended without any upstream
			// output; ExecuteStream retries it while nothing has reached the client.
			failEmptyUpstreamStream := func() {
				translatedClaudeErr = nil
				streamErr = antigravityEmptyStreamError{}
				stopDeliverySupport()
				switch {
				case allowEmptyRetry && !emittedToClient && !zeroOutputGuard.Emitted():
					emptyAbandoned = true
				case !streamUsage.PublishFailure(ctx, reporter, streamErr):
					helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
					reporter.PublishFailure(ctx, streamErr)
				default:
					helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
				}
				emitChunk(cliproxyexecutor.StreamChunk{Err: streamErr})
			}
			emitTranslatedPayload := func(p []byte) bool {
				// Filter usage metadata for normal requests so only the terminal chunk retains
				// client-visible usage statistics; 270s prompt-cache keepalives require early
				// usageMetadata unmodified so the client can cancel immediately.
				if !isKeepalive && (e.cfg == nil || !e.cfg.Antigravity.PreserveStreamUsageMetadata) {
					p = helps.JSONPayload(helps.FilterSSEUsageMetadata(append([]byte("data: "), p...)))
				}
				if len(p) == 0 {
					return true
				}
				chunkHasUsage := isKeepalive && antigravityPayloadHasUsageMetadata(p)
				reporter.ObserveResponseModel(p)

				p = e.resolveWebSearchGroundingURLs(ctx, auth, baseURL, prepared.token, from, originalPayload, translated, p)
				chunks := helps.TranslateStreamWithClaudeInputTokens(ctx, to, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), translated, bytes.Clone(p), &param, claudeInputTokens)
				helps.RecordApplyPatchStreamFailure(ctx, param, reporter, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage})
				helps.CaptureTranslatedClaudeStreamError(responseFormat, chunks, &translatedClaudeErr, func(msg string) error {
					return newGeminiTranslatedClaudeErrorStatusErr(msg)
				})
				hasTerminalCommitEvent := antigravityStreamChunksHaveTerminalCommitEvent(chunks)
				isTerminalChunk := hasTerminalCommitEvent || antigravityStreamChunksHaveTerminalDeliveryTailEvent(chunks)
				if replayAccumulator != nil && replayAccumulator.terminal && !replayCommitted && translatedClaudeErr == nil && hasTerminalCommitEvent {
					commitReplay()
				}
				emittedChunk := false
				for i := range chunks {
					if len(chunks[i]) == 0 {
						continue
					}
					if !emitChunk(cliproxyexecutor.StreamChunk{Payload: chunks[i]}) {
						return false
					}
					emittedChunk = true
					emittedToClient = true
					legEmittedToClient = true
					if isNativePassthrough && currentLeg == 1 && legSawContinuation && legContinuationToken != "" && !nativeContinuationDelivered {
						// A delivered nonterminal boundary counts for usage, not replay.
						tok, boundary := helps.ExtractAntigravityContinuationToken(chunks[i])
						nativeContinuationDelivered = boundary && tok == legContinuationToken
					}
					zeroOutputGuard.MarkEmitted()
					if chunkHasUsage {
						keepaliveUsageDelivered = true
					}
				}
				if emittedChunk && isTerminalChunk && translatedClaudeErr == nil {
					terminalDelivered = true
				}
				if helps.ApplyPatchTranslationError(param) != nil {
					publishHeaders(activeHeaders)
					return !helps.StopApplyPatchStream(ctx, param, reporter, out, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage})
				}
				return true
			}
			processPayload := func(p []byte) bool {
				if isKeepalive {
					return emitTranslatedPayload(p)
				}
				if len(pendingThinkingResendFrame) > 0 {
					return true
				}
				shells, action, finishReason := zeroOutputGuard.ObserveWithEarlyUsage(p, e.cfg != nil && e.cfg.Antigravity.PreserveStreamUsageMetadata)
				switch action {
				case helps.GeminiZeroOutputContinue:
					return true
				case helps.GeminiZeroOutputFailNow:
					return failZeroOutput(finishReason)
				case helps.GeminiZeroOutputEmitErrorThenFail:
					errFrame := zeroOutputGuard.AbnormalFrame()
					if len(errFrame) == 0 {
						errFrame = p
					}
					if !emitTranslatedPayload(errFrame) {
						return false
					}
					return failZeroOutput(finishReason)
				case helps.GeminiZeroOutputResendThinkingOnly:
					pendingThinkingResendFrame = bytes.Clone(p)
					return true
				default:
					for _, shell := range shells {
						if !emitTranslatedPayload(shell) {
							return false
						}
					}
					return emitTranslatedPayload(p)
				}
			}
			failZeroOutputFromGuard := func() {
				_, action, finishReason := zeroOutputGuard.Finalize()
				if action == helps.GeminiZeroOutputEmitErrorThenFail {
					errFrame := zeroOutputGuard.AbnormalFrame()
					if len(errFrame) > 0 {
						if !emitTranslatedPayload(errFrame) {
							return
						}
					} else {
						tailErr := helps.TranslateStreamWithClaudeInputTokens(ctx, to, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), translated, []byte("[DONE]"), &param, claudeInputTokens)
						for i := range tailErr {
							if len(tailErr[i]) == 0 {
								continue
							}
							if !emitChunk(cliproxyexecutor.StreamChunk{Payload: tailErr[i]}) {
								return
							}
							emittedToClient = true
						}
					}
				}
				failZeroOutput(finishReason)
			}
			finalizeSyntheticMaxTokens := func() {
				if zeroOutputGuard.HasAbnormalFinish() || zeroOutputGuard.HasOnlyEmptyShells() || (!emittedToClient && !zeroOutputGuard.HasVisibleOutput()) {
					failZeroOutputFromGuard()
					return
				}
				synthFrame := helps.SynthesizeAntigravityTerminalMaxTokensFrame(lastValidPayload, priorLegsUsage)
				streamUsage.ObserveAntigravityStream(synthFrame)
				if replayAccumulator != nil {
					replayAccumulator.ObserveSSELine(synthFrame)
				}
				if !processPayload(synthFrame) {
					return
				}
				publishHeaders(activeHeaders)
				if helps.EndApplyPatchStream(ctx, param, reporter, out, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}) {
					return
				}
				if helps.StopTranslatedClaudeStream(ctx, &translatedClaudeErr, reporter, &streamUsage, out) {
					stopDeliverySupport()
					translatedErrorStopped = true
					return
				}
				tail := helps.TranslateStreamWithClaudeInputTokens(ctx, to, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), translated, []byte("[DONE]"), &param, claudeInputTokens)
				helps.RecordApplyPatchStreamFailure(ctx, param, reporter, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage})
				helps.CaptureTranslatedClaudeStreamError(responseFormat, tail, &translatedClaudeErr, func(msg string) error {
					return newGeminiTranslatedClaudeErrorStatusErr(msg)
				})
				if translatedClaudeErr == nil && helps.ApplyPatchTranslationError(param) == nil {
					if replayAccumulator != nil {
						replayAccumulator.MarkCleanEOF()
					}
					commitReplay()
				}
				for i := range tail {
					if !emitChunk(cliproxyexecutor.StreamChunk{Payload: tail[i]}) {
						return
					}
					emittedToClient = true
				}
				publishHeaders(activeHeaders)
				if helps.StopTranslatedClaudeStream(ctx, &translatedClaudeErr, reporter, &streamUsage, out) {
					stopDeliverySupport()
					translatedErrorStopped = true
					return
				}
				terminalDelivered = true
			}
			eofDrained := false
			for {
				var frames [][]byte
				if !eofDrained && scanner.Scan() {
					line := scanner.Bytes()
					helps.AppendAPIResponseChunk(ctx, e.cfg, line)
					frames = sseJSON.PushFrames(line)
				} else if !eofDrained && scanner.Err() == nil {
					eofDrained = true
					frames = sseJSON.Drain()
				} else {
					break
				}
				for _, payload := range frames {
					sawUpstreamJSON = true
					legSawUpstreamJSON = true

					unwrappedPayload := helps.UnwrapGoogleRPCErrorObjectBytes(payload)
					if errorResult, okErr := extractAntigravityInBandError(unwrappedPayload); okErr {
						statusCode := antigravityInBandErrorStatusCode(errorResult)
						if usingAICode {
							// Pass wire HTTP status 0 for HTTP 200 in-band SSE frames so strict
							// 06 §19.3 zero-ErrorInfo 403 PERMISSION_DENIED fallback never fires on HTTP 200.
							if fbReason, okFB := e.shouldFallbackAICodeToV1InternalWithFlags(reqCtx, auth, built.aicodeExperimentFlags, 0, statusCode, unwrappedPayload); okFB {
								if currentLeg == 1 && !emittedToClient && !zeroOutputGuard.Emitted() && !aicodeFallbackUsed {
									log.Debugf("antigravity executor: aicode stream in-band %d %s for %s, falling back to v1internal", statusCode, fbReason, antigravityAuthID(auth))
									fbReq, fbPayload, fbUnfinalized, errFB := e.buildFallbackV1InternalRequest(reqCtx, auth, built)
									if errFB != nil {
										streamErr = errFB
										stopDeliverySupport()
										helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
										emitChunk(cliproxyexecutor.StreamChunk{Err: streamErr})
										return
									}
									httpReq = fbReq
									requestPayload = fbPayload
									currentLegPayload = fbPayload
									canonicalTranslated = fbPayload
									translated = fbPayload
									if len(fbUnfinalized) > 0 {
										leg1BaseDoc = ojson.NewDoc(fbUnfinalized)
									}
									usingAICode = false
									aicodeFallbackUsed = true
									attempt = 0
									leg401Retried = false
									streamUsage.SetRequestPayload(canonicalTranslated)
									reporter.SetTranslatedRequestMetadata(requestPayload, to.String())
									if dialStreamLeg(requestPayload, false, false, &attempt, &leg401Retried, 0) {
										resetLogicalState = true
										continue streamAttemptLoop
									}
									return
								}
								// Post-first-byte AICode route/location/scope rejection: state side effects
								// were recorded above; terminate without replay and without penalizing the
								// credential in Manager.MarkResult.
								log.Debugf("antigravity executor: post-first-byte aicode stream in-band %d %s for %s, terminating without credential penalty", statusCode, fbReason, antigravityAuthID(auth))
								streamErr = statusErr{
									code:          statusCode,
									msg:           string(unwrappedPayload),
									requestScoped: true,
									requestStop:   true,
								}
								stopDeliverySupport()
								helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
								emitChunk(cliproxyexecutor.StreamChunk{Err: streamErr})
								return
							}
						}
						if currentLeg == 1 {
							if !emittedToClient && !zeroOutputGuard.Emitted() && attempt < helps.AntigravityMaxTPURetries {
								if retryable, retryAfter := e.shouldAntigravitySameAuthMicroRetry(ctx, auth, statusCode, nil, unwrappedPayload); retryable {
									backoff := helps.AntigravityTPURetryBackoff(attempt, retryAfter)
									log.Debugf("antigravity executor: same-auth TPU micro-retry %d/%d on pre-first-byte in-band status %d (backoff=%s)", attempt+1, helps.AntigravityMaxTPURetries, statusCode, backoff)
									if dialStreamLeg(requestPayload, false, true, &attempt, &leg401Retried, backoff) {
										resetLogicalState = true
										continue streamAttemptLoop
									}
									return
								}
							}
						} else if !isNativePassthrough && !e.matchesRequestScopedStopRule(ctx, auth, statusCode, unwrappedPayload) && helps.IsAntigravityContinuationBudgetExhaustedError(statusCode, unwrappedPayload) {
							priorLegsUsage = helps.AccumulateAntigravityUsageMetadata(priorLegsUsage, legUsageRaw)
							legUsageRaw = nil
							log.Debugf("antigravity executor: continuation leg %d hit in-band budget exhaustion (status=%d), converting to synthetic MAX_TOKENS", currentLeg, statusCode)
							finalizeSyntheticMaxTokens()
							return
						} else if !legEmittedToClient && !legObservedPayload && legAttempt < helps.AntigravityMaxContinuationRetriesPerLeg {
							if retryable, retryAfter := e.shouldAntigravityContinuationLegRetry(ctx, auth, statusCode, nil, unwrappedPayload); retryable {
								backoff := helps.AntigravityContinuationRetryBackoff(legAttempt, retryAfter)
								log.Debugf("antigravity executor: continuation leg %d same-auth retry %d/%d on in-band status %d (backoff=%s)", currentLeg, legAttempt+1, helps.AntigravityMaxContinuationRetriesPerLeg, statusCode, backoff)
								if dialStreamLeg(currentLegPayload, true, true, &legAttempt, &leg401Retried, backoff) {
									continue streamAttemptLoop
								}
								if legBudgetExhausted {
									finalizeSyntheticMaxTokens()
								}
								return
							}
						}
						if statusCode == http.StatusUnauthorized && e.shouldAttemptAntigravity401RefreshRetry(ctx, auth, "application/json", unwrappedPayload, false) {
							rejectedToken := antigravityBearerTokenFromRequest(httpReq)
							canRetryInBand401 := !leg401Retried && !legEmittedToClient && !legObservedPayload && (currentLeg > 1 || (!emittedToClient && (zeroOutputGuard == nil || !zeroOutputGuard.Emitted())))
							if canRetryInBand401 {
								leg401Retried = true
								newToken, updatedAuth, errRefresh401 := e.forceRefreshAntigravityTokenOn401(ctx, auth, usingAICode, rejectedToken)
								if !usingAICode && updatedAuth != nil {
									auth = updatedAuth
									reporter.UpdateAccessTokenFingerprint(auth)
								}
								if errRefresh401 == nil && newToken != "" {
									if !usingAICode {
										prepared.token = newToken
									}
									redialPayload := requestPayload
									if currentLeg > 1 {
										redialPayload = currentLegPayload
									}
									refreshedReq, errClone := helps.CloneAntigravityAttemptRequest(reqCtx, httpReq, redialPayload)
									if errClone != nil {
										streamErr = errClone
										stopDeliverySupport()
										helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
										emitChunk(cliproxyexecutor.StreamChunk{Err: streamErr})
										return
									}
									refreshedReq.Header.Set("Authorization", "Bearer "+newToken)
									httpReq = refreshedReq
									if currentLeg == 1 {
										if dialStreamLeg(requestPayload, false, false, &attempt, &leg401Retried, 0) {
											resetLogicalState = true
											continue streamAttemptLoop
										}
										return
									}
									if dialStreamLeg(currentLegPayload, true, false, &legAttempt, &leg401Retried, 0) {
										continue streamAttemptLoop
									}
									if legBudgetExhausted {
										finalizeSyntheticMaxTokens()
									}
									return
								}
								if ctx.Err() != nil && (errors.Is(errRefresh401, context.Canceled) || errors.Is(errRefresh401, context.DeadlineExceeded)) {
									streamErr = errRefresh401
									stopDeliverySupport()
									helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
									emitChunk(cliproxyexecutor.StreamChunk{Err: streamErr})
									return
								}
								if refreshErr, okReturn := antigravity401RefreshErrorToReturn(errRefresh401); okReturn {
									log.Warnf("antigravity executor: token refresh error after stream in-band 401 (continuation=%t): %v", currentLeg > 1, refreshErr)
									streamErr = refreshErr
									stopDeliverySupport()
									helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
									emitChunk(cliproxyexecutor.StreamChunk{Err: streamErr})
									return
								}
								log.Warnf("antigravity executor: token refresh after stream in-band 401 failed (continuation=%t): %v", currentLeg > 1, errRefresh401)
							} else if usingAICode {
								e.evictRejectedAICodeAccessToken(auth, rejectedToken)
							}
						}
						streamErr = e.applyAntigravityUpstreamError(ctx, auth, selection.ID, useCredits, replayScope, statusCode, antigravityInBandSSEHeaders(resp.Header), unwrappedPayload, antigravityFailedAICodeToken(usingAICode, httpReq))
						streamErr = annotateAntigravityUnauthorizedError(streamErr, statusCode, leg401Retried, usingAICode, "application/json", unwrappedPayload, false)
						stopDeliverySupport()
						helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
						emitChunk(cliproxyexecutor.StreamChunk{Err: streamErr})
						return
					}

					if usingAICode {
						e.clearAICodeLocationBlockedIfGeneration(auth, aicodeLocGen)
						payload = helps.FromAICodeGenerateContentPayload(payload)
					}
					// In-band errors were handled above; this still surfaces prompt blocks
					// (promptFeedback.blockReason) and any error shape the RPC unwrap missed.
					if embeddedErr := antigravityEmbeddedStreamError(payload); embeddedErr != nil {
						streamUsage.ObserveAntigravityStream(payload)
						streamErr = embeddedErr
						stopDeliverySupport()
						helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
						emitChunk(cliproxyexecutor.StreamChunk{Err: streamErr})
						return
					}
					// Track terminal/content frames with the same semantics the upstream
					// translator and the zero-output guard use, so snake_case
					// finish_reason/grounding_metadata/usage_metadata frames are not
					// rejected as empty before translation can synthesize STOP (#8762).
					insp := helps.InspectGeminiZeroOutputPayload(payload, true)
					if insp.FinishReason != "" && helps.IsTerminalAntigravityFinishReason(insp.FinishReason) {
						terminalSeen = true
						terminalFinishReason = insp.FinishReason
					}
					if insp.HasVisibleOutput || insp.HasThoughtOutput || insp.HasOutputTokens {
						contentSeen = true
					}
					legObservedPayload = true
					legLastPayload = bytes.Clone(payload)
					lastValidPayload = legLastPayload
					rawUsage := helps.ExtractAntigravityUsageMetadataRaw(payload)
					if len(rawUsage) > 0 {
						legUsageRaw = rawUsage
					}
					tok, isCont := helps.ExtractAntigravityContinuationToken(payload)
					if tok != "" {
						legContinuationToken = tok
						if isNativePassthrough {
							cliproxysession.RememberAntigravityContinuationAuth(continuationCallerScope, tok, antigravityAuthID(auth))
						}
					}
					if isCont {
						legSawContinuation = true
					}

					workingPayload := payload
					// Native passthrough normally forwards per-leg usage untouched;
					// only a thinking-only resend leg gets the combined usage, so
					// continuation legs keep their original passthrough behaviour.
					if len(priorLegsUsage) > 0 && len(rawUsage) > 0 && (!isNativePassthrough || thinkingResendBudgetUsed) {
						combinedUsage := helps.AccumulateAntigravityUsageMetadata(priorLegsUsage, rawUsage)
						workingPayload = helps.InjectAntigravityUsageMetadata(workingPayload, combinedUsage)
					}

					// Capture accounting before the client-facing filter renames usage.
					streamUsage.ObserveAntigravityStream(workingPayload)
					helps.ObserveAntigravitySafetySignals(antigravityAuthID(auth), workingPayload)
					if !isKeepalive {
						helps.RecordAntigravityResponseThoughtSignaturesForScope(ctx, sigOwnershipScope, workingPayload)
					}
					if replayAccumulator != nil {
						replayAccumulator.ObserveSSELine(workingPayload)
					}
					if tok != "" {
						lastContToken = tok
					}
					if isNativePassthrough && replayAccumulator != nil && legContinuationToken != "" && !replayAccumulator.terminal {
						// Store a deep-cloned snapshot before emitting the continuationToken
						// chunk so a fast leg-2 request arriving before leg-1 EOF can resume.
						storeAntigravityPendingContinuationReplay(sigOwnershipScope, legContinuationToken, replayAccumulator)
					}

					forwardPayload := workingPayload
					if !isNativePassthrough {
						forwardPayload = helps.StripAntigravityIntermediateContinuationPayload(workingPayload)
						if isCont && !helps.AntigravityContinuationFrameHasContent(forwardPayload) {
							reporter.ObserveResponseModel(workingPayload)
							continue
						}
					}
					if len(pendingFilterPayload) > 0 {
						if !geminiPayloadHasContentParts(forwardPayload) {
							continue
						}
						flushed := pendingFilterPayload
						pendingFilterPayload = nil
						pendingFilterMsg = ""
						if !processPayload(flushed) {
							return
						}
					}
					if filterMsg, blocked := clienterror.GeminiFilterBlockMessage(forwardPayload); blocked {
						pendingFilterPayload = bytes.Clone(forwardPayload)
						pendingFilterMsg = filterMsg
						continue
					}
					if !processPayload(forwardPayload) {
						return
					}
				}
			}
			if errScan := scanner.Err(); errScan != nil {
				if currentLeg == 1 {
					if !emittedToClient && !zeroOutputGuard.Emitted() && attempt < helps.AntigravityMaxTPURetries && ctx.Err() == nil && !errors.Is(errScan, context.Canceled) && !errors.Is(errScan, context.DeadlineExceeded) && helps.IsAntigravityTPURetryableError(nil, errScan) {
						backoff := helps.AntigravityTPURetryBackoff(attempt, nil)
						log.Debugf("antigravity executor: same-auth TPU micro-retry %d/%d after pre-first-byte stream read error (backoff=%s)", attempt+1, helps.AntigravityMaxTPURetries, backoff)
						if dialStreamLeg(requestPayload, false, true, &attempt, &leg401Retried, backoff) {
							resetLogicalState = true
							continue streamAttemptLoop
						}
						return
					}
				} else if !legEmittedToClient && !legObservedPayload && legAttempt < helps.AntigravityMaxContinuationRetriesPerLeg && ctx.Err() == nil && !errors.Is(errScan, context.Canceled) && !errors.Is(errScan, context.DeadlineExceeded) && helps.IsAntigravityTPURetryableError(nil, errScan) {
					backoff := helps.AntigravityContinuationRetryBackoff(legAttempt, nil)
					log.Debugf("antigravity executor: continuation leg %d same-auth retry %d/%d after stream read error (backoff=%s)", currentLeg, legAttempt+1, helps.AntigravityMaxContinuationRetriesPerLeg, backoff)
					if dialStreamLeg(currentLegPayload, true, true, &legAttempt, &leg401Retried, backoff) {
						continue streamAttemptLoop
					}
					if legBudgetExhausted {
						finalizeSyntheticMaxTokens()
					}
					return
				}
			}
			if pendingFilterMsg != "" && scanner.Err() == nil && !terminalDelivered {
				streamErr = statusErr{code: http.StatusBadRequest, msg: pendingFilterMsg}
				stopDeliverySupport()
				helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
				emitChunk(cliproxyexecutor.StreamChunk{Err: streamErr})
				return
			}
			// The resend is only defined for the first leg: later legs are
			// continuation legs whose context (continuationToken, accumulated
			// parts) lives outside the leg-1 base document, so rebuilding the
			// resend payload from that base would silently drop it. A
			// thinking-only STOP after continuation is forwarded as-is.
			if len(pendingThinkingResendFrame) > 0 && scanner.Err() == nil && ctx.Err() == nil && !thinkingResendDone && !thinkingResendBudgetUsed && currentLeg == 1 {
				frame := pendingThinkingResendFrame
				pendingThinkingResendFrame = nil
				thinkingResendDone = true
				thinkingResendBudgetUsed = true
				// The resend is a separate upstream generation, so its usage must
				// be added to the first leg's. Prompt tokens follow the shared
				// accumulator's latest-value policy (prompts are not summed),
				// matching the continuation accumulation above.
				priorLegsUsage = helps.AccumulateAntigravityUsageMetadata(priorLegsUsage, legUsageRaw)
				legUsageRaw = nil
				zeroOutputGuard.DisableThinkingOnlyResend()
				if resendPayload, appended := e.buildThinkingOnlyResendPayload(reqCtx, built, leg1BaseDoc, currentLegPayload); appended {
					currentLegPayload = resendPayload
					log.Warnf("antigravity executor: auth %s model %s thinking-only STOP with no answer, resending once with answer instruction", auth.ID, req.Model)
					resendAttempt := 0
					leg401Retried = false
					if dialStreamLeg(currentLegPayload, false, false, &resendAttempt, &leg401Retried, 0) {
						continue streamAttemptLoop
					}
					return
				}
				if !emitTranslatedPayload(frame) {
					return
				}
			}
			if scanner.Err() == nil && ctx.Err() == nil && !legSawUpstreamJSON {
				if currentLeg == 1 {
					failEmptyUpstreamStream()
				} else {
					failZeroOutput("")
				}
				return
			}
			if scanner.Err() == nil && ctx.Err() == nil && legSawContinuation && legContinuationToken == "" {
				streamErr = statusErr{code: http.StatusBadGateway, msg: "upstream returned CONTINUATION finishReason without continuationToken"}
				stopDeliverySupport()
				helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
				emitChunk(cliproxyexecutor.StreamChunk{Err: streamErr})
				return
			}
			if scanner.Err() == nil && ctx.Err() == nil && zeroOutputGuard.HasAbnormalFinish() {
				failZeroOutputFromGuard()
				return
			}
			if scanner.Err() == nil && ctx.Err() == nil && !isNativePassthrough && legSawContinuation {
				priorLegsUsage = helps.AccumulateAntigravityUsageMetadata(priorLegsUsage, legUsageRaw)
				legUsageRaw = nil
				if currentLeg < helps.AntigravityMaxContinuationLegs {
					if usingAICode {
						// ContinuationToken is supported on v1internal CCPA only; route leg 2+ to v1internal.
						contReq, contPayload, ccpaBaseDoc, errCont := e.buildContinuationV1InternalRequest(reqCtx, auth, built, leg1BaseDoc, legContinuationToken, selection.ID)
						if errCont != nil {
							streamErr = errCont
							stopDeliverySupport()
							helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
							emitChunk(cliproxyexecutor.StreamChunk{Err: streamErr})
							return
						}
						httpReq = contReq
						currentLegPayload = contPayload
						if ccpaBaseDoc != nil {
							leg1BaseDoc = ccpaBaseDoc
						}
						usingAICode = false
					} else {
						contPayload, errCont := buildContinuationV1InternalPayload(ctx, built, leg1BaseDoc, legContinuationToken, selection.ID)
						if errCont != nil {
							streamErr = errCont
							stopDeliverySupport()
							helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
							emitChunk(cliproxyexecutor.StreamChunk{Err: streamErr})
							return
						}
						currentLegPayload = contPayload
					}
					currentLeg++
					legAttempt = 0
					leg401Retried = false
					log.Debugf("antigravity executor: resuming stream continuation leg %d/%d on same auth", currentLeg, helps.AntigravityMaxContinuationLegs)
					if dialStreamLeg(currentLegPayload, true, false, &legAttempt, &leg401Retried, 0) {
						continue streamAttemptLoop
					}
					if legBudgetExhausted {
						finalizeSyntheticMaxTokens()
					}
					return
				}
				// Exhausted all 32 continuation legs with valid tokens: synthesize MAX_TOKENS.
				if zeroOutputGuard.HasAbnormalFinish() || zeroOutputGuard.HasOnlyEmptyShells() || (!emittedToClient && !zeroOutputGuard.HasVisibleOutput()) {
					failZeroOutputFromGuard()
					return
				}
				synthFrame := helps.SynthesizeAntigravityTerminalMaxTokensFrame(lastValidPayload, priorLegsUsage)
				streamUsage.ObserveAntigravityStream(synthFrame)
				if replayAccumulator != nil {
					replayAccumulator.ObserveSSELine(synthFrame)
				}
				if !processPayload(synthFrame) {
					return
				}
			}
			if scanner.Err() == nil && ctx.Err() == nil && !sawUpstreamJSON {
				failEmptyUpstreamStream()
				return
			}
			if scanner.Err() == nil && ctx.Err() == nil && zeroOutputGuard.HasAbnormalFinish() {
				failZeroOutputFromGuard()
				return
			}
			publishHeaders(activeHeaders)
			if helps.EndApplyPatchStream(ctx, param, reporter, out, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}) {
				return
			}
			if helps.StopTranslatedClaudeStream(ctx, &translatedClaudeErr, reporter, &streamUsage, out) {
				stopDeliverySupport()
				translatedErrorStopped = true
				return
			}
			if errScan := scanner.Err(); errScan != nil {
				streamErr = errScan
				if errors.Is(errScan, context.Canceled) && ctx.Err() != nil {
					if terminalDelivered || nativeContinuationDelivered || (isKeepalive && keepaliveUsageDelivered) {
						return
					}
					if deliveryErr, tracked := usage.WaitStreamDelivery(ctx); tracked && deliveryErr == nil {
						return
					}
				}
				stopDeliverySupport()
				helps.RecordAPIResponseError(ctx, e.cfg, errScan)
				emitChunk(cliproxyexecutor.StreamChunk{Err: errScan})
			} else if ctx.Err() == nil {
				shells, action, finishReason := zeroOutputGuard.Finalize()
				switch action {
				case helps.GeminiZeroOutputFailNow:
					failZeroOutput(finishReason)
					return
				case helps.GeminiZeroOutputEmitErrorThenFail:
					errFrame := zeroOutputGuard.AbnormalFrame()
					if len(errFrame) == 0 {
						errFrame = []byte("[DONE]")
					}
					tailErr := helps.TranslateStreamWithClaudeInputTokens(ctx, to, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), translated, errFrame, &param, claudeInputTokens)
					for i := range tailErr {
						if !emitChunk(cliproxyexecutor.StreamChunk{Payload: tailErr[i]}) {
							return
						}
						emittedToClient = true
					}
					failZeroOutput(finishReason)
					return
				default:
					for _, shell := range shells {
						if !emitTranslatedPayload(shell) {
							return
						}
					}
					if helps.StopTranslatedClaudeStream(ctx, &translatedClaudeErr, reporter, &streamUsage, out) {
						stopDeliverySupport()
						translatedErrorStopped = true
						return
					}
				}
				// Only a clean end of stream may produce a synthetic terminal event.
				// Translating [DONE] after a read error would report a truncated
				// stream as a successful completion. A native passthrough leg that
				// ends on CONTINUATION is not a completion and skips the empty checks.
				//
				// A JSON frame that carried neither content nor a terminal reason (for
				// example an upstream metadata-only shell) is not a failure on its own:
				// the zero-output guard already rejects candidate and usage shells, and
				// upstream keeps such streams successful (#8865). Only a terminal
				// candidate with zero output is still an empty response.
				if !(isNativePassthrough && legSawContinuation) && terminalSeen && !contentSeen {
					emptyErr := fmt.Errorf("antigravity returned an empty response (%s)", terminalFinishReason)
					streamErr = emptyErr
					helps.RecordAPIResponseError(ctx, e.cfg, emptyErr)
					reporter.PublishFailure(ctx, emptyErr)
					emitChunk(cliproxyexecutor.StreamChunk{Err: emptyErr})
					return
				}
				tail := helps.TranslateStreamWithClaudeInputTokens(ctx, to, responseFormat, req.Model, helps.ApplyPatchOriginalRequest(req, opts), translated, []byte("[DONE]"), &param, claudeInputTokens)
				helps.RecordApplyPatchStreamFailure(ctx, param, reporter, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage})
				helps.CaptureTranslatedClaudeStreamError(responseFormat, tail, &translatedClaudeErr, func(msg string) error {
					return newGeminiTranslatedClaudeErrorStatusErr(msg)
				})
				// Commit upstream output before EOF-generated completion reaches interceptors.
				// Clean EOF without finishReason is a valid Antigravity completion once
				// error and zero-output guards pass; Commit still rejects incomplete tool calls.
				// Native passthrough legs ending with CONTINUATION are non-terminal and must
				// not commit replay until the final leg finishes.
				nativeNonTerminalContinuation := isNativePassthrough && legSawContinuation
				if !nativeNonTerminalContinuation && translatedClaudeErr == nil && helps.ApplyPatchTranslationError(param) == nil {
					if replayAccumulator != nil && !sseJSON.HasPending() {
						replayAccumulator.MarkCleanEOF()
					}
					commitReplay()
				}
				for i := range tail {
					if !emitChunk(cliproxyexecutor.StreamChunk{Payload: tail[i]}) {
						return
					}
					emittedToClient = true
				}
				publishHeaders(activeHeaders)
				if helps.StopTranslatedClaudeStream(ctx, &translatedClaudeErr, reporter, &streamUsage, out) {
					stopDeliverySupport()
					translatedErrorStopped = true
					return
				}
				if !nativeNonTerminalContinuation {
					terminalDelivered = true
				}
			}
			return
		}
	}(httpResp, attemptCount)
	finalHeaders := <-headersReady
	return &cliproxyexecutor.StreamResult{Headers: finalHeaders, Chunks: out}, nil
}

func antigravityEmbeddedStreamError(payload []byte) error {
	root := ojson.ParseBytes(payload)
	if errNode := root.Get("error"); errNode.Exists() && errNode.Type != ojson.Null {
		status := strings.TrimSpace(errNode.Get("status").String())
		message := strings.TrimSpace(errNode.Get("message").String())
		code := strings.TrimSpace(errNode.Get("code").String())
		labels := make([]string, 0, 2)
		if status != "" {
			labels = append(labels, status)
		}
		if code != "" {
			labels = append(labels, "code "+code)
		}
		label := ""
		if len(labels) > 0 {
			label = " (" + strings.Join(labels, ", ") + ")"
		}
		if message != "" {
			message = ": " + message
		}
		return fmt.Errorf("antigravity stream error%s%s", label, message)
	}

	feedback := root.Get("response.promptFeedback")
	if !feedback.Exists() {
		feedback = root.Get("promptFeedback")
	}
	reason := strings.TrimSpace(feedback.Get("blockReason").String())
	message := strings.TrimSpace(feedback.Get("blockReasonMessage").String())
	if reason == "" && message == "" {
		return nil
	}
	label := ""
	if reason != "" {
		label = " (" + reason + ")"
	}
	if message != "" {
		message = ": " + message
	}
	return fmt.Errorf("antigravity prompt blocked%s%s", label, message)
}

func antigravityCandidateHasContent(candidate ojson.Result) bool {
	parts := candidate.Get("content.parts")
	if !parts.IsArray() {
		return false
	}
	hasContent := false
	parts.ForEach(func(_, part ojson.Result) bool {
		if strings.TrimSpace(part.Get("text").String()) != "" || part.Get("functionCall").Exists() || part.Get("inlineData").Exists() ||
			part.Get("executableCode").Exists() || part.Get("codeExecutionResult").Exists() {
			hasContent = true
			return false
		}
		return true
	})
	return hasContent
}

func (e *AntigravityExecutor) executeCompactionStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	compactionResp, errCompact := e.executeCompaction(ctx, auth, req, opts)
	if errCompact != nil {
		return nil, errCompact
	}
	chunks, errChunks := helps.BuildResponsesCompactionStreamChunksFromResponse(baseModel, compactionResp.Payload)
	if errChunks != nil {
		errCompaction := statusErr{code: http.StatusBadGateway, msg: errChunks.Error()}
		helps.RecordAPIResponseError(ctx, e.cfg, errCompaction)
		return nil, errCompaction
	}
	out := make(chan cliproxyexecutor.StreamChunk, len(chunks))
	for _, chunk := range chunks {
		out <- cliproxyexecutor.StreamChunk{Payload: chunk}
	}
	close(out)

	headers := compactionResp.Headers.Clone()
	if headers == nil {
		headers = make(http.Header)
	}
	headers.Set("Content-Type", "text/event-stream")

	return &cliproxyexecutor.StreamResult{
		Headers: headers,
		Chunks:  out,
	}, nil
}

// buildThinkingOnlyResendPayload builds the one-off resend leg payload from the
// first leg's unfinalized business document (leg1BaseDoc): the answer instruction
// is appended first, payload rules are applied exactly once via FinalizePayloadDoc,
// and only then transport framing/serialization runs. Callers must only invoke it
// for leg 1. When no unfinalized base is available it falls back to appending the
// instruction to the already-finalized leg payload and logs a warning, because
// that fallback bypasses the payload-rule barrier.
func (e *AntigravityExecutor) buildThinkingOnlyResendPayload(ctx context.Context, built antigravityBuiltRequest, leg1BaseDoc *ojson.Doc, currentLegPayload []byte) ([]byte, bool) {
	if leg1BaseDoc == nil || leg1BaseDoc.Len() == 0 {
		log.Warnf("antigravity executor: thinking-only resend has no unfinalized base document; appending answer instruction after payload rules (barrier bypass)")
		return appendAntigravityThinkingOnlyResendInstruction(currentLegPayload)
	}
	baseBytes := leg1BaseDoc.Bytes()
	withInstruction, appended := appendAntigravityThinkingOnlyResendInstruction(baseBytes)
	if !appended {
		return nil, false
	}
	resendDoc := ojson.NewDoc(withInstruction)
	resendPayload, errFrame := frameAntigravityV1InternalWirePayload(ctx, built, resendDoc, built.fallbackModelID)
	if errFrame != nil {
		log.Warnf("antigravity executor: thinking-only resend framing failed: %v", errFrame)
		return nil, false
	}
	return resendPayload, true
}
