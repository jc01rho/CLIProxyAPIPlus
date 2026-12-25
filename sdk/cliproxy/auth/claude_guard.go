package auth

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	baseauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const (
	// claudeGuardBusyCode marks an internal retry within the guard's waiting
	// queue. It never reaches a client: the final rejection uses
	// claudeGuardExceededCode.
	claudeGuardBusyCode = "claude_guard_busy"
	// claudeGuardExceededCode is the client-facing 429 for a request that
	// exhausted the Claude guard queue or hit a limit with no queue.
	claudeGuardExceededCode = "claude_guard_exceeded"

	claudeGuardKindConcurrency = "concurrency"
	claudeGuardKindRPM         = "requests-per-minute"
	claudeGuardKindTPM         = "tokens-per-minute"

	claudeGuardQueuePoll = 100 * time.Millisecond

	// sessionAffinityBypassMetadataKey marks a pick that must neither read nor
	// write session bindings.
	sessionAffinityBypassMetadataKey = "session_affinity_bypass"
	// claudeGuardFallbackMetadataKey marks the fallback chain of a request the
	// guard rejected; Claude OAuth credentials are skipped on it.
	claudeGuardFallbackMetadataKey = "claude_guard_fallback"
)

func isSessionAffinityBypassed(opts cliproxyexecutor.Options) bool {
	bypass, _ := opts.Metadata[sessionAffinityBypassMetadataKey].(bool)
	return bypass
}

func isClaudeGuardFallbackRequest(opts cliproxyexecutor.Options) bool {
	fallback, _ := opts.Metadata[claudeGuardFallbackMetadataKey].(bool)
	return fallback
}

// holdsSessionBinding reports whether the request's session already has a
// binding that a guard spillover must leave in place. A new session has none and
// binds where it is served; a rebind-never model waits for its own credential.
func (m *Manager) holdsSessionBinding(providers []string, model string, opts cliproxyexecutor.Options) bool {
	affinity, ok := m.Selector().(*SessionAffinitySelector)
	if !ok || affinity == nil || affinity.rebindNeverForModel(model) {
		return false
	}
	_, bound := affinity.boundAuthForRequest(providers, model, opts)
	return bound
}

func claudeGuardFallbackOptions(opts cliproxyexecutor.Options) cliproxyexecutor.Options {
	opts.Metadata = cloneRequestMetadata(opts.Metadata)
	opts.Metadata[sessionAffinityBypassMetadataKey] = true
	opts.Metadata[claudeGuardFallbackMetadataKey] = true
	return opts
}

// claudeGuardFallbackEligible reports whether a rejected request may be served
// by another model. Continuations that reference server-side state stay on 429:
// another model would answer them without the conversation they point to.
func (m *Manager) claudeGuardFallbackEligible(req cliproxyexecutor.Request, opts cliproxyexecutor.Options) bool {
	if m.claudeGuardSettings().OnExceed != internalconfig.ClaudeGuardOnExceedFallback {
		return false
	}
	if pinnedAuthIDFromMetadata(opts.Metadata) != "" {
		return false
	}
	return !carriesServerSideContinuation(opts.OriginalRequest) && !carriesServerSideContinuation(req.Payload)
}

func carriesServerSideContinuation(payload []byte) bool {
	return ojson.GetBytesNoCopy(payload, "thread.previous_message_id").String() != "" ||
		ojson.GetBytesNoCopy(payload, "previous_response_id").String() != ""
}

// claudeGuard counts in-flight requests and request/token rate for Claude OAuth
// traffic per organization and per downstream API key. The organization layer
// caps the shared upstream account family (credentials sharing organization_uuid)
// while the API-key layer isolates downstream clients. Limits of zero disable
// that dimension. State persists across config reloads; a changed limit resets
// only the affected bucket.
type claudeGuard struct {
	mu        sync.Mutex
	inflight  map[string]int
	buckets   map[string]*claudeTokenBucket
	lastMode  string
	lastPrune time.Time
	now       func() time.Time
	sleep     func(context.Context, time.Duration) error
}

type claudeTokenBucket struct {
	capacity float64
	tokens   float64
	updated  time.Time
}

func newClaudeGuard() *claudeGuard {
	return &claudeGuard{
		inflight: make(map[string]int),
		buckets:  make(map[string]*claudeTokenBucket),
		now:      time.Now,
		sleep:    claudeGuardSleepContext,
	}
}

func claudeGuardSleepContext(ctx context.Context, wait time.Duration) error {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type claudeGuardDenial struct {
	layer         string
	kind          string
	limit         int
	current       int
	requestTokens int
	permanent     bool
	retryAfter    time.Duration
}

func (d *claudeGuardDenial) message() string {
	if d == nil {
		return ""
	}
	identity := "organization"
	if d.layer == "api-key" {
		identity = "api key"
	}
	switch d.kind {
	case claudeGuardKindConcurrency:
		return fmt.Sprintf("claude guard: %s max-concurrency %d reached (%d in flight)", identity, d.limit, d.current)
	case claudeGuardKindRPM:
		return fmt.Sprintf("claude guard: %s max-requests-per-minute %d reached", identity, d.limit)
	default:
		if d.permanent {
			return fmt.Sprintf("claude guard: %s max-tokens-per-minute %d cannot admit a request estimated at %d tokens", identity, d.limit, d.requestTokens)
		}
		return fmt.Sprintf("claude guard: %s max-tokens-per-minute %d reached", identity, d.limit)
	}
}

// claudeGuardError is a request-stop, client-facing 429 carrying Retry-After.
type claudeGuardError struct {
	base       *Error
	retryAfter time.Duration
	permanent  bool
}

func newClaudeGuardError(code string, denial *claudeGuardDenial) *claudeGuardError {
	retryAfter := time.Second
	if denial != nil && denial.retryAfter > 0 {
		retryAfter = denial.retryAfter
	}
	return &claudeGuardError{
		base: &Error{
			Code:       code,
			Message:    denial.message(),
			HTTPStatus: http.StatusTooManyRequests,
			Retryable:  code == claudeGuardBusyCode,
		},
		retryAfter: retryAfter,
		permanent:  denial != nil && denial.permanent,
	}
}

func (e *claudeGuardError) Error() string {
	if e == nil || e.base == nil {
		return ""
	}
	return e.base.Error()
}

func (e *claudeGuardError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.base
}

func (e *claudeGuardError) StatusCode() int {
	if e == nil || e.base == nil {
		return 0
	}
	return e.base.HTTPStatus
}

func (e *claudeGuardError) ErrorCode() string {
	if e == nil || e.base == nil {
		return ""
	}
	return e.base.Code
}

func (e *claudeGuardError) RetryAfter() *time.Duration {
	if e == nil || e.retryAfter <= 0 {
		return nil
	}
	retryAfter := e.retryAfter
	return &retryAfter
}

func (e *claudeGuardError) SafeResponseHeaders() http.Header {
	if e == nil {
		return nil
	}
	return safeRetryAfterHeader(e.retryAfter)
}

func isClaudeGuardError(err error) bool {
	var guardErr *claudeGuardError
	return errors.As(err, &guardErr) && guardErr != nil
}

func isClaudeGuardBusyError(err error) bool {
	var guardErr *claudeGuardError
	return errors.As(err, &guardErr) && guardErr != nil && guardErr.base != nil && guardErr.base.Code == claudeGuardBusyCode
}

func isClaudeGuardPermanentError(err error) bool {
	var guardErr *claudeGuardError
	return errors.As(err, &guardErr) && guardErr != nil && guardErr.permanent
}

// finalizeClaudeGuardError promotes an internal busy marker to the final
// client-facing rejection while keeping the denial message and Retry-After.
func finalizeClaudeGuardError(err error) error {
	var guardErr *claudeGuardError
	if !errors.As(err, &guardErr) || guardErr == nil || guardErr.base == nil {
		return err
	}
	if guardErr.base.Code == claudeGuardExceededCode {
		return guardErr
	}
	return &claudeGuardError{
		base: &Error{
			Code:       claudeGuardExceededCode,
			Message:    guardErr.base.Message,
			HTTPStatus: http.StatusTooManyRequests,
			Retryable:  false,
		},
		retryAfter: guardErr.retryAfter,
		permanent:  guardErr.permanent,
	}
}

// claudeGuardSlot is one held guard reservation. A nil slot holds nothing, so
// callers release it unconditionally.
type claudeGuardSlot struct {
	guard     *claudeGuard
	orgKey    string
	keyKey    string
	orgHeld   bool
	keyHeld   bool
	once      sync.Once
	handedOff bool
}

func (s *claudeGuardSlot) release() {
	if s == nil || s.handedOff {
		return
	}
	s.free()
}

func (s *claudeGuardSlot) free() {
	if s == nil {
		return
	}
	s.once.Do(func() {
		s.guard.release(s.orgKey, s.keyKey, s.orgHeld, s.keyHeld)
	})
}

// holdUntilStreamEnd hands the slot to the returned stream, which frees it when
// the stream finishes or ctx is canceled; later release calls are no-ops.
func (s *claudeGuardSlot) holdUntilStreamEnd(ctx context.Context, result *cliproxyexecutor.StreamResult) *cliproxyexecutor.StreamResult {
	if s == nil {
		return result
	}
	s.handedOff = true
	return wrapStreamResultRelease(result, s.free, ctx)
}

func (g *claudeGuard) release(orgKey, keyKey string, orgHeld, keyHeld bool) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if orgHeld {
		g.decrementInflightLocked(orgKey)
	}
	if keyHeld {
		g.decrementInflightLocked(keyKey)
	}
}

func (g *claudeGuard) decrementInflightLocked(key string) {
	if g.inflight[key] <= 1 {
		delete(g.inflight, key)
		return
	}
	g.inflight[key]--
}

func claudeBucketTokensAt(bucket *claudeTokenBucket, capacity float64, now time.Time) float64 {
	if bucket == nil || bucket.capacity != capacity {
		return capacity
	}
	tokens := bucket.tokens
	if now.After(bucket.updated) {
		tokens += capacity * now.Sub(bucket.updated).Seconds() / 60.0
		if tokens > capacity {
			tokens = capacity
		}
	}
	return tokens
}

func (g *claudeGuard) commitBucketLocked(key string, capacity, cost float64, now time.Time) float64 {
	bucket := g.buckets[key]
	if bucket == nil || bucket.capacity != capacity {
		bucket = &claudeTokenBucket{capacity: capacity, tokens: capacity, updated: now}
		g.buckets[key] = bucket
	} else if now.After(bucket.updated) {
		bucket.tokens += capacity * now.Sub(bucket.updated).Seconds() / 60.0
		if bucket.tokens > capacity {
			bucket.tokens = capacity
		}
		bucket.updated = now
	}
	bucket.tokens -= cost
	if bucket.tokens < 0 {
		bucket.tokens = 0
	}
	return bucket.tokens
}

// pruneFullBucketsLocked drops fully refilled buckets: a fresh bucket starts at
// capacity, so deleting one is behaviour-preserving and bounds map growth.
func (g *claudeGuard) pruneFullBucketsLocked(now time.Time) {
	for key, bucket := range g.buckets {
		if bucket == nil || claudeBucketTokensAt(bucket, bucket.capacity, now) >= bucket.capacity {
			delete(g.buckets, key)
		}
	}
}

func claudeBucketRetryAfter(available, capacity, cost float64) time.Duration {
	if capacity <= 0 {
		return time.Second
	}
	deficit := cost - available
	if deficit <= 0 {
		return time.Second
	}
	seconds := deficit * 60.0 / capacity
	if seconds < 1 {
		seconds = 1
	}
	return time.Duration(math.Ceil(seconds)) * time.Second
}

func claudeGuardEnforcing(cfg internalconfig.ClaudeGuardConfig) bool {
	return strings.EqualFold(strings.TrimSpace(cfg.Mode), internalconfig.ClaudeGuardModeEnforce)
}

// acquire evaluates every configured layer without mutating state; enforce mode
// rejects on the first denial, while observe mode still records usage so the
// warning reflects real traffic. The returned denial is non-nil for observe
// violations (the returned slot is still valid) and nil on a clean pass.
func (g *claudeGuard) acquire(cfg internalconfig.ClaudeGuardConfig, orgKey, keyKey string, tokens int) (*claudeGuardSlot, *claudeGuardDenial) {
	if g == nil {
		return nil, nil
	}
	if tokens < 1 {
		tokens = 1
	}
	now := g.now()
	if now.IsZero() {
		now = time.Now()
	}
	enforce := claudeGuardEnforcing(cfg)
	g.mu.Lock()
	defer g.mu.Unlock()

	mode := internalconfig.ClaudeGuardModeObserve
	if enforce {
		mode = internalconfig.ClaudeGuardModeEnforce
	}
	if g.lastMode != "" && g.lastMode != mode {
		clear(g.buckets)
	}
	g.lastMode = mode
	if g.lastPrune.IsZero() || now.Sub(g.lastPrune) >= time.Minute {
		g.pruneFullBucketsLocked(now)
		g.lastPrune = now
	}

	var denial *claudeGuardDenial
	consider := func(candidate *claudeGuardDenial) {
		if candidate != nil && denial == nil {
			denial = candidate
		}
	}

	type bucketCheck struct {
		key      string
		capacity float64
		cost     float64
		layer    string
		kind     string
	}
	var bucketChecks []bucketCheck

	orgLimit := cfg.Organization
	keyLimit := cfg.APIKey
	if orgLimit.MaxConcurrency > 0 {
		current := g.inflight[orgKey]
		if current >= orgLimit.MaxConcurrency {
			consider(&claudeGuardDenial{layer: "organization", kind: claudeGuardKindConcurrency, limit: orgLimit.MaxConcurrency, current: current, retryAfter: time.Second})
		}
	}
	if keyKey != "" && keyLimit.MaxConcurrency > 0 {
		current := g.inflight[keyKey]
		if current >= keyLimit.MaxConcurrency {
			consider(&claudeGuardDenial{layer: "api-key", kind: claudeGuardKindConcurrency, limit: keyLimit.MaxConcurrency, current: current, retryAfter: time.Second})
		}
	}
	if orgLimit.MaxRequestsPerMinute > 0 {
		bucketChecks = append(bucketChecks, bucketCheck{key: "org:rpm:" + orgKey, capacity: float64(orgLimit.MaxRequestsPerMinute), cost: 1, layer: "organization", kind: claudeGuardKindRPM})
	}
	if orgLimit.MaxTokensPerMinute > 0 {
		bucketChecks = append(bucketChecks, bucketCheck{key: "org:tpm:" + orgKey, capacity: float64(orgLimit.MaxTokensPerMinute), cost: float64(tokens), layer: "organization", kind: claudeGuardKindTPM})
	}
	if keyKey != "" && keyLimit.MaxRequestsPerMinute > 0 {
		bucketChecks = append(bucketChecks, bucketCheck{key: "key:rpm:" + keyKey, capacity: float64(keyLimit.MaxRequestsPerMinute), cost: 1, layer: "api-key", kind: claudeGuardKindRPM})
	}
	if keyKey != "" && keyLimit.MaxTokensPerMinute > 0 {
		bucketChecks = append(bucketChecks, bucketCheck{key: "key:tpm:" + keyKey, capacity: float64(keyLimit.MaxTokensPerMinute), cost: float64(tokens), layer: "api-key", kind: claudeGuardKindTPM})
	}
	for _, check := range bucketChecks {
		available := claudeBucketTokensAt(g.buckets[check.key], check.capacity, now)
		if check.kind == claudeGuardKindTPM && check.cost > check.capacity {
			consider(&claudeGuardDenial{
				layer:         check.layer,
				kind:          check.kind,
				limit:         int(check.capacity),
				current:       int(math.Floor(available)),
				requestTokens: tokens,
				permanent:     true,
			})
			continue
		}
		if available < check.cost {
			limit := int(check.capacity)
			consider(&claudeGuardDenial{
				layer:      check.layer,
				kind:       check.kind,
				limit:      limit,
				current:    int(math.Floor(available)),
				retryAfter: claudeBucketRetryAfter(available, check.capacity, check.cost),
			})
		}
	}
	if denial != nil && enforce {
		return nil, denial
	}

	slot := &claudeGuardSlot{guard: g, orgKey: orgKey, keyKey: keyKey}
	if orgLimit.MaxConcurrency > 0 {
		g.inflight[orgKey]++
		slot.orgHeld = true
	}
	if keyKey != "" && keyLimit.MaxConcurrency > 0 {
		g.inflight[keyKey]++
		slot.keyHeld = true
	}
	for _, check := range bucketChecks {
		g.commitBucketLocked(check.key, check.capacity, check.cost, now)
	}
	return slot, denial
}

func claudeGuardApplies(provider string, auth *Auth) bool {
	if auth == nil {
		return false
	}
	if canonicalSchedulingProvider(provider) != "claude" && !strings.EqualFold(strings.TrimSpace(auth.Provider), "claude") {
		return false
	}
	if auth.AuthSourceKind() == AuthSourceConfig || isClaudeSetupTokenMarker(auth) {
		return false
	}
	return auth.AuthKind() == AuthKindOAuth
}

func isClaudeSetupTokenKind(kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "setup_token", "setup-token":
		return true
	default:
		return false
	}
}

// isClaudeSetupTokenMarker reports whether auth explicitly marks itself as a
// setup-token credential (via auth_kind, boolean flags, or inference-only
// scopes without user:profile/user:office) so setup-token registrations stay
// excluded even when OAuth-shaped token metadata is also present.
func isClaudeSetupTokenMarker(auth *Auth) bool {
	if auth == nil {
		return false
	}
	baseauth.MetadataMu.RLock()
	defer baseauth.MetadataMu.RUnlock()
	if isClaudeSetupTokenKind(authAttributeLocked(auth, AttributeAuthKind)) ||
		isClaudeSetupTokenKind(authMetadataStringLocked(auth, AttributeAuthKind)) {
		return true
	}
	if authMetadataBoolLocked(auth, "is_setup_token") ||
		authMetadataBoolLocked(auth, "setup_token") ||
		strings.EqualFold(authAttributeLocked(auth, "is_setup_token"), "true") ||
		strings.EqualFold(authAttributeLocked(auth, "setup_token"), "true") {
		return true
	}
	return isClaudeSetupTokenScopeLocked(auth)
}

func authScopeStringLocked(auth *Auth, key string) string {
	if s := authMetadataStringLocked(auth, key); s != "" {
		return s
	}
	if auth != nil && auth.Metadata != nil {
		switch raw := auth.Metadata[key].(type) {
		case []string:
			return strings.Join(raw, " ")
		case []any:
			parts := make([]string, 0, len(raw))
			for _, item := range raw {
				if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
					parts = append(parts, strings.TrimSpace(s))
				}
			}
			return strings.Join(parts, " ")
		}
	}
	return authAttributeLocked(auth, key)
}

func isClaudeSetupTokenScopeLocked(auth *Auth) bool {
	scopes := strings.ToLower(strings.TrimSpace(authScopeStringLocked(auth, "scopes")))
	if scopes == "" {
		scopes = strings.ToLower(strings.TrimSpace(authScopeStringLocked(auth, "scope")))
	}
	return scopes != "" && !strings.Contains(scopes, "user:profile") && !strings.Contains(scopes, "user:office")
}

func claudeGuardOrganizationKey(auth *Auth) string {
	if auth == nil {
		return ""
	}
	if org := authMetadataString(auth, "organization_uuid"); org != "" {
		return "org:" + org
	}
	if org := authAttribute(auth, "organization_uuid"); org != "" {
		return "org:" + org
	}
	return "auth:" + strings.TrimSpace(auth.ID)
}

func claudeGuardAPIKeyKey(ctx context.Context) string {
	key := strings.TrimSpace(downstreamAPIKeyFromContext(ctx))
	if key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(key))
	return "key:" + string(sum[:])
}

func claudeGuardRequestTokens(req cliproxyexecutor.Request, opts cliproxyexecutor.Options) int {
	if count, ok := estimatedInputTokensFromMetadata(opts.Metadata); ok && count > 0 {
		return count
	}
	payload := opts.OriginalRequest
	if len(payload) == 0 {
		payload = req.Payload
	}
	count := len(payload) / 4
	if count < 1 {
		count = 1
	}
	return count
}

func (m *Manager) claudeGuardSettings() internalconfig.ClaudeGuardConfig {
	cfg := m.runtimeConfigSnapshot()
	if cfg == nil {
		return internalconfig.ClaudeGuardConfig{}
	}
	return cfg.ClaudeGuard
}

// acquireClaudeGuardSlot reserves one Claude guard slot for the selected OAuth
// credential. It is a no-op outside Claude OAuth credentials (including
// directly configured API keys and setup tokens), in Home mode, when disabled,
// and for non-Claude providers. Enforce-mode denials return a busy guard error;
// observe-mode violations are logged and the request continues.
func (m *Manager) acquireClaudeGuardSlot(ctx context.Context, auth *Auth, provider string, opts cliproxyexecutor.Options, req cliproxyexecutor.Request) (*claudeGuardSlot, error) {
	if m == nil || auth == nil || m.HomeEnabled() || m.claudeGuard == nil {
		return nil, nil
	}
	if !claudeGuardApplies(provider, auth) {
		return nil, nil
	}
	cfg := m.claudeGuardSettings()
	if !cfg.Enabled {
		return nil, nil
	}
	orgKey := claudeGuardOrganizationKey(auth)
	keyKey := claudeGuardAPIKeyKey(ctx)
	tokens := claudeGuardRequestTokens(req, opts)
	slot, denial := m.claudeGuard.acquire(cfg, orgKey, keyKey, tokens)
	if denial == nil {
		return slot, nil
	}
	if claudeGuardEnforcing(cfg) {
		return nil, newClaudeGuardError(claudeGuardBusyCode, denial)
	}
	logEntryWithRequestID(ctx).
		WithField("claude_guard_mode", internalconfig.ClaudeGuardModeObserve).
		WithField("layer", denial.layer).
		WithField("limit_kind", denial.kind).
		WithField("limit", denial.limit).
		WithField("current", denial.current).
		WithField("estimated_tokens", tokens).
		WithField("requested_model", req.Model).
		Warn("claude guard threshold exceeded")
	return slot, nil
}

// waitClaudeGuardQueue pauses before another candidate pass when every Claude
// candidate was rejected by the guard. It returns false once the configured
// queue timeout is exhausted or no queue is configured.
func (m *Manager) waitClaudeGuardQueue(ctx context.Context, deadline *time.Time, lastErr error) (bool, error) {
	if !isClaudeGuardBusyError(lastErr) || isClaudeGuardPermanentError(lastErr) {
		return false, nil
	}
	cfg := m.claudeGuardSettings()
	timeout := time.Duration(cfg.QueueTimeoutSeconds) * time.Second
	if timeout <= 0 {
		return false, nil
	}
	now := time.Now()
	sleep := claudeGuardSleepContext
	if m.claudeGuard != nil {
		if m.claudeGuard.now != nil {
			now = m.claudeGuard.now()
		}
		if m.claudeGuard.sleep != nil {
			sleep = m.claudeGuard.sleep
		}
	}
	if deadline.IsZero() {
		*deadline = now.Add(timeout)
	}
	remaining := deadline.Sub(now)
	if remaining <= 0 {
		return false, nil
	}
	wait := claudeGuardQueuePoll
	if remaining < wait {
		wait = remaining
	}
	if err := sleep(ctx, wait); err != nil {
		return false, err
	}
	return true, nil
}

// releaseClaudeGuardSkipped clears only the candidates the guard rejected so
// the next selection pass can retry them without re-picking credentials that
// already failed upstream in this round.
func releaseClaudeGuardSkipped(tried, skipped map[string]struct{}) {
	for authID := range skipped {
		delete(tried, authID)
		delete(skipped, authID)
	}
}
