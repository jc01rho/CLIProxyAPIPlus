// Model of internal/api/handlers/management/auth_cache.go: verify with a digest
// cache, one in-flight coalesced bcrypt lookup, and SetConfig/ConfigV8 invalidation.
// Bounds: two requests (r1g, r2g), two secret hashes (h1, h2), provided secret good|bad.
// A digest is the HMAC over the active secret hash and the provided secret, so each
// (hash, provided) pair has its own digest. Only successful verifications are cached.
// The model leaves out the 64-entry eviction cap and the TTL clock.

type Hash = "h1" | "h2";
type Provided = "good" | "bad";
type Digest = "h1:good" | "h2:good" | "h1:bad" | "h2:bad";
type ReqState = "idle" | "owner" | "waiter" | "accepted" | "rejected";

let secretHash: Hash = "h1";
let generation: 0 | 1 | 2 = 0;
let cache: Digest[] = [];
let inflightDigest: Digest | "none" = "none";
let inflightOk = false;
let inflightGen: 0 | 1 | 2 = 0;
let inflightDone = false;
let r1Provided: Provided = "good";
let r1Req: ReqState = "idle";
let r2Provided: Provided = "good";
let r2Req: ReqState = "idle";

const digestFor = (hash: Hash, provided: Provided): Digest => {
  if (hash === "h1") {
    return provided === "good" ? "h1:good" : "h1:bad";
  }
  return provided === "good" ? "h2:good" : "h2:bad";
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
  const digest = digestFor(secretHash, provided);
  if (cache.includes(digest)) {
    if (req === "r1") {
      r1Provided = provided;
      r1Req = "accepted";
    } else {
      r2Provided = provided;
      r2Req = "accepted";
    }
    return;
  }
  if (inflightDigest === digest && !inflightDone) {
    if (req === "r1") {
      r1Provided = provided;
      r1Req = "waiter";
    } else {
      r2Provided = provided;
      r2Req = "waiter";
    }
    return;
  }
  if (inflightDigest !== "none" && !inflightDone) return;
  inflightDigest = digest;
  inflightOk = provided === "good";
  inflightGen = generation;
  inflightDone = false;
  if (req === "r1") {
    r1Provided = provided;
    r1Req = "owner";
  } else {
    r2Provided = provided;
    r2Req = "owner";
  }
};

export const finishVerify = () => {
  if (inflightDigest === "none" || inflightDone) return;
  inflightDone = true;
  if (inflightOk && inflightGen === generation && !cache.includes(inflightDigest)) {
    cache = [...cache, inflightDigest];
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

const acceptedWithGoodOnly = (req: ReqState, provided: Provided) => req !== "accepted" || provided === "good";

const cacheHoldsGoodOnly = () => !cache.includes("h1:bad") && !cache.includes("h2:bad");

// A wrong management secret is never accepted, cached, or handed to a coalesced
// waiter, including across a secret rotation while a verification is in flight.
export const onlyValidSecretsAccepted = () =>
  acceptedWithGoodOnly(r1Req, r1Provided) && acceptedWithGoodOnly(r2Req, r2Provided) && cacheHoldsGoodOnly();
