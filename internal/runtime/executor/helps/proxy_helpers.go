package helps

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/httptransport"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
	"golang.org/x/net/http2"
)

// httpClientCache caches HTTP clients by proxy URL to enable connection reuse
var (
	httpClientCache      = make(map[string]*http.Client)
	httpClientCacheMutex sync.RWMutex
	kiroProxyChainMu     sync.Mutex
	kiroProxyCooling     = make(map[string]time.Time)
	kiroProxyTransports  = NewTransportCache[string](DefaultTransportCacheCapacity)
)

const (
	defaultTLSHandshakeTimeout  = 30 * time.Second
	defaultStreamingIdleTimeout = 5 * time.Minute
)

// NewProxyAwareHTTPClient creates an HTTP client with proper proxy configuration priority:
// 1. Use the execution-scoped request proxy if configured (highest priority)
// 2. Use auth.ProxyURL if configured
// 3. Use cfg.ProxyURL if auth proxy is not configured
// 4. Use RoundTripper from context if none are configured
//
// This function caches HTTP clients by proxy URL to enable TCP/TLS connection reuse.
//
// Parameters:
//   - ctx: The context containing optional RoundTripper
//   - cfg: The application configuration
//   - auth: The authentication information
//   - timeout: The client timeout (0 means no timeout)
//
// Returns:
//   - *http.Client: An HTTP client with configured proxy or transport
func NewProxyAwareHTTPClient(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, timeout time.Duration) (clientOut *http.Client) {
	defer func() { clientOut = httptransport.Decorate(ctx, clientOut) }()
	// Priority: request override, then auth.ProxyURL, then cfg.ProxyURL.
	proxyURL := effectiveProxyURL(ctx, cfg, auth)

	// If we have a proxy URL configured, try cache first to reuse TCP/TLS connections.
	if proxyURL != "" {
		httpClientCacheMutex.RLock()
		if cachedClient, ok := httpClientCache[proxyURL]; ok {
			httpClientCacheMutex.RUnlock()
			if timeout > 0 {
				return &http.Client{Transport: cachedClient.Transport, Timeout: timeout}
			}
			return cachedClient
		}
		httpClientCacheMutex.RUnlock()
	}

	// Create new client
	httpClient := &http.Client{}
	if bounded := newBoundedTransport(cfg); bounded != nil {
		httpClient.Transport = bounded
	}
	if timeout > 0 {
		httpClient.Timeout = timeout
	}

	// Priority 1 & 2: Explicit proxy URL takes precedence over context RoundTripper.
	if proxyURL != "" {
		if transport := pooledProxyTransport(proxyURL, cfg, auth); transport != nil {
			httpClient.Transport = wrapPooledTransportForStreaming(transport, proxyURL)
			return httpClient
		}
		// If proxy setup failed, log and fall through to context RoundTripper
		log.Debugf("failed to setup proxy from URL: %s, falling back to context transport", proxyutil.Redact(proxyURL))
	}

	// Priority 3: Use RoundTripper from context (typically from RoundTripperFor)
	if ctx != nil {
		if rt, ok := ctx.Value("cliproxy.roundtripper").(http.RoundTripper); ok && rt != nil {
			httpClient.Transport = withStreamingIdleTimeout(rt)
			return httpClient
		}
	}

	// Priority 4: A credential may opt into pooling without an explicit proxy-url.
	// With an empty proxy-url the pooled transport keeps the inherited
	// environment-proxy behavior while isolating the credential's pool.
	if transport := pooledProxyTransport("", cfg, auth); transport != nil {
		httpClient.Transport = transport
	}

	return httpClient
}

// NewKiroProxyChainHTTPClient builds a Kiro-only ordered proxy chain. A
// transport failure cools that proxy for 60 seconds and the next ready proxy
// is attempted. Ported from kiro-lb src/upstream/http.rs (1581af9).
func NewKiroProxyChainHTTPClient(cfg *config.Config, timeout time.Duration, proxyURLs []string) *http.Client {
	headerTimeout := responseHeaderTimeout(cfg)
	transports := make([]kiroProxyTransport, 0, len(proxyURLs))
	seen := make(map[string]struct{}, len(proxyURLs))
	for _, raw := range proxyURLs {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return &http.Client{Transport: kiroProxyConfigError{fmt.Errorf("kiro proxy-urls: empty entry; use direct for an explicit direct connection")}, Timeout: timeout}
		}
		if _, ok := seen[raw]; ok {
			continue
		}
		seen[raw] = struct{}{}
		// The cached transport carries the header timeout, so a changed
		// setting must miss the cache and build a fresh transport.
		transport, err := kiroProxyTransports.Get(raw+"\x00"+headerTimeout.String(), func() (*http.Transport, error) {
			transport, _, err := proxyutil.BuildHTTPTransport(raw)
			if err != nil {
				return nil, fmt.Errorf("kiro proxy-urls (%s): %w", proxyutil.Redact(raw), err)
			}
			tuneHTTPTransport(transport, cfg)
			if err := configureKiroProxyHTTP2(transport); err != nil {
				return nil, err
			}
			return transport, nil
		})
		if err != nil {
			return &http.Client{Transport: kiroProxyConfigError{err}, Timeout: timeout}
		}
		transports = append(transports, kiroProxyTransport{key: raw, transport: withStreamingIdleTimeout(transport)})
	}
	return &http.Client{Transport: kiroProxyChainRoundTripper{transports: transports}, Timeout: timeout}
}

type kiroProxyConfigError struct{ err error }

func (rt kiroProxyConfigError) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		if err := req.Body.Close(); err != nil {
			return nil, errors.Join(rt.err, err)
		}
	}
	return nil, rt.err
}

type kiroProxyTransport struct {
	key       string
	transport http.RoundTripper
}

type kiroProxyChainRoundTripper struct{ transports []kiroProxyTransport }

func (rt kiroProxyChainRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	ordered := make([]kiroProxyTransport, 0, len(rt.transports))
	var cooling []kiroProxyTransport
	now := time.Now()
	kiroProxyChainMu.Lock()
	for _, candidate := range rt.transports {
		if until, ok := kiroProxyCooling[candidate.key]; ok && until.After(now) {
			cooling = append(cooling, candidate)
		} else {
			delete(kiroProxyCooling, candidate.key)
			ordered = append(ordered, candidate)
		}
	}
	ordered = append(ordered, cooling...)
	kiroProxyChainMu.Unlock()
	var lastErr error
	for i, candidate := range ordered {
		attempt := req.Clone(req.Context())
		if i > 0 && req.Body != nil && req.Body != http.NoBody {
			if req.GetBody == nil {
				return nil, fmt.Errorf("kiro: cannot replay request through next proxy: %w", lastErr)
			}
			body, err := req.GetBody()
			if err != nil {
				return nil, fmt.Errorf("kiro: replay proxy request body: %w", err)
			}
			attempt.Body = body
		}
		resp, err := candidate.transport.RoundTrip(attempt)
		if err == nil {
			kiroProxyChainMu.Lock()
			delete(kiroProxyCooling, candidate.key)
			kiroProxyChainMu.Unlock()
			return resp, nil
		}
		lastErr = err
		if req.Context().Err() != nil {
			return nil, err
		}
		kiroProxyChainMu.Lock()
		kiroProxyCooling[candidate.key] = time.Now().Add(time.Minute)
		kiroProxyChainMu.Unlock()
	}
	if lastErr == nil {
		return nil, fmt.Errorf("kiro: no proxy in proxy chain is available")
	}
	return nil, lastErr
}

// NewStandardHTTPClient uses the standard transport without response or stream
// timeouts while honoring the same request, credential, and global proxy priority.
func NewStandardHTTPClient(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth) *http.Client {
	proxyURL := effectiveProxyURL(ctx, cfg, auth)
	if proxyURL != "" {
		transport, _, err := proxyutil.BuildHTTPTransport(proxyURL)
		if err != nil {
			log.Errorf("failed to configure proxy %q: %v", proxyutil.Redact(proxyURL), err)
		} else if transport != nil {
			return &http.Client{Transport: transport}
		}
	}
	if ctx != nil {
		if transport, ok := ctx.Value("cliproxy.roundtripper").(http.RoundTripper); ok && transport != nil {
			return &http.Client{Transport: transport}
		}
	}
	return &http.Client{Transport: http.DefaultTransport}
}

// proxyPoolKey identifies one cached pool. publisher isolates the runtime that
// published the config, kind separates transports with different TLS fingerprints,
// scope isolates credentials, proxy is the normalized proxy setting, and the
// remaining fields fold in every setting that changes the built transport.
type proxyPoolKey struct {
	publisher   uint64
	kind        proxyPoolKind
	scope       string
	proxy       string
	idle        time.Duration
	max         int
	invalidIdle string
}

// proxyPoolKind separates transports that cannot share a pool. The standard
// transport and the Claude Code uTLS transport differ in TLS fingerprint, HTTP
// version support, and header framing, so a transport built for one must never be
// handed to the other even when the proxy and pool settings match.
type proxyPoolKind uint8

const (
	proxyPoolKindStandard proxyPoolKind = iota
	proxyPoolKindClaudeCode
)

const (
	// proxyPoolDefaultIdleConnTimeout bounds how long an idle pooled connection
	// may survive before net/http closes it.
	//
	// Measured on 2026-10-29 against ollama.com through the local transparent
	// proxy, which is the upstream this pool was introduced for: a pooled
	// HTTP/2 connection was still reused after 120s, 180s, 300s and 600s of
	// idleness, and a bare HTTP/1.1 connection survived an idle 600s without a
	// close. 600s is therefore a lower bound on the upstream window, not a
	// limit. The 90s that used to bound this path was net/http's own
	// DefaultTransport IdleConnTimeout, a client-side timer rather than an
	// upstream cutoff. 300s stays well inside the observed window while still
	// recycling sockets, and it keeps the 31-300s request gaps that a 30s window
	// throws away.
	proxyPoolDefaultIdleConnTimeout = 300 * time.Second

	// proxyPoolDefaultMaxIdleConnsPerHost mirrors net/http's
	// DefaultMaxIdleConnsPerHost, so enabling the pool never retains more idle
	// sockets per upstream host than the standard library default.
	proxyPoolDefaultMaxIdleConnsPerHost = 2

	// proxyPoolKeepAlivePeriod is the TCP keepalive interval stamped on every
	// dialed upstream connection. Keepalive is what turns a silently dead peer
	// (NAT timeout, killed proxy, dropped mobile link) into an error in tens of
	// seconds instead of a request that blocks on TCP retransmits. It matches
	// net/http's DefaultTransport dialer and only probes idle sockets, so it
	// never truncates a long stream that is still flowing.
	proxyPoolKeepAlivePeriod = 30 * time.Second

	// proxyPoolCapacity bounds how many credential-scoped pools stay alive.
	//
	// The pool scales by eviction, not by sizing for the largest deployment:
	//   - 1 key: one entry, warm forever.
	//   - 100 keys: one entry each, nothing is evicted.
	//   - 100000 keys: the 512 most recently used credentials keep their pools
	//     and the rest fall back to the historical one-transport-per-request
	//     behavior, so memory stays at 512 transports and at most
	//     capacity*max idle sockets. Eviction only closes idle connections;
	//     in-flight requests keep their transport to completion.
	proxyPoolCapacity = 512
)

var proxyTransportCache = NewTransportCache[proxyPoolKey](proxyPoolCapacity)

// proxyPoolFence tracks the current snapshot generation of every runtime that
// publishes configs. Fencing is per publisher: a reload in one service must never
// retire the snapshots another service is still serving, because retiring a live
// snapshot silently turns that service's pooling into a fresh transport per request.
// One small entry per runtime is retained for the process lifetime.
var proxyPoolFence struct {
	sync.RWMutex
	nextPublisher  uint64
	nextGeneration uint64
	current        map[uint64]uint64
}

// RegisterProxyPoolPublisher reserves one publisher identity per runtime. Pass the
// result to AdvanceProxyPoolGeneration on every publication.
func RegisterProxyPoolPublisher() uint64 {
	proxyPoolFence.Lock()
	defer proxyPoolFence.Unlock()
	proxyPoolFence.nextPublisher++
	return proxyPoolFence.nextPublisher
}

// AdvanceProxyPoolGeneration publishes cfg as the current snapshot of publisher and
// retires only that publisher's older snapshots. cfg must be a private snapshot not
// yet visible to request handlers. Pass 0 when the caller owns no publisher (direct
// SDK embedding, helper probes, tests); those snapshots fence each other.
func AdvanceProxyPoolGeneration(publisher uint64, cfg *config.Config) {
	if cfg == nil {
		return
	}
	proxyPoolFence.Lock()
	proxyPoolFence.nextGeneration++
	generation := proxyPoolFence.nextGeneration
	if proxyPoolFence.current == nil {
		proxyPoolFence.current = make(map[uint64]uint64)
	}
	proxyPoolFence.current[publisher] = generation
	cfg.ProxyPoolPublisher = publisher
	cfg.ProxyPoolGeneration = generation
	// Retire this publisher's pools only, while the fence excludes its snapshots: a
	// purged-then-refilled cache would resurrect transports built from retired
	// settings. Purging the whole cache would close the idle connections of every
	// other runtime on each reload of this one. Detach under the fence lock and
	// close idle sockets after unlocking so socket teardown never blocks RLockers.
	toClose := proxyTransportCache.detachMatching(func(key proxyPoolKey) bool { return key.publisher == publisher })
	proxyPoolFence.Unlock()
	for _, t := range toClose {
		t.CloseIdleConnections()
	}
}

// RetireProxyPoolPublisher closes all pooled transports owned by publisher and
// removes its fence state when the owning service shuts down. Any snapshot carrying
// a non-zero generation for this publisher will see current[publisher]==0 and remain
// fenced out of the shared cache.
func RetireProxyPoolPublisher(publisher uint64) {
	if publisher == 0 {
		return
	}
	proxyPoolFence.Lock()
	delete(proxyPoolFence.current, publisher)
	toClose := proxyTransportCache.detachMatching(func(key proxyPoolKey) bool { return key.publisher == publisher })
	proxyPoolFence.Unlock()
	for _, t := range toClose {
		t.CloseIdleConnections()
	}
}

// ResetProxyTransports closes idle connections in cached explicit proxy transports.
func ResetProxyTransports() { proxyTransportCache.Purge() }

func pooledProxyTransport(proxyURL string, cfg *config.Config, auth *cliproxyauth.Auth) *http.Transport {
	tr, pooled := pooledTransport(proxyPoolKindStandard, proxyURL, cfg, auth, func() (*http.Transport, error) {
		return buildPooledBaseTransport(proxyURL)
	})
	if pooled {
		return tr
	}
	// Off unless this credential carries a connection-pool block. There is
	// deliberately no global switch: pooling one api key must never change the
	// transport lifecycle of another provider or OAuth identity. Without the
	// block every request keeps the historical behavior of a fresh transport.
	return buildProxyTransport(proxyURL, cfg)
}

// pooledTransport resolves one credential's pool for a transport kind. pooled is
// false when the credential did not opt in or its proxy setting cannot be pooled, so
// the caller keeps its historical transport.
func pooledTransport(kind proxyPoolKind, proxyURL string, cfg *config.Config, auth *cliproxyauth.Auth, build func() (*http.Transport, error)) (*http.Transport, bool) {
	settings, enabled := resolveProxyPoolSettings(auth)
	if !enabled {
		return nil, false
	}
	setting, errParse := proxyutil.Parse(proxyURL)
	if errParse != nil {
		return nil, false
	}
	// When pooling against an empty proxy-url (net/http's inherited environment
	// proxy), cloning http.DefaultTransport requires it to be a *http.Transport.
	// If an SDK embedder installed a non-*http.Transport (e.g. mTLS, tracing, custom
	// routing), decline pooling so the request keeps using the installed default
	// instead of being replaced by an empty transport.
	if kind == proxyPoolKindStandard && strings.TrimSpace(proxyURL) == "" {
		if base, ok := http.DefaultTransport.(*http.Transport); !ok || base == nil {
			return nil, false
		}
	}
	idle := proxyPoolDefaultIdleConnTimeout
	invalidIdle := ""
	if raw := strings.TrimSpace(settings.IdleConnTimeout); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil {
			if d <= 0 {
				return unpooledTransport(build), true
			}
			idle = d
		} else {
			invalidIdle = raw
		}
	}
	max := proxyPoolDefaultMaxIdleConnsPerHost
	if settings.MaxIdleConnsPerHost != nil {
		if *settings.MaxIdleConnsPerHost <= 0 {
			return unpooledTransport(build), true
		}
		max = *settings.MaxIdleConnsPerHost
	}
	var publisher uint64
	if cfg != nil {
		publisher = cfg.ProxyPoolPublisher
	}
	cacheProxy, poolLabel := proxyPoolCacheTarget(setting)
	key := proxyPoolKey{
		publisher:   publisher,
		kind:        kind,
		scope:       proxyPoolScope(auth),
		proxy:       cacheProxy,
		idle:        idle,
		max:         max,
		invalidIdle: invalidIdle,
	}
	// Only a snapshot that carries a retired generation is fenced. Generation 0 means
	// the config was never published through the SDK generation fence (direct api
	// callers, helper probes, tests), so it cannot be stale and must still pool;
	// treating it as stale would silently disable pooling for every non-SDK caller
	// that builds its own config.Config. The read lock is held across the cache lookup
	// so a concurrent publication cannot purge the cache and watch this snapshot refill
	// it with a transport built from retired settings.
	if cfg != nil && cfg.ProxyPoolGeneration != 0 {
		proxyPoolFence.RLock()
		defer proxyPoolFence.RUnlock()
		if cfg.ProxyPoolGeneration != proxyPoolFence.current[cfg.ProxyPoolPublisher] {
			return unpooledTransport(build), true
		}
	}
	tr, err := proxyTransportCache.Get(key, func() (*http.Transport, error) {
		tr, errBuild := build()
		if errBuild != nil {
			return nil, errBuild
		}
		if tr == nil {
			return nil, fmt.Errorf("build returned no transport")
		}
		if invalidIdle != "" {
			log.Warnf("proxy connection pool: invalid idle-conn-timeout %q, using %s", invalidIdle, proxyPoolDefaultIdleConnTimeout)
		}
		tr.IdleConnTimeout = idle
		tr.MaxIdleConnsPerHost = max
		// A cloned default transport keeps MaxIdleConns=100, which across 512
		// credential pools would allow 51200 idle sockets. Bound the whole pool
		// of one credential instead: at most max idle sockets in total.
		tr.MaxIdleConns = max
		if dial := tr.DialContext; dial != nil {
			tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				conn, errDial := dial(ctx, network, addr)
				if errDial != nil {
					return nil, errDial
				}
				return stampProxyKeepAlive(conn), nil
			}
		}
		log.Debugf("proxy connection pool: created transport kind=%d %s scope=%s idle=%s max=%d", kind, poolLabel, proxyPoolSecretScope("scope:", key.scope), idle, max)
		return tr, nil
	})
	if err != nil {
		log.Errorf("proxy connection pool: %v", err)
		return nil, true
	}
	return tr, true
}

// resolveProxyPoolSettings resolves the pooling settings carried by one api-key
// credential. Writing the connection-pool block is the opt-in, so an omitted
// `enabled` means enabled and only an explicit `enabled: false` turns pooling off
// (a key opting out of its group). Omitted fields fall back to the pool defaults.
func resolveProxyPoolSettings(auth *cliproxyauth.Auth) (config.ProxyConnectionPoolConfig, bool) {
	override := proxyPoolOverride(auth)
	if override == nil {
		return config.ProxyConnectionPoolConfig{}, false
	}
	if override.Enabled != nil && !*override.Enabled {
		return config.ProxyConnectionPoolConfig{}, false
	}
	return config.ProxyConnectionPoolConfig{
		Enabled:             override.Enabled,
		IdleConnTimeout:     strings.TrimSpace(override.IdleConnTimeout),
		MaxIdleConnsPerHost: override.MaxIdleConnsPerHost,
	}, true
}

func proxyPoolOverride(auth *cliproxyauth.Auth) *cliproxyauth.ProxyConnectionPoolOverride {
	if auth == nil {
		return nil
	}
	return auth.ProxyConnectionPool
}

// proxyPoolCacheTarget returns the cache key and redacted log label for a parsed
// proxy setting. Authenticated proxies fold a short SHA-256 digest of user:pass
// into the cache key instead of raw credentials: each proxy identity (including
// sticky-session residential proxy usernames) keeps its own pool, rotating proxy
// credentials immediately switches pools, and plaintext secrets never sit in the
// cache key or logs.
func proxyPoolCacheTarget(setting proxyutil.Setting) (cacheProxy, poolLabel string) {
	switch setting.Mode {
	case proxyutil.ModeDirect:
		// "direct" and "none" are the same setting and must not consume two slots.
		return "direct", "direct"
	case proxyutil.ModeInherit:
		return "inherit", "inherit"
	default:
		redacted := proxyutil.Redact(setting.Raw)
		if setting.URL != nil && setting.URL.User != nil {
			return redacted + "#" + proxyPoolSecretScope("proxyauth:", setting.URL.User.String()), redacted
		}
		return setting.Raw, redacted
	}
}

// proxyPoolAnonymousScope is the pool scope for requests that carry no credential.
const proxyPoolAnonymousScope = "anonymous"

// proxyPoolScope identifies the credential that owns a pool.
//
// Pooling must never mix accounts on one TCP/TLS connection: a shared connection
// correlates distinct identities upstream, and a rotated key would keep reusing a
// socket that was opened with the old one. Every credential therefore gets its own
// pool, mirroring the Antigravity executor's credential-scoped pools. The scope is
// only ever compared, never logged, so it cannot leak credential material.
func proxyPoolScope(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return proxyPoolAnonymousScope
	}
	var identity string
	if id := strings.TrimSpace(auth.ID); id != "" {
		identity = "id:" + id
	} else if auth.Attributes != nil {
		if path := strings.TrimSpace(auth.Attributes[cliproxyauth.AttributePath]); path != "" {
			identity = "path:" + path
		} else if source := strings.TrimSpace(auth.Attributes[cliproxyauth.AttributeSource]); source != "" {
			identity = "source:" + source
		}
	}
	// Auth.Label is deliberately not used: it is an optional human readable label
	// with no uniqueness guarantee, so two identities sharing a label would share a
	// pool. Fold in digested credential material even when an ID/path/source is
	// present so rotating an API key or token in-place under a stable Auth.ID
	// switches pools instead of reusing a socket opened with the old secret.
	secret := proxyPoolCredentialSecretScope(auth)
	if identity != "" && secret != "" {
		return identity + "#" + secret
	}
	if identity != "" {
		return identity
	}
	if secret != "" {
		return secret
	}
	return proxyPoolAnonymousScope
}

var (
	proxyPoolRefreshTokenKeys   = []string{"refresh_token", "refreshToken"}
	proxyPoolAccessTokenKeys    = []string{"access_token", "accessToken"}
	proxyPoolNestedTokenMapKeys = []string{"token", "Token", "siwc"}
)

// AuthMetadataRefreshToken returns the first non-empty refresh token found in
// top-level snake_case/camelCase keys or supported nested token maps.
func AuthMetadataRefreshToken(metadata map[string]any) string {
	return authMetadataTokenSecret(metadata, proxyPoolRefreshTokenKeys...)
}

// AuthMetadataAccessToken returns the first non-empty access token found in
// top-level snake_case/camelCase keys or supported nested token maps.
func AuthMetadataAccessToken(metadata map[string]any) string {
	return authMetadataTokenSecret(metadata, proxyPoolAccessTokenKeys...)
}

func proxyPoolCredentialSecretScope(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	if refresh := AuthMetadataRefreshToken(auth.Metadata); refresh != "" {
		return proxyPoolSecretScope("refresh:", refresh)
	}
	if access := AuthMetadataAccessToken(auth.Metadata); access != "" {
		return proxyPoolSecretScope("token:", access)
	}
	if auth.Attributes != nil {
		if apiKey := strings.TrimSpace(auth.Attributes[cliproxyauth.AttributeAPIKey]); apiKey != "" {
			return proxyPoolSecretScope("apikey:", apiKey)
		}
	}
	return ""
}

// proxyPoolSecretScope derives a scope from secret material. Only a short digest is
// retained, so a pool key cannot be turned back into the credential it came from.
func proxyPoolSecretScope(prefix, secret string) string {
	digest := sha256.Sum256([]byte(secret))
	return prefix + hex.EncodeToString(digest[:8])
}

func authMetadataTokenSecret(metadata map[string]any, keys ...string) string {
	if len(metadata) == 0 {
		return ""
	}
	if value := authMetadataFirstString(metadata, keys...); value != "" {
		return value
	}
	for _, nestedKey := range proxyPoolNestedTokenMapKeys {
		rawNested, ok := metadata[nestedKey]
		if !ok || rawNested == nil {
			continue
		}
		switch nested := rawNested.(type) {
		case map[string]any:
			if value := authMetadataFirstString(nested, keys...); value != "" {
				return value
			}
		case map[string]string:
			for _, key := range keys {
				if value := strings.TrimSpace(nested[key]); value != "" {
					return value
				}
			}
		}
	}
	return ""
}

func authMetadataFirstString(metadata map[string]any, keys ...string) string {
	for _, key := range keys {
		if value := authMetadataString(metadata, key); value != "" {
			return value
		}
	}
	return ""
}

func authMetadataString(metadata map[string]any, key string) string {
	if metadata == nil {
		return ""
	}
	value, ok := metadata[key]
	if !ok {
		return ""
	}
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed)
	case []byte:
		return strings.TrimSpace(string(typed))
	default:
		return ""
	}
}

// unpooledTransport constructs a one-off transport for an opted-in credential that
// must bypass the shared cache (zero/negative pool bounds or a fenced config
// generation). It uses the kind's own builder so an unpooled uTLS transport keeps
// its TLS fingerprint. DisableKeepAlives is always set: no cache owns this transport,
// so any connection left in its idle list would survive until an idle timer fires.
func unpooledTransport(build func() (*http.Transport, error)) *http.Transport {
	tr, errBuild := build()
	if errBuild != nil {
		log.Errorf("%v", errBuild)
		return nil
	}
	if tr != nil {
		tr.DisableKeepAlives = true
	}
	return tr
}

// buildPooledBaseTransport builds the transport a pool entry starts from. An empty
// proxy setting keeps net/http's inherited environment-proxy behavior and only takes
// ownership of the pool; explicit settings go through proxyutil as before.
func buildPooledBaseTransport(proxyURL string) (*http.Transport, error) {
	if strings.TrimSpace(proxyURL) == "" {
		if base, ok := http.DefaultTransport.(*http.Transport); ok && base != nil {
			return base.Clone(), nil
		}
		return nil, fmt.Errorf("http.DefaultTransport is not *http.Transport")
	}
	tr, _, errBuild := proxyutil.BuildHTTPTransport(proxyURL)
	if errBuild != nil {
		return nil, errBuild
	}
	return tr, nil
}

// stampProxyKeepAlive enables TCP keepalive on a freshly dialed upstream
// connection. Direct and HTTP-proxy transports inherit net/http's keepalive dialer,
// but the SOCKS5 path dials through proxy.Direct, which leaves keepalive at the OS
// default of hours; a peer that died silently would then pin a pooled connection for
// that long. Keepalive only probes idle sockets, so a live stream is never cut.
func stampProxyKeepAlive(conn net.Conn) net.Conn {
	tcp, ok := conn.(*net.TCPConn)
	if !ok {
		return conn
	}
	if err := tcp.SetKeepAlive(true); err != nil {
		return conn
	}
	if err := tcp.SetKeepAlivePeriod(proxyPoolKeepAlivePeriod); err != nil {
		return conn
	}
	return conn
}

var devinTransportCache = NewTransportCache[string](DefaultTransportCacheCapacity)

// NewDevinHTTPClient creates an HTTP client customized for Devin Connect-RPC upstream.
// Suppresses automatic Accept-Encoding: gzip while preserving connection reuse across requests.
func NewDevinHTTPClient(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, timeout time.Duration) (clientOut *http.Client) {
	defer func() { clientOut = httptransport.Decorate(ctx, clientOut) }()
	// A request proxy replaces both the injected round tripper and credential/global proxy.
	// Respect explicitly injected context RoundTripper only when no request override is set.
	if cliproxyexecutor.RequestProxyURL(ctx) == "" && ctx != nil {
		if rt, ok := ctx.Value("cliproxy.roundtripper").(http.RoundTripper); ok && rt != nil {
			if tr, ok := rt.(*http.Transport); ok {
				key := fmt.Sprintf("rt:%p", tr)
				cloned, err := devinTransportCache.Get(key, func() (*http.Transport, error) {
					c := tr.Clone()
					c.DisableCompression = true
					return c, nil
				})
				if err == nil && cloned != nil {
					return &http.Client{
						Transport: cloned,
						Timeout:   timeout,
					}
				}
			}
			return &http.Client{
				Transport: devinNoGzipRoundTripper{base: rt},
				Timeout:   timeout,
			}
		}
	}

	proxyURL := effectiveProxyURL(ctx, cfg, auth)

	// The cached transport carries the header timeout, so a changed setting
	// must miss the cache and build a fresh transport.
	tr, err := devinTransportCache.Get(proxyURL+"\x00"+responseHeaderTimeout(cfg).String(), func() (*http.Transport, error) {
		var base *http.Transport
		if proxyURL != "" {
			base = buildProxyTransport(proxyURL, cfg)
		}
		if base == nil {
			if dt, ok := http.DefaultTransport.(*http.Transport); ok {
				base = dt.Clone()
			} else {
				base = &http.Transport{}
			}
		}
		base.DisableCompression = true
		return base, nil
	})
	if err != nil || tr == nil {
		tr = &http.Transport{DisableCompression: true}
	}

	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
	}
}

type devinNoGzipRoundTripper struct {
	base http.RoundTripper
}

func (rt devinNoGzipRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Header.Get("Accept-Encoding") == "" {
		req.Header.Set("Accept-Encoding", "identity")
	}
	return rt.base.RoundTrip(req)
}

func effectiveProxyURL(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth) string {
	if proxyURL := cliproxyexecutor.RequestProxyURL(ctx); proxyURL != "" {
		return proxyURL
	}
	if auth != nil {
		if proxyURL := strings.TrimSpace(auth.ProxyURL); proxyURL != "" {
			return proxyURL
		}
	}
	if cfg != nil {
		return strings.TrimSpace(cfg.ProxyURL)
	}
	return ""
}

// buildProxyTransport creates an HTTP transport configured for the given proxy URL.
// It supports SOCKS5, HTTP, and HTTPS proxy protocols.
//
// Parameters:
//   - proxyURL: The proxy URL string (e.g., "socks5://user:pass@host:port", "http://host:port")
//
// Returns:
//   - *http.Transport: A configured transport, or nil if the proxy URL is invalid
func buildProxyTransport(proxyURL string, cfg *config.Config) *http.Transport {
	transport, _, errBuild := proxyutil.BuildHTTPTransport(proxyURL)
	if errBuild != nil {
		log.Errorf("%v", errBuild)
		return nil
	}
	tuneHTTPTransport(transport, cfg)
	return transport
}

func newBoundedTransport(cfg *config.Config) http.RoundTripper {
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok || transport == nil {
		return nil
	}
	clone := transport.Clone()
	tuneHTTPTransport(clone, cfg)
	return idleTimeoutRoundTripper{next: clone, idleTimeout: defaultStreamingIdleTimeout, processDefault: true}
}

// IsDefaultBoundedTransport reports whether rt is the process-default bounded
// transport NewProxyAwareHTTPClient installs when no proxy, context RoundTripper,
// or credential pool applies. Callers that substitute their own base transport in
// that case (upstream leaves Transport nil there) use this to recognize it.
func IsDefaultBoundedTransport(rt http.RoundTripper) bool {
	wrapped, ok := rt.(idleTimeoutRoundTripper)
	return ok && wrapped.processDefault
}

// responseHeaderTimeout resolves the upstream response-header wait for cfg,
// falling back to the default when cfg is nil.
func responseHeaderTimeout(cfg *config.Config) time.Duration {
	if cfg == nil {
		return config.DefaultResponseHeaderTimeout
	}
	return cfg.ResponseHeaderTimeout()
}

func tuneHTTPTransport(transport *http.Transport, cfg *config.Config) {
	if transport == nil {
		return
	}
	if transport.ResponseHeaderTimeout == 0 {
		transport.ResponseHeaderTimeout = responseHeaderTimeout(cfg)
	}
	if transport.TLSHandshakeTimeout == 0 {
		transport.TLSHandshakeTimeout = defaultTLSHandshakeTimeout
	}
}

func configureKiroProxyHTTP2(transport *http.Transport) error {
	transport.IdleConnTimeout = 30 * time.Minute
	transport.ForceAttemptHTTP2 = true
	h2Transport, err := http2.ConfigureTransports(transport)
	if err != nil {
		return fmt.Errorf("kiro: configure proxy HTTP/2: %w", err)
	}
	h2Transport.ReadIdleTimeout = 20 * time.Second
	h2Transport.PingTimeout = 10 * time.Second
	return nil
}

// wrapPooledTransportForStreaming layers the streaming idle-timeout guard on a
// pooled transport that dials through a proxy. A direct or inherited pool keeps
// the bare transport so callers can still type-assert the pooled *http.Transport.
func wrapPooledTransportForStreaming(transport *http.Transport, proxyURL string) http.RoundTripper {
	if setting, errParse := proxyutil.Parse(proxyURL); errParse != nil || setting.Mode != proxyutil.ModeProxy {
		return transport
	}
	return withStreamingIdleTimeout(transport)
}

func withStreamingIdleTimeout(rt http.RoundTripper) http.RoundTripper {
	if rt == nil {
		rt = http.DefaultTransport
	}
	return idleTimeoutRoundTripper{next: rt, idleTimeout: defaultStreamingIdleTimeout}
}

// UnwrapStreamingIdleTimeout strips the streaming-idle-timeout wrapper that
// NewProxyAwareHTTPClient layers on top of every transport. Callers that need
// to inspect the underlying *http.Transport (e.g. antigravity's HTTP/1.1
// fingerprint enforcement) must go through this helper instead of a raw type
// assertion, otherwise the wrapper hides the concrete type.
func UnwrapStreamingIdleTimeout(rt http.RoundTripper) http.RoundTripper {
	for {
		if u, ok := rt.(interface{ Unwrap() http.RoundTripper }); ok {
			inner := u.Unwrap()
			if inner == nil {
				return rt
			}
			rt = inner
			continue
		}
		return rt
	}
}

// RewrapStreamingIdleTimeout restores the streaming-idle-timeout guard that
// wrapped the transport in original, now that inner replaces it. Callers that
// must substitute a concrete transport on a proxy-aware client (e.g.
// antigravity's HTTP/1.1 fingerprint enforcement) use this so the guard
// NewProxyAwareHTTPClient installed is not silently dropped. When original
// carried no guard, inner is returned unchanged.
//
// processDefault is cleared: inner is the caller's own transport, so it must
// not be mistaken for the untouched process-default bounded transport.
func RewrapStreamingIdleTimeout(original, inner http.RoundTripper) http.RoundTripper {
	if inner == nil {
		return nil
	}
	if guard, ok := original.(idleTimeoutRoundTripper); ok {
		return idleTimeoutRoundTripper{next: inner, idleTimeout: guard.idleTimeout}
	}
	return inner
}

type idleTimeoutRoundTripper struct {
	next        http.RoundTripper
	idleTimeout time.Duration
	// processDefault marks the wrapper newBoundedTransport builds around the
	// cloned http.DefaultTransport (no proxy, no context RoundTripper).
	processDefault bool
}

func (rt idleTimeoutRoundTripper) Unwrap() http.RoundTripper {
	return rt.next
}

func (rt idleTimeoutRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := rt.next.RoundTrip(req)
	if err != nil || resp == nil || resp.Body == nil || rt.idleTimeout <= 0 {
		return resp, err
	}
	resp.Body = newIdleTimeoutBody(resp.Body, rt.idleTimeout)
	return resp, nil
}

type idleTimeoutBody struct {
	body    io.ReadCloser
	timeout time.Duration
	once    sync.Once
	err     error
}

func newIdleTimeoutBody(body io.ReadCloser, timeout time.Duration) io.ReadCloser {
	return &idleTimeoutBody{body: body, timeout: timeout}
}

func (b *idleTimeoutBody) Read(p []byte) (int, error) {
	if b == nil || b.body == nil {
		return 0, http.ErrBodyReadAfterClose
	}
	timer := time.AfterFunc(b.timeout, func() {
		_ = b.body.Close()
	})
	defer timer.Stop()
	return b.body.Read(p)
}

func (b *idleTimeoutBody) Close() error {
	if b == nil || b.body == nil {
		return nil
	}
	b.once.Do(func() {
		b.err = b.body.Close()
	})
	return b.err
}
