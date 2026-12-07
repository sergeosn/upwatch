# upwatch — Technical Specification

| Field          | Value                                   |
|----------------|-----------------------------------------|
| Document       | SPEC.md                                 |
| Version        | 1.0                                     |
| Status         | Draft for implementation                |
| Date           | 2026-12-06                              |
| Audience       | Implementing engineer / AI coding agent |

**Normative language.** The words MUST, MUST NOT, SHOULD, and MAY are used as in RFC 2119.
Anything marked MUST is checked by an acceptance criterion or a test. Requirement IDs (FR-n,
NFR-n) are stable: never renumber them; add new ones at the end.

**Changes to the given defaults** (each is justified where it appears):

| Default given              | This spec                                                                 | Section |
|----------------------------|---------------------------------------------------------------------------|---------|
| Go 1.23+                   | Go **1.25+** (`testing/synctest`, `sync.WaitGroup.Go`, container-aware `GOMAXPROCS`) | 14, 16 |
| In-memory scheduler (implied) | Database-driven scheduler: `sites.next_check_at` + `FOR UPDATE SKIP LOCKED` | 5, 8 |
| Direct Telegram call (implied) | Transactional **outbox** table for notifications                      | 9       |
| Free-form error JSON       | RFC 9457 `application/problem+json`                                       | 7       |

---

## 1. Goals and non-goals

### 1.1 Goals

1. Let a single operator register HTTP(S) URLs through a REST API and have each one checked on its own interval.
2. Store every check (timestamp, HTTP status, response time, error) and derive a site status (`unknown` / `up` / `down`) with hysteresis.
3. Send a Telegram message when a site goes DOWN or comes back UP, without losing messages when Telegram or the process is down, and without spamming when a site flaps.
4. Serve check history, incident history, and uptime percentage for a given time range.
5. Expose Prometheus metrics for the service itself and for monitored sites.
6. Be a portfolio-grade Go codebase: idiomatic, small dependency set, clean package boundaries, ≥ 80 % test coverage, reproducible with `docker compose up`, CI on GitHub Actions.

### 1.2 Non-goals (explicitly out of scope)

| #    | Out of scope                                                                                         |
|------|------------------------------------------------------------------------------------------------------|
| NG-1 | Users, accounts, multi-tenancy, RBAC. The service is single-tenant with one optional static API token. |
| NG-2 | Any web UI, status page, or dashboard (Grafana dashboards included).                                  |
| NG-3 | Check types other than HTTP(S) `GET`: no TCP, ICMP, DNS, keyword/body assertions, TLS-expiry checks, custom headers, request bodies, or target authentication. |
| NG-4 | Notification channels other than Telegram; per-site recipients; escalation; maintenance windows.     |
| NG-5 | Checking from several regions or locations.                                                         |
| NG-6 | Supported horizontal scaling or HA. The design does not prevent multiple replicas (Section 8.2), but only one replica is tested and supported. |
| NG-7 | Kubernetes manifests, Helm charts, Terraform.                                                        |
| NG-8 | Prometheus alerting rules and Alertmanager.                                                          |
| NG-9 | API rate limiting and CORS (no browser clients).                                                    |
| NG-10| Internationalized domain names in Unicode form (punycode `xn--` hosts are accepted).                 |

---

## 2. Glossary

| Term                    | Definition |
|-------------------------|------------|
| **Site**                | A monitored URL plus its settings (name, interval, timeout, enabled flag) and its derived state (status, streak counters, flapping flag). Stored in `sites`. |
| **Check**               | One evaluation of a site: up to `1 + CHECK_RETRIES` HTTP attempts, producing one **check result** stored as one row in `checks`. |
| **Attempt**             | A single HTTP request (including redirects) inside a check. |
| **Check result**        | `success` (bool), `status_code`, `response_time_ms`, `error_kind`, `error`, `attempts`, `checked_at`. |
| **Successful check**    | A check whose final attempt received a final HTTP status in 200–399. Everything else is a **failed check**. |
| **Status**              | Derived site state: `unknown` (no decision yet, or paused), `up`, `down`. |
| **Streak**              | The run of consecutive checks with the same outcome. `consecutive_failures` / `consecutive_successes` count it; `streak_started_at` is the `checked_at` of its first check. |
| **Failure threshold**   | `FAILURE_THRESHOLD`: consecutive failed checks needed to move to `down` (default 3). |
| **Recovery threshold**  | `RECOVERY_THRESHOLD`: consecutive successful checks needed to move from `down` to `up` (default 2). |
| **Transition**          | A change of status between `up` and `down`, or from `unknown` to either. |
| **Incident**            | A period during which a site was `down`. Opened by a transition to `down`, closed by a transition to `up` (`close_reason = recovered`) or by pausing the site (`close_reason = paused`). |
| **Flapping**            | A site with ≥ `FLAP_THRESHOLD` transitions inside `FLAP_WINDOW`. While flapping, per-transition notifications are suppressed. |
| **Notification**        | A rendered Telegram message stored in the `notifications` outbox table with state `pending` → `sent` or `failed`. |
| **Outbox**              | Pattern in which a notification row is written in the same DB transaction as the state change that caused it, and delivered later by a separate dispatcher. |
| **Due site**            | An enabled site with `next_check_at ≤ now`. |
| **Claim**               | Atomically selecting due sites and moving their `next_check_at` forward so no other claimer picks them. |
| **Scheduler lag**       | `claim_time − next_check_at` for a claimed site. |
| **Uptime %**            | `100 × successful checks / total checks` in a time range (Section 7.6.2). |
| **Blocked address**     | An IP address in a range listed in NFR-7; the service never connects to it unless `SSRF_ALLOW_PRIVATE=true`. |

---

## 3. Functional requirements

Notation: *AC* = acceptance criteria. Each AC is written so that a unit, integration, or e2e test can assert it. Defaults of configuration parameters (`UPPER_CASE` names, prefix `UPWATCH_` omitted) are in Section 11.

### 3.1 Site management

**FR-1 — Create a site.** `POST /api/v1/sites` creates a site from `url` (required), `name`, `interval_seconds`, `timeout_seconds`, `enabled` (optional) and returns it.
- AC1: A valid request returns `201`, a `Location: /api/v1/sites/{id}` header, and the site body (Section 7.4.1) with `status = "unknown"`.
- AC2: Omitted fields take defaults: `name` = URL host (with `:port` if non-default), `interval_seconds` = `DEFAULT_INTERVAL`, `timeout_seconds` = `DEFAULT_TIMEOUT`, `enabled` = `true`.
- AC3: A new enabled site is stored with `next_check_at = created_at` and `status = unknown`, `consecutive_failures = consecutive_successes = 0`, `last_check = null`.
- AC4: Creating a site whose normalized URL (FR-2) equals an existing site's URL returns `409` with code `site_already_exists`.

**FR-2 — URL validation and normalization.** The `url` field is validated and normalized before storing.
- AC1: Accepted only if: parses with `net/url.Parse`; scheme is `http` or `https` (case-insensitive); host is non-empty; no userinfo (`user:pass@`); length ≤ 2048 bytes; host is ASCII; port, if present, is 1–65535. Otherwise `422` with field error `url` and code `invalid_url` (or `scheme_not_allowed` for a wrong scheme).
- AC2: Normalization: scheme and host lower-cased; default port removed (`:80` for http, `:443` for https); fragment removed; empty path becomes `/`; query string kept byte-for-byte. Example: `HTTPS://Example.COM:443?a=1#x` → `https://example.com/?a=1`.
- AC3: Input → result (each line is one test case; the table test MUST contain at least these):

  | Input | Result |
  |-------|--------|
  | `https://example.com` | OK → `https://example.com/` |
  | `HTTP://Example.com:80/a?b=1#c` | OK → `http://example.com/a?b=1` |
  | `https://example.com:8443/x` | OK → `https://example.com:8443/x` |
  | `ftp://example.com/` | 422 `scheme_not_allowed` |
  | `example.com` (no scheme) | 422 `scheme_not_allowed` |
  | `https://` (no host) | 422 `invalid_url` |
  | `https://user:pw@example.com/` | 422 `invalid_url` |
  | `https://example.com:0/`, `https://example.com:70000/` | 422 `invalid_url` |
  | `https://пример.рф/` | 422 `invalid_url` (non-ASCII host) |
  | 2049-byte URL | 422 `too_long` |
  | `""` / field absent | 422 `required` |

**FR-3 — SSRF check at registration.** Unless `SSRF_ALLOW_PRIVATE=true`, the URL's host must not point to a blocked address.
- AC1: If the host is an IP literal in a blocked range (NFR-7), return `422`, field `url`, code `address_blocked`.
- AC2: If the host is a name, resolve it with a 3 s timeout. If **any** resolved address is blocked → `422 address_blocked`. If resolution fails or returns no addresses → `422 unresolvable_host`.
- AC3: `localhost`, `127.0.0.1`, `[::1]`, `169.254.169.254`, `10.0.0.1`, `[::ffff:127.0.0.1]`, `0.0.0.0` are each rejected (unit test with a fake resolver).
- AC4: With `SSRF_ALLOW_PRIVATE=true`, AC1–AC2 blocking is skipped (resolution failures still return `unresolvable_host`).

**FR-4 — List sites.** `GET /api/v1/sites` returns sites ordered by `id` ascending with cursor pagination (Section 7.3).
- AC1: Optional filters `status` (`unknown|up|down`) and `enabled` (`true|false`) combine with AND. Invalid values → `400 invalid_query_param`.
- AC2: With 120 sites and `limit=50`, three requests following `next_cursor` return 50, 50, 20 items, no duplicates, last `next_cursor = null`.

**FR-5 — Get a site.** `GET /api/v1/sites/{id}` returns one site including `last_check` (the newest check, or `null`).
- AC1: Unknown id → `404 site_not_found`. Non-integer or non-positive id → `400 invalid_path_param`.
- AC2: An existing site → `200` with the site object of Section 7.4.1; `last_check = null` before the first check.
- AC3: After the site's N-th check is stored, `last_check.id` equals the id of that N-th `checks` row, and `status`, `consecutive_failures`, `consecutive_successes` equal the values in the `sites` row.

**FR-6 — Update a site.** `PATCH /api/v1/sites/{id}` with JSON merge semantics: only keys present are changed.
- AC1: Updatable keys: `name`, `interval_seconds`, `timeout_seconds`, `enabled`. Validation is the same as FR-1 and FR-14 budget rule. Response `200` with the updated site.
- AC2: Key `url` present → `422`, field `url`, code `immutable`. Any key with JSON `null` → `422`, code `null_not_allowed`.
- AC3: `{}` → `200`, site unchanged, `updated_at` unchanged.
- AC4: Changing `interval_seconds` sets `next_check_at = min(next_check_at, now + new_interval)`.

**FR-7 — Pause and resume.** `enabled` controls monitoring.
- AC1: Setting `enabled=false` on an enabled site, in one transaction: closes the open incident (if any) with `resolved_at = now`, `close_reason = "paused"`; sets `status = "unknown"`, both counters to 0, `streak_started_at = null`, `flapping = false`. No notification is created.
- AC2: A disabled site is never claimed by the scheduler (integration test: 0 new checks in 3 × interval).
- AC3: Setting `enabled=true` on a disabled site sets `next_check_at = now`.
- AC4: A check result that arrives for a site that was disabled or deleted after it was claimed is discarded: no `checks` row, no state change.

**FR-8 — Delete a site.** `DELETE /api/v1/sites/{id}` removes the site and, by cascade, its checks, incidents, and notifications (including `pending` ones).
- AC1: Returns `204` with an empty body; a second call returns `404 site_not_found`.
- AC2: After deletion, `SELECT count(*)` of `checks`, `incidents`, `notifications` with that `site_id` each return 0 (integration test).

**FR-9 — Site limit.** At most `MAX_SITES` sites may exist.
- AC1: Creating site number `MAX_SITES + 1` returns `409 site_limit_reached`.

### 3.2 Monitoring

**FR-10 — Scheduling.** A scheduler runs every `SCHEDULER_TICK` and claims due sites up to the number of idle workers (Section 8.2).
- AC1: Each claimed site gets `next_check_at = claim_time + interval`.
- AC2: A site is never checked twice concurrently, even with 2 scheduler instances against one DB (integration test with 2 claimers and 100 due sites: every site claimed exactly once).
- AC3: When all workers are busy, no site is claimed; due sites stay due and are claimed on a later tick.
- AC4: With `interval = 2 s` and a target that answers immediately, over 20 s each enabled site has 9–11 checks (integration test with a real scheduler and Postgres). The 1000-site version of this is NFR-1.
- AC5: A newly created enabled site has its first `checks` row within `SCHEDULER_TICK` + 1 s of creation when the target answers immediately.

**FR-11 — HTTP check execution.** The checker performs `GET` on the site URL.
- AC1: The target `httptest` server observes: method `GET`; header `User-Agent: upwatch/<version>`; header `Accept: */*`; no `Cookie` header even when the previous response set one; header `Connection: close`. Two consecutive checks of one site open two TCP connections (server `ConnState` reports `StateNew` twice).
- AC1a: With env `HTTP_PROXY`/`HTTPS_PROXY` pointing to a fake proxy, the fake proxy receives 0 requests and the target receives the request.
- AC2: Redirects are followed up to `CHECK_MAX_REDIRECTS` (default 5) hops; each hop must be `http`/`https`. More hops → failed check, `error_kind = too_many_redirects`.
- AC3: Success ⇔ final status code in 200–399.
- AC4: `response_time_ms` = milliseconds from sending the request of the final attempt until its final response headers are received (redirect hops included). Target delaying headers by 300 ms → `300 ≤ response_time_ms < 1000`. No response headers received (e.g. timeout) → `null`.
- AC5: Up to `CHECK_MAX_BODY_BYTES` of the body are read and discarded. Target sending `200` headers and then an endless body → successful check finishing within `timeout_seconds`. Target sending `200` headers and then closing the connection mid-body → successful check.
- AC6: Each attempt has a deadline of `timeout_seconds`, covering DNS, connect, TLS, redirects, and headers.
- AC7: TLS certificates are verified with the system roots; verification failures are failed checks with `error_kind = tls`.

**FR-12 — Retries inside a check.** A failed attempt is retried up to `CHECK_RETRIES` times, `CHECK_RETRY_DELAY` apart, only for `error_kind` ∈ {`timeout`, `dns`, `connection`} or HTTP status 500–599.
- AC1: Target returns 503 then 200 → one successful check, `attempts = 2`.
- AC2: Target returns 404 → one failed check, `attempts = 1` (no retry).
- AC3: The stored result is that of the last attempt; `attempts` = number of attempts made.

**FR-13 — Error classification.** Every failed check has exactly one `error_kind`:

| `error_kind`          | Condition | Test stimulus (AC1) |
|-----------------------|-----------|---------------------|
| `timeout`             | Attempt deadline exceeded | Target sleeps 2 s, `timeout = 1 s` |
| `dns`                 | Name resolution failed (`*net.DNSError`) | Host `nonexistent.invalid` |
| `connection`          | Connect refused/reset/unreachable, EOF before headers | Port of a closed listener; server that hijacks and closes the connection |
| `tls`                 | TLS handshake or certificate verification failed | `httptest.NewTLSServer` (self-signed cert) |
| `http_status`         | Response received with status outside 200–399 | Target returns `503` → `status_code = 503` |
| `too_many_redirects`  | Redirect limit exceeded or redirect to a non-http(s) scheme | Redirect loop `/a → /a`; redirect to `ftp://x/` |
| `blocked_address`     | Dial-time guard refused the IP (FR-14) | See FR-14 AC2 |
| `other`               | Anything else | Server writes `garbage\r\n\r\n` instead of an HTTP status line |

- AC1: Each stimulus in the table produces a failed check with exactly that `error_kind`.
- AC2: `error` is a human-readable message, at most 512 bytes (truncated with `…`), containing no URL query string. For `http_status` it is `unexpected status 503`.

**FR-14 — Dial-time SSRF guard.** The checker's dialer validates the actual IP before each connection.
- AC1: Implemented as `net.Dialer.Control` (or equivalent) checking the resolved IP against NFR-7 ranges, so DNS rebinding and redirects to internal addresses are blocked. Result: failed check, `error_kind = blocked_address`, no TCP connection made.
- AC2: Redirects are guarded too. The guard's "is blocked" predicate is injectable (`func(netip.AddrPort) bool`); test: server A redirects to server B, the predicate blocks only B's port → failed check, `error_kind = blocked_address`, server B receives no request.
- AC3: With `SSRF_ALLOW_PRIVATE=true`, a check of an `httptest` server on `127.0.0.1` succeeds; with `false`, the same check fails with `blocked_address`.

**FR-15 — Check result persistence.** Each finished check produces exactly one `checks` row and updates `sites.last_checked_at = checked_at`.
- AC1: `checked_at` = time the check started (first attempt), UTC.
- AC2: Check insert, site update, and (from Stage 2/3) incident change and notification insert happen in **one** transaction (Section 8.5). Integration test (works from Stage 1): an `eval` that returns a next state with `consecutive_failures = 1` and `consecutive_successes = 1` (violates the `sites` `CHECK`) makes `RecordResult` return an error, and afterwards the `checks` row count and the `sites` row are unchanged.
- AC3: A check cancelled because of shutdown is not stored (FR-33 AC3).

**FR-16 — Status state machine.** After each check, the site status is updated by the rules in Section 8.4.
- AC1: Table-driven unit tests cover every row of the transition table in Section 8.4 and every threshold boundary (`threshold − 1`, `threshold`).
- AC2: e2e: with `interval = 1 s`, `FAILURE_THRESHOLD = 3`, target switched to 500, the site becomes `down` after exactly 3 failed checks; after switching back to 200 and `RECOVERY_THRESHOLD = 2`, it becomes `up` after exactly 2 successful checks.

**FR-17 — Incidents.** A transition to `down` opens an incident; a transition to `up` closes it.
- AC1: `started_at` = `streak_started_at` (first failed check of the triggering streak); `cause` = `"<error_kind>: <error>"` of the check that triggered the transition.
- AC2: On recovery, `resolved_at` = `streak_started_at` of the success streak (first successful check), `close_reason = "recovered"`.
- AC3: At most one open incident per site (partial unique index; integration test expects a unique-violation on a second open insert).

**FR-18 — Flapping detection.** Rules in Section 8.6.
- AC1: With `FLAP_THRESHOLD = 4`, `FLAP_WINDOW = 30m`, the 4th transition inside 30 minutes sets `flapping = true` and creates one `flapping_start` notification instead of the transition notification.
- AC2: While flapping, transitions create incidents but no `down`/`up` notifications.
- AC3: The first check processed when `flapping = true` and `status_changed_at ≤ checked_at − FLAP_WINDOW` sets `flapping = false` and creates one `flapping_end` notification with the current status.
- AC4: `FLAP_THRESHOLD = 0` disables flapping detection.

### 3.3 Notifications

**FR-19 — Outbox enqueue.** A notification row is inserted in the same transaction as the state change that causes it (Section 9.1).
- AC1: Kinds: `down`, `up`, `flapping_start`, `flapping_end`. A transition `unknown → up` creates no notification. A transition `unknown → down` creates a `down` notification.
- AC2: The message text is rendered at enqueue time (Section 9.3) and stored in `notifications.message`: renaming the site after enqueue and before delivery does not change the delivered text.

**FR-20 — Telegram delivery.** A single dispatcher delivers pending notifications in `id` order via the Telegram Bot API `sendMessage` (Section 9.2).
- AC1: Request body: `chat_id`, `text`, `parse_mode = "HTML"`, `link_preview_options = {"is_disabled": true}`. Endpoint: `{TELEGRAM_API_URL}/bot{TOKEN}/sendMessage`.
- AC2: HTTP 200 with `"ok": true` → `state = sent`, `sent_at = now`.
- AC3: For notification text `T`, chat `-100123`, the fake Telegram server receives exactly the JSON `{"chat_id":"-100123","text":T,"parse_mode":"HTML","link_preview_options":{"is_disabled":true}}` (compared as decoded JSON) on path `/bot<token>/sendMessage`.

**FR-21 — Delivery retries and failure.**
- AC1: Network error, timeout, or HTTP 5xx → `attempts += 1`, `next_attempt_at = now + backoff(attempts)` (Section 9.4), `last_error` set; message stays `pending`.
- AC2: HTTP 429 → `next_attempt_at = now + parameters.retry_after` seconds (from the response JSON; 30 s if absent), `attempts += 1`.
- AC3: HTTP 400, 401, 403, 404 → `state = failed` immediately; the dispatcher continues with the next message.
- AC4: When `attempts` reaches `NOTIFY_MAX_ATTEMPTS`, or `now − created_at > NOTIFY_MAX_AGE` before a send, → `state = failed` (`last_error = "expired"` for the age case).
- AC5: Messages are delivered in strict `id` order: a retrying message blocks later ones (head-of-line). Test: 3 pending messages, fake server fails the 1st twice → delivery order is 1, 2, 3.
- AC6: Pending notifications survive a restart and are delivered after it (NFR-4).

**FR-22 — Message format.** Messages match the templates in Section 9.3 byte-for-byte.
- AC1: Golden-file tests in `internal/notify/testdata/*.golden` for all 4 kinds, including a site name containing `<b>&` (HTML-escaped).

**FR-23 — Notifier disabled mode.** If `TELEGRAM_BOT_TOKEN` and `TELEGRAM_CHAT_ID` are both empty, a log notifier is used.
- AC1: The log notifier writes one INFO log line `msg="notification"` with fields `kind`, `site_id`, `text`, and returns success (`state = sent`).
- AC2: Exactly one of the two settings set → configuration error, exit code 2 (FR-31).

### 3.4 Query API

**FR-24 — Check history.** `GET /api/v1/sites/{id}/checks` returns checks newest first, cursor-paginated (Section 7.4.6).
- AC1: Optional `from`, `to` (RFC 3339). Defaults: `to = now`, `from = to − 24h`. Range is `[from, to)` on `checked_at`. `from ≥ to` → `400 invalid_query_param`.
- AC2: Order: `checked_at DESC, id DESC`. Pagination over 250 rows with `limit=100` returns 100, 100, 50 with no duplicates.

**FR-25 — Uptime report.** `GET /api/v1/sites/{id}/uptime` returns statistics for a range (Section 7.4.7).
- AC1: Range selected by `period` ∈ {`1h`, `24h`, `7d`, `30d`} (ending now) or by `from`/`to`; both given → `400`; neither → `period=24h`. `to` later than now is clamped to now.
- AC2: `uptime_percent = round(100 × successful_checks / total_checks, 3)`; `null` when `total_checks = 0`. Integration test: 997 successes + 3 failures → `99.7`.
- AC3: `downtime_seconds` = total overlap of incidents (open incidents end at `min(now, to)`) with `[from, to)`, integer seconds, rounded down.
- AC4: `avg_response_time_ms` and `p95_response_time_ms` are computed over successful checks only, rounded to integers; `null` if there are none.

**FR-26 — Incident history.** `GET /api/v1/sites/{id}/incidents` returns incidents ordered `started_at DESC, id DESC`, cursor-paginated (Section 7.4.8).
- AC1: Optional `open=true|false` filter; other values → `400 invalid_query_param`. `open=true` returns only incidents with `resolved_at = null`.
- AC2: `duration_seconds = floor(resolved_at − started_at)` in seconds; `null` for open incidents. Incident 08:12:00 → 08:15:02 → `182`.
- AC3: Order `started_at DESC, id DESC`; 7 incidents with `limit=3` → pages of 3, 3, 1, no duplicates, last `next_cursor = null`.

### 3.5 Operations

**FR-27 — Health and readiness.**
- AC1: `GET /healthz` returns `200 {"status":"ok"}` while the process is running (no dependency checks).
- AC2: `GET /readyz` returns `200 {"status":"ready"}` only when startup finished, shutdown has not started, and a DB ping (1 s timeout) succeeds; otherwise `503` problem with code `not_ready`.
- AC3: Both endpoints and `/metrics` require no authentication.

**FR-28 — Metrics endpoint.** `GET /metrics` serves the metrics in Section 10 in Prometheus text format.
- AC1: Test scrapes `/metrics` after one successful check and finds `upwatch_checks_total{error_kind="none",result="success"} 1`.

**FR-29 — API authentication.** If `API_TOKEN` is non-empty, every `/api/v1/*` request needs `Authorization: Bearer <API_TOKEN>`.
- AC1: Missing or wrong token → `401 unauthorized` with header `WWW-Authenticate: Bearer`. Comparison uses `crypto/subtle.ConstantTimeCompare`.
- AC2: `API_TOKEN` non-empty and shorter than 32 characters → configuration error, exit code 2.
- AC3: `API_TOKEN` empty → no auth; one WARN log at startup: `msg="API authentication disabled"`.

**FR-30 — Data retention.** Every `RETENTION_INTERVAL`, delete `checks` with `checked_at < now − RETENTION` and `notifications` in state `sent`/`failed` with `created_at < now − RETENTION`, in batches of `RETENTION_BATCH` rows, one transaction per batch.
- AC1: Integration test with `RETENTION = 1h`: rows older than 1 h are deleted, newer rows remain, incidents are untouched.
- AC2: `RETENTION = 0` disables the job.

**FR-31 — Configuration loading.** Configuration is built as: built-in defaults → YAML file (if given) → environment variables (Section 11).
- AC1: YAML file path from flag `-config` or env `UPWATCH_CONFIG_FILE`; a missing file given explicitly → exit code 2.
- AC2: Unknown YAML keys → exit code 2 with the key name in the error.
- AC3: Every constraint in Section 11 is validated at startup; violations are all reported in one error message; exit code 2.
- AC4: Precedence: default `WORKER_COUNT=50`, YAML `worker_count: 20`, env `UPWATCH_WORKER_COUNT=10` → 10; without env → 20; without both → 50. The same holds for one string (`HTTP_ADDR`), bool (`MIGRATE_ON_START`), and duration (`SCHEDULER_TICK`) key.

**FR-32 — Database migrations.** SQL migrations live in `migrations/`, are embedded in the binary, and are applied with goose.
- AC1: With `MIGRATE_ON_START=true` (default), `serve` applies pending migrations before starting components, holding a Postgres advisory lock (goose session locker), so two concurrent starts do not conflict.
- AC2: `upwatch migrate up|down|status` runs the goose command and exits (0 on success).
- AC3: Integration test: `up` from empty DB, then `down` to version 0, then `up` again — all succeed.

**FR-33 — Graceful shutdown.** On SIGINT or SIGTERM the process shuts down as described in Section 12.2 within `SHUTDOWN_TIMEOUT`.
- AC1: `/readyz` returns 503 immediately after the signal.
- AC2: A request that is in progress when shutdown starts (test-only handler registered through an `app` option, sleeping 500 ms) receives `200`; a new TCP connection attempted after `http.Server.Shutdown` returned is refused.
- AC3: In-flight checks either finish and are stored, or are cancelled and **not** stored (never stored as failures).
- AC4: Sites claimed but not yet started get `next_check_at` reset to the claim time.
- AC5: Exit code 0 if everything stopped within `SHUTDOWN_TIMEOUT`, 1 otherwise.

**FR-34 — Request logging and request IDs.**
- AC1: Each HTTP request produces one INFO log line `msg="http request"` with `method`, `route` (the matched `ServeMux` pattern, e.g. `GET /api/v1/sites/{id}`), `status`, `duration_ms`, `bytes`, `request_id`.
- AC2: An incoming `X-Request-ID` matching `^[A-Za-z0-9_-]{1,64}$` is reused; otherwise a new 16-byte random hex ID is generated. It is returned in the `X-Request-ID` response header and in every problem body.
- AC3: A panic in a handler returns `500 internal_error`, logs at ERROR with stack trace, and the process keeps running.

**FR-35 — CLI.** The single binary `upwatch` provides:

| Command                          | Behavior |
|----------------------------------|----------|
| `upwatch serve` (also no args)   | Runs the service |
| `upwatch migrate up\|down\|status` | Runs migrations, exits |
| `upwatch healthcheck`            | `GET http://127.0.0.1:<port of HTTP_ADDR>/healthz` with 2 s timeout; exit 0 on 200, else 1 (used by Docker `HEALTHCHECK`) |
| `upwatch version`                | Prints `upwatch <version> (commit <sha>, built <RFC3339>, <go version>)` |

- AC1: Unknown command → usage on stderr, exit code 2.
- AC2: `upwatch version` prints one line matching `^upwatch \S+ \(commit \S+, built \S+, go1\.\d+(\.\d+)?\)$` and exits 0.
- AC3: `upwatch healthcheck` exits 0 when `/healthz` on the configured port returns 200, and 1 when nothing listens on that port or the call exceeds 2 s.
- AC4: `upwatch migrate status` on an up-to-date DB exits 0; with an unreachable DB it exits 1.

---

## 4. Non-functional requirements

### 4.1 Performance

**NFR-1 — Capacity.** With 1000 enabled sites, interval 60 s, `WORKER_COUNT = 50`, against a stub server answering `200` in 200 ms, running 10 minutes on a 2-vCPU / 4 GiB machine:
- scheduler lag p99 ≤ 2 s (from `upwatch_scheduler_lag_seconds`);
- every site has 9–11 checks;
- zero `checks` rows with `error_kind` other than `none` (i.e. all succeed).
Verified by `make loadtest` (Section 13.4).

**NFR-2 — Resource usage.** In the NFR-1 scenario: process RSS ≤ 150 MiB, average CPU ≤ 0.5 core, DB connections ≤ `DB_MAX_CONNS`.

**NFR-3 — API latency.** With 1 site having 43 200 checks (30 days at 60 s) and 1000 sites total, 10 concurrent clients, 60 s: p95 latency ≤ 50 ms for `GET /api/v1/sites?limit=50` and ≤ 150 ms for `GET /api/v1/sites/{id}/uptime?period=30d`. Measured by the load test.

### 4.2 Reliability

**NFR-4 — Durability across restarts.** After `kill -9` and restart: all sites, statuses, counters, open incidents, and `pending` notifications are intact, and pending notifications are delivered (e2e test E2E-4).

**NFR-5 — Notification delivery guarantee.** At-least-once delivery. A duplicate message is possible only if the process dies between Telegram accepting a message and the `sent` update committing (documented in README). With Telegram unavailable for 10 minutes, every notification created during the outage is delivered within 6 minutes after it becomes available again (backoff cap 5 min + poll interval).

**NFR-6 — DB outage tolerance.** If PostgreSQL becomes unreachable at runtime, the process does not exit: `/readyz` returns 503, scheduler ticks fail and are logged at ERROR (at most one log line per tick), checks are not started. When the DB returns, checks resume within 10 s without a restart (integration test: stop and start the container).

**NFR-17 — Bounded shutdown.** From signal to process exit ≤ `SHUTDOWN_TIMEOUT` in all cases (e2e test with a target that sleeps 60 s and `SHUTDOWN_TIMEOUT = 5s`: exit within 5.5 s).

### 4.3 Security

**NFR-7 — SSRF protection.** Blocked ranges (checked after unmapping IPv4-mapped IPv6 addresses):

| Range                           | Reason |
|---------------------------------|--------|
| `0.0.0.0/8`                     | "this" network |
| `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16` | private (RFC 1918) |
| `100.64.0.0/10`                 | carrier-grade NAT |
| `127.0.0.0/8`, `::1/128`        | loopback |
| `169.254.0.0/16`, `fe80::/10`   | link-local (incl. cloud metadata `169.254.169.254`) |
| `192.0.0.0/24`                  | IETF protocol assignments |
| `192.0.2.0/24`, `198.51.100.0/24`, `203.0.113.0/24`, `2001:db8::/32` | documentation |
| `198.18.0.0/15`                 | benchmarking |
| `224.0.0.0/4`, `ff00::/8`       | multicast |
| `240.0.0.0/4`, `255.255.255.255/32` | reserved, broadcast |
| `::/128`                        | unspecified |
| `fc00::/7`                      | unique local |
| `64:ff9b::/96`, `64:ff9b:1::/48` | NAT64 (can map to internal IPv4) |

Enforced at registration (FR-3) and at dial time (FR-14). `internal/urlguard` has a table test with ≥ 1 address inside and 1 just outside each range.

**NFR-8 — Input hardening.**
- Request bodies > 64 KiB → `413 payload_too_large`.
- `POST`/`PATCH` without `Content-Type: application/json` (charset parameter allowed) → `415 unsupported_media_type`.
- Unknown JSON fields, malformed JSON, or trailing data after the JSON value → `400 invalid_json`.
- HTTP server timeouts: `ReadHeaderTimeout`, `ReadTimeout`, `WriteTimeout`, `IdleTimeout` from config (Section 11); `MaxHeaderBytes = 16 KiB`.

**NFR-9 — Secret handling.** `TELEGRAM_BOT_TOKEN`, `API_TOKEN`, and the password in `DATABASE_URL` never appear in logs, error responses, or `/metrics`. Errors from the Telegram HTTP client (which contain the URL with the token) are redacted before logging/storing (`bot<redacted>`). Test: run the notifier against a failing fake server, capture logs and `notifications.last_error`, assert the token string is absent.

**NFR-10 — Supply chain and container.**
- `govulncheck ./...` reports 0 vulnerabilities affecting the code (CI job).
- Runtime image is `gcr.io/distroless/static-debian12:nonroot`, runs as UID 65532, contains only the binary (+ CA certs from the base), uncompressed size ≤ 40 MB.

### 4.4 Observability

**NFR-11 — Logging.** `log/slog` with JSON handler by default (`LOG_FORMAT=text` for local use). Every line has `time` (RFC 3339 nano, UTC), `level`, `msg`, `component` (`app`, `http`, `scheduler`, `worker`, `monitor`, `notifier`, `retention`). Levels:

| Event | Level |
|-------|-------|
| Each check result | DEBUG (`site_id`, `success`, `status_code`, `response_time_ms`, `error_kind`) |
| Status transition, flapping start/end | INFO (`site_id`, `from`, `to`) |
| Notification sent | INFO (`notification_id`, `kind`) |
| Notification retry scheduled | WARN (`notification_id`, `attempts`, `next_attempt_at`, `error`) |
| Notification failed permanently, DB errors, panics | ERROR |

**NFR-12 — Metrics.** All metrics of Section 10 exist with the exact names, types, and labels listed there (test parses `/metrics` output with `prometheus/common/expfmt` or `testutil` and checks each name and type).

### 4.5 Engineering quality

**NFR-13 — Static analysis.** `golangci-lint run` (config `.golangci.yml`, Section 14) and `go vet ./...` pass with 0 issues; all tests pass with `-race`.

**NFR-14 — Test coverage.** Combined unit + integration statement coverage of `./internal/...` ≥ 80 %; `internal/monitor` and `internal/urlguard` ≥ 95 %; `internal/httpapi` ≥ 85 %. CI fails below these values.

**NFR-15 — Dependencies.** Direct dependencies in `go.mod` are limited to:

| Module | Purpose |
|--------|---------|
| `github.com/jackc/pgx/v5` | PostgreSQL driver and pool |
| `github.com/pressly/goose/v3` | migrations |
| `github.com/prometheus/client_golang` | metrics |
| `go.yaml.in/yaml/v3` | YAML config (maintained successor of `gopkg.in/yaml.v3`) |
| `github.com/testcontainers/testcontainers-go` (+ `modules/postgres`) | tests only |

No HTTP router, no assertion library, no env-parsing library, no Telegram SDK, no UUID library. Adding a direct dependency requires updating this table.

**NFR-16 — Reproducible local run.** On a clean clone with only Docker (Compose v2) installed, `docker compose up -d` makes `GET http://localhost:8080/readyz` return 200 within 60 s (image pulls excluded), and Prometheus at `http://localhost:9090` shows target `upwatch` as `UP`.

**NFR-18 — Detection latency.** Time from a target starting to fail to the `down` notification row being committed ≤ `FAILURE_THRESHOLD × interval + (1 + CHECK_RETRIES) × timeout + CHECK_RETRIES × CHECK_RETRY_DELAY + SCHEDULER_TICK`. With defaults: 3 × 60 + 2 × 10 + 2 + 1 = **203 s**. e2e test with `interval = 1s`, `timeout = 1s`, `CHECK_RETRIES = 0`: ≤ 3 + 1 + 1 = 5 s, asserted ≤ 6 s.

---

## 5. Architecture

### 5.1 Components

| Component | Package | Responsibility |
|-----------|---------|----------------|
| CLI / entry point | `cmd/upwatch` | Parse command and flags, call `app`. No logic. |
| App | `internal/app` | Build components from config, run them, coordinate startup and shutdown order. |
| Config | `internal/config` | Defaults → YAML → env; validation. |
| Domain | `internal/domain` | Plain types (`Site`, `CheckResult`, `Incident`, `Notification`, `Status`, `ErrorKind`) and sentinel errors (`ErrNotFound`, `ErrConflict`, ...). No dependencies on other internal packages. |
| URL guard | `internal/urlguard` | URL validation/normalization, blocked-IP table, registration-time resolver check, dial `Control` function. |
| HTTP API | `internal/httpapi` | `net/http` `ServeMux` routes, JSON codec, problem responses, middleware (request ID, logging, metrics, auth, recover, body limit). |
| Storage | `internal/storage/postgres` | The only package that imports pgx. Implements all storage interfaces with SQL. |
| Scheduler | `internal/scheduler` | Tick loop: claim due sites, hand jobs to the worker pool; release unstarted jobs at shutdown. |
| Worker pool | `internal/scheduler` (type `Pool`) | Fixed `WORKER_COUNT` goroutines; runs `Checker.Check` then `Monitor.Process`. |
| Checker | `internal/checker` | Executes one check (attempts, retries, redirects, classification). Knows nothing about the DB. |
| Monitor | `internal/monitor` | Pure state machine `Evaluate` + `Processor` that persists a result through `ResultStore` and updates metrics. |
| Notify | `internal/notify` | Message templates, `Dispatcher` (outbox loop), `Telegram` and `Log` notifiers, backoff. |
| Retention | `internal/retention` | Periodic deletion of old rows. |
| Metrics | `internal/metrics` | Registry, metric definitions, DB-backed collector for site gauges. |
| Clock | `internal/clock` | `Clock` interface (`Now() time.Time`, always UTC) for deterministic tests. |
| Migrations | `migrations` | `*.sql` goose files + `embed.go` exposing `embed.FS`. |

Dependency rule: packages depend on `domain` and on interfaces they declare themselves (consumer-side interfaces). Only `app` imports `storage/postgres`. No import cycles (`go vet` enforces).

### 5.2 Interfaces

Interfaces are defined in the consuming package. Signatures are normative; names of unexported helpers are not.

```go
// internal/domain
type Status string // "unknown" | "up" | "down"
type ErrorKind string // "" (success) | "timeout" | "dns" | "connection" | "tls" |
                      // "http_status" | "too_many_redirects" | "blocked_address" | "other"

type CheckResult struct {
    SiteID       int64
    CheckedAt    time.Time     // start of first attempt, UTC
    Success      bool
    StatusCode   int           // 0 = no response
    ResponseTime time.Duration // < 0 = not measured
    ErrorKind    ErrorKind
    Error        string
    Attempts     int
}
```

```go
// internal/checker
type Target struct {
    SiteID  int64
    URL     string
    Timeout time.Duration
}
type Checker interface {
    // Check encodes every check failure (timeout, DNS, status, ...) in the result
    // and returns a nil error. It returns a non-nil error only when ctx was
    // cancelled (shutdown); the caller must then discard the result (FR-33 AC3).
    Check(ctx context.Context, t Target) (domain.CheckResult, error)
}
```

```go
// internal/scheduler
type Job struct {
    Target    checker.Target
    ClaimedAt time.Time
    DueAt     time.Time // previous next_check_at, for lag metric
}
type JobSource interface {
    // ClaimDue atomically selects up to limit due sites ordered by next_check_at,
    // sets next_check_at = now + interval, and returns them.
    ClaimDue(ctx context.Context, now time.Time, limit int) ([]Job, error)
    // Release sets next_check_at = at for the given sites (unstarted jobs at shutdown).
    Release(ctx context.Context, siteIDs []int64, at time.Time) error
}
type ResultProcessor interface {
    Process(ctx context.Context, r domain.CheckResult) error
}
```

```go
// internal/monitor
type Policy struct {
    FailureThreshold  int
    RecoveryThreshold int
    FlapThreshold     int           // 0 = disabled
    FlapWindow        time.Duration
}
type SiteState struct {
    Status               domain.Status
    ConsecutiveFailures  int
    ConsecutiveSuccesses int
    StreakStartedAt      *time.Time
    Flapping             bool
    StatusChangedAt      *time.Time
}
type Decision struct {
    Next          SiteState
    Transition    *Transition    // nil = status unchanged
    OpenIncident  *IncidentOpen  // {StartedAt time.Time; Cause string}
    CloseIncident *time.Time     // resolved_at, close_reason "recovered"
    Notification  *domain.NotificationKind // nil = none
}
type Transition struct{ From, To domain.Status; At time.Time }

// Evaluate is pure: no I/O, no clock. transitionsInWindow counts transitions
// in (r.CheckedAt - FlapWindow, r.CheckedAt], excluding the current check.
func Evaluate(p Policy, s SiteState, r domain.CheckResult, transitionsInWindow int) Decision

type ResultStore interface {
    // RecordResult runs in one transaction: SELECT site FOR UPDATE; if missing or
    // disabled return (false, nil); count transitions in window; call eval;
    // INSERT check; UPDATE site; open/close incident; INSERT notification.
    RecordResult(ctx context.Context, r domain.CheckResult, flapWindow time.Duration,
        eval func(site domain.Site, transitionsInWindow int) (Decision, string /*rendered message*/)) (applied bool, err error)
}
```

```go
// internal/notify
type Notifier interface {
    // Send delivers text. It returns nil on success, a *PermanentError for
    // non-retryable failures, a *RetryAfterError when the server asks to wait,
    // or any other error for retryable failures.
    Send(ctx context.Context, text string) error
}
type Outbox interface {
    // WithNextPending opens a transaction, locks the pending notification with the
    // smallest id (FOR UPDATE SKIP LOCKED), calls fn, writes the returned Outcome
    // (attempts += 1 when Outcome.Attempted), and commits. ok=false if there is
    // no pending row.
    WithNextPending(ctx context.Context, fn func(n domain.Notification) (Outcome, error)) (ok bool, err error)
}
type Outcome struct {
    Attempted     bool       // a Send call was made (false for "not yet due" and age expiry)
    State         string     // "sent" | "pending" | "failed"
    NextAttemptAt time.Time  // when State == "pending"
    LastError     string
}
```

```go
// internal/httpapi
type SiteRepository interface {
    CreateSite(ctx context.Context, s domain.NewSite, maxSites int, now time.Time) (domain.Site, error)
    GetSite(ctx context.Context, id int64) (domain.Site, error)               // with LastCheck
    ListSites(ctx context.Context, f domain.SiteFilter, p domain.Page) ([]domain.Site, error)
    UpdateSite(ctx context.Context, id int64, u domain.SiteUpdate, now time.Time) (domain.Site, error)
    DeleteSite(ctx context.Context, id int64) error
}
type HistoryRepository interface {
    ListChecks(ctx context.Context, siteID int64, from, to time.Time, p domain.Page) ([]domain.Check, error)
    ListIncidents(ctx context.Context, siteID int64, open *bool, p domain.Page) ([]domain.Incident, error)
    Uptime(ctx context.Context, siteID int64, from, to time.Time, now time.Time) (domain.UptimeStats, error)
}
type Readiness interface { Ping(ctx context.Context) error }
type Resolver interface { // satisfied by *net.Resolver; faked in tests
    LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}
```

```go
// internal/retention
type Store interface {
    DeleteChecksBefore(ctx context.Context, t time.Time, batch int) (int64, error)
    DeleteNotificationsBefore(ctx context.Context, t time.Time, batch int) (int64, error)
}
```

"Storage" in the task statement = the union of `JobSource`, `ResultStore`, `Outbox`, `SiteRepository`, `HistoryRepository`, `Readiness`, `retention.Store`, all implemented by `*postgres.Store`. Each consumer gets a fake in unit tests and the real store in integration tests. Repository errors use `domain.ErrNotFound`, `domain.ErrAlreadyExists`, `domain.ErrLimitReached`; handlers map them to HTTP codes with `errors.Is`.

### 5.3 Component diagram

```mermaid
flowchart LR
    client([API client]) -->|REST /api/v1| api[HTTP API<br/>internal/httpapi]
    prom([Prometheus]) -->|GET /metrics| api
    api -->|SiteRepository / HistoryRepository| db[(PostgreSQL)]

    subgraph core[Monitoring core]
        sched[Scheduler<br/>tick loop] -->|Job| pool[Worker pool<br/>WORKER_COUNT]
        pool -->|Check| chk[Checker]
        pool -->|CheckResult| mon[Monitor<br/>Evaluate + Processor]
    end

    sched -->|ClaimDue / Release| db
    chk -->|HTTP GET via guarded dialer| target([Monitored sites])
    mon -->|RecordResult: one tx<br/>check + site + incident + outbox| db

    disp[Notification dispatcher] -->|WithNextPending| db
    disp -->|Send| tg[Telegram notifier]
    tg -->|sendMessage| tgapi([Telegram Bot API])

    ret[Retention job] -->|batched DELETE| db
```

### 5.4 Data flow: scheduler → notification

```mermaid
sequenceDiagram
    autonumber
    participant S as Scheduler
    participant DB as PostgreSQL
    participant W as Worker
    participant C as Checker
    participant T as Target site
    participant M as Monitor
    participant D as Dispatcher
    participant TG as Telegram

    loop every SCHEDULER_TICK
        S->>DB: ClaimDue(now, freeWorkers)
        DB-->>S: jobs (next_check_at moved to now+interval)
        S->>W: submit job
    end
    W->>C: Check(ctx, target)
    C->>T: GET url (attempts, retries, redirects)
    T-->>C: status / error
    C-->>W: CheckResult
    W->>M: Process(result)
    M->>DB: BEGIN; SELECT site FOR UPDATE; count transitions
    M->>M: Evaluate(policy, state, result) → Decision
    M->>DB: INSERT check; UPDATE site; open/close incident; INSERT notification (pending); COMMIT
    loop every NOTIFY_POLL_INTERVAL
        D->>DB: oldest pending FOR UPDATE SKIP LOCKED
        D->>TG: sendMessage
        alt ok
            D->>DB: state=sent
        else retryable
            D->>DB: attempts+1, next_attempt_at=now+backoff
        else permanent
            D->>DB: state=failed
        end
    end
```

Steps in prose:
1. The scheduler computes `free = WORKER_COUNT − busy` and, if `free > 0`, claims up to `free` due sites.
2. Each job goes to an idle worker (submission never blocks because capacity was reserved).
3. The worker runs the check with a context derived from the run context.
4. The worker passes the result to `monitor.Processor.Process`, which calls `ResultStore.RecordResult` with a closure that calls `Evaluate` and renders the message.
5. The transaction commits; the processor updates metrics (`checks_total`, `check_duration`, `state_transitions_total`) after commit.
6. The dispatcher, independently, delivers pending notifications.

---

## 6. Data model

PostgreSQL 17. All timestamps `timestamptz`, written by the application from `clock.Now()` (never `now()` in SQL), so tests control time. The schema below MUST be created by three goose migrations, one per stage that needs it (column order and constraint names may differ): `00001_sites_checks.sql` (6.1, 6.2; Stage 1), `00002_incidents.sql` (6.3; Stage 2), `00003_notifications.sql` (6.4; Stage 3). `sites` is created complete in `00001`, including columns used only later (`flapping`).

### 6.1 `sites`

```sql
CREATE TABLE sites (
    id                    bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name                  text        NOT NULL CHECK (char_length(name) BETWEEN 1 AND 100),
    url                   text        NOT NULL CHECK (char_length(url) <= 2048),
    interval_seconds      integer     NOT NULL CHECK (interval_seconds > 0),
    timeout_seconds       integer     NOT NULL CHECK (timeout_seconds > 0),
    enabled               boolean     NOT NULL DEFAULT true,
    status                text        NOT NULL DEFAULT 'unknown'
                                      CHECK (status IN ('unknown', 'up', 'down')),
    consecutive_failures  integer     NOT NULL DEFAULT 0 CHECK (consecutive_failures >= 0),
    consecutive_successes integer     NOT NULL DEFAULT 0 CHECK (consecutive_successes >= 0),
    streak_started_at     timestamptz NULL,
    flapping              boolean     NOT NULL DEFAULT false,
    status_changed_at     timestamptz NULL,
    last_checked_at       timestamptz NULL,
    next_check_at         timestamptz NOT NULL,
    created_at            timestamptz NOT NULL,
    updated_at            timestamptz NOT NULL,
    CHECK (consecutive_failures = 0 OR consecutive_successes = 0)
);
CREATE UNIQUE INDEX sites_url_key    ON sites (url);
CREATE INDEX        sites_due_idx    ON sites (next_check_at) WHERE enabled;
CREATE INDEX        sites_status_idx ON sites (status);
```

### 6.2 `checks`

```sql
CREATE TABLE checks (
    id               bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    site_id          bigint      NOT NULL REFERENCES sites (id) ON DELETE CASCADE,
    checked_at       timestamptz NOT NULL,
    success          boolean     NOT NULL,
    status_code      smallint    NULL CHECK (status_code BETWEEN 100 AND 599),
    response_time_ms integer     NULL CHECK (response_time_ms >= 0),
    error_kind       text        NULL CHECK (error_kind IN ('timeout', 'dns', 'connection', 'tls',
                                   'http_status', 'too_many_redirects', 'blocked_address', 'other')),
    error            text        NULL CHECK (octet_length(error) <= 512),
    attempts         smallint    NOT NULL CHECK (attempts >= 1),
    CHECK (success = (error_kind IS NULL))
);
CREATE INDEX checks_site_time_idx  ON checks (site_id, checked_at DESC, id DESC);
CREATE INDEX checks_checked_at_idx ON checks (checked_at);           -- retention
```

### 6.3 `incidents`

```sql
CREATE TABLE incidents (
    id           bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    site_id      bigint      NOT NULL REFERENCES sites (id) ON DELETE CASCADE,
    started_at   timestamptz NOT NULL,
    resolved_at  timestamptz NULL,
    cause        text        NOT NULL CHECK (octet_length(cause) <= 600),
    close_reason text        NULL CHECK (close_reason IN ('recovered', 'paused')),
    CHECK ((resolved_at IS NULL) = (close_reason IS NULL)),
    CHECK (resolved_at IS NULL OR resolved_at >= started_at)
);
CREATE UNIQUE INDEX incidents_one_open_per_site ON incidents (site_id) WHERE resolved_at IS NULL;
CREATE INDEX        incidents_site_started_idx  ON incidents (site_id, started_at DESC, id DESC);
CREATE INDEX        incidents_site_resolved_idx ON incidents (site_id, resolved_at)
                                                WHERE close_reason = 'recovered';
```

### 6.4 `notifications` (outbox)

```sql
CREATE TABLE notifications (
    id              bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    site_id         bigint      NOT NULL REFERENCES sites (id) ON DELETE CASCADE,
    incident_id     bigint      NULL REFERENCES incidents (id) ON DELETE SET NULL,
    kind            text        NOT NULL CHECK (kind IN ('down', 'up', 'flapping_start', 'flapping_end')),
    message         text        NOT NULL CHECK (char_length(message) <= 4096),
    state           text        NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'sent', 'failed')),
    attempts        integer     NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_attempt_at timestamptz NOT NULL,
    last_error      text        NULL CHECK (octet_length(last_error) <= 512),
    created_at      timestamptz NOT NULL,
    sent_at         timestamptz NULL
);
CREATE INDEX notifications_pending_idx    ON notifications (id) WHERE state = 'pending';
CREATE INDEX notifications_created_at_idx ON notifications (created_at) WHERE state <> 'pending';
```

### 6.5 Relationships

```mermaid
erDiagram
    sites ||--o{ checks : "has"
    sites ||--o{ incidents : "has"
    sites ||--o{ notifications : "has"
    incidents |o--o{ notifications : "about"
```

- Deleting a site cascades to checks, incidents, notifications.
- Transitions for flapping detection are derived from `incidents`: in window `W = (t − FLAP_WINDOW, t]`, `transitions = count(started_at ∈ W) + count(close_reason = 'recovered' AND resolved_at ∈ W)`. No separate transitions table.
- Volume estimate: 1000 sites × 1440 checks/day × 30 days ≈ 43.2 M `checks` rows ≈ 5–6 GB with indexes. Partitioning is out of scope (Section 16).

---

## 7. REST API contract

### 7.1 Conventions

- Base path `/api/v1`. JSON only, UTF-8. Success responses: `Content-Type: application/json; charset=utf-8`. Errors: `application/problem+json`.
- Timestamps: RFC 3339, UTC, millisecond precision: `2026-12-06T12:00:00.123Z`. Query parameters accept any RFC 3339 value with offset.
- IDs: positive 64-bit integers in JSON numbers.
- Field names: `snake_case`. Optional values that are absent are `null`, never omitted.
- Auth: `Authorization: Bearer <token>` when `API_TOKEN` is set (FR-29).
- Every response has header `X-Request-ID`.

### 7.2 Error format (RFC 9457)

```json
{
  "type": "urn:upwatch:problem:validation_failed",
  "title": "Validation failed",
  "status": 422,
  "detail": "Request body has 2 invalid fields.",
  "code": "validation_failed",
  "request_id": "9f86d081884c7d65",
  "errors": [
    { "field": "url", "code": "address_blocked", "message": "host resolves to a blocked address 10.0.0.5" },
    { "field": "interval_seconds", "code": "out_of_range", "message": "must be between 30 and 3600" }
  ]
}
```

`type` is always `urn:upwatch:problem:<code>`. `errors` is present only for `validation_failed`. `detail` for `500` is always `"Internal server error."` (no internals leaked).

| HTTP | `code` | When |
|------|--------|------|
| 400 | `invalid_json` | Malformed JSON, unknown field, trailing data, wrong JSON type |
| 400 | `invalid_query_param` | Bad `limit`, `from`, `to`, `period`, `status`, `enabled`, `open`; `from ≥ to`; `period` with `from`/`to` |
| 400 | `invalid_cursor` | Cursor not decodable |
| 400 | `invalid_path_param` | `{id}` not a positive int64 |
| 401 | `unauthorized` | Missing/wrong bearer token |
| 404 | `site_not_found` | Site id does not exist |
| 404 | `route_not_found` | No route matches |
| 405 | `method_not_allowed` | Route exists, method doesn't; `Allow` header set |
| 409 | `site_already_exists` | Normalized URL already registered |
| 409 | `site_limit_reached` | `MAX_SITES` reached |
| 413 | `payload_too_large` | Body > 64 KiB |
| 415 | `unsupported_media_type` | Non-JSON content type on POST/PATCH |
| 422 | `validation_failed` | Field-level errors (see below) |
| 500 | `internal_error` | Unexpected error |
| 503 | `not_ready` | `/readyz` only |

Field error codes: `required`, `invalid_url`, `scheme_not_allowed`, `address_blocked`, `unresolvable_host`, `too_long`, `empty`, `invalid_characters` (control characters in `name`), `out_of_range`, `timeout_budget_exceeded`, `immutable`, `null_not_allowed`. All field errors of a request are reported together, sorted by field name.

### 7.3 Pagination

Cursor-based for all list endpoints.
- `limit`: integer 1–200, default 50. Outside the range → `400 invalid_query_param`.
- `cursor`: opaque string from a previous `next_cursor`. Encoding: base64url (no padding) of a JSON object holding the last item's sort key, e.g. `{"id":51}` or `{"t":"2026-12-06T12:00:00.123456Z","id":9001}`. Clients MUST NOT construct it.
- Response envelope:

```json
{ "items": [ ... ], "next_cursor": "eyJpZCI6NTB9" }
```

`next_cursor` is `null` when there are no more items (implementation fetches `limit + 1` rows). A cursor is only meaningful with the same filters it was produced with.

### 7.4 Endpoints

| Method | Path | Purpose | Success |
|--------|------|---------|---------|
| POST   | `/api/v1/sites` | Create site (FR-1) | 201 |
| GET    | `/api/v1/sites` | List sites (FR-4) | 200 |
| GET    | `/api/v1/sites/{id}` | Get site (FR-5) | 200 |
| PATCH  | `/api/v1/sites/{id}` | Update site (FR-6, FR-7) | 200 |
| DELETE | `/api/v1/sites/{id}` | Delete site (FR-8) | 204 |
| GET    | `/api/v1/sites/{id}/checks` | Check history (FR-24) | 200 |
| GET    | `/api/v1/sites/{id}/uptime` | Uptime report (FR-25) | 200 |
| GET    | `/api/v1/sites/{id}/incidents` | Incident history (FR-26) | 200 |
| GET    | `/healthz` | Liveness (FR-27) | 200 |
| GET    | `/readyz` | Readiness (FR-27) | 200 / 503 |
| GET    | `/metrics` | Prometheus (FR-28) | 200 |

#### 7.4.1 Site object

```json
{
  "id": 42,
  "name": "Example API",
  "url": "https://api.example.com/health",
  "interval_seconds": 60,
  "timeout_seconds": 10,
  "enabled": true,
  "status": "up",
  "flapping": false,
  "consecutive_failures": 0,
  "consecutive_successes": 17,
  "status_changed_at": "2026-12-06T11:43:10.512Z",
  "last_check": {
    "id": 90211,
    "checked_at": "2026-12-06T12:00:01.004Z",
    "success": true,
    "status_code": 200,
    "response_time_ms": 132,
    "error_kind": null,
    "error": null,
    "attempts": 1
  },
  "next_check_at": "2026-12-06T12:01:01.004Z",
  "created_at": "2026-12-01T09:00:00.000Z",
  "updated_at": "2026-12-01T09:00:00.000Z"
}
```

`last_check` is `null` before the first check.

#### 7.4.2 `POST /api/v1/sites`

Request:
```json
{ "url": "https://api.example.com/health", "name": "Example API", "interval_seconds": 60, "timeout_seconds": 10, "enabled": true }
```

| Field | Type | Required | Rules |
|-------|------|----------|-------|
| `url` | string | yes | FR-2, FR-3 |
| `name` | string | no | Trimmed; 1–100 characters (runes); no control characters |
| `interval_seconds` | integer | no | `MIN_INTERVAL` ≤ v ≤ `MAX_INTERVAL` (in seconds) |
| `timeout_seconds` | integer | no | 1 ≤ v ≤ `MAX_TIMEOUT`; **budget rule**: `v × (1 + CHECK_RETRIES) + CHECK_RETRIES × CHECK_RETRY_DELAY ≤ interval_seconds`, else `timeout_budget_exceeded` |
| `enabled` | boolean | no | — |

Response `201` + `Location` + site object. Errors: 400, 401, 409, 413, 415, 422.

#### 7.4.3 `GET /api/v1/sites`

Query: `limit`, `cursor`, `status`, `enabled`. Response `200`:

```json
{ "items": [ { "id": 1, "name": "...", "...": "..." } ], "next_cursor": null }
```

#### 7.4.4 `GET /api/v1/sites/{id}` → `200` site object; `404 site_not_found`.

#### 7.4.5 `PATCH /api/v1/sites/{id}`

```json
{ "interval_seconds": 120, "enabled": false }
```
Response `200` site object. Errors: 400, 401, 404, 413, 415, 422.

`DELETE /api/v1/sites/{id}` → `204`, empty body; `404 site_not_found`.

#### 7.4.6 `GET /api/v1/sites/{id}/checks`

Query: `from`, `to`, `limit`, `cursor`.

```json
{
  "items": [
    {
      "id": 90211,
      "checked_at": "2026-12-06T12:00:01.004Z",
      "success": false,
      "status_code": 503,
      "response_time_ms": 87,
      "error_kind": "http_status",
      "error": "unexpected status 503",
      "attempts": 2
    }
  ],
  "next_cursor": "eyJ0IjoiMjAyNi0xMi0wNlQxMjowMDowMS4wMDRaIiwiaWQiOjkwMjExfQ"
}
```

#### 7.4.7 `GET /api/v1/sites/{id}/uptime`

Query: `period` **or** `from` + `to` (both required if either is given).

```json
{
  "site_id": 42,
  "from": "2026-12-05T12:00:00.000Z",
  "to": "2026-12-06T12:00:00.000Z",
  "total_checks": 1440,
  "successful_checks": 1437,
  "failed_checks": 3,
  "uptime_percent": 99.792,
  "avg_response_time_ms": 128,
  "p95_response_time_ms": 241,
  "incident_count": 1,
  "downtime_seconds": 182
}
```

`incident_count` = incidents overlapping `[from, to)`. `p95` uses `percentile_cont(0.95)`.

#### 7.4.8 `GET /api/v1/sites/{id}/incidents`

Query: `open`, `limit`, `cursor`.

```json
{
  "items": [
    {
      "id": 7,
      "site_id": 42,
      "started_at": "2026-12-06T08:12:00.000Z",
      "resolved_at": "2026-12-06T08:15:02.000Z",
      "duration_seconds": 182,
      "cause": "http_status: unexpected status 503",
      "close_reason": "recovered"
    }
  ],
  "next_cursor": null
}
```

#### 7.4.9 Operational endpoints

- `GET /healthz` → `200 {"status":"ok"}`
- `GET /readyz` → `200 {"status":"ready"}` or `503` problem `not_ready`
- `GET /metrics` → Prometheus text exposition format

---

## 8. Check logic

### 8.1 Intervals and timeouts

| Setting | Scope | Default | Range |
|---------|-------|---------|-------|
| Interval | per site | `DEFAULT_INTERVAL` = 60 s | `MIN_INTERVAL` (30 s) – `MAX_INTERVAL` (3600 s) |
| Timeout per attempt | per site | `DEFAULT_TIMEOUT` = 10 s | 1 s – `MAX_TIMEOUT` (30 s), plus budget rule (7.4.2) |
| Retries per check | global | `CHECK_RETRIES` = 1 | 0–3 |
| Delay between attempts | global | `CHECK_RETRY_DELAY` = 2 s | 0–10 s |

The budget rule guarantees a check (worst case) finishes before the site's next due time, so checks of one site never overlap.

### 8.2 Scheduling

- The scheduler loop wakes every `SCHEDULER_TICK` (1 s). `free = WORKER_COUNT − busy`; if `free = 0` it skips the tick and increments `upwatch_scheduler_skipped_ticks_total`.
- Claim query (normative semantics; `$1 = now`, `$2 = limit`):

```sql
UPDATE sites s
SET    next_check_at = $1 + make_interval(secs => s.interval_seconds)
FROM  (SELECT id, next_check_at AS due_at
       FROM   sites
       WHERE  enabled AND next_check_at <= $1
       ORDER  BY next_check_at
       LIMIT  $2
       FOR UPDATE SKIP LOCKED) d
WHERE  s.id = d.id
RETURNING s.id, s.url, s.timeout_seconds, d.due_at;
```

- `FOR UPDATE SKIP LOCKED` makes concurrent claimers safe (FR-10 AC2); the design is replica-safe but multi-replica is not a goal (NG-6).
- After a restart, all overdue sites are due at once; the worker count bounds concurrency, and lag drains at `WORKER_COUNT / avg check duration` checks/s.
- No jitter: sites created at different times are naturally spread.

### 8.3 Check execution (summary of FR-11–FR-14)

```
for attempt := 1; ; attempt++ {
    result = doAttempt(ctx with timeout)          // GET, redirects ≤ 5, guarded dialer
    if result.success or !retryable(result) or attempt == 1+CHECK_RETRIES { break }
    sleep(CHECK_RETRY_DELAY) or return early if ctx cancelled
}
```

`retryable`: `error_kind ∈ {timeout, dns, connection}` or `500 ≤ status_code ≤ 599`.

The checker uses one `http.Client` per checker instance with: custom `Transport` (`Proxy: nil`, `DisableKeepAlives: true`, `DialContext` with guard `Control`, `TLSHandshakeTimeout` = attempt timeout, `ResponseHeaderTimeout` = attempt timeout, `MaxResponseHeaderBytes = 64 KiB`) and `CheckRedirect` enforcing the hop limit and scheme.

### 8.4 Status state machine

Counters update first: success → `consecutive_successes += 1`, `consecutive_failures = 0`; failure → the reverse. When a counter goes 0 → 1, `streak_started_at = checked_at`.

| # | Current status | Check | Condition after counter update | New status | Incident | Notification (if not flapping) |
|---|----------------|-------|-------------------------------|------------|----------|-------------------------------|
| 1 | `unknown` | success | — | `up` | — | none |
| 2 | `unknown` | failure | `consecutive_failures < FAILURE_THRESHOLD` | `unknown` | — | none |
| 3 | `unknown` | failure | `consecutive_failures ≥ FAILURE_THRESHOLD` | `down` | open | `down` |
| 4 | `up` | success | — | `up` | — | none |
| 5 | `up` | failure | `consecutive_failures < FAILURE_THRESHOLD` | `up` | — | none |
| 6 | `up` | failure | `consecutive_failures ≥ FAILURE_THRESHOLD` | `down` | open | `down` |
| 7 | `down` | failure | — | `down` | — | none |
| 8 | `down` | success | `consecutive_successes < RECOVERY_THRESHOLD` | `down` | — | none |
| 9 | `down` | success | `consecutive_successes ≥ RECOVERY_THRESHOLD` | `up` | close (`recovered`) | `up` |

On every transition: `status_changed_at = checked_at`. Conditions use `≥` (not `=`) so that lowering a threshold between restarts cannot leave a site stuck; because the status changes on the first match, a transition still happens once per streak.

### 8.5 Result processing transaction

```
BEGIN
  SELECT … FROM sites WHERE id = $site FOR UPDATE      -- missing or !enabled → ROLLBACK, discard
  transitions := count from incidents (Section 6.5)    -- only if FLAP_THRESHOLD > 0
  decision, message := eval(site, transitions)
  INSERT INTO checks …
  UPDATE sites SET status, counters, streak_started_at, flapping, status_changed_at,
                   last_checked_at = checked_at, updated_at = now
  [UPDATE incidents SET resolved_at, close_reason='recovered' WHERE site_id AND resolved_at IS NULL]
  [INSERT INTO incidents …]
  [INSERT INTO notifications (…, state='pending', next_attempt_at=now, created_at=now)]
COMMIT
```

On any error: rollback, log ERROR, increment `upwatch_result_store_errors_total`; the check is lost but site state stays consistent.

### 8.6 Flapping protection

Two layers:
1. **Hysteresis** — 3 failures to go down, 2 successes to come up (8.4). A single blip never notifies.
2. **Flap detection** (`FLAP_THRESHOLD > 0`):
   - When a check produces a transition and `flapping = false` and `transitionsInWindow + 1 ≥ FLAP_THRESHOLD`: set `flapping = true`; the notification is `flapping_start` (replaces `down`/`up`).
   - When a check produces a transition and `flapping = true`: no notification.
   - When a check produces **no** transition, `flapping = true`, and `status_changed_at ≤ checked_at − FLAP_WINDOW`: set `flapping = false`; notification `flapping_end`.
   - Incidents are recorded regardless of flapping.
   - At most one notification per check.

Example (defaults, 4 in 30 min): DOWN 10:00 (notify), UP 10:05 (notify), DOWN 10:10 (notify), UP 10:15 → 4th transition → `flapping_start`; DOWN 10:20, UP 10:22 → silent; no change until 10:52 → first check after 10:52 → `flapping_end` ("Current status: UP").

---

## 9. Notifications

### 9.1 When notifications are created

| Kind | Trigger |
|------|---------|
| `down` | Transition to `down` (rows 3, 6 of 8.4), not flapping |
| `up` | Transition `down → up` (row 9), not flapping |
| `flapping_start` | Transition that makes the site flapping (8.6) |
| `flapping_end` | Flapping cleared (8.6) |

Never created for: `unknown → up`, pausing/resuming, deleting, configuration changes.

### 9.2 Delivery (dispatcher)

- One dispatcher goroutine. Loop: take the pending notification with the smallest `id` (`FOR UPDATE SKIP LOCKED`). If none, or its `next_attempt_at > now`, wait `NOTIFY_POLL_INTERVAL` (1 s). Otherwise check age (`NOTIFY_MAX_AGE`), call `Notifier.Send` with timeout `TELEGRAM_TIMEOUT` (10 s), apply the outcome (FR-20, FR-21) and commit; loop again immediately.
- Strict FIFO is intentional: there is one destination chat, so message order matters more than throughput.
- The row lock is held during `Send`; this is acceptable for one dispatcher and keeps state consistent.

Telegram request:
```http
POST {TELEGRAM_API_URL}/bot{TELEGRAM_BOT_TOKEN}/sendMessage
Content-Type: application/json

{"chat_id":"-1001234567890","text":"<message>","parse_mode":"HTML","link_preview_options":{"is_disabled":true}}
```

Response mapping:

| Response | Outcome |
|----------|---------|
| 200 and `"ok": true` | `sent` |
| 429 | `pending`, `next_attempt_at = now + retry_after` (default 30 s) |
| 400, 401, 403, 404 | `failed` (`last_error = "telegram <code>: <description>"`) |
| 5xx, other status, network error, timeout | `pending`, `next_attempt_at = now + backoff(attempts)` |

### 9.3 Message format

`parse_mode = HTML`. `{name}`, `{url}`, `{reason}` are escaped with `html.EscapeString`. Times are UTC, format `2006-01-02 15:04:05 UTC`. Durations use Go's `time.Duration.String()` after rounding to seconds (`5m2s`). `{reason}` is the check's `error` prefixed by its kind, truncated to 300 bytes. Messages are rendered by `text/template` from embedded templates. Exact templates (lines separated by `\n`):

**down**
```
🔴 <b>DOWN</b> · {name}
{url}
Since: {incident.started_at}
Reason: {error_kind}: {error}
Failed checks: {consecutive_failures}
```

**up**
```
🟢 <b>UP</b> · {name}
{url}
Recovered: {incident.resolved_at}
Downtime: {resolved_at − started_at}
```

**flapping_start**
```
🟠 <b>FLAPPING</b> · {name}
{url}
State changed {n} times in {FLAP_WINDOW}. Notifications for this site are paused until it is stable for {FLAP_WINDOW}.
Current status: {STATUS}
```

**flapping_end**
```
🔵 <b>STABLE</b> · {name}
{url}
No state changes for {FLAP_WINDOW}. Notifications resumed.
Current status: {STATUS}
```

`{STATUS}` is `UP` or `DOWN`. No trailing newline.

Example (down):
```
🔴 <b>DOWN</b> · Example API
https://api.example.com/health
Since: 2026-12-06 08:12:00 UTC
Reason: http_status: unexpected status 503
Failed checks: 3
```

### 9.4 Behavior when Telegram is unavailable

- `backoff(n) = min(NOTIFY_BACKOFF_BASE × 2^(n−1) × J, NOTIFY_BACKOFF_MAX)`, where `n` = attempts after increment and `J` is uniform in [0.8, 1.2] (jitter is applied before the cap, so a delay never exceeds the max). Nominal defaults: 5 s, 10 s, 20 s, 40 s, 80 s, 160 s, 300 s, 300 s, …
- Gives up after `NOTIFY_MAX_ATTEMPTS` (20) attempts or `NOTIFY_MAX_AGE` (24 h); ≈ 75 min of retries at defaults before the attempt limit.
- Monitoring is never blocked by notifications: checks and state changes continue; only the outbox grows (`upwatch_notifications_pending`).
- Unit tests use a fake `Notifier` and fake clock; integration tests use an `httptest` fake Telegram server.

---

## 10. Prometheus metrics

Namespace `upwatch_`. Registered in a custom `prometheus.Registry` (not the global default) together with `collectors.NewGoCollector()` and `collectors.NewProcessCollector()`.

| Name | Type | Labels | Description |
|------|------|--------|-------------|
| `upwatch_build_info` | Gauge (=1) | `version`, `commit`, `go_version` | Build metadata |
| `upwatch_checks_total` | Counter | `result` (`success`\|`failure`), `error_kind` (`none` or a kind from FR-13) | Finished, stored checks |
| `upwatch_check_duration_seconds` | Histogram | `result` | Whole check duration incl. retries. Buckets: 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60 |
| `upwatch_check_attempts_total` | Counter | — | HTTP attempts made |
| `upwatch_state_transitions_total` | Counter | `to` (`up`\|`down`) | Status transitions |
| `upwatch_site_up` | Gauge | `site_id` | 1 = up, 0 = down; only enabled sites with status ≠ unknown. Collected from DB at scrape time |
| `upwatch_sites` | Gauge | `status` (`unknown`\|`up`\|`down`), `enabled` (`true`\|`false`) | Site counts, from DB at scrape time |
| `upwatch_scheduler_lag_seconds` | Histogram | — | `claim_time − due_at`. Buckets: 0.1, 0.25, 0.5, 1, 2, 5, 10, 30, 60 |
| `upwatch_scheduler_claimed_total` | Counter | — | Jobs claimed |
| `upwatch_scheduler_skipped_ticks_total` | Counter | — | Ticks skipped because no worker was free |
| `upwatch_workers_busy` | Gauge | — | Workers running a check |
| `upwatch_workers_total` | Gauge | — | `WORKER_COUNT` |
| `upwatch_result_store_errors_total` | Counter | — | Failed `RecordResult` transactions |
| `upwatch_notifications_created_total` | Counter | `kind` | Notifications enqueued |
| `upwatch_notifications_send_total` | Counter | `kind`, `outcome` (`sent`\|`retry`\|`failed`) | Delivery attempts by outcome |
| `upwatch_notifications_pending` | Gauge | — | Pending rows, from DB at scrape time |
| `upwatch_retention_deleted_total` | Counter | `table` (`checks`\|`notifications`) | Rows deleted |
| `upwatch_http_requests_total` | Counter | `method`, `route`, `code` | API requests; `route` = matched pattern or `unmatched` |
| `upwatch_http_request_duration_seconds` | Histogram | `method`, `route` | Default buckets (`prometheus.DefBuckets`) |
| `upwatch_db_pool_conns` | Gauge | `state` (`acquired`\|`idle`\|`total`) | From `pgxpool.Stat()` at scrape time |

Rules:
- `site_id` is the only per-site label and appears only on gauges computed at scrape time, so deleted sites disappear from output immediately. Cardinality ≤ `MAX_SITES`.
- DB-backed collectors run with a 2 s timeout; on error they emit nothing for that scrape and log WARN.
- No URL or site name is used as a label.

---

## 11. Configuration

Environment variable = `UPWATCH_` + name. YAML key = name in lower case (flat file, e.g. `worker_count: 50`). Durations use Go syntax (`1s`, `5m`, `720h`). Precedence: default < YAML < env.

| Name | Type | Default | Constraints | Description |
|------|------|---------|-------------|-------------|
| `CONFIG_FILE` | string | `""` | env only; or flag `-config` | YAML file path |
| `HTTP_ADDR` | string | `:8080` | `host:port` | API, health, metrics listener |
| `HTTP_READ_HEADER_TIMEOUT` | duration | `5s` | > 0 | |
| `HTTP_READ_TIMEOUT` | duration | `10s` | > 0 | |
| `HTTP_WRITE_TIMEOUT` | duration | `30s` | > 0 | |
| `HTTP_IDLE_TIMEOUT` | duration | `60s` | > 0 | |
| `API_TOKEN` | string (secret) | `""` | empty or ≥ 32 chars | Bearer token; empty = auth off |
| `DATABASE_URL` | string (secret) | — | **required**; pgx DSN/URL | e.g. `postgres://upwatch:upwatch@postgres:5432/upwatch?sslmode=disable` |
| `DB_MAX_CONNS` | int | `10` | 2–100 | pgxpool max connections |
| `DB_CONNECT_TIMEOUT` | duration | `30s` | > 0 | Total time to retry initial connect (1 s between tries) |
| `MIGRATE_ON_START` | bool | `true` | | Apply migrations in `serve` |
| `LOG_LEVEL` | string | `info` | `debug\|info\|warn\|error` | |
| `LOG_FORMAT` | string | `json` | `json\|text` | |
| `SCHEDULER_TICK` | duration | `1s` | 100ms–10s | |
| `WORKER_COUNT` | int | `50` | 1–500 | Concurrent checks |
| `MAX_SITES` | int | `1000` | 1–100000 | |
| `DEFAULT_INTERVAL` | duration | `60s` | whole seconds; `MIN_INTERVAL` ≤ v ≤ `MAX_INTERVAL` | |
| `MIN_INTERVAL` | duration | `30s` | whole seconds; ≥ 1s | |
| `MAX_INTERVAL` | duration | `1h` | whole seconds; ≥ `MIN_INTERVAL` | |
| `DEFAULT_TIMEOUT` | duration | `10s` | whole seconds; ≤ `MAX_TIMEOUT`; budget rule against `MIN_INTERVAL` | |
| `MAX_TIMEOUT` | duration | `30s` | whole seconds; 1s–60s | |
| `CHECK_RETRIES` | int | `1` | 0–3 | |
| `CHECK_RETRY_DELAY` | duration | `2s` | 0–10s | |
| `CHECK_MAX_REDIRECTS` | int | `5` | 0–10 | |
| `CHECK_MAX_BODY_BYTES` | int | `1048576` | 0–10485760 | |
| `FAILURE_THRESHOLD` | int | `3` | 1–10 | |
| `RECOVERY_THRESHOLD` | int | `2` | 1–10 | |
| `FLAP_THRESHOLD` | int | `4` | 0 (off) or 2–20 | |
| `FLAP_WINDOW` | duration | `30m` | 1m–24h | |
| `SSRF_ALLOW_PRIVATE` | bool | `false` | | Disable SSRF guard (dev/tests only); WARN logged at startup when true |
| `TELEGRAM_BOT_TOKEN` | string (secret) | `""` | set together with `TELEGRAM_CHAT_ID` | |
| `TELEGRAM_CHAT_ID` | string | `""` | integer or `@channelname` | |
| `TELEGRAM_API_URL` | string | `https://api.telegram.org` | absolute http(s) URL | Overridden in tests |
| `TELEGRAM_TIMEOUT` | duration | `10s` | 1s–60s | |
| `NOTIFY_POLL_INTERVAL` | duration | `1s` | 100ms–1m | |
| `NOTIFY_BACKOFF_BASE` | duration | `5s` | 100ms–1m | |
| `NOTIFY_BACKOFF_MAX` | duration | `5m` | ≥ base | |
| `NOTIFY_MAX_ATTEMPTS` | int | `20` | 1–100 | |
| `NOTIFY_MAX_AGE` | duration | `24h` | 1m–168h | |
| `RETENTION` | duration | `720h` | 0 (off) or ≥ 1h | Check/notification retention (30 days) |
| `RETENTION_INTERVAL` | duration | `1h` | 1m–24h | |
| `RETENTION_BATCH` | int | `10000` | 100–100000 | |
| `SHUTDOWN_TIMEOUT` | duration | `30s` | 1s–5m | |

Invalid values (unparsable or out of range) → startup fails with exit code 2 listing every invalid key. `.env.example` in the repo lists all variables with defaults; `config.example.yaml` shows the YAML form.

---

## 12. Application lifecycle

### 12.1 Startup (`upwatch serve`)

1. Parse flags and load config (FR-31). On error: print to stderr, exit 2.
2. Create the slog logger. Log INFO `msg="starting"` with version and a redacted config summary.
3. Connect `pgxpool` and ping, retrying every 1 s until `DB_CONNECT_TIMEOUT`. On failure: ERROR, exit 1.
4. If `MIGRATE_ON_START`: run goose `Up` with the Postgres session locker. On failure: ERROR, exit 1.
5. Create metrics registry, store, checker, monitor, notifier (Telegram or Log), dispatcher, worker pool, scheduler, retention job, HTTP server.
6. Start, each in its own goroutine (`sync.WaitGroup.Go`): dispatcher, worker pool, scheduler, retention, HTTP server (`net.Listen` first, so a bind error exits 1 before anything else runs).
7. Mark ready (`/readyz` can now return 200). Log INFO `msg="started"` with `addr`.

### 12.2 Graceful shutdown

Triggered by SIGINT/SIGTERM (`signal.NotifyContext`) or a fatal component error. A single deadline `SHUTDOWN_TIMEOUT` covers all steps:

1. Mark not ready (`/readyz` → 503). Log INFO `msg="shutting down"`.
2. Stop the scheduler: no new claims. Jobs claimed but not started are released (`next_check_at = claimed_at`).
3. Close the worker pool's intake; in-flight checks continue until finished (bounded by their timeout budget). When the deadline is 1 s away, cancel the checks' context; cancelled results are discarded (FR-33 AC3).
4. `http.Server.Shutdown` with the remaining deadline.
5. Stop the retention job (cancels its context between batches).
6. Stop the dispatcher after its current send completes (send has its own `TELEGRAM_TIMEOUT`).
7. Close the DB pool. Log INFO `msg="stopped"`. Exit 0; if the deadline was exceeded, log ERROR and exit 1.

Second signal during shutdown → immediate exit 1.

### 12.3 Runtime failure handling

- DB errors in scheduler/dispatcher/retention loops: log and retry on the next tick (NFR-6); never exit.
- Panic inside a worker: recovered, logged at ERROR with stack, counted as `upwatch_result_store_errors_total`; the worker continues.
- HTTP listener error after start (not `http.ErrServerClosed`): triggers shutdown, exit 1.

---

## 13. Testing strategy

### 13.1 Levels

| Level | Build tag | Needs Docker | Command | Scope |
|-------|-----------|--------------|---------|-------|
| Unit | none | no | `make test` | Pure logic, handlers with fakes, checker against `httptest` |
| Integration | `integration` | yes | `make test-integration` | `storage/postgres` and components wired to a real Postgres (testcontainers, `postgres:17-alpine`), one container per package, schema reset between tests via `TRUNCATE … RESTART IDENTITY CASCADE` |
| End-to-end | `e2e` | yes | `make test-e2e` | Whole app in-process (`app.Run`) against testcontainers Postgres, fake Telegram, controllable target server |
| Load | `load` | yes | `make loadtest` | NFR-1–NFR-3; manual / `workflow_dispatch`, not on every PR |

All tests use the standard `testing` package (table-driven, `t.Run`, `t.Parallel()` where safe, `t.Cleanup`). Time-dependent loops (scheduler tick, dispatcher poll, backoff, retry delay) are tested with `testing/synctest`; DB-facing logic uses the injected `clock.Clock` fake.

### 13.2 Coverage by package

| Package | Unit | Integration |
|---------|------|-------------|
| `config` | defaults, YAML, env precedence, every validation rule, error aggregation | — |
| `urlguard` | FR-2 normalization table, NFR-7 range table, resolver check with fake resolver, dial `Control` | — |
| `checker` | each `error_kind`, retries/retryable set, redirects (limit, scheme, to blocked IP), body limit, timeout, TLS (`httptest.NewTLSServer` with untrusted cert), User-Agent | — |
| `monitor` | `Evaluate`: all 9 rows of 8.4, threshold boundaries, streak timestamps, flapping start/suppress/end, flapping disabled | `RecordResult` transaction, discard for deleted/disabled site, rollback on error |
| `notify` | golden templates, HTML escaping, backoff (with jitter bounds), Telegram client against fake server (200, 429 with `retry_after`, 400, 500, timeout), token redaction, dispatcher FIFO & outcomes with fake outbox | outbox locking and state updates |
| `scheduler` | free-worker accounting, skip when busy, release on shutdown (fake `JobSource`) | `ClaimDue` correctness and concurrency (2 claimers), disabled sites never claimed |
| `httpapi` | every endpoint × success and each error code in 7.2, pagination, auth, body limit, content type, request ID, panic recovery, 404/405 JSON | — |
| `storage/postgres` | — | every repository method, cursor pagination, uptime math (FR-25 AC2–AC4), retention, migrations up/down/up |
| `retention` | loop and batching with fake store | real deletes |
| `metrics` | names/types/labels present (NFR-12) | DB-backed collectors |
| `app` | — | startup/shutdown ordering via e2e |

### 13.3 End-to-end scenarios (`test/e2e`)

Common setup: `SSRF_ALLOW_PRIVATE=true`, `MIN_INTERVAL=1s`, `DEFAULT_TIMEOUT=1s`, `CHECK_RETRIES=0`, `FAILURE_THRESHOLD=3`, `RECOVERY_THRESHOLD=2`, `FLAP_THRESHOLD=0` (except E2E-5), fake Telegram on `httptest`, target server whose status code is switchable at runtime.

| ID | Scenario | Pass condition |
|----|----------|----------------|
| E2E-1 | Happy path: create site (interval 1 s) → wait | Within 3 s status `up`, ≥ 1 check, no Telegram message |
| E2E-2 | Outage and recovery: target → 500, later → 200 | **Stage 1:** `GET /api/v1/sites/{id}` shows `down` after exactly 3 failed checks and `up` after exactly 2 successful ones (FR-16 AC2). **+ Stage 2:** one incident with `close_reason = recovered`; uptime endpoint matches DB counts. **+ Stage 3:** `down` message received ≤ 6 s after switch (NFR-18), then `up` message. **+ Stage 4:** `/metrics` has `upwatch_state_transitions_total{to="down"} 1` |
| E2E-3 | Telegram outage: fake Telegram returns 500 for 5 s during an outage | Message delivered after it returns; `attempts > 1`; order preserved |
| E2E-4 | Crash durability: the app runs as a subprocess (binary built in `TestMain`); with fake Telegram returning 500, cause a `down` transition, send SIGKILL, make Telegram healthy, start a new process on the same DB | Pending notification delivered by the second process; site status, counters, and open incident unchanged (NFR-4) |
| E2E-5 | Flapping: `FLAP_THRESHOLD=4`, `FLAP_WINDOW=20s`, toggle target to create 4 transitions | Messages: `down`, `up`, `down`, `flapping_start`; then stable 20 s → `flapping_end` |
| E2E-6 | Graceful shutdown: `MAX_TIMEOUT=30s`, site with `interval_seconds=60`, `timeout_seconds=30`, target sleeps 60 s, `SHUTDOWN_TIMEOUT=5s`; cancel the run context 1 s after the check starts | `Run` returns within 5.5 s; no check row stored for that site (NFR-17, FR-33 AC3) |
| E2E-7 | SSRF on: `SSRF_ALLOW_PRIVATE=false`, `POST` with `http://127.0.0.1:<port>/` | `422 address_blocked` |

### 13.4 Load test (`test/load`)

Starts Postgres (testcontainers), a stub target (200 after 200 ms), the app with `WORKER_COUNT=50`, `SSRF_ALLOW_PRIVATE=true`; creates 1000 sites at 60 s interval; runs 10 min; reads `/metrics` and the DB; prints a report and fails if NFR-1, NFR-2 (RSS via `/proc/self/status` or process metrics), or NFR-3 thresholds are violated. Seeds 43 200 checks for one site for the NFR-3 query part.

### 13.5 Coverage targets and CI gates

- NFR-14 thresholds, measured with `go test -race -coverpkg=./internal/... -coverprofile` for unit and integration runs, merged, and checked by `scripts/coverage-check.sh` (uses `go tool cover -func`).
- All tests run with `-race`, `-count=1`, `-shuffle=on`.
- Flaky-test policy: e2e waits use polling with deadlines (`waitFor(t, 6*time.Second, cond)`), never fixed sleeps.

---

## 14. Repository structure and README

### 14.1 Directory tree

```
upwatch/
├── .github/
│   └── workflows/
│       ├── ci.yml                 # lint, unit, integration, e2e, govulncheck, coverage, docker build
│       └── release.yml            # on tag v*: build & push image to ghcr.io (Stage 5)
├── api/
│   └── openapi.yaml               # OpenAPI 3.1 description of Section 7 (Stage 5)
├── cmd/
│   └── upwatch/
│       └── main.go
├── deploy/
│   └── prometheus/
│       └── prometheus.yml         # scrape upwatch:8080/metrics every 15s
├── docs/
│   └── adr/                       # Architecture Decision Records (MADR), e.g. 0001-db-driven-scheduler.md
├── internal/
│   ├── app/
│   ├── checker/
│   ├── clock/
│   ├── config/
│   ├── domain/
│   ├── httpapi/
│   ├── metrics/
│   ├── monitor/
│   ├── notify/
│   │   ├── templates/             # *.tmpl, embedded
│   │   └── testdata/              # *.golden
│   ├── retention/
│   ├── scheduler/
│   ├── storage/
│   │   └── postgres/
│   └── urlguard/
├── migrations/
│   ├── 00001_sites_checks.sql
│   ├── 00002_incidents.sql
│   ├── 00003_notifications.sql
│   └── embed.go                   # package migrations; //go:embed *.sql
├── scripts/
│   └── coverage-check.sh
├── test/
│   ├── e2e/
│   └── load/
├── .dockerignore
├── .env.example
├── .gitignore
├── .golangci.yml
├── config.example.yaml
├── docker-compose.yml
├── Dockerfile
├── go.mod                         # module github.com/<owner>/upwatch, go 1.25
├── go.sum
├── LICENSE                        # MIT
├── Makefile
├── README.md
└── SPEC.md
```

### 14.2 Toolchain and infrastructure files

- **Go**: `go 1.25` in `go.mod`. Reason: `testing/synctest` is stable from 1.25 (deterministic tests of tick/backoff loops), `sync.WaitGroup.Go`, container-aware `GOMAXPROCS` (relevant in Docker). `net/http` patterns (`GET /api/v1/sites/{id}`, `r.PathValue`, `r.Pattern`) are used for routing.
- **Dockerfile** (multi-stage): `golang:1.25-alpine` builder with module cache mount, `CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X …version/commit/date"`; final `gcr.io/distroless/static-debian12:nonroot`, `USER 65532:65532`, `EXPOSE 8080`, `HEALTHCHECK CMD ["/upwatch","healthcheck"]`, `ENTRYPOINT ["/upwatch"]`, `CMD ["serve"]`.
- **docker-compose.yml**: services `postgres` (`postgres:17-alpine`, named volume, `pg_isready` healthcheck), `upwatch` (built from Dockerfile, `depends_on: postgres: condition: service_healthy`, `env_file: .env` optional, port `8080:8080`), `prometheus` (image pinned to an exact version tag, config from `deploy/prometheus/prometheus.yml`, port `9090:9090`). No `latest` tags.
- **Makefile** targets: `build`, `run` (local binary), `test`, `test-integration`, `test-e2e`, `test-all`, `cover` (HTML report), `cover-check`, `lint`, `fmt`, `vuln`, `migrate-up`, `migrate-down`, `docker-build`, `up` (`docker compose up -d --build`), `down`, `logs`, `loadtest`, `help` (default, lists targets).
- **.golangci.yml** (golangci-lint v2): linters `errcheck`, `govet`, `staticcheck`, `unused`, `ineffassign`, `gosec`, `bodyclose`, `noctx`, `errorlint`, `rowserrcheck`, `sqlclosecheck`, `contextcheck`, `misspell`, `revive`, `gocritic`, `nilerr`, `copyloopvar`; formatters `gofumpt`, `goimports`.
- **CI (`ci.yml`)**: on push to `main` and on pull requests. Jobs: `lint` (golangci-lint action), `unit` (`-race`, coverage artifact), `integration`, `e2e`, `coverage` (merges profiles, runs gate), `vuln` (`govulncheck`), `docker` (builds image, checks size ≤ 40 MB). Go version from `go.mod`. Total wall time target ≤ 10 min.

### 14.3 README requirements

`README.md` MUST contain, in this order:
1. Title, one-sentence description, badges: CI status, Go version, license, Go Report Card.
2. Features (bullet list, ≤ 10 items).
3. Architecture: the component diagram from 5.3 and a 5-line explanation of the scheduler → outbox → Telegram flow.
4. Quick start: `cp .env.example .env`, `docker compose up -d`, then `curl` examples to create a site, list sites, get uptime — copy-pasteable and verified working.
5. Telegram setup: how to create a bot with @BotFather, find the chat ID, set the two variables.
6. API overview: endpoint table + link to `api/openapi.yaml` and SPEC Section 7.
7. Configuration: table of the 10 most important variables + link to SPEC Section 11.
8. Development: prerequisites (Go 1.25, Docker), `make` targets, how to run each test level.
9. Design decisions: short bullets with links to `docs/adr/` (DB-driven scheduler, outbox, hysteresis + flap detection, SSRF guard at dial time, minimal dependencies).
10. Known limitations (single replica, at-least-once duplicates, no partitioning) and roadmap.
11. License.

---

## 15. Delivery stages

Every stage ends with: CI green, `docker compose up -d` works, README updated for what exists, and a demo command list in the PR description. Configuration keys (Section 11) are added in the stage that introduces the feature they control; validation of a key ships with the key.

### Stage 1 — MVP: add a site → it gets checked → see its status

**Scope (exactly the user flow, nothing more):** `POST` a URL, the service checks it on its interval, `GET` shows `status` (`unknown`/`up`/`down`) and the last check.

| Included | IDs |
|----------|-----|
| FR — flow | FR-1 (create), FR-2 (URL validation), FR-4 (list), FR-5 (get with `last_check`), FR-10 (scheduling), FR-11 (HTTP check), FR-13 (error kinds, except `blocked_address`), FR-15 (persist check), FR-16 (status with thresholds) |
| FR — minimum to run | FR-27 (health/ready), FR-31 (config), FR-32 (migrations), FR-33 (graceful shutdown), FR-35 (CLI) |
| NFR | NFR-11, NFR-13, NFR-14, NFR-15, NFR-17 |
| Schema | `00001_sites_checks.sql`: tables `sites`, `checks` (Section 6.1, 6.2) |
| Tests | unit + integration for the packages above; e2e E2E-1, E2E-2 (Stage 1 part), E2E-6 |
| Infra | `go.mod`, Dockerfile, compose (`upwatch` + `postgres`), Makefile, `.golangci.yml`, CI jobs `lint`, `unit`, `integration`, `e2e`, `coverage` |

**Deliberately not in the MVP** (explicit, so the plan does not pull them in):

| Left out | Arrives in | MVP behavior meanwhile |
|----------|-----------|------------------------|
| Retries (FR-12) | Stage 2 | One attempt per check; budget rule uses `CHECK_RETRIES = 0` |
| SSRF protection (FR-3, FR-14) | Stage 2 | None. README states: "Stage 1 build — do not expose to untrusted users" |
| Update / pause / delete / site limit (FR-6–FR-9) | Stage 2 | Not routed → `405`/`404` problem responses |
| Incidents, history, uptime (FR-17, FR-24–FR-26) | Stage 2 | Status and `last_check` only; columns 8.4 "Incident"/"Notification" are ignored |
| Request IDs and access log (FR-34) | Stage 2 | slog JSON logging for app events only |
| Notifications, flapping (FR-18–FR-23) | Stage 3 | None |
| Metrics, auth, retention (FR-28–FR-30) | Stage 4 | None |

**Definition of done:** E2E-1 and the Stage 1 part of E2E-2 pass in CI, and this works on a clean clone:

```bash
docker compose up -d
curl -s -X POST localhost:8080/api/v1/sites -H 'Content-Type: application/json' -d '{"url":"https://example.com","interval_seconds":30}'
curl -s localhost:8080/api/v1/sites/1   # within ~2 s: "status":"up", "last_check" filled
```

Size: 9 flow FRs + 5 runtime FRs, 2 tables, 3 endpoints (+ health).

### Stage 2 — Site management, history, safety

**Result:** full site lifecycle, retries, SSRF protection, incidents, check history and uptime.

| Included | IDs |
|----------|-----|
| FR | FR-3, FR-6, FR-7, FR-8, FR-9, FR-12, FR-13 (`blocked_address`), FR-14, FR-17, FR-24, FR-25, FR-26, FR-34 |
| NFR | NFR-7, NFR-8, NFR-9 (API token placeholder and DB password parts) |
| Schema | `00002_incidents.sql` (Section 6.3) |
| Tests | E2E-2 (Stage 2 part), E2E-7 |

**Demo:** pause a site, delete a site, `GET /api/v1/sites/1/uptime?period=24h`, adding `http://127.0.0.1/` returns `422 address_blocked`.

### Stage 3 — Telegram notifications

**Result:** DOWN/UP messages in Telegram, delivered reliably via the outbox, with flapping protection.

| Included | IDs |
|----------|-----|
| FR | FR-18, FR-19, FR-20, FR-21, FR-22, FR-23 |
| NFR | NFR-4, NFR-5, NFR-9 (Telegram token), NFR-18 |
| Schema | `00003_notifications.sql` (Section 6.4) |
| Tests | E2E-2 (Stage 3 part), E2E-3, E2E-4, E2E-5 |

**Demo:** point a site at a URL you control, stop it, receive DOWN in Telegram, restore it, receive UP.

### Stage 4 — Observability and hardening

**Result:** Prometheus metrics via compose, API authentication, retention, DB-outage tolerance.

| Included | IDs |
|----------|-----|
| FR | FR-28, FR-29, FR-30 |
| NFR | NFR-6, NFR-10, NFR-12, NFR-16 |
| Tests | E2E-2 (Stage 4 part), metrics test; CI jobs `vuln`, `docker` |
| Infra | `prometheus` service in compose, `deploy/prometheus/prometheus.yml` |

**Demo:** `docker compose up -d`, open `http://localhost:9090`, query `upwatch_site_up`.

### Stage 5 — Performance proof and portfolio polish

| Included | IDs |
|----------|-----|
| NFR | NFR-1, NFR-2, NFR-3 (load test, report committed to `docs/loadtest.md`) |
| Deliverables | `api/openapi.yaml` (all endpoints of 7.4, linted in CI with `npx @redocly/cli lint`), `docs/adr/` (≥ 5 ADRs), `release.yml` publishing `ghcr.io/<owner>/upwatch:<tag>`, final README per 14.3 |

**Demo:** `make loadtest` prints a report meeting NFR-1–NFR-3.

### Traceability summary

| Stage | FR | NFR |
|-------|----|-----|
| 1 (MVP) | 1, 2, 4, 5, 10, 11, 13 (partial), 15, 16, 27, 31, 32, 33, 35 | 11, 13, 14, 15, 17 |
| 2 | 3, 6, 7, 8, 9, 12, 13 (rest), 14, 17, 24, 25, 26, 34 | 7, 8, 9 (partial) |
| 3 | 18, 19, 20, 21, 22, 23 | 4, 5, 9 (rest), 18 |
| 4 | 28, 29, 30 | 6, 10, 12, 16 |
| 5 | — | 1, 2, 3 |

All FR-1…FR-35 and NFR-1…NFR-18 are assigned exactly once (FR-13 and NFR-9 are split as marked).

---

## 16. Open questions and assumptions

### 16.1 Assumptions (the spec is written as if these hold)

| # | Assumption |
|---|------------|
| A-1 | Single operator, single tenant. One Telegram chat receives all notifications. |
| A-2 | One static bearer token is enough API security for a self-hosted pet project; TLS termination, if any, happens in a reverse proxy outside this service. |
| A-3 | One replica runs at a time. The claim query is replica-safe, but leader election, dispatcher coordination, and multi-replica tests are not provided. |
| A-4 | "Uptime %" is check-based (share of successful checks); time-based downtime is reported separately as `downtime_seconds`. Paused time is excluded automatically (no checks). |
| A-5 | A check is successful on HTTP 200–399 after following redirects. Per-site expected status codes are not supported. |
| A-6 | All times are UTC; Telegram messages show UTC. |
| A-7 | 30-day retention of checks is acceptable; incidents are kept forever. Up to ~43 M check rows fit a single unpartitioned table for the targeted 1000 sites. |
| A-8 | At-least-once notification delivery (rare duplicates) is preferred over at-most-once (possible loss). |
| A-9 | Go 1.25 instead of 1.23 is acceptable (current stable Go is newer; the floor is raised for `testing/synctest`). |
| A-10 | Hosts that do not resolve at registration time are rejected (`unresolvable_host`) rather than accepted. |
| A-11 | The Go module path is `github.com/<owner>/upwatch`; `<owner>` is the GitHub account that will host the repo. License is MIT. |
| A-12 | Metrics are served on the same port as the API without authentication; in production the port would sit behind a proxy. |

### 16.2 Open questions

| # | Question | Default if unanswered |
|---|----------|-----------------------|
| Q-1 | Which GitHub owner/module path? | Placeholder `github.com/<owner>/upwatch` until known |
| Q-2 | Should there be a "check now" endpoint (`POST /api/v1/sites/{id}/check`) for demos? | Not included; can be added as FR-36 in Stage 5 |
| Q-3 | Should Grafana with a provisioned dashboard be in compose? It helps the portfolio demo but conflicts with NG-2. | Not included |
| Q-4 | Should failure/recovery thresholds be overridable per site? | Global only |
| Q-5 | Should the API serve metrics on a separate port (e.g. `:9091`) to keep them private? | Same port (A-12) |
| Q-6 | Should incidents and checks be partitioned by month for long retention? | No; revisit if `RETENTION` > 90 days is needed |
| Q-7 | Should a "reminder" notification be sent while a site stays down (e.g. every 24 h)? | No |
