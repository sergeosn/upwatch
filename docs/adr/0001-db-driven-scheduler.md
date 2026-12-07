# 1. Database-driven scheduler with `next_check_at` and `FOR UPDATE SKIP LOCKED`

- Status: accepted
- Date: 2026-12-07
- Requirements: FR-10, NFR-1, NFR-2, NFR-4, NFR-6, NG-6, A-3
- SPEC: [§5.4 Data flow](../../SPEC.md#54-data-flow-scheduler--notification),
  [§6.1 `sites`](../../SPEC.md#61-sites), [§8.1 Intervals and timeouts](../../SPEC.md#81-intervals-and-timeouts),
  [§8.2 Scheduling](../../SPEC.md#82-scheduling)

## Context and problem statement

upwatch checks every enabled site on its own interval (30 s – 3600 s). Something has to decide, for each site, when
its next check is due, and hand due sites to a bounded pool of `WORKER_COUNT` workers. The schedule must survive a
restart (`kill -9` included, NFR-4), must never run two checks of one site at the same time (FR-10 AC2), must keep up
with 1000 sites at a 60 s interval on a 2-vCPU machine (NFR-1), and must behave sensibly when PostgreSQL is briefly
unreachable (NFR-6). How should due checks be scheduled?

## Decision drivers

- **Durability.** The schedule is state; losing it on restart means a burst or a gap of checks.
- **No overlapping checks** of one site, even if a second instance is started by mistake.
- **Bounded concurrency.** The worker count, not the number of sites, limits outgoing requests and DB connections.
- **Simplicity and testability.** One source of truth that integration tests can inspect with SQL; no timer
  bookkeeping that has to be rebuilt on every create, update, pause or delete.
- **Performance.** Claiming must be cheap enough for ~17 checks/s (1000 sites / 60 s) with headroom.

## Considered options

1. **In-memory scheduler** — one timer (or a min-heap) per site, loaded from the DB at startup.
2. **Database-driven scheduler** — `sites.next_check_at` column, a 1 s tick that claims due rows with
   `UPDATE … FROM (SELECT … FOR UPDATE SKIP LOCKED)` and moves `next_check_at` forward in the same statement.
3. **External job queue** — a broker (Redis, NATS, a Postgres queue library) with delayed jobs.

## Decision outcome

Chosen option: **2, database-driven scheduler**, because it is the only option that is durable, overlap-safe and
dependency-free at the same time.

The scheduler wakes every `SCHEDULER_TICK` (1 s), computes `free = WORKER_COUNT − busy`, and, if `free > 0`, runs the
normative claim query of §8.2 with `LIMIT free`. The query sets `next_check_at = now + interval` for each claimed row
and returns the old due time, from which `upwatch_scheduler_lag_seconds` is observed. Capacity is reserved before
claiming, so handing a job to a worker never blocks. If all workers are busy the tick is skipped
(`upwatch_scheduler_skipped_ticks_total`) and due sites stay due. The budget rule of §8.1 (timeout × attempts + retry
delays < interval) guarantees a site's check finishes before it is due again. The query lives in
`internal/storage/postgres/jobs.go`; the loop lives in `internal/scheduler`.

### Consequences

- Good: the schedule is in the database, so a restart resumes exactly where it stopped; overdue sites are claimed
  at once and drained at `WORKER_COUNT / average check duration` checks/s.
- Good: `FOR UPDATE SKIP LOCKED` makes concurrent claimers take disjoint rows (FR-10 AC2 is tested with two claimers
  and 100 due sites). Multi-replica is not a goal (NG-6), but a second instance cannot double-check a site.
- Good: create, update, pause, resume and delete need no scheduler call: they only write `sites` rows
  (`enabled`, `interval_seconds`, `next_check_at`).
- Good: when the DB is down, the claim fails, the tick logs one ERROR and no check starts; checks resume on the
  next successful tick without a restart (NFR-6).
- Good: measured in the load test ([docs/loadtest.md](../loadtest.md)) with 1000 sites at 60 s, 50 workers,
  2 vCPU / 4 GiB: scheduler lag p99 **0.987 s** (limit 2 s), 9–10 checks per site in 10 minutes (band 9–11), 0 skipped
  ticks, average CPU **0.013 cores**, peak RSS **30.4 MiB**, DB pool at most **10** connections.
- Bad: a check can start up to one tick (1 s) after its due time; the lag p99 above is that tick. Lowering
  `SCHEDULER_TICK` trades lag for more claim queries.
- Bad: one claim query per second even when nothing is due. It uses the partial index `sites_due_idx`
  (`next_check_at WHERE enabled`) and costs little, but it is not zero.
- Bad: no jitter. Sites created at the same moment stay in phase; this is accepted because real sites are created
  at different times (§8.2).

## Pros and cons of the options

### 1. In-memory scheduler

- Good: no polling, precise timing, no DB round trip per tick.
- Bad: the schedule is lost on restart and has to be rebuilt; every write to `sites` must also notify the scheduler,
  which couples the HTTP API to the scheduler and adds race conditions (update while a timer fires).
- Bad: nothing stops two processes from checking the same site.

### 2. Database-driven scheduler

- Good: durable, overlap-safe, observable with plain SQL, no new dependency.
- Bad: tick granularity adds up to one tick of lag; constant light DB load.

### 3. External job queue

- Good: mature retry and delay features.
- Bad: a new service in `docker compose` or a new direct dependency (NFR-15, see
  [ADR 0005](0005-minimal-dependencies.md)); two sources of truth (queue and `sites` table) that must be kept
  in sync on every site change.

## More information

- Claim query: `internal/storage/postgres/jobs.go`; tick loop and pool: `internal/scheduler`.
- The same `SKIP LOCKED` pattern is used by the notification dispatcher, see
  [ADR 0002](0002-transactional-outbox.md).
