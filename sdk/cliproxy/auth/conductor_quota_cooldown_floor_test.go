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
	if got := next.Sub(now); got != quotaBackoffBase || level != 1 {
		t.Fatalf("no floor: cooldown=%v level=%d, want %v level 1", got, level, quotaBackoffBase)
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

func TestMarkResultQuotaCooldownOverride(t *testing.T) {
	retryAfter := 30 * time.Second
	tests := []struct {
		name       string
		metadata   map[string]any
		model      string
		retryAfter *time.Duration
		wantMin    time.Duration
		wantMax    time.Duration
	}{
		{name: "default model scope", model: "m", wantMin: quotaBackoffBase - time.Minute, wantMax: quotaBackoffBase + time.Minute},
		{name: "override model scope", model: "m", metadata: map[string]any{"quota_cooldown_seconds": 43200}, wantMin: 12*time.Hour - time.Minute, wantMax: 12*time.Hour + time.Minute},
		{name: "override auth scope", metadata: map[string]any{"quota_cooldown_seconds": 43200}, wantMin: 12*time.Hour - time.Minute, wantMax: 12*time.Hour + time.Minute},
		{name: "override beats short Retry-After", model: "m", retryAfter: &retryAfter, metadata: map[string]any{"quota_cooldown_seconds": 43200}, wantMin: 12*time.Hour - time.Minute, wantMax: 12*time.Hour + time.Minute},
		{name: "Retry-After kept without override", model: "m", retryAfter: &retryAfter, wantMin: 25 * time.Second, wantMax: time.Minute},
		{name: "non-positive override ignored", model: "m", metadata: map[string]any{"quota_cooldown_seconds": 0}, wantMin: quotaBackoffBase - time.Minute, wantMax: quotaBackoffBase + time.Minute},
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
			got := next.Sub(before)
			if got < tc.wantMin || got > tc.wantMax {
				t.Fatalf("cooldown = %v, want within [%v, %v]", got, tc.wantMin, tc.wantMax)
			}
		})
	}
}
