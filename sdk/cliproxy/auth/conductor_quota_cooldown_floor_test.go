package auth

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestQuotaCooldownAfterFailureFloor(t *testing.T) {
	now := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)

	next, level := quotaCooldownAfterFailure(QuotaState{}, now, 0)
	if got := next.Sub(now); got != 15*time.Second || level != 1 {
		t.Fatalf("no floor: cooldown=%v level=%d, want 15s level 1", got, level)
	}

	next, level = quotaCooldownAfterFailure(QuotaState{}, now, 12*time.Hour)
	if got := next.Sub(now); got != 12*time.Hour || level != 1 {
		t.Fatalf("floor 12h: cooldown=%v level=%d, want 12h level 1", got, level)
	}

	next, _ = quotaCooldownAfterFailure(QuotaState{BackoffLevel: maxQuotaBackoffLevel}, now, time.Hour)
	if got := next.Sub(now); got != quotaBackoffMax {
		t.Fatalf("floor below backoff: cooldown=%v, want %v", got, quotaBackoffMax)
	}
}

func TestQuotaCooldownReachesCapAtLevel13(t *testing.T) {
	for _, tc := range []struct {
		level int
		want  time.Duration
	}{
		{level: 12, want: 17*time.Hour + 4*time.Minute},
		{level: 13, want: 24 * time.Hour},
		{level: 64, want: 24 * time.Hour},
	} {
		got, nextLevel := nextQuotaCooldown(tc.level, false)
		if got != tc.want || nextLevel != tc.level+1 {
			t.Errorf("level %d: cooldown=%v next level=%d, want %v and %d", tc.level, got, nextLevel, tc.want, tc.level+1)
		}
	}
}

func TestMarkResultQuotaCooldownOverride(t *testing.T) {
	retryAfter := 30 * time.Second
	tests := []struct {
		name       string
		metadata   map[string]any
		model      string
		retryAfter *time.Duration
		want       time.Duration
	}{
		{name: "default model scope", model: "m", want: 15 * time.Second},
		{name: "override model scope", model: "m", metadata: map[string]any{"quota_cooldown_seconds": 43200}, want: 12 * time.Hour},
		{name: "override auth scope", metadata: map[string]any{"quota_cooldown_seconds": 43200}, want: 12 * time.Hour},
		{name: "override beats short Retry-After", model: "m", retryAfter: &retryAfter, metadata: map[string]any{"quota_cooldown_seconds": 43200}, want: 12 * time.Hour},
		{name: "Retry-After kept without override", model: "m", retryAfter: &retryAfter, want: 30 * time.Second},
		{name: "non-positive override ignored", model: "m", metadata: map[string]any{"quota_cooldown_seconds": 0}, want: 15 * time.Second},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			manager := NewManager(nil, nil, nil)
			auth := &Auth{ID: tc.name, Provider: "claude", Status: StatusActive, Metadata: tc.metadata}
			if _, err := manager.Register(context.Background(), auth); err != nil {
				t.Fatalf("Register() error = %v", err)
			}

			before := time.Now()
			manager.MarkResult(context.Background(), Result{
				AuthID:     auth.ID,
				Provider:   auth.Provider,
				Model:      tc.model,
				RetryAfter: tc.retryAfter,
				Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota exhausted"},
			})
			after := time.Now()

			updated, ok := manager.GetByID(auth.ID)
			if !ok || updated == nil {
				t.Fatalf("auth %q missing after MarkResult", auth.ID)
			}
			next := updated.NextRetryAfter
			if tc.model != "" {
				state := updated.ModelStates[tc.model]
				if state == nil {
					t.Fatalf("model state %q missing", tc.model)
				}
				next = state.NextRetryAfter
			}
			if next.Before(before.Add(tc.want)) || next.After(after.Add(tc.want)) {
				t.Fatalf("cooldown deadline = %v, want %v after failure", next, tc.want)
			}
		})
	}
}
