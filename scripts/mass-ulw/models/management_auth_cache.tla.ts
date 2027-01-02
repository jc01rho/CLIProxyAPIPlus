// Run: npx -y tla@0.0.37 scripts/mass-ulw/models/management_auth_cache.tla.ts -workers auto
// Model of internal/api/handlers/management/auth_cache.go verify(): digest cache,
// one coalesced in-flight bcrypt lookup, and SetConfig/ConfigV8 invalidation.
// Bounds: two requests, two secret hashes h1/h2, provided secrets s1|s2|bad.
// A secret is valid only for its hash (s1 for h1, s2 for h2). A request verifies
// against the hash active when it starts, so a request that started before a
// rotation can still be accepted for its starting hash, while the entry it
// would cache must not survive the rotation that cleared the cache.
// The 64-entry cap and the TTL clock are not modeled.

type Hash = "h1" | "h2";
type Provided = "s1" | "s2" | "bad";
type Digest = "h1:s1" | "h1:s2" | "h1:bad" | "h2:s1" | "h2:s2" | "h2:bad";
type ReqState = "idle" | "owner" | "waiter" | "accepted" | "rejected";
type CacheEntry = { digest: Digest; generation: 0 | 1 | 2 };

let secretHash: Hash = "h1";
let generation: 0 | 1 | 2 = 0;
let cache: CacheEntry[] = [];
let inflightDigest: Digest | "none" = "none";
let inflightOk = false;
let inflightGen: 0 | 1 | 2 = 0;
let inflightDone = false;
let r1Hash: Hash | "none" = "none";
let r1Provided: Provided = "bad";
let r1Req: ReqState = "idle";
let r2Hash: Hash | "none" = "none";
let r2Provided: Provided = "bad";
let r2Req: ReqState = "idle";

const digestFor = (hash: Hash, provided: Provided): Digest => {
  if (hash === "h1") {
    return provided === "s1" ? "h1:s1" : provided === "s2" ? "h1:s2" : "h1:bad";
  }
  return provided === "s1" ? "h2:s1" : provided === "s2" ? "h2:s2" : "h2:bad";
};

const isValid = (hash: Hash, provided: Provided): boolean =>
  (hash === "h1" && provided === "s1") || (hash === "h2" && provided === "s2");

const cacheHas = (digest: Digest): boolean => {
  for (const entry of cache) {
    if (entry.digest === digest) return true;
  }
  return false;
};

const cacheEntriesCurrentGeneration = (): boolean => {
  for (const entry of cache) {
    if (entry.generation !== generation) return false;
  }
  return true;
};

export const rotateSecret = (nextHash: Hash) => {
  if (nextHash === secretHash) return;
  if (generation === 2) return;
  secretHash = nextHash;
  generation = generation === 0 ? 1 : 2;
  cache = [];
};

export const startVerify = (req: "r1" | "r2", provided: Provided) => {
  if (req === "r1" ? r1Req !== "idle" : r2Req !== "idle") return;
  const hash = secretHash;
  const digest = digestFor(hash, provided);
  if (req === "r1") {
    r1Hash = hash;
    r1Provided = provided;
  } else {
    r2Hash = hash;
    r2Provided = provided;
  }
  if (cacheHas(digest)) {
    if (req === "r1") {
      r1Req = "accepted";
    } else {
      r2Req = "accepted";
    }
    return;
  }
  if (inflightDigest === digest && !inflightDone) {
    if (req === "r1") {
      r1Req = "waiter";
    } else {
      r2Req = "waiter";
    }
    return;
  }
  if (inflightDigest !== "none" && !inflightDone) return;
  inflightDigest = digest;
  inflightOk = isValid(hash, provided);
  inflightGen = generation;
  inflightDone = false;
  if (req === "r1") {
    r1Req = "owner";
  } else {
    r2Req = "owner";
  }
};

export const finishVerify = () => {
  if (inflightDigest === "none" || inflightDone) return;
  inflightDone = true;
  if (inflightOk && inflightGen === generation && !cacheHas(inflightDigest)) {
    cache = [...cache, { digest: inflightDigest, generation: inflightGen }];
  }
  if (inflightOk) {
    if (r1Req === "owner" || r1Req === "waiter") r1Req = "accepted";
    if (r2Req === "owner" || r2Req === "waiter") r2Req = "accepted";
  } else {
    if (r1Req === "owner" || r1Req === "waiter") r1Req = "rejected";
    if (r2Req === "owner" || r2Req === "waiter") r2Req = "rejected";
  }
};

export const clearInflight = () => {
  if (inflightDigest === "none" || !inflightDone) return;
  inflightDigest = "none";
  inflightDone = false;
};

const acceptedOnlyWithValidSecret = (req: ReqState, hash: Hash | "none", provided: Provided): boolean => {
  if (req !== "accepted") return true;
  if (hash === "none") return false;
  return isValid(hash, provided);
};

// A wrong management secret is never accepted or cached, and no cached entry
// survives a secret rotation.
export const onlyValidSecretsAccepted = () =>
  acceptedOnlyWithValidSecret(r1Req, r1Hash, r1Provided) &&
  acceptedOnlyWithValidSecret(r2Req, r2Hash, r2Provided) &&
  cacheEntriesCurrentGeneration();
