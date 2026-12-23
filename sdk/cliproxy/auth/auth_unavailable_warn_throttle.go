package auth

import (
	"slices"
	"strings"
	"sync"
	"time"
)

// An exhausted pool rejects every request for hours, so the cooldown warning is
// emitted at most once per window for each provider set and model.
const (
	authUnavailableWarnInterval = 15 * time.Minute
	authUnavailableWarnCap      = 512
)

type authUnavailableWarnKey struct {
	providers string
	model     string
}

type authUnavailableWarnState struct {
	last       time.Time
	suppressed int
}

// authUnavailableWarnThrottle is ready to use as a zero value.
type authUnavailableWarnThrottle struct {
	mu   sync.Mutex
	seen map[authUnavailableWarnKey]authUnavailableWarnState
}

func newAuthUnavailableWarnKey(providers []string, model string) authUnavailableWarnKey {
	// Spellings that select the same pool must share one window.
	names := make([]string, 0, len(providers))
	for _, provider := range providers {
		names = append(names, canonicalSchedulingProvider(provider))
	}
	slices.Sort(names)
	return authUnavailableWarnKey{providers: strings.Join(slices.Compact(names), ","), model: model}
}

// allow reports whether the warning may be logged at now and how many identical
// warnings were suppressed since it was last logged.
func (t *authUnavailableWarnThrottle) allow(key authUnavailableWarnKey, now time.Time) (suppressed int, allow bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	state, ok := t.seen[key]
	if ok && now.Sub(state.last) < authUnavailableWarnInterval {
		state.suppressed++
		t.seen[key] = state
		return state.suppressed, false
	}
	if t.seen == nil {
		t.seen = make(map[authUnavailableWarnKey]authUnavailableWarnState)
	}
	if !ok && len(t.seen) >= authUnavailableWarnCap {
		t.prune(now)
	}
	t.seen[key] = authUnavailableWarnState{last: now}
	return state.suppressed, true
}

// prune drops expired entries and then the oldest ones until a new key fits.
// The caller holds t.mu.
func (t *authUnavailableWarnThrottle) prune(now time.Time) {
	for key, state := range t.seen {
		if now.Sub(state.last) >= authUnavailableWarnInterval {
			delete(t.seen, key)
		}
	}
	for len(t.seen) >= authUnavailableWarnCap {
		oldestKey, oldestAt := authUnavailableWarnKey{}, time.Time{}
		for key, state := range t.seen {
			if oldestAt.IsZero() || state.last.Before(oldestAt) {
				oldestKey, oldestAt = key, state.last
			}
		}
		delete(t.seen, oldestKey)
	}
}
