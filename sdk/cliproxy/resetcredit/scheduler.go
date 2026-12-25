// Package resetcredit spends Claude and Codex usage-limit reset credits shortly
// before they expire.
package resetcredit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	// tickInterval is how often the scheduler checks whether a status read is due.
	tickInterval = 30 * time.Second
	// requestTimeout bounds each account-management call so a hung connection
	// cannot silently stop the scheduler.
	requestTimeout = 25 * time.Second
	maxBodyBytes   = int64(1 << 20)

	providerClaude = "claude"
	providerCodex  = "codex"
)

// Manager is the subset of *coreauth.Manager the scheduler needs.
type Manager interface {
	List() []*coreauth.Auth
	HttpRequest(ctx context.Context, auth *coreauth.Auth, req *http.Request) (*http.Response, error)
	ResetQuota(ctx context.Context, authID string) (*coreauth.Auth, []string, error)
}

// claim remembers what was done with one credit of one credential.
type claim struct {
	// done marks a credit that was spent; it is never claimed again.
	done bool
	// requestID is reused while the outcome of a sent claim is unknown, so that
	// the retry cannot spend a second credit.
	requestID string
	// remaining is the uses left when the unresolved claim was sent.
	remaining int
	expiresAt time.Time
}

// Scheduler reads credit status on an interval and spends expiring credits.
// All state is owned by the single goroutine started by Start.
type Scheduler struct {
	manager Manager
	config  func() config.ResetCreditAutoUseConfig
	now     func() time.Time
	newID   func() string

	lastSweep time.Time
	claims    map[string]*claim
}

// NewScheduler builds a scheduler that follows the live config.
func NewScheduler(manager Manager, cfg func() config.ResetCreditAutoUseConfig) *Scheduler {
	return &Scheduler{
		manager: manager,
		config:  cfg,
		now:     time.Now,
		newID:   uuid.NewString,
		claims:  make(map[string]*claim),
	}
}

// Start runs the scheduler loop until ctx is cancelled.
func (s *Scheduler) Start(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(tickInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.tick(ctx)
			}
		}
	}()
}

// tick sweeps the credentials when a provider is enabled and a read is due.
func (s *Scheduler) tick(ctx context.Context) {
	cfg := s.config()
	if !cfg.Claude && !cfg.Codex {
		return
	}
	now := s.now()
	if !s.lastSweep.IsZero() && now.Sub(s.lastSweep) < cfg.PollInterval() {
		return
	}
	s.lastSweep = now
	s.sweep(ctx)
}

func (s *Scheduler) sweep(ctx context.Context) {
	now := s.now()
	for key, c := range s.claims {
		if !c.expiresAt.After(now) {
			delete(s.claims, key)
		}
	}
	auths := s.manager.List()
	sort.Slice(auths, func(i, j int) bool { return auths[i].ID < auths[j].ID })
	for _, auth := range auths {
		if ctx.Err() != nil {
			return
		}
		provider := eligibleProvider(auth)
		if provider == "" || !s.enabled(provider) {
			continue
		}
		var err error
		if provider == providerClaude {
			err = s.sweepClaude(ctx, auth)
		} else {
			err = s.sweepCodex(ctx, auth)
		}
		if err != nil && ctx.Err() == nil {
			logFor(auth).Warnf("reset credit auto-use: %v", err)
		}
	}
}

func (s *Scheduler) enabled(provider string) bool {
	cfg := s.config()
	if provider == providerClaude {
		return cfg.Claude
	}
	return cfg.Codex
}

// eligibleProvider returns the provider of an enabled first-party OAuth
// credential, or "" when the credential must not be touched. A credential with a
// third-party base URL is skipped so its token is never sent to the vendor.
func eligibleProvider(auth *coreauth.Auth) string {
	if auth == nil || auth.Disabled || auth.Status == coreauth.StatusDisabled || auth.AuthKind() != coreauth.AuthKindOAuth {
		return ""
	}
	var provider, host string
	switch strings.ToLower(strings.TrimSpace(auth.Provider)) {
	case providerClaude:
		provider, host = providerClaude, "api.anthropic.com"
	case providerCodex:
		provider, host = providerCodex, "chatgpt.com"
	default:
		return ""
	}
	if base := strings.TrimSpace(auth.Attributes["base_url"]); base != "" {
		parsed, err := url.Parse(base)
		if err != nil || !strings.EqualFold(parsed.Hostname(), host) {
			return ""
		}
	}
	return provider
}

func claimKey(auth *coreauth.Auth, creditID string) string { return auth.ID + "\x00" + creditID }

// unresolved returns a claim of this credential with an unknown outcome whose
// credit is absent from present.
func (s *Scheduler) unresolved(auth *coreauth.Auth, present map[string]bool) (string, *claim) {
	prefix := claimKey(auth, "")
	for key, c := range s.claims {
		if id, ours := strings.CutPrefix(key, prefix); ours && !c.done && !present[id] {
			return id, c
		}
	}
	return "", nil
}

// markSpent records a spent credit and lets the credential serve traffic again.
func (s *Scheduler) markSpent(ctx context.Context, auth *coreauth.Auth, creditID string, expiresAt time.Time) error {
	s.claims[claimKey(auth, creditID)] = &claim{done: true, expiresAt: expiresAt}
	logFor(auth).Infof("reset credit auto-use: spent %s credit %q (expiry %s)", auth.Provider, creditID, expiresAt.UTC().Format(time.RFC3339))
	if _, _, err := s.manager.ResetQuota(ctx, auth.ID); err != nil {
		return fmt.Errorf("credit spent but clearing the local cooldown failed: %w", err)
	}
	return nil
}

// call sends one authenticated request and returns the status and bounded body.
func (s *Scheduler) call(ctx context.Context, auth *coreauth.Auth, method, target string, headers http.Header, body []byte) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return 0, nil, fmt.Errorf("build request: %w", err)
	}
	req.Header = headers.Clone()
	resp, err := s.manager.HttpRequest(ctx, auth, req)
	if err != nil {
		// The URL carries the organization id, so only the cause is kept.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return 0, nil, fmt.Errorf("%s request failed: %w", method, err)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Debugf("reset credit auto-use: close response body: %v", errClose)
		}
	}()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("read %s response: %w", method, err)
	}
	return resp.StatusCode, data, nil
}

// refused reports statuses that prove a claim was not carried out.
func refused(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusTooManyRequests
}

func logFor(auth *coreauth.Auth) *log.Entry {
	return log.WithFields(log.Fields{"provider": auth.Provider, "auth_index": auth.EnsureIndex()})
}
