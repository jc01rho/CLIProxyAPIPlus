package auth

import (
	"fmt"
	"testing"
)

func TestAuthModelReleaseTrackerPerAuthRecordEvictionDoesNotBlockOtherAuth(t *testing.T) {
	tracker := newAuthModelReleaseTracker(64)
	for epoch := uint64(1); epoch <= 17; epoch++ {
		tracker.record("auth-a", epoch, map[string]struct{}{fmt.Sprintf("model-%d", epoch): {}}, nil)
	}
	if tracker.isReleasedAfter("auth-b", 0, "model-1") {
		t.Fatal("release records of auth-a blocked auth-b, which never released a model")
	}
	if !tracker.isReleasedAfter("auth-a", 0, "model-1") {
		t.Fatal("auth-a lost the conservative fallback for its evicted release record")
	}
}
