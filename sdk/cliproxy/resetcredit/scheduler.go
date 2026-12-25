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
	"strconv"
	"strings"
	"sync"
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
	// cannot silently stop a credential from being checked.
	requestTimeout = 25 * time.Second
	maxBodyBytes   = int64(1 << 20)
	// maxParallel bounds how many credentials are checked at once, so a slow
	// account does not push the others past their expiry.
	maxParallel = 8
	// confirmGrace keeps an unresolved claim past the credit expiry so that its
	// outcome can still be confirmed.
	confirmGrace = 30 * time.Minute

	providerClaude = "claude"
	providerCodex  = "codex"
)

// errRefused marks a claim the upstream definitely did not carry out.
var errRefused = errors.New("was not spent")

// Manager is the subset of *coreauth.Manager the scheduler needs.
type Manager interface {
	List() []*coreauth.Auth
	HttpRequest(ctx context.Context, auth *coreauth.Auth, req *http.Request) (*http.Response, error)
	ResetQuota(ctx context.Context, authID string) (*coreauth.Auth, []string, error)
}

// claim remembers what was done with one credit of one credential.
type claim struct {
	// pending marks a sent claim whose outcome is unknown.
	pending bool
	// spent marks a claim the upstream confirmed.
	spent bool
	// remaining is the uses left when the pending or confirmed claim was sent.
	// Single-use Codex credits leave it zero.
	remaining int
	// refusals counts definitive refusals; each one moves to a new request id.
	refusals  int
	expiresAt time.Time
}

// credential is the state of one auth. It is owned by the single goroutine that
// holds busy.
type credential struct {
	busy   bool
	claims map[string]*claim
	// uncleared marks a confirmed claim whose local cooldown still has to be lifted.
	uncleared bool
}

// Scheduler reads credit status on an interval and spends expiring credits.
type Scheduler struct {
	manager Manager
	config  func() config.ResetCreditAutoUseConfig
	now     func() time.Time

	lastSweep time.Time
	mu        sync.Mutex
	states    map[string]*credential
	slots     chan struct{}
	running   sync.WaitGroup
}

// NewScheduler builds a scheduler that follows the live config.
func NewScheduler(manager Manager, cfg func() config.ResetCreditAutoUseConfig) *Scheduler {
	return &Scheduler{
		manager: manager,
		config:  cfg,
		now:     time.Now,
		states:  make(map[string]*credential),
		slots:   make(chan struct{}, maxParallel),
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

// tick starts a check of the credentials when a read is due.
func (s *Scheduler) tick(ctx context.Context) {
	cfg := s.config()
	now := s.now()
	if !s.lastSweep.IsZero() && now.Sub(s.lastSweep) < cfg.PollInterval() {
		return
	}
	if !cfg.Claude && !cfg.Codex && !s.hasUncleared() {
		return
	}
	s.lastSweep = now
	s.sweep(ctx)
}

// sweep starts one check per credential that is not already being checked. It
// does not wait, so one slow account never delays the next tick.
func (s *Scheduler) sweep(ctx context.Context) {
	auths := s.manager.List()
	sort.Slice(auths, func(i, j int) bool { return auths[i].ID < auths[j].ID })
	for _, auth := range auths {
		state := s.acquire(auth)
		if state == nil {
			continue
		}
		s.running.Add(1)
		go func() {
			defer s.running.Done()
			defer s.release(state)
			select {
			case <-ctx.Done():
				return
			case s.slots <- struct{}{}:
			}
			defer func() { <-s.slots }()
			if err := s.check(ctx, auth, state); err != nil && ctx.Err() == nil {
				logFor(auth).Warnf("reset credit auto-use: %v", err)
			}
		}()
	}
}

// acquire returns the state of a credential that has work to do and is idle.
func (s *Scheduler) acquire(auth *coreauth.Auth) *credential {
	if auth == nil {
		return nil
	}
	provider := eligibleProvider(auth)
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.states[auth.ID]
	if state == nil {
		if provider == "" || !s.enabled(provider) {
			return nil
		}
		state = &credential{claims: make(map[string]*claim)}
		s.states[auth.ID] = state
	}
	if state.busy {
		return nil
	}
	state.busy = true
	return state
}

func (s *Scheduler) release(state *credential) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state.busy = false
}

// hasUncleared reports whether an idle credential still waits for its cooldown
// to be lifted. A busy one is being handled.
func (s *Scheduler) hasUncleared() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, state := range s.states {
		if !state.busy && state.uncleared {
			return true
		}
	}
	return false
}

func (s *Scheduler) check(ctx context.Context, auth *coreauth.Auth, state *credential) error {
	now := s.now()
	for id, c := range state.claims {
		keepUntil := c.expiresAt
		if c.pending {
			keepUntil = keepUntil.Add(confirmGrace)
		}
		if !keepUntil.After(now) {
			delete(state.claims, id)
		}
	}
	if state.uncleared {
		if err := s.clearCooldown(ctx, auth, state); err != nil {
			return err
		}
	}
	provider := eligibleProvider(auth)
	if provider == "" || !s.enabled(provider) {
		return nil
	}
	if provider == providerClaude {
		return s.checkClaude(ctx, auth, state)
	}
	return s.checkCodex(ctx, auth, state)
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
	if auth.Disabled || auth.Status == coreauth.StatusDisabled || auth.AuthKind() != coreauth.AuthKindOAuth {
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

// requestID is derived from what is being claimed rather than generated, so a
// retry after a lost answer or a restart cannot spend a second use. A refusal
// moves to a new id only when one use is left: the refusal count does not survive
// a restart, and only a credit with several uses could then be spent twice.
func requestID(account, creditID string, remaining, refusals int) string {
	if remaining > 1 {
		refusals = 0
	}
	name := strings.Join([]string{"reset-credit", account, creditID, strconv.Itoa(remaining), strconv.Itoa(refusals)}, "\x00")
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte(name)).String()
}

// markSpent records a confirmed claim and lets the credential serve traffic again.
func (s *Scheduler) markSpent(ctx context.Context, auth *coreauth.Auth, state *credential, creditID string, c *claim) error {
	c.pending, c.spent, c.refusals = false, true, 0
	state.claims[creditID] = c
	state.uncleared = true
	logFor(auth).Infof("reset credit auto-use: spent %s credit %q (expiry %s)", auth.Provider, creditID, c.expiresAt.UTC().Format(time.RFC3339))
	return s.clearCooldown(ctx, auth, state)
}

func (s *Scheduler) clearCooldown(ctx context.Context, auth *coreauth.Auth, state *credential) error {
	if _, _, err := s.manager.ResetQuota(ctx, auth.ID); err != nil {
		return fmt.Errorf("credit spent but clearing the local cooldown failed, will retry: %w", err)
	}
	state.uncleared = false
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

// settle applies an answer that did not confirm a spend. definitive means the
// upstream said this request spent nothing.
func settle(state *credential, creditID string, c *claim, definitive bool) {
	switch {
	case c.pending:
		// A refused retry does not prove the earlier unresolved claim failed.
		return
	case definitive:
		c.refusals++
	default:
		c.pending = true
	}
	state.claims[creditID] = c
}

func logFor(auth *coreauth.Auth) *log.Entry {
	return log.WithFields(log.Fields{"provider": auth.Provider, "auth_index": auth.EnsureIndex()})
}
