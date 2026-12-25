package executor

import (
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
)

// Ported from cortexkit/anthropic-auth packages/core/src/{quota-headers.ts,reset-time.ts}.

func cortexKitEpoch(at time.Time) string {
	return strconv.FormatInt(at.Unix(), 10)
}

func cortexKitAssertCooldown(t *testing.T, name string, headers http.Header, now time.Time, min, max time.Duration) {
	t.Helper()
	got := helps.ParseClaudeRateLimitReset(headers, now)
	if got == nil {
		t.Fatalf("%s: ParseClaudeRateLimitReset() = nil, want %v..%v", name, min, max)
	}
	if *got < min || *got > max {
		t.Fatalf("%s: cooldown = %v, want %v..%v", name, *got, min, max)
	}
}

// CortexKit treats utilization >= 1 as confirmed exhaustion and rounded 0.999 as not exhausted.
func TestCortexKitUnifiedRateLimitHeaders_Cooldown(t *testing.T) {
	now := time.Date(2030, 1, 2, 3, 4, 0, 0, time.UTC)

	t.Run("rejected 5h window without utilization uses epoch reset", func(t *testing.T) {
		headers := http.Header{
			"Anthropic-Ratelimit-Unified-5h-Status": []string{"rejected"},
			"Anthropic-Ratelimit-Unified-5h-Reset":  []string{cortexKitEpoch(now.Add(5 * time.Hour))},
		}
		cortexKitAssertCooldown(t, "5h rejected", headers, now, 5*time.Hour+time.Second, 5*time.Hour+30*time.Second)
	})

	t.Run("rejected 7d window without utilization uses epoch reset", func(t *testing.T) {
		headers := http.Header{
			"Anthropic-Ratelimit-Unified-7d-Status": []string{"rejected"},
			"Anthropic-Ratelimit-Unified-7d-Reset":  []string{cortexKitEpoch(now.Add(7 * 24 * time.Hour))},
		}
		cortexKitAssertCooldown(t, "7d rejected", headers, now, 7*24*time.Hour+time.Second, 7*24*time.Hour+30*time.Second)
	})

	t.Run("utilization at one without status confirms exhaustion", func(t *testing.T) {
		headers := http.Header{
			"Anthropic-Ratelimit-Unified-5h-Utilization": []string{"1.0"},
			"Anthropic-Ratelimit-Unified-5h-Reset":       []string{cortexKitEpoch(now.Add(5 * time.Hour))},
		}
		cortexKitAssertCooldown(t, "5h utilization 1.0", headers, now, 5*time.Hour+time.Second, 5*time.Hour+30*time.Second)
	})

	t.Run("rounded near-exhaustion utilization does not confirm", func(t *testing.T) {
		headers := http.Header{
			"Anthropic-Ratelimit-Unified-5h-Utilization": []string{"0.999"},
			"Anthropic-Ratelimit-Unified-5h-Reset":       []string{cortexKitEpoch(now.Add(5 * time.Hour))},
		}
		if got := helps.ParseClaudeRateLimitReset(headers, now); got != nil {
			t.Fatalf("ParseClaudeRateLimitReset() = %v, want nil for 0.999 utilization", *got)
		}
	})

	t.Run("allowed_warning window does not produce a cooldown", func(t *testing.T) {
		headers := http.Header{
			"Anthropic-Ratelimit-Unified-5h-Status": []string{"allowed_warning"},
			"Anthropic-Ratelimit-Unified-5h-Reset":  []string{cortexKitEpoch(now.Add(5 * time.Hour))},
		}
		if got := helps.ParseClaudeRateLimitReset(headers, now); got != nil {
			t.Fatalf("ParseClaudeRateLimitReset() = %v, want nil for allowed_warning", *got)
		}
	})

	t.Run("unified rejected status falls back to unified reset", func(t *testing.T) {
		headers := http.Header{
			"Anthropic-Ratelimit-Unified-Status": []string{"rejected"},
			"Anthropic-Ratelimit-Unified-Reset":  []string{cortexKitEpoch(now.Add(5 * time.Hour))},
		}
		cortexKitAssertCooldown(t, "unified reset", headers, now, 5*time.Hour+time.Second, 5*time.Hour+30*time.Second)
	})

	t.Run("latest rejected window wins", func(t *testing.T) {
		headers := http.Header{
			"Anthropic-Ratelimit-Unified-5h-Status": []string{"rejected"},
			"Anthropic-Ratelimit-Unified-5h-Reset":  []string{cortexKitEpoch(now.Add(2 * time.Hour))},
			"Anthropic-Ratelimit-Unified-7d-Status": []string{"rejected"},
			"Anthropic-Ratelimit-Unified-7d-Reset":  []string{cortexKitEpoch(now.Add(7 * 24 * time.Hour))},
		}
		cortexKitAssertCooldown(t, "both rejected", headers, now, 7*24*time.Hour+time.Second, 7*24*time.Hour+30*time.Second)
	})

	t.Run("malformed reset yields no cooldown", func(t *testing.T) {
		headers := http.Header{
			"Anthropic-Ratelimit-Unified-7d-Status": []string{"rejected"},
			"Anthropic-Ratelimit-Unified-7d-Reset":  []string{"later"},
		}
		if got := helps.ParseClaudeRateLimitReset(headers, now); got != nil {
			t.Fatalf("ParseClaudeRateLimitReset() = %v, want nil for malformed reset", *got)
		}
	})

	t.Run("past reset yields no cooldown", func(t *testing.T) {
		headers := http.Header{
			"Anthropic-Ratelimit-Unified-7d-Status": []string{"rejected"},
			"Anthropic-Ratelimit-Unified-7d-Reset":  []string{cortexKitEpoch(now.Add(-time.Minute))},
		}
		if got := helps.ParseClaudeRateLimitReset(headers, now); got != nil {
			t.Fatalf("ParseClaudeRateLimitReset() = %v, want nil for past reset", *got)
		}
	})

	t.Run("non-finite and out-of-range reset values are ignored", func(t *testing.T) {
		for _, value := range []string{"NaN", "Infinity", "1e40", "1e308", "-1"} {
			headers := http.Header{
				"Anthropic-Ratelimit-Unified-5h-Status": []string{"rejected"},
				"Anthropic-Ratelimit-Unified-5h-Reset":  []string{value},
			}
			if got := helps.ParseClaudeRateLimitReset(headers, now); got != nil {
				t.Fatalf("ParseClaudeRateLimitReset() with reset %q = %v, want nil", value, *got)
			}
		}
	})

	t.Run("lowercase header names are recognized", func(t *testing.T) {
		headers := http.Header{
			"anthropic-ratelimit-unified-5h-status": []string{"rejected"},
			"anthropic-ratelimit-unified-5h-reset":  []string{cortexKitEpoch(now.Add(5 * time.Hour))},
		}
		cortexKitAssertCooldown(t, "lowercase headers", headers, now, 5*time.Hour+time.Second, 5*time.Hour+30*time.Second)
	})

	t.Run("overage-only rejection does not cool the credential", func(t *testing.T) {
		headers := http.Header{
			"Anthropic-Ratelimit-Unified-Status":               []string{"rejected"},
			"Anthropic-Ratelimit-Unified-5h-Status":            []string{"allowed"},
			"Anthropic-Ratelimit-Unified-7d-Status":            []string{"allowed"},
			"Anthropic-Ratelimit-Unified-Overage-Status":       []string{"rejected"},
			"Anthropic-Ratelimit-Unified-Overage-Reset":        []string{cortexKitEpoch(now.Add(30 * 24 * time.Hour))},
			"Anthropic-Ratelimit-Unified-Reset":                []string{cortexKitEpoch(now.Add(5 * time.Hour))},
			"Anthropic-Ratelimit-Unified-Representative-Claim": []string{"overage"},
			"Retry-After": []string{"60"},
		}
		if got := helps.ParseClaudeRateLimitReset(headers, now); got != nil {
			t.Fatalf("ParseClaudeRateLimitReset() = %v, want nil for overage-only rejection", *got)
		}
	})
}

func TestCortexKitUnifiedRateLimitHeaders_Rejection(t *testing.T) {
	tests := []struct {
		name     string
		headers  http.Header
		expected bool
	}{
		{
			name: "rejected 5h window without utilization is a rejection",
			headers: http.Header{
				"Anthropic-Ratelimit-Unified-5h-Status": []string{"rejected"},
			},
			expected: true,
		},
		{
			name: "rejected 7d window without utilization is a rejection",
			headers: http.Header{
				"Anthropic-Ratelimit-Unified-7d-Status": []string{"rejected"},
			},
			expected: true,
		},
		{
			name: "utilization at one without status is a rejection",
			headers: http.Header{
				"Anthropic-Ratelimit-Unified-5h-Utilization": []string{"1.0"},
			},
			expected: true,
		},
		{
			name: "rounded near-exhaustion utilization is not a rejection",
			headers: http.Header{
				"Anthropic-Ratelimit-Unified-5h-Utilization": []string{"0.999"},
			},
			expected: false,
		},
		{
			name: "allowed_warning is not a rejection",
			headers: http.Header{
				"Anthropic-Ratelimit-Unified-5h-Status": []string{"allowed_warning"},
			},
			expected: false,
		},
		{
			name: "unified rejected status alone is a rejection",
			headers: http.Header{
				"Anthropic-Ratelimit-Unified-Status": []string{"rejected"},
			},
			expected: true,
		},
		{
			name: "overage-only rejection stays model scoped",
			headers: http.Header{
				"Anthropic-Ratelimit-Unified-Status":         []string{"rejected"},
				"Anthropic-Ratelimit-Unified-5h-Status":      []string{"allowed"},
				"Anthropic-Ratelimit-Unified-7d-Status":      []string{"allowed"},
				"Anthropic-Ratelimit-Unified-Overage-Status": []string{"rejected"},
			},
			expected: false,
		},
		{
			name: "lowercase header names are recognized",
			headers: http.Header{
				"anthropic-ratelimit-unified-7d-status": []string{"rejected"},
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := helps.ClaudeHeadersIndicateUnifiedRateLimitRejection(tt.headers); got != tt.expected {
				t.Fatalf("ClaudeHeadersIndicateUnifiedRateLimitRejection() = %v, want %v", got, tt.expected)
			}
		})
	}
}

// CortexKit parses zone-less reset times as UTC; Asia/Tokyo catches local-zone parsing.
func TestCortexKitZoneLessResetTimesParseAsUTC(t *testing.T) {
	previousLocal := time.Local
	time.Local = time.FixedZone("Asia/Tokyo", 9*60*60)
	t.Cleanup(func() { time.Local = previousLocal })

	reset := time.Date(2030, 1, 2, 8, 4, 0, 0, time.UTC)
	now := reset.Add(-5 * time.Hour)

	tests := []struct {
		name       string
		resetValue string
		min        time.Duration
		max        time.Duration
	}{
		{
			name:       "zone-less T separator",
			resetValue: "2030-01-02T08:04:00",
			min:        5*time.Hour + time.Second,
			max:        5*time.Hour + 30*time.Second,
		},
		{
			name:       "zone-less lowercase t separator",
			resetValue: "2030-01-02t08:04:00",
			min:        5*time.Hour + time.Second,
			max:        5*time.Hour + 30*time.Second,
		},
		{
			name:       "zone-less space separator",
			resetValue: "2030-01-02 08:04:00",
			min:        5*time.Hour + time.Second,
			max:        5*time.Hour + 30*time.Second,
		},
		{
			name:       "zone-less without seconds",
			resetValue: "2030-01-02T08:04",
			min:        5*time.Hour + time.Second,
			max:        5*time.Hour + 30*time.Second,
		},
		{
			name:       "zone-less with fractional seconds",
			resetValue: "2030-01-02T08:04:00.125",
			min:        5*time.Hour + time.Second,
			max:        5*time.Hour + 31*time.Second,
		},
		{
			name:       "zone-less with surrounding whitespace",
			resetValue: " 2030-01-02T08:04:00 ",
			min:        5*time.Hour + time.Second,
			max:        5*time.Hour + 30*time.Second,
		},
		{
			name:       "expanded year zone-less",
			resetValue: "+002030-01-02T08:04:00",
			min:        5*time.Hour + time.Second,
			max:        5*time.Hour + 30*time.Second,
		},
		{
			name:       "explicit offset control",
			resetValue: "2030-01-02T09:04:00+01:00",
			min:        5*time.Hour + time.Second,
			max:        5*time.Hour + 30*time.Second,
		},
		{
			name:       "UTC Z control",
			resetValue: "2030-01-02T08:04:00Z",
			min:        5*time.Hour + time.Second,
			max:        5*time.Hour + 30*time.Second,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			headers := http.Header{
				"Anthropic-Ratelimit-Unified-5h-Status": []string{"rejected"},
				"Anthropic-Ratelimit-Unified-5h-Reset":  []string{tt.resetValue},
			}
			cortexKitAssertCooldown(t, tt.name, headers, now, tt.min, tt.max)
		})
	}

	t.Run("zone-less unified reset header parses as UTC", func(t *testing.T) {
		headers := http.Header{
			"Anthropic-Ratelimit-Unified-Status": []string{"rejected"},
			"Anthropic-Ratelimit-Unified-Reset":  []string{"2030-01-02T08:04:00"},
		}
		cortexKitAssertCooldown(t, "zone-less unified reset", headers, now, 5*time.Hour+time.Second, 5*time.Hour+30*time.Second)
	})
}
