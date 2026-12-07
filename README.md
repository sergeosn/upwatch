# upwatch

Self-hosted website uptime monitor: register HTTP(S) URLs through a REST API and upwatch checks each one on its own interval and tracks whether it is up or down.

[![CI](https://github.com/sergeosn/upwatch/actions/workflows/ci.yml/badge.svg)](https://github.com/sergeosn/upwatch/actions/workflows/ci.yml)
[![Go version](https://img.shields.io/github/go-mod/go-version/sergeosn/upwatch)](go.mod)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![Go Report Card](https://goreportcard.com/badge/github.com/sergeosn/upwatch)](https://goreportcard.com/report/github.com/sergeosn/upwatch)

> [!WARNING]
> **Stage 1 build — do not expose to untrusted users.**
> There is no SSRF protection yet: anyone who can reach the API can make the
> service send requests to internal addresses. There is no API authentication
> either. Run it only on a trusted network.

## Features

- REST API to add sites, list them (filter by status or enabled, cursor pagination) and get one site with its last check.
- Each site is checked with an HTTP `GET` on its own interval (default 60 s) and timeout (default 10 s).
- Status `unknown` / `up` / `down` with hysteresis: 3 failures in a row to go down, 2 successes to come back up.
- Every check is stored: time, HTTP status code, response time and a classified error kind.
- Database-driven scheduler (`FOR UPDATE SKIP LOCKED`) with a bounded worker pool.
- Errors as RFC 9457 `application/problem+json`.
- Configuration from defaults, an optional YAML file and `UPWATCH_*` environment variables.
- Embedded database migrations, applied on start or with `upwatch migrate`.
- Graceful shutdown: in-flight checks and requests finish within one deadline.
- Single static binary in a distroless, non-root image; `/healthz` and `/readyz` probes.

## Architecture

```mermaid
flowchart LR
    client([API client]) -->|REST /api/v1| api[HTTP API<br/>internal/httpapi]
    api -->|SiteRepository| db[(PostgreSQL)]

    subgraph core[Monitoring core]
        sched[Scheduler<br/>tick loop] -->|Job| pool[Worker pool<br/>WORKER_COUNT]
        pool -->|Check| chk[Checker]
        pool -->|CheckResult| mon[Monitor<br/>Evaluate + Processor]
    end

    sched -->|ClaimDue / Release| db
    chk -->|HTTP GET| target([Monitored sites])
    mon -->|RecordResult: one tx<br/>check + site| db
```

Every `SCHEDULER_TICK` the scheduler claims the sites whose `next_check_at` has passed and hands them to the worker pool.
A worker runs the HTTP check, and the monitor applies the thresholds to decide the new status.
The check row and the updated site are written in one transaction, so status and history never disagree.
Telegram notifications through a transactional outbox arrive in a later stage.

## Quick start

You need Docker with Compose v2. The `curl` commands use [`jq`](https://jqlang.org/) only to pretty-print; drop `| jq` if you don't have it.

```bash
git clone https://github.com/sergeosn/upwatch.git && cd upwatch
cp .env.example .env
docker compose up -d
```

The first run builds the image; after pulling new code, use `docker compose up -d --build` (or `make up`) to rebuild it.
Wait until the service is ready:

```bash
until curl -sf localhost:8080/readyz; do sleep 1; done
```

Add a site:

```bash
curl -s -X POST localhost:8080/api/v1/sites -H 'Content-Type: application/json' -d '{"url":"https://example.com","interval_seconds":30}' | jq
```

After a couple of seconds the first check has run: the site shows `"status": "up"` and `last_check` is filled:

```bash
curl -s localhost:8080/api/v1/sites/1 | jq
```

List all sites, or only those that are down:

```bash
curl -s localhost:8080/api/v1/sites | jq
```

```bash
curl -s 'localhost:8080/api/v1/sites?status=down' | jq
```

Stop the stack (`docker compose down -v` also deletes the database):

```bash
docker compose down
```

## Configuration

Every setting is an environment variable `UPWATCH_<NAME>` or a lower-case key in a YAML file passed with `-config` (or `UPWATCH_CONFIG_FILE`).
Precedence: default < YAML file < environment. Durations use Go syntax (`500ms`, `30s`, `1h`).
[`.env.example`](.env.example) and [`config.example.yaml`](config.example.yaml) list every setting with its default; the full reference with constraints is [SPEC.md §11](SPEC.md#11-configuration).
An invalid value stops startup with exit code 2 and a list of every invalid key.

| Name | Default | Description |
|------|---------|-------------|
| `DATABASE_URL` | — (required) | PostgreSQL DSN, e.g. `postgres://upwatch:upwatch@postgres:5432/upwatch?sslmode=disable` |
| `HTTP_ADDR` | `:8080` | API and health probe listener |
| `HTTP_READ_HEADER_TIMEOUT` / `HTTP_READ_TIMEOUT` / `HTTP_WRITE_TIMEOUT` / `HTTP_IDLE_TIMEOUT` | `5s` / `10s` / `30s` / `60s` | HTTP server timeouts |
| `DB_MAX_CONNS` | `10` | Connection pool size (2–100) |
| `DB_CONNECT_TIMEOUT` | `30s` | How long to retry the first database connection |
| `MIGRATE_ON_START` | `true` | Apply migrations when `serve` starts |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error` |
| `LOG_FORMAT` | `json` | `json` or `text` |
| `SCHEDULER_TICK` | `1s` | How often due sites are claimed (100ms–10s) |
| `WORKER_COUNT` | `50` | Concurrent checks (1–500) |
| `DEFAULT_INTERVAL` | `60s` | Check interval for a site created without one |
| `MIN_INTERVAL` / `MAX_INTERVAL` | `30s` / `1h` | Allowed range of a site's interval |
| `DEFAULT_TIMEOUT` / `MAX_TIMEOUT` | `10s` / `30s` | Default and maximum check timeout |
| `CHECK_RETRIES` | `1` | Extra attempts after a timeout, DNS or connection error or a 5xx response (0–3) |
| `CHECK_RETRY_DELAY` | `2s` | Pause between attempts (0–10s). With retries, `timeout × (1 + retries) + retries × delay` must fit in the interval |
| `CHECK_MAX_REDIRECTS` | `5` | Redirects followed per check (0–10) |
| `CHECK_MAX_BODY_BYTES` | `1048576` | Response body bytes read per check |
| `FAILURE_THRESHOLD` | `3` | Consecutive failures before a site is `down` |
| `RECOVERY_THRESHOLD` | `2` | Consecutive successes before a `down` site is `up` again |
| `SHUTDOWN_TIMEOUT` | `30s` | Deadline for graceful shutdown |

## Development

Prerequisites: Go 1.25, Docker (for integration and e2e tests, and the compose stack), [golangci-lint](https://golangci-lint.run/) v2.

Run `make` to list every target. The main ones:

| Target | What it does |
|--------|--------------|
| `make build` | Build `bin/upwatch` with version information |
| `make run ARGS=version` | Build and run the local binary |
| `make lint` / `make fmt` | Run golangci-lint / format the code |
| `make test` | Unit tests with the race detector |
| `make test-integration` | Unit + integration tests against Postgres in testcontainers (needs Docker) |
| `make test-e2e` | End-to-end tests: the whole app in-process against Postgres (needs Docker) |
| `make test-all` | All three test levels |
| `make cover` / `make cover-check` | Coverage report in `coverage/` / check the coverage gates |
| `make migrate-up` / `make migrate-down` | Apply / roll back migrations (needs `UPWATCH_DATABASE_URL`) |
| `make docker-build` | Build the `upwatch:dev` image |
| `make up` / `make down` / `make logs` | Start (and wait for) / stop / follow the compose stack |

Test levels:

- **Unit** (`make test`): no external services; time-based loops use `testing/synctest`.
- **Integration** (`make test-integration`, build tag `integration`): the storage layer and app wiring against a real `postgres:17-alpine` container.
- **End-to-end** (`make test-e2e`, build tag `e2e`): the full application with a fake target server, covering checks, status transitions, scheduling cadence and graceful shutdown.

The binary also has a small CLI: `upwatch serve` (default), `upwatch migrate up|down|status`, `upwatch healthcheck` (used by the Docker `HEALTHCHECK`) and `upwatch version`.

## License

[MIT](LICENSE)
