package helps

import (
	"sync"
	"time"
)

// A provider that silently serves another model does so on every request, so one
// swap is reported at most once per window and the table stays bounded.
const (
	modelSubstitutionWarnInterval = 15 * time.Minute
	modelSubstitutionWarnCap      = 512
)

type modelSubstitutionWarnKey struct {
	provider  string
	requested string
	served    string
	authIndex string
}

type modelSubstitutionWarnState struct {
	last       time.Time
	suppressed int
}

var (
	modelSubstitutionWarnMu   sync.Mutex
	modelSubstitutionWarnSeen = make(map[modelSubstitutionWarnKey]modelSubstitutionWarnState)
	modelSubstitutionWarnNow  = time.Now
)

// allowModelSubstitutionWarn reports whether the swap may be logged now and how
// many identical warnings were suppressed since it was last logged.
func allowModelSubstitutionWarn(key modelSubstitutionWarnKey) (suppressed int, allow bool) {
	now := modelSubstitutionWarnNow()
	modelSubstitutionWarnMu.Lock()
	defer modelSubstitutionWarnMu.Unlock()
	if state, ok := modelSubstitutionWarnSeen[key]; ok && now.Sub(state.last) < modelSubstitutionWarnInterval {
		state.suppressed++
		modelSubstitutionWarnSeen[key] = state
		return state.suppressed, false
	}
	suppressed = modelSubstitutionWarnSeen[key].suppressed
	if len(modelSubstitutionWarnSeen) >= modelSubstitutionWarnCap {
		pruneModelSubstitutionWarn(now)
	}
	modelSubstitutionWarnSeen[key] = modelSubstitutionWarnState{last: now}
	return suppressed, true
}

// pruneModelSubstitutionWarn drops expired swaps and then the oldest ones, so the
// table never grows past its cap even while every swap is still inside its window.
func pruneModelSubstitutionWarn(now time.Time) {
	for key, state := range modelSubstitutionWarnSeen {
		if now.Sub(state.last) >= modelSubstitutionWarnInterval {
			delete(modelSubstitutionWarnSeen, key)
		}
	}
	for len(modelSubstitutionWarnSeen) >= modelSubstitutionWarnCap {
		oldestKey, oldestAt := modelSubstitutionWarnKey{}, time.Time{}
		for key, state := range modelSubstitutionWarnSeen {
			if oldestAt.IsZero() || state.last.Before(oldestAt) {
				oldestKey, oldestAt = key, state.last
			}
		}
		delete(modelSubstitutionWarnSeen, oldestKey)
	}
}
