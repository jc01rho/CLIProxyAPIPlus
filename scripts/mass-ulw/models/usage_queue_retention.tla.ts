// Model of internal/redisqueue/queue.go: Enqueue -> publishToSubscribers ->
// enqueue (retention) -> PopOldest, plus consumer Buffer reads.
// Bounds: one subscriber, subscriber buffer capacity 1, at most 2 enqueued records.
// The subscriber is dropped on overflow exactly like publishToSubscribers deletes a
// full subscriber and reports delivered=false so Enqueue keeps the record in the queue.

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
