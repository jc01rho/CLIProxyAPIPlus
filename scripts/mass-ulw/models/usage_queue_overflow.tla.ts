// Run: npx -y tla@0.0.37 scripts/mass-ulw/models/usage_queue_overflow.tla.ts -workers auto
// Model of internal/redisqueue/queue.go overflow retention: Enqueue ->
// publishToSubscribers drop of a full subscriber -> queue retention -> PopOldest,
// plus consumer buffer reads. Bounds: one subscriber, subscriber buffer capacity 1,
// at most 2 enqueued records. The TTL prune (pruneLocked) and the EnqueueError path
// are not modeled; this proves only that an overflowed subscriber's record is kept
// in the queue instead of being lost.

type Rec = 0 | 1;

const maxEnqueues = 2;

let produced: Rec[] = [];
let subscriberAlive = true;
let buffer: Rec[] = [];
let queue: Rec[] = [];
let done: Rec[] = [];

export const enqueue = (payload: Rec) => {
  if (produced.length >= maxEnqueues) return;
  produced = [...produced, payload];
  if (subscriberAlive && buffer.length < 1) {
    buffer = [...buffer, payload];
    return;
  }
  subscriberAlive = false;
  queue = [...queue, payload];
};

export const consume = () => {
  if (buffer.length === 0) return;
  const head = buffer[0];
  buffer = buffer.slice(1);
  done = [...done, head];
};

export const popOldest = () => {
  if (queue.length === 0) return;
  const head = queue[0];
  queue = queue.slice(1);
  done = [...done, head];
};

const count = (items: Rec[], value: Rec) => items.filter((item) => item === value).length;

const balanced = (value: Rec) =>
  count(produced, value) === count(buffer, value) + count(queue, value) + count(done, value);

// Every accepted usage record is delivered to a subscriber buffer, retained in
// the queue for PopOldest, or already consumed/popped; nothing is silently lost
// when a full subscriber is dropped.
export const recordsAreNeverLost = () => balanced(0) && balanced(1);
