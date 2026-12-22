package claude

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	tls "github.com/refraction-networking/utls"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

type blockingUtlsDialer struct {
	started chan struct{}
	release chan struct{}
	once    *sync.Once
}

func (d blockingUtlsDialer) Dial(network, addr string) (net.Conn, error) {
	d.once.Do(func() { close(d.started) })
	<-d.release
	return nil, errors.New("released blocking dial")
}

func (d blockingUtlsDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	d.once.Do(func() { close(d.started) })
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-d.release:
		return nil, errors.New("released blocking dial")
	}
}

func TestUtlsRoundTripperCancelsConnectionSetupWhenRequestContextEnds(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	release := make(chan struct{})
	rt := newUtlsRoundTripper(nil)
	rt.dialer = blockingUtlsDialer{started: started, release: release, once: &sync.Once{}}
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	req, errReq := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.anthropic.com/v1/messages", nil)
	if errReq != nil {
		t.Fatalf("NewRequestWithContext returned error: %v", errReq)
	}

	done := make(chan error, 1)
	go func() {
		_, errRoundTrip := rt.RoundTrip(req)
		done <- errRoundTrip
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("utls dial did not start")
	}
	select {
	case errRoundTrip := <-done:
		if errRoundTrip == nil || !errors.Is(errRoundTrip, context.DeadlineExceeded) && !strings.Contains(errRoundTrip.Error(), context.DeadlineExceeded.Error()) {
			t.Fatalf("RoundTrip error = %v, want context deadline exceeded", errRoundTrip)
		}
	case <-time.After(time.Second):
		t.Fatal("RoundTrip did not return after request context deadline")
	}
}

func TestClaudeLegacyTLSResumptionIsWireSafe(t *testing.T) {
	t.Parallel()

	// RFC 8446 4.2.11 requires pre_shared_key to be the final extension.
	spec := claudeOAuthTLSClientHelloSpec()
	last := spec.Extensions[len(spec.Extensions)-1]
	if _, ok := last.(*tls.UtlsPreSharedKeyExtension); !ok {
		t.Fatalf("last OAuth extension = %T, want *tls.UtlsPreSharedKeyExtension", last)
	}

	// Without OmitEmptyPsk uTLS refuses to marshal an empty PSK, and without
	// PreferSkipResumptionOnNilExtension a HelloCustom resumption attempt panics.
	cfg := newClaudeOAuthTLSConfig("api.anthropic.com", tls.NewLRUClientSessionCache(claudeOAuthSessionCacheCapacity))
	if cfg.ServerName != "api.anthropic.com" {
		t.Fatalf("ServerName = %q, want api.anthropic.com", cfg.ServerName)
	}
	if cfg.ClientSessionCache == nil {
		t.Fatal("ClientSessionCache = nil, want a session cache so resumption is possible")
	}
	if !cfg.OmitEmptyPsk {
		t.Fatal("OmitEmptyPsk = false, want true so an unresumed ClientHello stays byte-identical")
	}
	if !cfg.PreferSkipResumptionOnNilExtension {
		t.Fatal("PreferSkipResumptionOnNilExtension = false, want true to avoid a HelloCustom resumption panic")
	}

	// ClaudeAuth is rebuilt for every refresh and every executor profile check, so
	// the cache must be keyed on the proxy rather than owned by the transport;
	// otherwise every dial starts with an empty cache and never resumes.
	first := newUtlsRoundTripper(&sdkconfig.SDKConfig{ProxyURL: "http://127.0.0.1:9"})
	second := newUtlsRoundTripper(&sdkconfig.SDKConfig{ProxyURL: "http://127.0.0.1:9"})
	if first.sessionCache == nil || second.sessionCache == nil {
		t.Fatal("round tripper session cache = nil, want a shared per-proxy cache")
	}
	if first.sessionCache != second.sessionCache {
		t.Fatal("same-proxy transports have different session caches, so resumption can never hit")
	}

	// Resumption must not cross proxy boundaries.
	other := newUtlsRoundTripper(&sdkconfig.SDKConfig{ProxyURL: "http://127.0.0.1:10"})
	if first.sessionCache == other.sessionCache {
		t.Fatal("different proxies share a session cache, want per-proxy isolation")
	}

	// The OAuth entry point now uses the standard transport; retain the
	// legacy uTLS invariant for the independent transport implementation.
	if _, ok := NewClaudeAuthWithProxyURL(nil, "http://127.0.0.1:11").httpClient.Transport.(*http.Transport); !ok {
		t.Fatal("ClaudeAuth did not use the standard transport")
	}
}
