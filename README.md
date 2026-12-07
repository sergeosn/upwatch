# upwatch

Self-hosted website uptime monitor: register HTTP(S) URLs through a REST API and upwatch checks each one on its own interval and tracks whether it is up or down.

[![CI](https://github.com/sergeosn/upwatch/actions/workflows/ci.yml/badge.svg)](https://github.com/sergeosn/upwatch/actions/workflows/ci.yml)
[![Go version](https://img.shields.io/github/go-mod/go-version/sergeosn/upwatch)](go.mod)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![Go Report Card](https://goreportcard.com/badge/github.com/sergeosn/upwatch)](https://goreportcard.com/report/github.com/sergeosn/upwatch)

## Features

- REST API for the full site lifecycle: create, list (filters, cursor pagination), get, update, pause/resume, delete; a configurable site limit.
- Each site is checked with an HTTP `GET` on its own interval and timeout; transient failures (timeout, DNS, connection, 5xx) are retried.
- Status `unknown` / `up` / `down` with hysteresis: 3 failures in a row to go down, 2 successes to come back up.
- Incidents and history: every outage is recorded from the first failed to the first successful check; paginated check and incident history, uptime percentage, downtime and p95 response time per period.
- Telegram notifications for DOWN/UP through a transactional outbox: retries with backoff, strict order, flapping protection, delivered after a crash or restart.
- SSRF protection: internal addresses are rejected at registration and blocked again at dial time.
- Database-driven scheduler (`FOR UPDATE SKIP LOCKED`) with a bounded worker pool.
- Errors as RFC 9457 `application/problem+json`; `X-Request-ID` on every response and one access log line per request.
- Configuration from defaults, an optional YAML file and `UPWATCH_*` environment variables; embedded migrations.
- Prometheus metrics at `/metrics` (checks, durations, transitions, notifications, HTTP requests, DB pool, per-site `up`); a Prometheus server is part of the compose stack.
- Optional bearer-token authentication for the API (`API_TOKEN`); health probes and metrics stay open.
- Data retention: old checks and delivered notifications are deleted in batches; incidents are kept.
- Survives database outages: the process keeps running, `/readyz` reports `503`, and checks resume when the database returns.
- Graceful shutdown; single static binary in a distroless, non-root image with `/healthz` and `/readyz` probes.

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
    mon -->|RecordResult: one tx<br/>check + site + incident + notification| db
    disp[Notification dispatcher<br/>internal/notify] -->|WithNextPending| db
    disp -->|sendMessage| tg([Telegram Bot API])
    ret[Retention job<br/>internal/retention] -->|delete in batches| db
    prom([Prometheus]) -->|scrape /metrics| api
```

Every `SCHEDULER_TICK` the scheduler claims the sites whose `next_check_at` has passed and hands them to the worker pool.
A worker runs the HTTP check, and the monitor applies the thresholds and flapping rules to decide the new status.
The check row, the updated site, any incident opened or closed by the transition and the rendered notification are written in one transaction, so status, history and the outbox never disagree.
A single dispatcher takes the oldest pending notification from the `notifications` outbox and sends it to Telegram (or to the log).
A failed send is retried with exponential backoff and blocks later messages, so they always arrive in order.
A retention job deletes expired checks and delivered notifications every `RETENTION_INTERVAL`, and Prometheus scrapes `/metrics` every 15 s.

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

Get the uptime report for the last 24 hours (`period` is `1h`, `24h`, `7d` or `30d`, or pass `from` and `to` in RFC 3339):

```bash
curl -s 'localhost:8080/api/v1/sites/1/uptime?period=24h' | jq
```

See the latest checks and the incident history:

```bash
curl -s 'localhost:8080/api/v1/sites/1/checks?limit=5' | jq
```

```bash
curl -s localhost:8080/api/v1/sites/1/incidents | jq
```

Pause a site (its status becomes `unknown` and it is not checked until resumed), then resume it:

```bash
curl -s -X PATCH localhost:8080/api/v1/sites/1 -H 'Content-Type: application/json' -d '{"enabled":false}' | jq
```

```bash
curl -s -X PATCH localhost:8080/api/v1/sites/1 -H 'Content-Type: application/json' -d '{"enabled":true}' | jq
```

Internal addresses are refused with `422` and `errors[0].code = "address_blocked"`:

```bash
curl -s -X POST localhost:8080/api/v1/sites -H 'Content-Type: application/json' -d '{"url":"http://127.0.0.1/"}' | jq
```

Delete a site with its checks and incidents (`204`; a second call returns `404`):

```bash
curl -si -X DELETE localhost:8080/api/v1/sites/1 | head -1
```

Stop the stack (`docker compose down -v` also deletes the database):

```bash
docker compose down
```

## Metrics and Prometheus

`GET /metrics` serves every metric of [SPEC.md §10](SPEC.md#10-prometheus-metrics) in the Prometheus text format; it needs no token.

```bash
curl -s localhost:8080/metrics | grep ^upwatch_
```

The main series:

| Metric | What it shows |
|--------|---------------|
| `upwatch_site_up{site_id}` | `1` = up, `0` = down, for every enabled site with a known status |
| `upwatch_checks_total{result, error_kind}` | Finished checks, by outcome and error kind |
| `upwatch_check_duration_seconds{result}` | Check duration histogram |
| `upwatch_state_transitions_total{to}` | Status changes to `up` / `down` |
| `upwatch_notifications_created_total{kind}` / `upwatch_notifications_send_total{kind, outcome}` | Notifications queued / send attempts |
| `upwatch_retention_deleted_total{table}` | Rows deleted by the retention job |
| `upwatch_http_requests_total{method, route, code}` / `upwatch_http_request_duration_seconds{method, route}` | API traffic |
| `upwatch_notifications_pending`, `upwatch_scheduler_lag_seconds`, `upwatch_workers_busy`, `upwatch_db_pool_conns{state}` | Backlog and saturation |

The compose stack runs Prometheus ([`deploy/prometheus/prometheus.yml`](deploy/prometheus/prometheus.yml)), which scrapes `upwatch:8080/metrics` every 15 s.
Check that the target is healthy (`"health":"up"` within about 30 s of startup):

```bash
curl -s localhost:9090/api/v1/targets | grep -o '"health":"[a-z]*"'
```

**Demo.** Open <http://localhost:9090>, enter `upwatch_site_up` and press *Execute*: every enabled site appears with `1` (up) or `0` (down).
Other useful queries: `sum by (error_kind) (rate(upwatch_checks_total{result="failure"}[5m]))` (failure rate by cause) and `histogram_quantile(0.95, sum by (le) (rate(upwatch_check_duration_seconds_bucket[5m])))` (p95 check duration).

## Authentication

By default the API is open and upwatch logs one `WARN` at startup: `API authentication disabled`.
To protect it, set `UPWATCH_API_TOKEN` in `.env` to a token of at least 32 characters and restart the stack:

```bash
sed -i.bak "s/^UPWATCH_API_TOKEN=.*/UPWATCH_API_TOKEN=$(openssl rand -hex 32)/" .env && rm .env.bak
```

```bash
docker compose up -d
```

Every `/api/v1` request then needs the header `Authorization: Bearer <token>`; without it, or with a wrong token, the answer is `401` with `code: "unauthorized"` and `WWW-Authenticate: Bearer`:

```bash
curl -si localhost:8080/api/v1/sites | head -1
```

```bash
curl -s localhost:8080/api/v1/sites -H "Authorization: Bearer $(grep ^UPWATCH_API_TOKEN= .env | cut -d= -f2)" | jq
```

`/healthz`, `/readyz` and `/metrics` never need the token, so probes and Prometheus keep working.
The token is compared in constant time, masked in the startup configuration summary and never logged; a token shorter than 32 characters stops startup with exit code 2.

## Data retention

Checks pile up quickly (a site checked every 30 s writes about 2 900 rows a day), so upwatch deletes old data:
every `RETENTION_INTERVAL` (default `1h`) it deletes checks and `sent`/`failed` notifications older than `RETENTION` (default `720h`, 30 days), `RETENTION_BATCH` rows per transaction.
Incidents and pending notifications are never deleted, so the incident history and the uptime report's `incident_count` and `downtime_seconds` survive, while check-based figures cover only the retained period.
Set `UPWATCH_RETENTION=0` to keep everything. Deleted rows are counted in `upwatch_retention_deleted_total{table}`.

## Telegram setup

upwatch sends a message when a site goes down, when it recovers, and when it starts or stops flapping.
Without Telegram settings the messages are written to the log instead, so everything works out of the box.

1. In Telegram, open [@BotFather](https://t.me/BotFather), send `/newbot` and follow the prompts. BotFather replies with the bot token, e.g. `123456789:AAE…`.
2. Find the chat ID:
   - **Private chat:** send any message to your new bot, then open `https://api.telegram.org/bot<token>/getUpdates` and copy `result[0].message.chat.id` (a positive number).
   - **Group:** add the bot to the group, send a message there and read the ID the same way (a negative number, e.g. `-1001234567890`).
   - **Public channel:** add the bot as an administrator and use the channel name, e.g. `@my_status_channel`.
3. Put both values into `.env` and restart the stack with `docker compose up -d`:

   ```bash
   UPWATCH_TELEGRAM_BOT_TOKEN=123456789:AAE…
   UPWATCH_TELEGRAM_CHAT_ID=-1001234567890
   ```

Set both variables or neither: setting only one stops startup with exit code 2.
The token is a secret; it is masked in the startup configuration summary and never appears in logs or errors.

**Log mode.** With both variables empty, each notification is one `INFO` log line with `"msg":"notification"`, `kind`, `site_id` and `text`:

```bash
docker compose logs upwatch | grep '"msg":"notification"'
```

**Messages.** Messages use Telegram HTML formatting; times are UTC:

```text
🔴 DOWN · Example API
https://api.example.com/health
Since: 2026-12-06 08:12:00 UTC
Reason: http_status: unexpected status 503
Failed checks: 3
```

```text
🟢 UP · Example API
https://api.example.com/health
Recovered: 2026-12-06 08:17:02 UTC
Downtime: 5m2s
```

A site that changes state `FLAP_THRESHOLD` times (default 4) within `FLAP_WINDOW` (default 30m) is *flapping*: one 🟠 FLAPPING message replaces the per-transition messages, and a 🔵 STABLE message follows once the site has not changed state for `FLAP_WINDOW`. Set `UPWATCH_FLAP_THRESHOLD=0` to turn this off.
A new site becoming `up`, pausing, resuming and deleting never send a message.

**Delivery guarantee.** Delivery is *at least once*. The notification is stored in the same transaction as the status change, so a crash or restart never loses it: the next process sends every pending message.
When Telegram is unavailable, a message is retried with exponential backoff (5 s doubling up to 5 min, `UPWATCH_NOTIFY_BACKOFF_*`) and later messages wait behind it.
A message is given up after `UPWATCH_NOTIFY_MAX_ATTEMPTS` (20) attempts, after `UPWATCH_NOTIFY_MAX_AGE` (24 h), or immediately when Telegram rejects it with `400`, `401`, `403` or `404` (for example a wrong token or chat ID); the reason is in `notifications.last_error`.
A message can be sent twice only if the process dies after Telegram accepted it but before upwatch recorded it as sent; the restarted process then sends it again.

**Try it.** Point a site at a server you can stop and watch the DOWN and UP messages arrive (in Telegram, or in the log in log mode).
The target runs on your machine, so allow internal addresses for this demo by adding `UPWATCH_SSRF_ALLOW_PRIVATE=true` to `.env` (don't keep it in production):

```bash
docker compose up -d --build
```

```bash
python3 -m http.server 9000 &
curl -s -X POST localhost:8080/api/v1/sites -H 'Content-Type: application/json' -d '{"url":"http://host.docker.internal:9000/","interval_seconds":30}' | jq
```

Stop the target; after three failed checks (about 2 minutes with the default interval, timeout and retry) the DOWN message arrives:

```bash
kill %1
```

Start it again; after two successful checks (about 1 minute) the UP message arrives with the downtime:

```bash
python3 -m http.server 9000 &
```

The outbox shows both notifications as sent:

```bash
docker compose exec postgres psql -U upwatch -c 'SELECT id, kind, state, attempts FROM notifications'
```

`host.docker.internal` is provided by Docker Desktop; on Linux with Docker Engine use the host's address on the Docker bridge (usually `172.17.0.1`) instead.
Stop the target with `kill %1` when you are done.

## API overview

All endpoints are JSON under `/api/v1`; errors are `application/problem+json` with a machine-readable `code`.
`POST` and `PATCH` require `Content-Type: application/json` and bodies up to 64 KiB.
Every response carries an `X-Request-ID` header (a valid incoming one is reused).
When `API_TOKEN` is set, `/api/v1` requests need `Authorization: Bearer <token>` ([Authentication](#authentication)).
The full contract is [SPEC.md §7](SPEC.md#7-rest-api-contract).

| Method | Path | Purpose |
|--------|------|---------|
| `POST` | `/api/v1/sites` | Create a site (`201`; `409 site_limit_reached` at `MAX_SITES`) |
| `GET` | `/api/v1/sites` | List sites: `limit`, `cursor`, `status`, `enabled` |
| `GET` | `/api/v1/sites/{id}` | Get a site with its last check |
| `PATCH` | `/api/v1/sites/{id}` | Change `name`, `interval_seconds`, `timeout_seconds`, `enabled` (pause/resume); `url` is immutable |
| `DELETE` | `/api/v1/sites/{id}` | Delete a site with its checks and incidents (`204`) |
| `GET` | `/api/v1/sites/{id}/checks` | Check history, newest first: `from`, `to` (default last 24 h), `limit`, `cursor` |
| `GET` | `/api/v1/sites/{id}/incidents` | Incident history, newest first: `open`, `limit`, `cursor` |
| `GET` | `/api/v1/sites/{id}/uptime` | Uptime report: `period` (`1h`, `24h`, `7d`, `30d`; default `24h`) or `from` + `to` |
| `GET` | `/healthz` / `/readyz` | Liveness / readiness probes (no token needed) |
| `GET` | `/metrics` | Prometheus metrics (no token needed) |

## Configuration

Every setting is an environment variable `UPWATCH_<NAME>` or a lower-case key in a YAML file passed with `-config` (or `UPWATCH_CONFIG_FILE`).
Precedence: default < YAML file < environment. Durations use Go syntax (`500ms`, `30s`, `1h`).
[`.env.example`](.env.example) and [`config.example.yaml`](config.example.yaml) list every setting with its default; the full reference with constraints is [SPEC.md §11](SPEC.md#11-configuration).
An invalid value stops startup with exit code 2 and a list of every invalid key.

| Name | Default | Description |
|------|---------|-------------|
| `DATABASE_URL` | — (required) | PostgreSQL DSN, e.g. `postgres://upwatch:upwatch@postgres:5432/upwatch?sslmode=disable` |
| `HTTP_ADDR` | `:8080` | API, health probe and metrics listener |
| `API_TOKEN` | empty | Bearer token for `/api/v1` (at least 32 characters); empty = no authentication ([Authentication](#authentication)) |
| `HTTP_READ_HEADER_TIMEOUT` / `HTTP_READ_TIMEOUT` / `HTTP_WRITE_TIMEOUT` / `HTTP_IDLE_TIMEOUT` | `5s` / `10s` / `30s` / `60s` | HTTP server timeouts |
| `DB_MAX_CONNS` | `10` | Connection pool size (2–100) |
| `DB_CONNECT_TIMEOUT` | `30s` | How long to retry the first database connection |
| `MIGRATE_ON_START` | `true` | Apply migrations when `serve` starts |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error` |
| `LOG_FORMAT` | `json` | `json` or `text` |
| `SCHEDULER_TICK` | `1s` | How often due sites are claimed (100ms–10s) |
| `WORKER_COUNT` | `50` | Concurrent checks (1–500) |
| `MAX_SITES` | `1000` | Maximum number of sites (1–100000) |
| `SSRF_ALLOW_PRIVATE` | `false` | Allow registering and checking internal addresses (loopback, private, link-local, …) |
| `DEFAULT_INTERVAL` | `60s` | Check interval for a site created without one |
| `MIN_INTERVAL` / `MAX_INTERVAL` | `30s` / `1h` | Allowed range of a site's interval |
| `DEFAULT_TIMEOUT` / `MAX_TIMEOUT` | `10s` / `30s` | Default and maximum check timeout |
| `CHECK_RETRIES` | `1` | Extra attempts after a timeout, DNS or connection error or a 5xx response (0–3) |
| `CHECK_RETRY_DELAY` | `2s` | Pause between attempts (0–10s). With retries, `timeout × (1 + retries) + retries × delay` must fit in the interval |
| `CHECK_MAX_REDIRECTS` | `5` | Redirects followed per check (0–10) |
| `CHECK_MAX_BODY_BYTES` | `1048576` | Response body bytes read per check |
| `FAILURE_THRESHOLD` | `3` | Consecutive failures before a site is `down` |
| `RECOVERY_THRESHOLD` | `2` | Consecutive successes before a `down` site is `up` again |
| `FLAP_THRESHOLD` / `FLAP_WINDOW` | `4` / `30m` | State changes within the window that make a site flapping (`0` turns detection off) |
| `TELEGRAM_BOT_TOKEN` / `TELEGRAM_CHAT_ID` | empty | Telegram bot and chat for notifications; both empty = log mode ([Telegram setup](#telegram-setup)) |
| `NOTIFY_BACKOFF_BASE` / `NOTIFY_BACKOFF_MAX` | `5s` / `5m` | Retry delay of a failed notification, doubling up to the maximum |
| `NOTIFY_MAX_ATTEMPTS` / `NOTIFY_MAX_AGE` | `20` / `24h` | When an undeliverable notification is given up |
| `RETENTION` / `RETENTION_INTERVAL` / `RETENTION_BATCH` | `720h` / `1h` / `10000` | Delete checks and sent/failed notifications older than `RETENTION` (`0` = keep forever) every interval, in batches; incidents are kept |
| `SHUTDOWN_TIMEOUT` | `30s` | Deadline for graceful shutdown |

## Development

Prerequisites: Go 1.25 or newer (with the default `GOTOOLCHAIN=auto`, Go downloads the 1.26 toolchain pinned in `go.mod`, the same one CI uses), Docker (for integration and e2e tests, and the compose stack), [golangci-lint](https://golangci-lint.run/) v2.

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
| `make vuln` | Scan dependencies with govulncheck (same as CI) |
| `make docker-build` | Build the `upwatch:dev` image |
| `make up` / `make down` / `make logs` | Start (and wait for) / stop / follow the compose stack |

Test levels:

- **Unit** (`make test`): no external services; time-based loops use `testing/synctest`.
- **Integration** (`make test-integration`, build tag `integration`): the storage layer and app wiring against a real `postgres:17-alpine` container, including a database outage (the container is stopped and started again).
- **End-to-end** (`make test-e2e`, build tag `e2e`): the full application with a fake target server and a fake Telegram server, covering checks, status transitions, incidents, uptime, pausing, the site limit, SSRF blocking, scheduling cadence, graceful shutdown, notification delivery, Telegram outages, flapping, delivery after a `kill -9` (the binary runs as a subprocess), the metrics after an outage, and API authentication.

The binary also has a small CLI: `upwatch serve` (default), `upwatch migrate up|down|status`, `upwatch healthcheck` (used by the Docker `HEALTHCHECK`) and `upwatch version`.

## License

[MIT](LICENSE)
