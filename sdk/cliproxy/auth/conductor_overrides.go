package auth

import (
	"sync/atomic"
	"time"
)

var transientErrorCooldownSeconds atomic.Int64

// SetTransientErrorCooldownSeconds configures cooldowns for 408/500/502/503/504.
// 0 keeps the legacy default; negative values disable transient error cooldowns.
func SetTransientErrorCooldownSeconds(seconds int) {
	transientErrorCooldownSeconds.Store(int64(seconds))
}

var (
	slowResponseCooldownEnabled             atomic.Bool
	slowResponseCooldownThresholdSeconds    atomic.Int64
	slowResponseCooldownSeconds             atomic.Int64
	slowResponseCooldownSkipSingleCandidate atomic.Bool
)

// Defaults used when the configured threshold or cooldown is not positive.
const (
	defaultSlowResponseCooldownThresholdSeconds = 100
	defaultSlowResponseCooldownSeconds          = 60
)

// SetSlowResponseCooldownConfig configures the fixed cooldown applied to a
// provider+model whose response took longer than the threshold.
func SetSlowResponseCooldownConfig(enabled bool, thresholdSeconds, cooldownSeconds int, skipSingleCandidate bool) {
	slowResponseCooldownEnabled.Store(enabled)
	slowResponseCooldownThresholdSeconds.Store(int64(thresholdSeconds))
	slowResponseCooldownSeconds.Store(int64(cooldownSeconds))
	slowResponseCooldownSkipSingleCandidate.Store(skipSingleCandidate)
}

func slowResponseCooldownPolicy() (enabled bool, threshold time.Duration, cooldown time.Duration, skipSingleCandidate bool) {
	thresholdSeconds := int(slowResponseCooldownThresholdSeconds.Load())
	if thresholdSeconds <= 0 {
		thresholdSeconds = defaultSlowResponseCooldownThresholdSeconds
	}
	cooldownSeconds := int(slowResponseCooldownSeconds.Load())
	if cooldownSeconds <= 0 {
		cooldownSeconds = defaultSlowResponseCooldownSeconds
	}
	return slowResponseCooldownEnabled.Load(), time.Duration(thresholdSeconds) * time.Second, time.Duration(cooldownSeconds) * time.Second, slowResponseCooldownSkipSingleCandidate.Load()
}
