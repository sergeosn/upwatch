# Load test report

This report records the measurements that prove NFR-1 (capacity), NFR-2 (resource usage) and NFR-3 (API latency)
of SPEC §4.1. The test is `test/load` (build tag `load`, SPEC §13.4) and runs with `make loadtest`.

**Result: every threshold is met. No tuning was needed.**

| Field   | Value |
|---------|-------|
| Date    | 2026-12-07 |
| Commit  | `c840bbc` (T-64), with no code changes since |
| Command | `make loadtest` (full run: `LOAD_DURATION` unset, so the window is 10 minutes) |

## 1. Environment

The test ran twice on the same host. The Linux run is the run of record: it matches the NFR machine shape and is the
only one that can read peak RSS from `/proc`.

| | Run of record (Linux, 2 vCPU / 4 GiB) | Cross-check (macOS host) |
|---|---|---|
| Host | Apple M2, 8 cores, 16 GiB, Docker Desktop 27.4.0 | same |
| Where the test and the app run | `golang:1.26-bookworm` container, `linux/arm64`, limited with `--cpus=2 --memory=4g --memory-swap=4g` (cgroup `cpu.max` = `200000 100000`, `memory.max` = 4 GiB) | directly on macOS, `darwin/arm64` |
| Go | go1.26.11 (the `toolchain` line of `go.mod`) | go1.27.4 |
| PostgreSQL | `postgres:17-alpine` started by testcontainers (a sibling container, reached through `host.docker.internal`) | same |
| Peak RSS | measured (`/proc/<pid>/status` `VmHWM`) | not measured (no `/proc` on macOS) |

How the Linux run was started (from the repository root; the Docker socket is mounted so testcontainers can start
PostgreSQL):

```bash
docker run --rm --cpus=2 --memory=4g --memory-swap=4g \
  -v "$PWD":/src:ro -w /src \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -e TESTCONTAINERS_HOST_OVERRIDE=host.docker.internal \
  -e TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE=/var/run/docker.sock \
  -e GOFLAGS=-buildvcs=false \
  golang:1.26-bookworm make loadtest
```

The 2-vCPU / 4 GiB limit applies to the whole test container: the upwatch process, the stub target and the test
driver share it. PostgreSQL runs outside the limit. The Go runtime reads the cgroup CPU limit, so the app runs with
`GOMAXPROCS=2` even though the host has 8 cores (the report's "8 CPUs" is `runtime.NumCPU`).

The same test can also run on a GitHub-hosted runner: start the `CI` workflow by hand (`workflow_dispatch`, input
`load_duration`, default `10m`). The report is then uploaded as the `loadtest-report` artifact.

## 2. Configuration

The app runs as a subprocess built from `./cmd/upwatch` without `-race`, configured only through `UPWATCH_*`
variables (so `config.Load` checks every value):

| Key | Value | Note |
|-----|-------|------|
| `WORKER_COUNT` | 50 | NFR-1 |
| `DB_MAX_CONNS` | 10 | default |
| `MAX_SITES` | 1000 | so the 1000 sites fit |
| `SSRF_ALLOW_PRIVATE` | `true` | the stub target listens on 127.0.0.1 |
| `SHUTDOWN_TIMEOUT` | 10s | |
| `SCHEDULER_TICK` | 1s | default |
| everything else | default (SPEC §11) | |

Scenarios:

- **NFR-1 / NFR-2 (`TestCapacity`):** a stub target answers `200` after 200 ms. 1000 sites with interval 60 s are
  created through `POST /api/v1/sites`, spread evenly over one minute (the ramp) so that their `next_check_at` values
  are spread over the interval. Measurements cover the 10-minute window after the ramp. `/metrics` is read every
  5 s to track the peak number of DB connections.
- **NFR-3 (`TestAPILatency`):** 1000 sites and 43 200 checks for one site (30 days at 60 s, every 50th check failed)
  are inserted with `COPY`, followed by `ANALYZE`. The seeded sites are not due for a day, so the scheduler stays idle.
  10 concurrent clients run for 60 s, alternating `GET /api/v1/sites?limit=50` and
  `GET /api/v1/sites/{id}/uptime?period=30d`.

## 3. Results

### NFR-1: capacity

| Measurement | Linux 2 vCPU / 4 GiB | macOS | Limit | Result |
|-------------|---------------------:|------:|-------|--------|
| Scheduler lag p99 (`upwatch_scheduler_lag_seconds`, window only) | 0.987 s | 0.945 s | ≤ 2 s | ok |
| Checks per site in the 10-minute window (min / max) | 9 / 10 | 10 / 10 | 9–11 | ok |
| Checks with `error_kind` other than `none` (whole run) | 0 | 0 | 0 | ok |
| Scheduler skipped ticks (whole run) | 0 | 0 | — | — |

### NFR-2: resource usage

| Measurement | Linux 2 vCPU / 4 GiB | macOS | Limit | Result |
|-------------|---------------------:|------:|-------|--------|
| Peak RSS (`VmHWM`) | 30.4 MiB | not measured | ≤ 150 MiB | ok |
| Average CPU (`process_cpu_seconds_total` delta / window) | 0.013 cores | 0.015 cores | ≤ 0.5 cores | ok |
| Max DB pool connections (`upwatch_db_pool_conns{state="total"}`) | 10 | 10 | ≤ 10 (`DB_MAX_CONNS`) | ok |

### NFR-3: API latency

| Endpoint | Requests (Linux) | p50 | p95 | p99 | max | Limit (p95) | Result |
|----------|-----------------:|----:|----:|----:|----:|-------------|--------|
| `GET /api/v1/sites?limit=50` | 34 559 | 3.3 ms | 7.8 ms | 10.5 ms | 134 ms | ≤ 50 ms | ok |
| `GET /api/v1/sites/{id}/uptime?period=30d` | 34 556 | 12.8 ms | 20.9 ms | 26.0 ms | 146.3 ms | ≤ 150 ms | ok |
| Failed requests | 0 | | | | | 0 | ok |

macOS cross-check: p95 7.6 ms (list) and 22.6 ms (uptime), 0 failed requests.

## 4. Reading the numbers

- **Scheduler lag.** The scheduler claims due sites once per `SCHEDULER_TICK` (1 s), so a check can start up to one
  tick after its `next_check_at`. The p99 near 1 s is that tick, not queueing: the value is interpolated inside the
  0.5–1 s histogram bucket (bounds `0.1, 0.25, 0.5, 1, 2, 5, …`), and no tick was skipped. Lowering `SCHEDULER_TICK`
  would lower the lag at the cost of more claim queries; the 2 s limit does not call for it.
- **Checks per site.** One site had 9 checks in the Linux run: the window is 10 minutes of wall time and a site's
  10th check can fall just after the window ends. Both 9 and 10 are inside the 9–11 band of NFR-1.
- **Worker headroom.** 1000 sites / 60 s is about 17 checks per second; at 200 ms each that keeps about 3.3 of the
  50 workers busy on average.
- **DB connections.** The pool reached `DB_MAX_CONNS` (10) but did not exceed it, which is what NFR-2 asks. Reaching the limit
  did no visible harm: lag stayed within one tick and no check failed.
- **CPU and memory** are far below the limits (about 3 % of the CPU limit, 20 % of the memory limit).

## 5. Tuning

None. Every threshold passed on the first full run, so no code, query, index or configuration was changed.
