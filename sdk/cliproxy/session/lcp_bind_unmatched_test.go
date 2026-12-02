package session

import (
	"testing"
	"time"
)

// A request whose LCP match missed re-matches under the matcher lock, so a
// concurrent request of the same conversation that bound the session first is
// adopted instead of creating a second credential binding. The upstream v8.1.11
// merge dropped this guard once; these cases pin it.
func TestMerklePrefixMatcherBindUnmatchedAdoptsConcurrentlyBoundAuth(t *testing.T) {
	t.Parallel()

	const namespace = "lcp:v1:unmatched:model:caller"
	turns := turnsFromTexts("one", "two")

	boundByConcurrentRequest := func(t *testing.T) (*MerklePrefixMatcher, MerklePrefixBindResult) {
		t.Helper()
		matcher := NewMerklePrefixMatcher(time.Minute)
		t.Cleanup(matcher.Clear)
		first := matcher.BindWithResult(namespace, turns, "auth-a")
		if first.AuthID != "auth-a" || first.SessionID == "" {
			t.Fatalf("setup bind = %#v, want auth-a with a session", first)
		}
		return matcher, first
	}

	t.Run("accepted concurrent auth is adopted", func(t *testing.T) {
		matcher, first := boundByConcurrentRequest(t)
		fp, minPref, tail, env := matcher.PrepareExt(turns)
		var offered []string
		got := matcher.BindUnmatchedFingerprintsWithContext(namespace, fp, tail, env, minPref, "auth-b", func(boundAuthID string) bool {
			offered = append(offered, boundAuthID)
			return true
		})
		if got.AuthID != "auth-a" || got.SessionID != first.SessionID {
			t.Fatalf("bind result = %#v, want auth-a and session %q", got, first.SessionID)
		}
		if len(offered) != 1 || offered[0] != "auth-a" {
			t.Fatalf("accept offered %v, want exactly auth-a", offered)
		}
		if match, ok := matcher.Peek(namespace, turns); !ok || match.AuthID != "auth-a" {
			t.Fatalf("peek = %#v, %v; want the session to stay on auth-a", match, ok)
		}
	})

	t.Run("rejected concurrent auth keeps the requested auth", func(t *testing.T) {
		matcher, _ := boundByConcurrentRequest(t)
		fp, minPref, tail, env := matcher.PrepareExt(turns)
		got := matcher.BindUnmatchedFingerprintsWithContext(namespace, fp, tail, env, minPref, "auth-b", func(string) bool { return false })
		if got.AuthID != "auth-b" {
			t.Fatalf("bind result = %#v, want auth-b when accept refuses auth-a", got)
		}
	})

	t.Run("nil accept binds the requested auth unconditionally", func(t *testing.T) {
		matcher, _ := boundByConcurrentRequest(t)
		fp, minPref, tail, env := matcher.PrepareExt(turns)
		got := matcher.BindUnmatchedFingerprintsWithContext(namespace, fp, tail, env, minPref, "auth-b", nil)
		if got.AuthID != "auth-b" {
			t.Fatalf("bind result = %#v, want auth-b", got)
		}
	})

	t.Run("accept is not consulted when nothing is bound yet", func(t *testing.T) {
		matcher := NewMerklePrefixMatcher(time.Minute)
		t.Cleanup(matcher.Clear)
		fp, minPref, tail, env := matcher.PrepareExt(turns)
		got := matcher.BindUnmatchedFingerprintsWithContext(namespace, fp, tail, env, minPref, "auth-b", func(string) bool {
			t.Error("accept called without a concurrent binding")
			return true
		})
		if got.AuthID != "auth-b" || got.SessionID == "" {
			t.Fatalf("bind result = %#v, want auth-b with a session", got)
		}
	})

	t.Run("release fence still applies to the guarded bind", func(t *testing.T) {
		matcher := NewMerklePrefixMatcher(time.Minute)
		t.Cleanup(matcher.Clear)
		fp, minPref, tail, env := matcher.PrepareExt(turns)
		derivedSessionID := newLCPSessionID(namespace, rollingPrefixKeys(fp)[minPref-1])
		startGen := matcher.CurrentGeneration()
		matcher.InvalidateSession(derivedSessionID)
		if _, ok := matcher.BindUnmatchedFingerprintsWithSessionIDIfNotReleased(namespace, fp, tail, env, minPref, "auth-b", "", startGen, func(string) bool { return true }); ok {
			t.Fatal("bind succeeded for a session released after the request started")
		}
	})
}
