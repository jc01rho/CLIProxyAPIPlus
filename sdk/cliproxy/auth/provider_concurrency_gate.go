package auth

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// providerConcurrencyGate counts in-flight requests per configured provider
// entry so max-concurrency can refuse an extra request instead of queueing it.
type providerConcurrencyGate struct {
	mu       sync.Mutex
	inflight map[providerConcurrencyKey]int64
}

// providerConcurrencyKey identifies one API key of a provider entry. The entry
// is matched by name and base URL, not by position, so entries sharing a display
// name (or having none) keep separate slots and a config reload that reorders
// entries does not mix up in-flight counts. Each API key gets its own count; the
// key is stored only as a hash.
type providerConcurrencyKey struct {
	name       string
	baseURL    string
	apiKeyHash [sha256.Size]byte
}

func newProviderConcurrencyGate() *providerConcurrencyGate {
	return &providerConcurrencyGate{inflight: make(map[providerConcurrencyKey]int64)}
}

func (g *providerConcurrencyGate) tryAcquire(key providerConcurrencyKey, limit int) bool {
	if g == nil {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.inflight[key] >= int64(limit) {
		return false
	}
	g.inflight[key]++
	return true
}

func (g *providerConcurrencyGate) release(key providerConcurrencyKey) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.inflight[key]--
	if g.inflight[key] <= 0 {
		delete(g.inflight, key)
	}
}

func (g *providerConcurrencyGate) inFlight(key providerConcurrencyKey) int64 {
	if g == nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.inflight[key]
}

// providerSlot is one held max-concurrency slot. A nil slot holds nothing, so
// callers release it unconditionally.
type providerSlot struct {
	gate      *providerConcurrencyGate
	key       providerConcurrencyKey
	once      sync.Once
	handedOff bool
}

// release frees the slot once, unless a stream took it over.
func (s *providerSlot) release() {
	if s == nil || s.handedOff {
		return
	}
	s.free()
}

func (s *providerSlot) free() {
	s.once.Do(func() { s.gate.release(s.key) })
}

// holdUntilStreamEnd hands the slot to the returned stream, which frees it when
// the stream finishes or ctx is canceled; later release calls are no-ops.
func (s *providerSlot) holdUntilStreamEnd(ctx context.Context, result *cliproxyexecutor.StreamResult) *cliproxyexecutor.StreamResult {
	if s == nil {
		return result
	}
	s.handedOff = true
	return wrapStreamResultRelease(result, s.free, ctx)
}

// acquireProviderSlot takes a max-concurrency slot for the provider entry
// behind auth. It returns a nil slot when the provider has no cap, and a busy
// error without waiting when the provider is already at its cap.
func (m *Manager) acquireProviderSlot(ctx context.Context, auth *Auth) (*providerSlot, error) {
	key, name, limit := m.providerConcurrencyCap(auth)
	if limit <= 0 || m.providerConcurrencyGate == nil {
		return nil, nil
	}
	if !m.providerConcurrencyGate.tryAcquire(key, limit) {
		logEntryWithRequestID(ctx).Infof("provider %s reached max-concurrency %d, trying the next candidate", name, limit)
		return nil, &Error{
			Code:       providerConcurrencyExceededCode,
			Message:    fmt.Sprintf("provider %s reached max-concurrency %d", name, limit),
			Retryable:  true,
			HTTPStatus: http.StatusTooManyRequests,
		}
	}
	return &providerSlot{gate: m.providerConcurrencyGate, key: key}, nil
}

// providerConcurrencyCap returns the gate key, display name and max-concurrency
// of the config-backed openai-compatibility provider behind auth; a limit of 0
// means no cap. Home mode never caps here because Home owns credential
// concurrency.
func (m *Manager) providerConcurrencyCap(auth *Auth) (providerConcurrencyKey, string, int) {
	if m == nil || auth == nil || m.HomeEnabled() || !isConfiguredOpenAICompatAuth(auth) {
		return providerConcurrencyKey{}, "", 0
	}
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	entry := resolveOpenAICompatConfigForAuth(cfg, auth, strings.TrimSpace(auth.Attributes["provider_key"]), strings.TrimSpace(auth.Attributes["compat_name"]))
	if entry == nil || entry.MaxConcurrency <= 0 {
		return providerConcurrencyKey{}, "", 0
	}
	key := providerConcurrencyKeyFor(entry)
	key.apiKeyHash = sha256.Sum256([]byte(strings.TrimSpace(auth.Attributes["api_key"])))
	return key, providerConcurrencyName(entry), entry.MaxConcurrency
}

// providerConcurrencyKeyFor folds case only where URLs are case-insensitive
// (scheme and host), so paths that differ in case stay separate providers.
func providerConcurrencyKeyFor(entry *internalconfig.OpenAICompatibility) providerConcurrencyKey {
	baseURL := strings.TrimRight(strings.TrimSpace(entry.BaseURL), "/")
	if parsed, errParse := url.Parse(baseURL); errParse == nil && parsed.Host != "" {
		parsed.Scheme = strings.ToLower(parsed.Scheme)
		parsed.Host = strings.ToLower(parsed.Host)
		baseURL = parsed.String()
	}
	return providerConcurrencyKey{name: strings.ToLower(strings.TrimSpace(entry.Name)), baseURL: baseURL}
}

func providerConcurrencyName(entry *internalconfig.OpenAICompatibility) string {
	if name := strings.TrimSpace(entry.Name); name != "" {
		return name
	}
	return "openai-compatibility"
}

const providerConcurrencyExceededCode = "provider_concurrency_exceeded"

func isProviderConcurrencyBusyError(err error) bool {
	var authErr *Error
	return errors.As(err, &authErr) && authErr != nil && authErr.Code == providerConcurrencyExceededCode
}
