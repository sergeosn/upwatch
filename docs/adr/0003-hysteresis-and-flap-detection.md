# 3. Hysteresis thresholds and incident-based flap detection

- Status: accepted
- Date: 2026-12-07
- Requirements: FR-16, FR-17, FR-18, FR-19, NFR-14, NFR-18
- SPEC: [§8.4 Status state machine](../../SPEC.md#84-status-state-machine),
  [§8.5 Result processing transaction](../../SPEC.md#85-result-processing-transaction),
  [§8.6 Flapping protection](../../SPEC.md#86-flapping-protection),
  [§6.3 `incidents`](../../SPEC.md#63-incidents), [§6.5 Relationships](../../SPEC.md#65-relationships),
  [§9.1 When notifications are created](../../SPEC.md#91-when-notifications-are-created)

## Context and problem statement

A single failed request does not mean a site is down: networks drop packets, deploys restart servers. A site that
really is unstable can also switch between up and down every few minutes. Notifying on every check result, or even on
every status change, would spam the single Telegram chat and train the operator to ignore it. How do we derive a site
status and decide when to notify, so that real outages are reported quickly and noise is suppressed?

## Decision drivers

- **No alert on a single blip**; a real outage is still reported within a bounded time (NFR-18: 203 s with defaults).
- **A flapping site produces a bounded number of messages**, and the operator is told when it settles.
- **The history stays complete**: incidents are recorded even when notifications are suppressed.
- **Deterministic and testable**: the decision logic must be a pure function covered by table tests
  (`internal/monitor` ≥ 95 % coverage, NFR-14).
- **No extra schema** beyond what the incident history already needs.

## Considered options

1. **Notify on every failed / recovered check.**
2. **Hysteresis only** — `FAILURE_THRESHOLD` consecutive failures to go down, `RECOVERY_THRESHOLD` consecutive
   successes to come up.
3. **Hysteresis + flap detection derived from incidents** — option 2, plus a "flapping" mode entered when the number
   of transitions in `FLAP_WINDOW` reaches `FLAP_THRESHOLD`, with transitions counted from the `incidents` table.
4. **Hysteresis + flap detection with a separate transitions table or a weighted flap score** (Nagios-style).

## Decision outcome

Chosen option: **3, hysteresis plus flap detection derived from incidents**, because it gives two independent layers
of noise reduction without new tables, and keeps the decision a pure function.

- **Hysteresis (§8.4).** Counters update first (success resets failures and vice versa; `streak_started_at` marks the
  first check of a streak). The status changes when a counter reaches its threshold (defaults: 3 failures down,
  2 successes up). Conditions use `≥`, so lowering a threshold between restarts cannot leave a site stuck, and a
  transition still happens once per streak. `unknown → up` is silent; `unknown → down` notifies.
- **Flap detection (§8.6).** When a check causes a transition, `transitions = count(incidents started in the window)
  + count(incidents recovered in the window)` (§6.5). If the site is not flapping and `transitions + 1 ≥
  FLAP_THRESHOLD` (default 4 in 30 min), it becomes flapping and the notification is `flapping_start` instead of
  `down`/`up`. While flapping, transitions are silent. The first check without a transition after
  `FLAP_WINDOW` of stable status clears the flag and sends `flapping_end` with the current status.
  `FLAP_THRESHOLD = 0` disables it.
- **One pure function.** `monitor.Evaluate(policy, state, result, transitionsInWindow) Decision`
  (`internal/monitor/evaluate.go`) returns the next state, the incident action and at most one notification kind.
  The processor runs it inside the result transaction, with the site row locked, so the decision and its effects
  commit together ([ADR 0002](0002-transactional-outbox.md)).

### Consequences

- Good: a single blip never notifies; a flapping site sends at most one `flapping_start` and one `flapping_end`
  per episode, plus the messages before the threshold is reached.
- Good: incidents are recorded whether or not the site is flapping, so `/incidents` and `/uptime` stay accurate.
- Good: no transitions table: the count is a small indexed query on `incidents`, run only when flap detection is on.
- Good: every row of the transition table and every threshold boundary is covered by table-driven unit tests with a
  fake clock; the e2e test checks DOWN after exactly 3 failures and UP after exactly 2 successes (FR-16 AC2).
- Bad: detection is slower than "notify on first failure": with defaults, up to 203 s from the first failure to the
  committed `down` notification (NFR-18).
- Bad: thresholds are global, not per site (Q-4).
- Bad: `flapping_end` is only evaluated when a check runs; a paused site keeps its flag until it is checked again.
- Bad: the transition count depends on incident history, so deleting incidents (not possible through the API;
  incidents are kept forever, A-7) would change flap decisions.

## Pros and cons of the options

### 1. Notify on every failed / recovered check

- Good: fastest detection, trivial logic.
- Bad: a single dropped request pages the operator; unusable in practice.

### 2. Hysteresis only

- Good: removes single-blip noise, simple.
- Bad: a site that fails 3 times, recovers twice, fails 3 times … still sends a message every few minutes.

### 3. Hysteresis + flap detection from incidents

- Good: two layers, no new table, pure and testable, one notification per check at most.
- Bad: more rules to explain; flap state is cleared lazily on the next check.

### 4. Separate transitions table or weighted flap score

- Good: a score can react more smoothly to partial instability.
- Bad: duplicates information the incidents already hold, needs its own retention, and a weighted score is harder
  to explain in a message and to test at exact boundaries.

## More information

- Message templates for the four kinds: [SPEC §9.3](../../SPEC.md#93-message-format).
- Worked example of a flapping episode: end of [SPEC §8.6](../../SPEC.md#86-flapping-protection).
