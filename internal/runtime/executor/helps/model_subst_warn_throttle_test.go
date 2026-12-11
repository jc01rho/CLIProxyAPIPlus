package helps

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func resetModelSubstitutionWarnThrottle() {
	modelSubstitutionWarnMu.Lock()
	modelSubstitutionWarnSeen = make(map[modelSubstitutionWarnKey]modelSubstitutionWarnState)
	modelSubstitutionWarnMu.Unlock()
}

func warnKey(provider, requested, served, authIndex string) modelSubstitutionWarnKey {
	return modelSubstitutionWarnKey{provider: provider, requested: requested, served: served, authIndex: authIndex}
}

func withModelSubstitutionWarnClock(t *testing.T) *time.Time {
	t.Helper()
	now := time.Date(2026, time.December, 11, 17, 50, 0, 0, time.UTC)
	resetModelSubstitutionWarnThrottle()
	modelSubstitutionWarnNow = func() time.Time { return now }
	t.Cleanup(func() {
		modelSubstitutionWarnNow = time.Now
		resetModelSubstitutionWarnThrottle()
	})
	return &now
}

func modelSubstitutionWarnSize() int {
	modelSubstitutionWarnMu.Lock()
	defer modelSubstitutionWarnMu.Unlock()
	return len(modelSubstitutionWarnSeen)
}

func TestAllowModelSubstitutionWarnSuppressesRepeatInsideWindow(t *testing.T) {
	now := withModelSubstitutionWarnClock(t)
	key := warnKey("openai-compatible-openscale", "deepseek/deepseek-v4.1-flash", "deepseek/deepseek-v4.1-flash-1017", "1ba7a4df7def9b38")

	if suppressed, allow := allowModelSubstitutionWarn(key); !allow || suppressed != 0 {
		t.Fatalf("first swap = (suppressed %d, allow %v), want (0, true)", suppressed, allow)
	}
	if suppressed, allow := allowModelSubstitutionWarn(key); allow || suppressed != 1 {
		t.Fatalf("second swap = (suppressed %d, allow %v), want (1, false)", suppressed, allow)
	}
	*now = now.Add(modelSubstitutionWarnInterval - time.Second)
	if suppressed, allow := allowModelSubstitutionWarn(key); allow || suppressed != 2 {
		t.Fatalf("swap one second before the window ends = (suppressed %d, allow %v), want (2, false)", suppressed, allow)
	}
	*now = now.Add(time.Second)
	if suppressed, allow := allowModelSubstitutionWarn(key); !allow || suppressed != 2 {
		t.Fatalf("swap at the window end = (suppressed %d, allow %v), want (2, true)", suppressed, allow)
	}
}

func TestAllowModelSubstitutionWarnTracksSwapsSeparately(t *testing.T) {
	withModelSubstitutionWarnClock(t)
	first := warnKey("codex", "gpt-6-astra", "gpt-5.6-luna", "auth-index-7")
	otherCredential := warnKey("codex", "gpt-6-astra", "gpt-5.6-luna", "auth-index-8")
	otherServed := warnKey("codex", "gpt-6-astra", "gpt-5.6-sol", "auth-index-7")
	otherRequested := warnKey("codex", "gpt-6-sol", "gpt-5.6-luna", "auth-index-7")

	for _, key := range []modelSubstitutionWarnKey{first, otherCredential, otherServed, otherRequested} {
		if _, allow := allowModelSubstitutionWarn(key); !allow {
			t.Fatalf("%+v must warn while no other swap shares its window", key)
		}
		if _, allow := allowModelSubstitutionWarn(key); allow {
			t.Fatalf("%+v must stay suppressed on repeat", key)
		}
	}
}

func TestAllowModelSubstitutionWarnDropsExpiredSwapsAtCap(t *testing.T) {
	now := withModelSubstitutionWarnClock(t)
	for i := 0; i < modelSubstitutionWarnCap; i++ {
		key := warnKey("codex", "gpt-6-astra", fmt.Sprintf("served-%d", i), "auth-index-1")
		if _, allow := allowModelSubstitutionWarn(key); !allow {
			t.Fatalf("swap %d must warn while no entry holds its key", i)
		}
	}
	if size := modelSubstitutionWarnSize(); size != modelSubstitutionWarnCap {
		t.Fatalf("tracked swaps = %d, want the cap %d", size, modelSubstitutionWarnCap)
	}

	*now = now.Add(modelSubstitutionWarnInterval)
	fresh := warnKey("codex", "gpt-6-astra", "gpt-5.9-nova", "auth-index-9")
	if _, allow := allowModelSubstitutionWarn(fresh); !allow {
		t.Fatal("an expired window must not suppress a new swap")
	}
	if size := modelSubstitutionWarnSize(); size != 1 {
		t.Fatalf("tracked swaps = %d, want only the new swap left", size)
	}
}

func TestAllowModelSubstitutionWarnEvictsOldestSwapAtCap(t *testing.T) {
	now := withModelSubstitutionWarnClock(t)
	oldest := warnKey("codex", "gpt-6-astra", "served-oldest", "auth-index-1")
	if _, allow := allowModelSubstitutionWarn(oldest); !allow {
		t.Fatal("the first swap must warn")
	}
	*now = now.Add(time.Second)
	for i := 0; i < modelSubstitutionWarnCap-1; i++ {
		key := warnKey("codex", "gpt-6-astra", fmt.Sprintf("served-%d", i), "auth-index-1")
		if _, allow := allowModelSubstitutionWarn(key); !allow {
			t.Fatalf("swap %d must warn while the table holds room", i)
		}
	}

	fresh := warnKey("codex", "gpt-6-astra", "served-fresh", "auth-index-1")
	if _, allow := allowModelSubstitutionWarn(fresh); !allow {
		t.Fatal("a new swap must warn while every tracked swap is inside its window")
	}
	if size := modelSubstitutionWarnSize(); size != modelSubstitutionWarnCap {
		t.Fatalf("tracked swaps = %d, want the table to stay at the cap %d", size, modelSubstitutionWarnCap)
	}
	*now = now.Add(time.Second)
	if _, allow := allowModelSubstitutionWarn(oldest); !allow {
		t.Fatal("the oldest swap must have been evicted, so it warns again")
	}
}

func TestAllowModelSubstitutionWarnAllowsOneConcurrentAttempt(t *testing.T) {
	withModelSubstitutionWarnClock(t)
	key := warnKey("claude", "claude-opus-5", "claude-sonnet-5", "auth-index-3")

	var allowed atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	wg.Add(16)
	for range 16 {
		go func() {
			defer wg.Done()
			<-start
			if _, allow := allowModelSubstitutionWarn(key); allow {
				allowed.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if got := allowed.Load(); got != 1 {
		t.Fatalf("concurrent warnings = %d, want exactly 1", got)
	}
}
