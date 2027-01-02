// Model of sdk/cliproxy/auth/session_cache.go authModelReleaseTracker after the
// per-auth eviction fix: trimming an auth's oldest record raises only that
// auth's evictedMaxEpoch; the tracker-wide epoch is reserved for whole-entry
// LRU eviction. maxRecordsPerAuth stays at 2 to keep the state space small
// (the Go code uses 16 with the same logic). Auth B never releases a model, so
// any release knowledge that blocks B must come from a tracker-wide epoch.

type ReleaseRecord = { epoch: 1 | 2 | 3 | 4 | 5; model: "m" };

const maxRecordsPerAuth = 2;

let recordsA: ReleaseRecord[] = [];
let evictedMaxEpochA = 0;
let trimmedA = false;
let trackerEvictedMaxEpoch = 0;

export const releaseA = (epoch: 1 | 2 | 3 | 4 | 5) => {
  const next: ReleaseRecord[] = [...recordsA, { epoch, model: "m" }];
  if (next.length > maxRecordsPerAuth) {
    const dropped = next[0];
    if (dropped.epoch > evictedMaxEpochA) {
      evictedMaxEpochA = dropped.epoch;
    }
    trimmedA = true;
    recordsA = next.slice(1);
    return;
  }
  recordsA = next;
};

const releasedAfterB = (minEpoch: number) => {
  if (trackerEvictedMaxEpoch > minEpoch) {
    return true;
  }
  return false;
};

const releasedAfterA = (minEpoch: number) => {
  if (trackerEvictedMaxEpoch > minEpoch) {
    return true;
  }
  if (evictedMaxEpochA > minEpoch) {
    return true;
  }
  return false;
};

// A release recorded for auth A must never refuse an explicit session binding
// for auth B, which never released anything, while A keeps its conservative
// fallback once one of its own records has been dropped.
export const perAuthEvictionIsScoped = () =>
  !releasedAfterB(0) && (!trimmedA || releasedAfterA(0));
