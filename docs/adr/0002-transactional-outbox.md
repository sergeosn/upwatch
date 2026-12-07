# 2. Transactional outbox for Telegram notifications

- Status: accepted
- Date: 2026-12-07
- Requirements: FR-15 AC2, FR-19, FR-20, FR-21, NFR-4, NFR-5, NFR-9, A-1, A-8
- SPEC: [§6.4 `notifications` (outbox)](../../SPEC.md#64-notifications-outbox),
  [§8.5 Result processing transaction](../../SPEC.md#85-result-processing-transaction),
  [§9.1 When notifications are created](../../SPEC.md#91-when-notifications-are-created),
  [§9.2 Delivery (dispatcher)](../../SPEC.md#92-delivery-dispatcher),
  [§9.4 Behavior when Telegram is unavailable](../../SPEC.md#94-behavior-when-telegram-is-unavailable)

## Context and problem statement

When a site goes DOWN or comes back UP, the operator gets a Telegram message. The state change is written to
PostgreSQL (check row, site status, incident); the message goes to an external HTTP API that can be slow, rate-limited
(429) or down for minutes. The process itself can be killed at any moment. How do we make sure that every committed
state change produces its message, that no message is sent for a change that was rolled back, and that a Telegram
outage never blocks monitoring?

## Decision drivers

- **No lost notifications** across Telegram outages and process crashes (NFR-4, NFR-5).
- **No phantom notifications** for state changes that did not commit.
- **Monitoring is never blocked** by notification delivery (§9.4).
- **Message order matters** more than throughput: there is one chat (A-1).
- **Testability**: retries, backoff and expiry must be testable with a fake clock and a fake Telegram server.
- **No new infrastructure or dependency** (NFR-15).

## Considered options

1. **Direct call** — the worker calls Telegram right after the result transaction commits.
2. **In-memory queue** — the worker pushes the message to a buffered channel that a sender goroutine drains.
3. **Transactional outbox** — the worker inserts a `notifications` row (`state = pending`) in the same transaction as
   the state change; a single dispatcher delivers pending rows in `id` order.
4. **Message broker** — publish to a broker and let a consumer send to Telegram.

## Decision outcome

Chosen option: **3, transactional outbox**, because it makes "state changed" and "message must be sent" one atomic
fact, which is what the durability and no-phantom drivers ask for.

The result transaction of §8.5 inserts the check, updates the site, opens or closes the incident and, when §9.1 says
so, inserts one `notifications` row with the message text already rendered (FR-19 AC2: renaming the site later does
not change the text). One dispatcher goroutine (`internal/notify/dispatcher.go`) loops: take the pending row with the
smallest `id` (`FOR UPDATE SKIP LOCKED`); if it is not due yet, wait `NOTIFY_POLL_INTERVAL`; otherwise check its age,
call `Notifier.Send` with `TELEGRAM_TIMEOUT`, and commit the outcome: `sent`, `pending` with
`next_attempt_at = now + backoff(attempts)` (5 s doubling to a 300 s cap, ±20 % jitter), `pending` with Telegram's
`retry_after` on 429, or `failed` on 400/401/403/404, after `NOTIFY_MAX_ATTEMPTS` (20) or after `NOTIFY_MAX_AGE`
(24 h). When Telegram is not configured, a log notifier takes its place (FR-23), so the same pipeline runs in demos.

### Consequences

- Good: a notification exists if and only if its state change committed (FR-15 AC2 is tested by forcing the
  transaction to fail and checking that no rows changed).
- Good: pending rows survive `kill -9` and are delivered after restart (E2E-4). With Telegram down for 10 minutes,
  every message is delivered within 6 minutes after it returns (NFR-5).
- Good: checks and state changes continue during an outage; only `upwatch_notifications_pending` grows.
- Good: strict FIFO keeps DOWN before UP for every site in the single chat.
- Bad: **at-least-once, not exactly-once.** If the process dies after Telegram accepted a message and before the
  `sent` update commits, the message is sent again after restart. This is accepted (A-8) and documented in the README.
- Bad: **head-of-line blocking.** A message in backoff delays all later messages (FR-21 AC5). Accepted because
  order matters more than throughput for one chat; the attempt and age limits bound the delay.
- Bad: the row lock is held during the HTTP call (at most `TELEGRAM_TIMEOUT`). Fine for one dispatcher, but the
  design does not scale to many dispatchers without changes (NG-6).
- Bad: a 1 s polling loop instead of push (`LISTEN/NOTIFY` was not needed at this volume).
- Neutral: Telegram errors contain the bot token in the URL; they are redacted to `bot<redacted>` before logging or
  storing in `last_error` (NFR-9).

## Pros and cons of the options

### 1. Direct call

- Good: simplest, lowest latency.
- Bad: a crash between commit and send loses the message; a slow Telegram blocks a worker and so delays checks;
  retries would have to live in the worker.

### 2. In-memory queue

- Good: decouples workers from Telegram latency.
- Bad: the queue is lost on crash or restart; a full buffer either blocks workers or drops messages.

### 3. Transactional outbox

- Good: atomic with the state change, durable, ordered, testable with plain SQL and a fake clock.
- Bad: at-least-once duplicates, head-of-line blocking, polling.

### 4. Message broker

- Good: delivery features out of the box.
- Bad: still needs an outbox (or two-phase commit) to be atomic with the Postgres write; adds a service and a
  dependency (NFR-15, [ADR 0005](0005-minimal-dependencies.md)).

## More information

- Which state changes enqueue which kind, and how flapping suppresses them: [ADR 0003](0003-hysteresis-and-flap-detection.md).
- Outbox queries: `internal/storage/postgres/outbox.go`; backoff: `internal/notify/backoff.go`.
