# upwatch — Implementation Plan

| Field    | Value                                         |
|----------|-----------------------------------------------|
| Document | PLAN.md                                       |
| Source   | SPEC.md v1.0 (2026-12-06)                     |
| Audience | AI coding agent (executor), human reviewer    |
| Module   | `github.com/sergeosn/upwatch` (from `git remote`; resolves SPEC Q-1) |

---

## 1. Overview

- **5 phases, 94 tasks.** Phases map one-to-one to the delivery stages of SPEC §15. Every phase ends with a
  runnable application, green CI, a working `docker compose up -d`, and a manual checkpoint (§5 of this plan).
- **One task = one focused session = one commit.** Tasks are listed in execution order; dependencies are explicit.
  Do not reorder tasks unless the dependency graph allows it.
- **The repository builds and every test passes after every task.** A task that cannot meet that is split, not
  committed half-done.
- **Tests ship with the code they cover**, in the same task and commit.

### 1.1 How the executing agent uses this plan

1. The human names the task: the first one whose dependencies are all done (a task is done when every box in its
   **Definition of done** is ticked). Session rules for the agent are in `AGENTS.md`.
2. Read the SPEC sections the task cites (requirement IDs and § numbers). SPEC.md is normative; this plan says
   *how and in what order*. If the two disagree, stop and ask the human.
3. Implement only what the task describes: no features from later tasks, no features outside SPEC.
4. Run the task's **Verification** commands plus the **Standard definition of done** below.
5. Tick the task's **Definition of done** boxes in this file and propose the task's commit message (Conventional
   Commits; the body may list details). The human reviews and commits: one commit per task, including the ticked boxes.
6. At the end of a phase, the human runs the phase **Checkpoint** (§5).

### 1.2 Standard definition of done (applies to every task, in addition to the task's own list)

- [ ] `go build ./...` and `go vet ./...` succeed.
- [ ] `make lint` reports 0 issues (golangci-lint v2, config `.golangci.yml`, run with build tags `integration,e2e,load`).
- [ ] `make test` passes (`-race -count=1 -shuffle=on`).
- [ ] If the task touches `internal/storage/postgres`, `internal/app`, migrations, or any `integration`-tagged test:
      `make test-integration` passes (needs Docker).
- [ ] If the task touches `test/e2e` or `internal/app`: `make test-e2e` passes (from T-28 on).
- [ ] From T-03 on: `make cover-check` passes (NFR-14 gates; packages that do not exist yet are skipped).
- [ ] No new direct dependency outside NFR-15:
      `go list -m -f '{{if not .Indirect}}{{.Path}}{{end}}' all` lists only the module itself, `github.com/jackc/pgx/v5`,
      `github.com/pressly/goose/v3`, `github.com/prometheus/client_golang`, `go.yaml.in/yaml/v3`,
      `github.com/testcontainers/testcontainers-go` (+ `/modules/postgres`).
- [ ] Every new configuration key (SPEC §11) is added together with its validation, to `.env.example` and to
      `config.example.yaml` (from T-31 on a test enforces this). A task that adds keys touches `config.go`,
      a config test and both example files; wiring the value into a component happens in the consuming task.
- [ ] No secret (Telegram token, API token, DB password) can reach logs, problem bodies, or `/metrics`.

### 1.3 Conventions used by every task

- Timestamps come from `clock.Clock` (always UTC, truncated to microseconds to match `timestamptz`), never from
  SQL `now()` (SPEC §6).
- Interfaces live in the consuming package (SPEC §5.2); signatures given in SPEC §5.2 are normative.
- Unit tests: standard `testing` only, table-driven, `t.Parallel()` where safe. Time loops use `testing/synctest`.
  Network (`httptest`) is never used inside a `synctest` bubble.
- Integration tests: build tag `integration`, testcontainers `postgres:17-alpine`, one container per package
  (`TestMain`), reset with `TRUNCATE … RESTART IDENTITY CASCADE` between tests.
- e2e tests: build tag `e2e`, package `test/e2e`; waits use `waitFor(t, timeout, cond)` polling, never fixed sleeps.
- Logs: `*slog.Logger` injected into each component with `component=<name>` already attached (NFR-11).

### 1.4 Spec issues found and how this plan resolves them

None of these blocks planning; each has a resolution below that the plan follows. The human may override any
of them before the affected task starts.

| # | Issue in SPEC.md | Resolution used by this plan | Affects |
|---|------------------|------------------------------|---------|
| S-1 | E2E-5 uses `FLAP_WINDOW=20s`, but §11 constrains `FLAP_WINDOW` to 1m–24h. | e2e runs `app.Run` in-process with a `config.Config` built from `config.Defaults()` plus overrides; validation is applied only by `config.Load`, so the in-process harness can use 20 s. Subprocess tests (E2E-4) go through `Load` and use valid values. | T-28, T-70 |
| S-2 | FR-23 AC1: the log notifier must log `kind` and `site_id`, but `Notifier.Send(ctx, text)` only receives text. | The dispatcher attaches metadata to the context (`notify.WithMeta(ctx, kind, siteID)`); the log notifier reads it. The normative `Send` signature is kept. | T-65, T-66 |
| S-3 | NFR-8 (server timeouts) is a Stage 2 item, but Stage 1 already runs an `http.Server`, and `gosec` (required linter) flags a server without `ReadHeaderTimeout`. | `HTTP_*_TIMEOUT` keys and `MaxHeaderBytes` ship in Stage 1 (T-04, T-25). Body limit and content-type checks stay in Stage 2 (T-55). | T-04, T-25, T-55 |
| S-4 | NFR-9 (DB password redaction) is a Stage 2 item, but §12.1 step 2 already logs a redacted config summary in Stage 1. | Redaction of `DATABASE_URL` ships in Stage 1 (T-05, T-25). Telegram token (T-64) and API token (T-79) follow in their stages. | T-05, T-25 |
| S-5 | NFR-6 test says "stop and start the container"; Docker assigns a new random host port when a testcontainers container restarts, so the app's DSN would break. | The test points the app at a small in-test TCP proxy that forwards to the container's *current* mapped port (re-read on each new connection). Container is really stopped/started. | T-83 |
| S-6 | NFR-12 suggests `prometheus/common/expfmt`; importing it would add a direct dependency that NFR-15 forbids. Same for `prometheus/client_model/go`. | Tests use `client_golang/prometheus/testutil` and `Registry.Gather()`, comparing `mf.GetType().String()` without importing `client_model`. | T-73 |
| S-7 | Tooling (golangci-lint, govulncheck, goose CLI) would add `tool` lines to `go.mod`, conflicting with NFR-15. | No `tool` directives. CI uses the official golangci-lint action; `govulncheck` runs via `go run golang.org/x/vuln/cmd/govulncheck@<pinned>`; migrations run through `upwatch migrate`. | T-01, T-85 |
| S-8 | `SiteRepository.CreateSite` takes `maxSites`, but FR-9 / `MAX_SITES` arrive in Stage 2. | Stage 1 store accepts the parameter and documents that `maxSites <= 0` means "no limit"; Stage 1 handler passes 0. T-46 enforces it in the store, T-48 maps the error, T-49 adds the key. | T-13, T-46, T-48, T-49 |
| S-9 | `monitor.Decision` / `monitor.Policy` contain incident, notification and flapping fields that only make sense in Stages 2–3. | Fields are added in the stage that populates them (T-17 → T-43 → T-60); the final shape equals SPEC §5.2. | T-17, T-43, T-60 |
| S-10 | NFR-14 coverage is measured on unit + integration profiles only, but `internal/app` is otherwise exercised only by e2e. | T-26 adds an `integration`-tagged `internal/app` test (start, ready, shutdown) so `app` contributes coverage. | T-26 |
| S-11 | Glossary "Uptime %" points to "Section 7.6.2", which does not exist. | Read as §7.4.7. | — |

---

## 2. Phases

| Phase | SPEC stage | Tasks | Goal | Runnable result at the end |
|-------|-----------|-------|------|----------------------------|
| P1 — MVP | Stage 1 | T-01 – T-32 | Add a site → it gets checked → see its status. | `docker compose up -d` (postgres + upwatch); `POST /api/v1/sites` then `GET /api/v1/sites/1` shows `status: up` and `last_check`. CLI `serve/migrate/healthcheck/version`. Graceful shutdown. CI: lint, unit, integration, e2e, coverage. |
| P2 — Management, history, safety | Stage 2 | T-33 – T-56 | Full site lifecycle, retries, SSRF protection, incidents, history, uptime, request logging. | PATCH/DELETE sites, pause/resume, site limit, `/checks`, `/incidents`, `/uptime`, `422 address_blocked` for internal hosts, `X-Request-ID` + access log. |
| P3 — Telegram notifications | Stage 3 | T-57 – T-72 | DOWN/UP messages via transactional outbox, retries/backoff, flapping protection. | DOWN/UP/FLAPPING/STABLE messages in Telegram (or as log lines when Telegram is not configured); pending messages survive `kill -9`. |
| P4 — Observability and hardening | Stage 4 | T-73 – T-86 | Prometheus metrics, API auth, retention, DB-outage tolerance, supply-chain checks. | `/metrics`; Prometheus in compose at `:9090` with target `upwatch` UP; bearer auth; retention job; CI `vuln` and `docker` jobs. |
| P5 — Performance proof and polish | Stage 5 | T-87 – T-94 | Prove NFR-1–NFR-3; OpenAPI, ADRs, release pipeline, final README. | `make loadtest` report in `docs/loadtest.md`; `api/openapi.yaml` linted in CI; ≥ 5 ADRs; `release.yml`; README per SPEC §14.3. |

---

## 3. Tasks

### Phase P1 — MVP (Stage 1)

### T-01: Bootstrap the repository skeleton, tooling and CI
- **Phase:** P1 — MVP
- **Requirements:** NFR-13, NFR-15 (baseline)
- **Depends on:** none
- **Files:** `go.mod`, `cmd/upwatch/main.go`, `Makefile`, `.golangci.yml`, `.github/workflows/ci.yml`
- **Description:** Scaffolding only: no domain code, no dependencies, no version plumbing. `go.mod` declares
  `module github.com/sergeosn/upwatch` and `go 1.25`, with no `require` and no `tool` lines. `cmd/upwatch/main.go` is
  `package main` with an empty `main` (commands arrive in T-27). Directory layout: the target tree is SPEC §14.1; git
  does not track empty directories and empty package stubs would be dead code, so each directory is created by the
  first task that puts a file in it (only `cmd/upwatch/` now). The existing `.gitignore` already covers `bin/`,
  `*.out`, `.env*` and needs no change. The Makefile defines `help` (default target, lists targets from `## comments`),
  `build` (`go build -trimpath -o bin/upwatch ./cmd/upwatch`), `run`, `test` (`go test -race -count=1 -shuffle=on
  ./...`), `lint`, `fmt`. `.golangci.yml` is golangci-lint v2 format with exactly the linters and formatters of SPEC
  §14.2 (`goimports` local prefix = module path) and `run.build-tags: [integration, e2e, load]`. CI runs on push to
  `main` and on pull requests with jobs `lint` (official golangci-lint action, exact version pinned) and `unit`
  (`actions/setup-go` with `go-version-file: go.mod`, then build, vet, test).
- **Definition of done:**
  - [x] Exactly the 5 files above are added; no file under `internal/`.
  - [x] `go build ./...` succeeds; `go.mod` has no dependencies.
  - [x] `make` with no target prints the target list.
  - [x] `make build` creates `bin/upwatch`; running it exits 0.
  - [x] `.golangci.yml` enables every linter and formatter listed in SPEC §14.2 and nothing else.
  - [x] CI workflow passes on GitHub (both jobs green).
- **Verification:** `make build && ./bin/upwatch; echo $?` → `0`; `make lint`; `make test`; `make help`
- **Commit message:** `chore: bootstrap repository skeleton with Makefile, linter config and CI`

### T-02: Define domain types and clock
- **Phase:** P1 — MVP
- **Requirements:** FR-15 (types), FR-16 (types), NFR-13
- **Depends on:** T-01
- **Files:** `internal/domain/domain.go`, `internal/domain/errors.go`, `internal/domain/domain_test.go`, `internal/clock/clock.go`, `internal/clock/clock_test.go`
- **Description:** `internal/domain` holds plain types with no internal imports: `Status` (`unknown|up|down`,
  `Valid()`), `ErrorKind` (`""` + the 8 kinds of FR-13, `Valid()`), `CheckResult` exactly as SPEC §5.2, `Check`
  (stored row: nullable `StatusCode`, `ResponseTimeMS`, `ErrorKind`, `Error` as pointers), `Site` (all `sites`
  columns + `LastCheck *Check`), `NewSite`, `SiteFilter{Status *Status; Enabled *bool}`, `Page{Limit int; After
  *Cursor}`, `Cursor{ID int64; T time.Time}`, and sentinel errors `ErrNotFound`, `ErrAlreadyExists`,
  `ErrLimitReached`. Stage 2/3 types (`SiteUpdate`, `Incident`, `UptimeStats`, `Notification`) are added by the tasks
  that need them. `internal/clock` defines `Clock interface{ Now() time.Time }`, `Real()` (UTC, truncated to
  microseconds) and a goroutine-safe `Fake` (`NewFake(t)`, `Set`, `Advance`).
- **Definition of done:**
  - [x] `domain` imports only the standard library.
  - [x] `Status.Valid` and `ErrorKind.Valid` table tests cover every value plus an invalid one.
  - [x] `clock.Real().Now()` is UTC with zero sub-microsecond part (test).
  - [x] `Fake` is safe under `-race` with concurrent `Now`/`Advance` (test).
- **Verification:** `go test -race ./internal/domain/... ./internal/clock/...`; `go list -f '{{.Imports}}' ./internal/domain` shows only std packages
- **Commit message:** `feat(domain): add core domain types, sentinel errors and clock`

### T-03: Add coverage gate script and CI coverage job
- **Phase:** P1 — MVP
- **Requirements:** NFR-14
- **Depends on:** T-02
- **Files:** `scripts/coverage-check.sh`, `Makefile` (modify), `.github/workflows/ci.yml` (modify), `.gitignore` (modify: `/coverage/`)
- **Description:** `scripts/coverage-check.sh <profile>...` merges one or more Go cover profiles (same block key →
  covered if covered in any profile), prints per-package statement coverage, and fails if total coverage of
  `./internal/...` < 80 %, `internal/monitor` or `internal/urlguard` < 95 %, or `internal/httpapi` < 85 %. Packages
  that do not exist yet are skipped (so the gate works from day one); the total is cross-checked with
  `go tool cover -func`. New target `make cover` writes `coverage/unit.out` (`-coverpkg=./internal/...`) and an HTML report;
  `make cover-check` runs the script on every profile present in `coverage/`. CI: the `unit` job uploads its profile as
  an artifact, a new `coverage` job downloads all profiles and runs the gate.
- **Definition of done:**
  - [x] Script exits non-zero when fed a hand-made profile below a threshold (test by running it on a fixture in the PR description, not committed).
  - [x] `make cover-check` passes on the current code.
  - [x] CI `coverage` job runs after `unit` and is green.
- **Verification:** `make cover && make cover-check`; `bash -n scripts/coverage-check.sh`
- **Commit message:** `ci: add coverage gate script and coverage job`

### T-04: Implement configuration loading with precedence
- **Phase:** P1 — MVP
- **Requirements:** FR-31 (AC1, AC2, AC4), NFR-15
- **Depends on:** T-02
- **Files:** `internal/config/config.go`, `internal/config/load.go`, `internal/config/load_test.go`
- **Description:** `Config` struct holds the Stage 1 keys of SPEC §11: `HTTP_ADDR`, `HTTP_READ_HEADER_TIMEOUT`,
  `HTTP_READ_TIMEOUT`, `HTTP_WRITE_TIMEOUT`, `HTTP_IDLE_TIMEOUT` (see S-3), `DATABASE_URL`, `DB_MAX_CONNS`,
  `DB_CONNECT_TIMEOUT`, `MIGRATE_ON_START`, `LOG_LEVEL`, `LOG_FORMAT`, `SCHEDULER_TICK`, `WORKER_COUNT`,
  `DEFAULT_INTERVAL`, `MIN_INTERVAL`, `MAX_INTERVAL`, `DEFAULT_TIMEOUT`, `MAX_TIMEOUT`, `CHECK_MAX_REDIRECTS`,
  `CHECK_MAX_BODY_BYTES`, `FAILURE_THRESHOLD`, `RECOVERY_THRESHOLD`, `SHUTDOWN_TIMEOUT`. A single key registry
  (name, kind ∈ string/int/bool/duration, field accessor, per-key rule such as range or enum, `secret` flag) drives defaults, YAML, env and validation, so later stages add a key in
  one place. `Defaults()` returns the defaults; `Load(opts LoadOptions)` applies defaults → YAML (flat keys in lower
  case, decoded with `go.yaml.in/yaml/v3` into `map[string]yaml.Node`, unknown key → error naming it) → env
  (`UPWATCH_<NAME>`). `LoadOptions{File string; LookupEnv func(string) (string, bool)}` — file comes from the `-config`
  flag (CLI) or `UPWATCH_CONFIG_FILE`; a missing explicit file is an error. All errors are `*config.Error` so the CLI
  can map them to exit code 2.
- **Definition of done:**
  - [x] FR-31 AC4 table test passes for `WORKER_COUNT` (int), `HTTP_ADDR` (string), `MIGRATE_ON_START` (bool), `SCHEDULER_TICK` (duration): env > YAML > default.
  - [x] Unknown YAML key → error whose message contains the key name (AC2).
  - [x] Missing explicit file → `*config.Error` (AC1); `UPWATCH_CONFIG_FILE` is honored.
  - [x] Unparsable env/YAML values produce errors naming the key.
  - [x] Tests use the injected `LookupEnv` (no global env mutation), run with `t.Parallel()`.
- **Verification:** `go test -race ./internal/config/...`
- **Commit message:** `feat(config): load configuration from defaults, YAML and environment`

### T-05: Add configuration validation and redacted summary
- **Phase:** P1 — MVP
- **Requirements:** FR-31 (AC3), NFR-9 (DB password, see S-4)
- **Depends on:** T-04
- **Files:** `internal/config/validate.go`, `internal/config/validate_test.go`, `internal/config/summary.go`
- **Description:** `Validate(cfg) error` runs every per-key rule from the registry plus the cross-key rules of SPEC §11 for the Stage 1 keys and returns a
  single `*config.Error` listing **all** violations sorted by key (AC3). Rules include: `DATABASE_URL` required;
  ranges (`DB_MAX_CONNS` 2–100, `SCHEDULER_TICK` 100ms–10s, `WORKER_COUNT` 1–500, …); "whole seconds" for interval
  and timeout keys; `MIN_INTERVAL ≤ DEFAULT_INTERVAL ≤ MAX_INTERVAL`; `DEFAULT_TIMEOUT ≤ MAX_TIMEOUT`; budget rule
  of `DEFAULT_TIMEOUT` against `MIN_INTERVAL` with `CHECK_RETRIES = 0` until T-40; `LOG_LEVEL`/`LOG_FORMAT` enums;
  `HTTP_ADDR` parses with `net.SplitHostPort`. `Load` calls `Validate`. `Summary()` masks keys flagged `secret` and returns `[]slog.Attr` of all keys
  with `DATABASE_URL`'s password replaced (URL form via `url.URL.Redacted`, key/value DSN form by replacing the
  `password=` value).
- **Definition of done:**
  - [x] One test case per rule (valid edge + invalid edge).
  - [x] A config with 3 violations yields one error mentioning all 3 keys.
  - [x] `Summary()` of `postgres://u:s3cret@h/db` and of `user=u password=s3cret host=h` contains no `s3cret` (test).
- **Verification:** `go test -race ./internal/config/...`
- **Commit message:** `feat(config): validate all settings and add redacted summary`

### T-06: Add structured logger setup
- **Phase:** P1 — MVP
- **Requirements:** NFR-11
- **Depends on:** T-04
- **Files:** `internal/app/logging.go`, `internal/app/logging_test.go`
- **Description:** `NewLogger(w io.Writer, level, format string) *slog.Logger` builds a JSON (default) or text handler
  whose `ReplaceAttr` renders `time` as RFC 3339 nano in UTC. Components receive `logger.With("component", name)`
  for the names of NFR-11 (`app`, `http`, `scheduler`, `worker`, `monitor`, `notifier`, `retention`); a helper
  `componentLogger(base, name)` keeps the names in one place as constants.
- **Definition of done:**
  - [x] Test decodes JSON lines and asserts `time` (UTC, parses with `time.RFC3339Nano`), `level`, `msg`, `component`.
  - [x] Level filtering works for all four levels; `text` format produces `key=value` output.
- **Verification:** `go test -race ./internal/app/...`
- **Commit message:** `feat(app): add slog logger with UTC timestamps and component attribute`

### T-07: Implement URL validation and normalization
- **Phase:** P1 — MVP
- **Requirements:** FR-2, FR-1 (AC2 default name)
- **Depends on:** T-01
- **Files:** `internal/urlguard/normalize.go`, `internal/urlguard/normalize_test.go`
- **Description:** `Normalize(raw string) (string, *Error)` where `Error{Code, Message string}` carries a field error
  code (`required`, `too_long`, `invalid_url`, `scheme_not_allowed`). Order: empty → `required`; > 2048 bytes →
  `too_long`; `url.Parse`; scheme must be http/https (case-insensitive, missing scheme → `scheme_not_allowed`);
  non-empty ASCII host; no userinfo; port 1–65535. Normalization per FR-2 AC2 (lower-case scheme/host, drop default
  port, drop fragment, empty path → `/`, keep `RawQuery` byte-for-byte; IPv6 literals keep brackets).
  `DefaultName(normalized string) string` returns host plus `:port` if non-default (FR-1 AC2).
- **Definition of done:**
  - [x] Table test contains every row of FR-2 AC3 plus IPv6 literal, uppercase scheme, and `?` with empty query.
  - [x] Package statement coverage ≥ 95 %.
- **Verification:** `go test -race -cover ./internal/urlguard/...`
- **Commit message:** `feat(urlguard): validate and normalize monitored URLs`

### T-08: Implement check error classification
- **Phase:** P1 — MVP
- **Requirements:** FR-13 (all kinds except `blocked_address`; AC2)
- **Depends on:** T-02
- **Files:** `internal/checker/classify.go`, `internal/checker/classify_test.go`
- **Description:** `classify(err error, attemptDeadlineHit bool) domain.ErrorKind` maps an attempt error to exactly one
  kind using `errors.As`/`errors.Is`: attempt deadline / `net.Error.Timeout()` → `timeout`; `*net.DNSError` → `dns`;
  `*tls.CertificateVerificationError`, `x509` errors, `tls.RecordHeaderError`, handshake alerts → `tls`; redirect
  sentinel `errTooManyRedirects` / `errRedirectScheme` → `too_many_redirects`; `ECONNREFUSED`, `ECONNRESET`,
  `EHOSTUNREACH`, `ENETUNREACH`, `io.EOF`/`io.ErrUnexpectedEOF` before headers, dial `*net.OpError` → `connection`;
  everything else → `other`. `errorMessage(err error) string` unwraps `*url.Error` (drops the URL), removes any query
  string, and truncates to ≤ 512 bytes on a UTF-8 boundary with `…`; `statusMessage(code)` returns
  `unexpected status <code>`.
- **Definition of done:**
  - [x] Table test with synthetic errors for every kind, including wrapped variants.
  - [x] Truncation test: 600-byte multi-byte message → ≤ 512 bytes, valid UTF-8, ends with `…`.
  - [x] A message containing `https://h/p?token=x` has no `token=x` after sanitising.
- **Verification:** `go test -race ./internal/checker/...`
- **Commit message:** `feat(checker): classify attempt errors into error kinds`

### T-09: Implement the HTTP checker (single attempt)
- **Phase:** P1 — MVP
- **Requirements:** FR-11 (AC1–AC7), FR-13 (AC1, except `blocked_address`), FR-33 (AC3, checker side)
- **Depends on:** T-08, T-02
- **Files:** `internal/checker/checker.go`, `internal/checker/checker_test.go`
- **Description:** Define `Target` and the `Checker` interface exactly as SPEC §5.2, and `HTTPChecker` built by
  `New(Config{UserAgent string; MaxRedirects, MaxBodyBytes int; Clock clock.Clock})`. One `http.Client` per checker:
  `Transport` with `Proxy: nil`, `DisableKeepAlives: true`, `TLSHandshakeTimeout` and `ResponseHeaderTimeout` set per
  attempt via context deadline, `MaxResponseHeaderBytes = 64 KiB`, no cookie jar; `CheckRedirect` enforces hop limit and
  http/https scheme. Each attempt runs under `context.WithTimeout(ctx, t.Timeout)`; request headers `User-Agent`,
  `Accept: */*`, `Connection: close`; `response_time_ms` = time from `Do` start to headers (monotonic); body read up to
  `MaxBodyBytes` via `io.CopyN(io.Discard, …)`, read errors ignored. Success ⇔ 200–399, else `http_status`. If the
  **parent** ctx is cancelled, `Check` returns `ctx.Err()` (result must be discarded); otherwise the error is always nil.
  Retries come in T-39 (one attempt now, `Attempts = 1`).
- **Definition of done:**
  - [x] FR-11 AC1: headers asserted on an `httptest` server; no `Cookie` after a `Set-Cookie`; `ConnState` sees `StateNew` twice for two checks.
  - [x] FR-11 AC1a: with `HTTP_PROXY`/`HTTPS_PROXY` (`t.Setenv`) pointing at a fake proxy, proxy gets 0 requests.
  - [x] FR-11 AC2–AC7 and each FR-13 stimulus (except `blocked_address`) produce the expected result.
  - [x] Parent-ctx cancellation returns a non-nil error; attempt timeout returns `timeout` with nil error.
- **Verification:** `go test -race -run 'Test(Check|Classify)' ./internal/checker/...`
- **Commit message:** `feat(checker): execute HTTP checks with timeouts, redirects and body limit`

### T-10: Add the initial schema migration
- **Phase:** P1 — MVP
- **Requirements:** FR-32 (migration files)
- **Depends on:** T-01
- **Files:** `migrations/00001_sites_checks.sql`, `migrations/embed.go`, `migrations/embed_test.go`
- **Description:** Goose SQL migration with `-- +goose Up` creating `sites` and `checks` exactly as SPEC §6.1–6.2
  (complete `sites` including `flapping`, all CHECK constraints and indexes) and `-- +goose Down` dropping them in
  reverse order. `embed.go` is `package migrations` with `//go:embed *.sql` exposing `var FS embed.FS`.
- **Definition of done:**
  - [x] Unit test: `FS` contains `00001_sites_checks.sql` with both Up and Down sections.
  - [x] SQL reviewed against §6.1–6.2 (all constraints present; real application is tested in T-12).
- **Verification:** `go test -race ./migrations/...`
- **Commit message:** `feat(migrations): add sites and checks schema`

### T-11: Add the Postgres connection and migration runner
- **Phase:** P1 — MVP
- **Requirements:** FR-32 (runner), FR-27 (Ping), NFR-15
- **Depends on:** T-10, T-02
- **Files:** `internal/storage/postgres/store.go`, `internal/storage/postgres/migrate.go`, `internal/storage/postgres/store_test.go`
- **Description:** `Store{pool *pgxpool.Pool; clock clock.Clock}`; `Connect(ctx, dsn, maxConns, connectTimeout, logger)`
  retries `pgxpool.New`+`Ping` every 1 s until `connectTimeout` (SPEC §12.1 step 3); `Ping(ctx)`, `Close()`.
  `Migrate(ctx, dsn string, command string, w io.Writer)` opens a `database/sql` handle via `pgx/v5/stdlib`, builds a
  goose `Provider` over `migrations.FS` with `lock.NewPostgresSessionLocker` (advisory lock), and runs `up`, `down`
  (one step) or `status`. Runs against a real database are tested in T-12.
- **Definition of done:**
  - [x] Unit test (no Docker): `Connect` to a closed port with `connectTimeout=2s` fails after ~2 s; `Migrate` with an unreachable DSN returns an error.
  - [x] `go.mod` gains only `pgx/v5` and `goose/v3` as direct dependencies.
- **Verification:** `go test -race ./internal/storage/postgres/...`
- **Commit message:** `feat(storage): add Postgres connection and goose migration runner`

### T-12: Add the integration-test harness and CI integration job
- **Phase:** P1 — MVP
- **Requirements:** FR-32 (AC1, AC3), NFR-13, NFR-14, NFR-15
- **Depends on:** T-11
- **Files:** `internal/storage/postgres/pgtest/pgtest.go`, `internal/storage/postgres/migrate_integration_test.go`, `Makefile` (modify), `.github/workflows/ci.yml` (modify)
- **Description:** `pgtest` (build tag `integration`) starts one `postgres:17-alpine` testcontainer per package, migrates
  it, and offers `DSN()` and `Reset(t)` (`TRUNCATE … RESTART IDENTITY CASCADE`). Add `make test-integration`
  (`-tags integration`, writes `coverage/integration.out`) and a CI `integration` job whose profile feeds the coverage
  job.
- **Definition of done:**
  - [x] FR-32 AC3: `up` from empty → `down` to version 0 → `up` all succeed.
  - [x] FR-32 AC1: two concurrent `Migrate(up)` calls both succeed and the final version is the latest.
  - [x] `go.mod` gains only `testcontainers-go` (+ `modules/postgres`); CI `integration` job green.
- **Verification:** `make test-integration`; `go test -race -tags integration -run Migrat -v ./internal/storage/postgres/...`
- **Commit message:** `test(storage): add Postgres integration harness and CI job`

### T-13: Implement site repository: create, get, list
- **Phase:** P1 — MVP
- **Requirements:** FR-1 (AC3, AC4), FR-4 (AC1, AC2), FR-5 (AC2, AC3), FR-9 (parameter only, S-8)
- **Depends on:** T-12
- **Files:** `internal/storage/postgres/sites.go`, `internal/storage/postgres/sites_integration_test.go`
- **Description:** `CreateSite(ctx, domain.NewSite, maxSites int, now time.Time)` inserts with
  `next_check_at = created_at = updated_at = now`, `status='unknown'`, counters 0; unique violation on `sites_url_key`
  (`23505`) → `domain.ErrAlreadyExists`; `maxSites <= 0` = no limit (S-8). `GetSite` returns the row plus `LastCheck`
  via `LEFT JOIN LATERAL (… ORDER BY checked_at DESC, id DESC LIMIT 1)`; missing → `domain.ErrNotFound`. `ListSites`
  applies `status`/`enabled` filters with AND, keyset `id > cursor.ID`, `ORDER BY id`, `LIMIT page.Limit` (the handler
  asks for `limit+1` to detect more), and includes `LastCheck` the same way.
- **Definition of done:**
  - [x] FR-1 AC3: stored defaults and `next_check_at = created_at` asserted.
  - [x] FR-1 AC4: duplicate URL → `ErrAlreadyExists`.
  - [x] FR-4 AC2: 120 sites, pages of 50/50/20 (limit 51 requested), no duplicates; filters combine with AND.
  - [x] `LastCheck` is nil before any check and equals the newest row after inserting checks directly (FR-5 AC2/AC3 store part).
- **Verification:** `go test -race -tags integration -run Site ./internal/storage/postgres/...`
- **Commit message:** `feat(storage): implement site create, get and list`

### T-14: Add scheduler types and worker pool
- **Phase:** P1 — MVP
- **Requirements:** FR-10 (AC3), FR-33 (AC3), NFR-11
- **Depends on:** T-09
- **Files:** `internal/scheduler/types.go`, `internal/scheduler/pool.go`, `internal/scheduler/pool_test.go`
- **Description:** `types.go` declares `Job`, `JobSource`, `ResultProcessor` exactly as SPEC §5.2. `Pool` runs a fixed
  number of worker goroutines reading a buffered channel of capacity `n`. `Free()` = `n − busy − queued`;
  `Submit(Job) bool` never blocks (returns false if no capacity); `Close() []Job` stops intake and returns queued,
  unstarted jobs; `CancelInFlight()` cancels the checks' context; `Wait()` waits for workers. Each worker calls
  `Checker.Check(checkCtx, job.Target)`; on non-nil error (cancelled) the result is discarded; otherwise
  `ResultProcessor.Process(checkCtx, r)`. `checkCtx` is **not** derived from the signal context (in-flight checks must
  finish during shutdown). Panics are recovered, logged at ERROR with stack, and the worker continues (SPEC §12.3).
- **Definition of done:**
  - [x] `synctest` tests: free-worker accounting under load, `Submit` never blocks, `Close` returns unstarted jobs, worker survives a panic.
  - [x] Cancelled check → `Process` not called (FR-33 AC3, unit level).
  - [x] No goroutine leak after `Close`+`Wait` (test with `synctest` bubble exit).
- **Verification:** `go test -race ./internal/scheduler/...`
- **Commit message:** `feat(scheduler): add job types and fixed-size worker pool`

### T-15: Implement the scheduler tick loop with release on stop
- **Phase:** P1 — MVP
- **Requirements:** FR-10 (AC1, AC3), FR-33 (AC4), NFR-6 (one log line per failed tick)
- **Depends on:** T-14
- **Files:** `internal/scheduler/scheduler.go`, `internal/scheduler/scheduler_test.go`
- **Description:** `Scheduler{src JobSource; pool workerPool; tick time.Duration; clock; logger}` where `workerPool` is a
  local interface (`Free`, `Submit`, `Close`). `Run(ctx)` ticks every `SCHEDULER_TICK`: `free := pool.Free()`; if 0,
  skip the tick; else `ClaimDue(ctx, now, free)` and submit every job. A failing claim logs one ERROR line and the
  loop continues. When `ctx` is done: `pool.Close()`, then `Release` the unstarted jobs with `at = job.ClaimedAt`
  (grouped by `ClaimedAt`) using a short context detached from the cancelled one (`context.WithoutCancel` + timeout).
- **Definition of done:**
  - [x] `synctest` + fake `JobSource`: claims `limit = free`; no claim when `free = 0` (AC3); claim error → exactly one ERROR log per tick.
  - [x] Stop with 3 queued jobs → `Release` called with their ids and `ClaimedAt` (FR-33 AC4).
- **Verification:** `go test -race ./internal/scheduler/...`
- **Commit message:** `feat(scheduler): add tick loop that claims due sites and releases on stop`

### T-16: Implement ClaimDue and Release in Postgres
- **Phase:** P1 — MVP
- **Requirements:** FR-10 (AC1, AC2), FR-7 (AC2, store level)
- **Depends on:** T-13, T-14
- **Files:** `internal/storage/postgres/jobs.go`, `internal/storage/postgres/jobs_integration_test.go`
- **Description:** `ClaimDue` executes the normative claim query of SPEC §8.2 and maps rows to `scheduler.Job`
  (`Target{SiteID, URL, Timeout}`, `ClaimedAt = now`, `DueAt = due_at`). `Release(ctx, ids, at)` runs
  `UPDATE sites SET next_check_at = $2 WHERE id = ANY($1)`. `postgres` may import `scheduler` and `checker` for these
  types (no cycle: neither imports `postgres`).
- **Definition of done:**
  - [x] Only enabled sites with `next_check_at ≤ now` are claimed, ordered by `next_check_at`, at most `limit`.
  - [x] Claimed rows have `next_check_at = now + interval` (AC1).
  - [x] Two goroutines claiming concurrently over 100 due sites claim each exactly once (AC2).
  - [x] Disabled sites are never claimed; `Release` resets `next_check_at`.
- **Verification:** `go test -race -tags integration -run 'Claim|Release' ./internal/storage/postgres/...`
- **Commit message:** `feat(storage): claim due sites with FOR UPDATE SKIP LOCKED`

### T-17: Implement the status state machine
- **Phase:** P1 — MVP
- **Requirements:** FR-16 (AC1)
- **Depends on:** T-02
- **Files:** `internal/monitor/evaluate.go`, `internal/monitor/evaluate_test.go`
- **Description:** Define `Policy{FailureThreshold, RecoveryThreshold int}`, `SiteState`, `Transition` and
  `Decision{Next SiteState; Transition *Transition}` (incident fields arrive in T-43, notification/flapping in T-60,
  see S-9). `Evaluate(p, s, r, transitionsInWindow)` is pure: update counters (and `StreakStartedAt` on 0→1), then
  apply rows 1–9 of SPEC §8.4 using `≥`; on transition set `StatusChangedAt = r.CheckedAt`. `transitionsInWindow` is
  accepted and ignored until T-60.
- **Definition of done:**
  - [x] Table test covers all 9 rows and both boundaries (`threshold−1`, `threshold`) for both thresholds.
  - [x] Streak timestamps and `StatusChangedAt` asserted; unrelated fields unchanged.
  - [x] Package coverage ≥ 95 %.
- **Verification:** `go test -race -cover ./internal/monitor/...`
- **Commit message:** `feat(monitor): implement status state machine with hysteresis`

### T-18: Implement the result processor
- **Phase:** P1 — MVP
- **Requirements:** FR-15 (flow), FR-16, NFR-11
- **Depends on:** T-17, T-14
- **Files:** `internal/monitor/processor.go`, `internal/monitor/processor_test.go`
- **Description:** Declare `ResultStore` exactly as SPEC §5.2. `Processor{store ResultStore; policy Policy; logger}`
  implements `scheduler.ResultProcessor`: `Process(ctx, r)` calls `RecordResult` with a closure that maps
  `domain.Site` → `SiteState`, calls `Evaluate`, and returns an empty message for now (rendering arrives in T-61).
  `flapWindow` is passed as 0 until T-62. Logs: DEBUG per check (`site_id`, `success`, `status_code`,
  `response_time_ms`, `error_kind`), INFO on transition (`site_id`, `from`, `to`), DEBUG "result discarded" when
  `applied=false`, ERROR when the store fails (error returned).
- **Definition of done:**
  - [ ] Fake store tests: closure receives the stored site and yields the expected decision; transition logged at INFO; discard path; error path logs ERROR.
  - [ ] Package coverage stays ≥ 95 %.
- **Verification:** `go test -race -cover ./internal/monitor/...`
- **Commit message:** `feat(monitor): add result processor that evaluates and persists checks`

### T-19: Implement the RecordResult transaction (Stage 1)
- **Phase:** P1 — MVP
- **Requirements:** FR-15 (AC1, AC2), FR-5 (AC3), FR-7 (AC4)
- **Depends on:** T-18, T-13
- **Files:** `internal/storage/postgres/results.go`, `internal/storage/postgres/results_integration_test.go`
- **Description:** `RecordResult` implements the Stage 1 subset of SPEC §8.5 in one transaction: `SELECT … FOR UPDATE`;
  missing or disabled → rollback, `(false, nil)`; call `eval(site, 0)`; `INSERT checks` (NULL for `status_code = 0`,
  `response_time < 0`, empty `error_kind`/`error`); `UPDATE sites` (status, counters, streak, flapping,
  `status_changed_at`, `last_checked_at = checked_at`, `updated_at = clock.Now()`); commit. Any error → rollback and
  return it.
- **Definition of done:**
  - [ ] FR-15 AC2: eval returning both counters = 1 → error; `checks` count and `sites` row unchanged.
  - [ ] FR-7 AC4: result for a deleted or disabled site → `applied=false`, no row, no state change.
  - [ ] FR-5 AC3: after N results, `GetSite().LastCheck.ID` is the N-th row and status/counters match.
  - [ ] FR-15 AC1: stored `checked_at` equals `r.CheckedAt` (UTC).
- **Verification:** `go test -race -tags integration -run RecordResult ./internal/storage/postgres/...`
- **Commit message:** `feat(storage): persist check results and site state in one transaction`

### T-20: Add HTTP API foundation: problems, JSON codec, 404/405
- **Phase:** P1 — MVP
- **Requirements:** NFR-8 (`invalid_json`), SPEC §7.1–7.2 (prepares the `request_id` field filled in by T-54)
- **Depends on:** T-02
- **Files:** `internal/httpapi/problem.go`, `internal/httpapi/json.go`, `internal/httpapi/router.go`, `internal/httpapi/foundation_test.go`
- **Description:** `Problem` per SPEC §7.2 (`type = urn:upwatch:problem:<code>`, `errors` only for
  `validation_failed`, `detail = "Internal server error."` for 500, `request_id` null until T-54) written as
  `application/problem+json`; `FieldError{Field, Code, Message}` sorted by field. `writeJSON` sets
  `application/json; charset=utf-8`. `decodeJSON` uses `DisallowUnknownFields`, rejects trailing data and type
  mismatches → `400 invalid_json`. `router.go` builds the `http.ServeMux` (`New(Deps) http.Handler`), registers a
  catch-all `/` → `404 route_not_found`, and converts the mux's own 405 into `405 method_not_allowed` JSON while
  keeping the `Allow` header (wrap when `mux.Handler(r)` returns an empty pattern).
- **Definition of done:**
  - [ ] Tests: problem JSON shape and content type; malformed JSON, unknown field, trailing data, wrong type → `invalid_json`.
  - [ ] Unknown path → 404 `route_not_found` JSON; wrong method on a known route → 405 JSON with `Allow`.
- **Verification:** `go test -race ./internal/httpapi/...`
- **Commit message:** `feat(httpapi): add RFC 9457 problems, strict JSON codec and JSON 404/405`

### T-21: Add pagination cursor and query-parameter parsing
- **Phase:** P1 — MVP
- **Requirements:** FR-4 (AC1), SPEC §7.3
- **Depends on:** T-20
- **Files:** `internal/httpapi/params.go`, `internal/httpapi/params_test.go`
- **Description:** Helpers returning problems on failure: `parseLimit` (1–200, default 50 →
  `invalid_query_param`), `encodeCursor`/`decodeCursor` (base64url without padding of `{"id":…}` or
  `{"t":"<RFC3339Nano µs>","id":…}`; undecodable → `invalid_cursor`), `parseBoolParam`, `parseEnumParam`,
  `parseTimeParam` (RFC 3339 with offset → UTC), `parseID` (positive int64 → else `invalid_path_param`), and
  `pageEnvelope(items, more bool, lastKey)` producing `{"items":[…],"next_cursor":…|null}`.
- **Definition of done:**
  - [ ] Table tests for every helper incl. boundaries (`limit=0,1,200,201`, garbage cursor, negative id, `id=abc`).
  - [ ] Cursor round-trip preserves microsecond time precision.
- **Verification:** `go test -race ./internal/httpapi/...`
- **Commit message:** `feat(httpapi): add cursor pagination and query parameter parsing`

### T-22: Add site input validation and JSON views
- **Phase:** P1 — MVP
- **Requirements:** FR-1 (AC2), FR-2, SPEC §7.4.1–7.4.2
- **Depends on:** T-07, T-21
- **Files:** `internal/httpapi/sites_validate.go`, `internal/httpapi/views.go`, `internal/httpapi/sites_validate_test.go`
- **Description:** `createSiteRequest` with pointer fields; `validateCreate(req, Limits) (domain.NewSite, []FieldError)`
  collects all field errors: `url` via `urlguard.Normalize`; `name` trimmed, 1–100 runes (`empty`, `too_long`), no
  control chars (`invalid_characters`), default `urlguard.DefaultName`; `interval_seconds` in
  `[MIN_INTERVAL, MAX_INTERVAL]` (`out_of_range`); `timeout_seconds` in `[1, MAX_TIMEOUT]` and the budget rule
  (`timeout_budget_exceeded`) using `Limits.Retries`/`Limits.RetryDelay` (0 until T-41); defaults from `Limits`.
  `views.go` maps `domain.Site`/`domain.Check` to the JSON of §7.4.1 (timestamps `2006-01-02T15:04:05.000Z`, absent
  values as `null`, never omitted).
- **Definition of done:**
  - [ ] Table tests for every field rule and for multiple errors reported together, sorted by field.
  - [ ] View test compares against the JSON example of §7.4.1 (decoded comparison) incl. `last_check: null`.
- **Verification:** `go test -race ./internal/httpapi/...`
- **Commit message:** `feat(httpapi): validate site input and render site JSON`

### T-23: Add site create, list and get handlers
- **Phase:** P1 — MVP
- **Requirements:** FR-1 (AC1, AC4), FR-4, FR-5 (AC1, AC2)
- **Depends on:** T-22
- **Files:** `internal/httpapi/sites.go`, `internal/httpapi/sites_test.go`, `internal/httpapi/router.go` (modify)
- **Description:** Declare `SiteRepository` as SPEC §5.2 (only Create/Get/List used now). Routes
  `POST /api/v1/sites` (201, `Location`, site body; `ErrAlreadyExists` → `409 site_already_exists`; field errors →
  `422 validation_failed`), `GET /api/v1/sites` (filters `status`, `enabled` → `400 invalid_query_param` on bad values;
  repository called with `limit+1`), `GET /api/v1/sites/{id}` (`invalid_path_param`, `404 site_not_found`).
  `Deps{Sites SiteRepository; Clock clock.Clock; Logger; Limits Limits}`; unexpected errors → `500 internal_error`
  logged at ERROR.
- **Definition of done:**
  - [ ] Fake-repository tests for each endpoint × success and each error code it can return.
  - [ ] Pagination: `next_cursor` set when the repo returns `limit+1` rows, `null` otherwise.
  - [ ] `internal/httpapi` coverage ≥ 85 %.
- **Verification:** `go test -race -cover ./internal/httpapi/...`
- **Commit message:** `feat(httpapi): add create, list and get site endpoints`

### T-24: Add health and readiness endpoints
- **Phase:** P1 — MVP
- **Requirements:** FR-27 (AC1–AC3)
- **Depends on:** T-20
- **Files:** `internal/httpapi/health.go`, `internal/httpapi/health_test.go`, `internal/httpapi/router.go` (modify)
- **Description:** Declare `Readiness` (SPEC §5.2). `GET /healthz` → `200 {"status":"ok"}` always. `GET /readyz` →
  `200 {"status":"ready"}` only if `Deps.Ready()` (an `atomic.Bool` owned by `app`) is true and `Ping` with a 1 s
  timeout succeeds; otherwise `503` problem `not_ready`. No authentication on either (auth arrives in T-78 and must
  skip them).
- **Definition of done:**
  - [ ] Tests: healthz 200; readyz 200 / 503 for not-started, ping error, and ping exceeding 1 s.
- **Verification:** `go test -race ./internal/httpapi/...`
- **Commit message:** `feat(httpapi): add health and readiness endpoints`

### T-25: Wire application startup
- **Phase:** P1 — MVP
- **Requirements:** FR-32 (AC1 `MIGRATE_ON_START`), NFR-8 (server timeouts, `MaxHeaderBytes`), NFR-9 (DB password), NFR-11, SPEC §12.1
- **Depends on:** T-05, T-06, T-15, T-16, T-19, T-23, T-24
- **Files:** `internal/app/app.go`, `internal/app/options.go`, `internal/app/app_test.go`
- **Description:** `Run(ctx, cfg config.Config, info BuildInfo, opts ...Option) error` performs SPEC §12.1: logger,
  INFO `starting` with `version` and `cfg.Summary()`, `postgres.Connect` with retry, migrations if
  `MIGRATE_ON_START`, then builds checker (`User-Agent: upwatch/<version>`), processor, pool, scheduler, HTTP
  handler and `http.Server` (all four timeouts from config, `MaxHeaderBytes = 16 KiB`). `net.Listen` happens before any
  goroutine starts (bind error → return error). Components start with `sync.WaitGroup.Go`; then `ready.Store(true)` and
  INFO `started` with `addr`. Until T-26 the shutdown is minimal (cancel components, `Shutdown` the server). Options:
  `WithLogWriter(io.Writer)`, `WithHandler(pattern, http.Handler)` (test-only routes, FR-33 AC2),
  `WithStartedHook(func(net.Addr))`, `WithClock(clock.Clock)`.
- **Definition of done:**
  - [ ] Unit test (no Docker): unreachable DSN `postgres://u:s3cretpw@127.0.0.1:1/db`, `DB_CONNECT_TIMEOUT=1s` → `Run` returns an error; neither the error nor captured logs contain `s3cretpw` (NFR-9).
  - [ ] Unit test: address already in use → error before components start.
  - [ ] Manual: `UPWATCH_DATABASE_URL=… go run ./cmd/upwatch` is not yet wired (T-27); exercised via `make test-integration` in T-26.
- **Verification:** `go test -race ./internal/app/...`
- **Commit message:** `feat(app): wire components and start the service`

### T-26: Implement graceful shutdown orchestration
- **Phase:** P1 — MVP
- **Requirements:** FR-33 (AC1, AC3, AC4, AC5), NFR-17, NFR-14 (app coverage, S-10), SPEC §12.2–12.3, FR-27 (AC2 during shutdown)
- **Depends on:** T-25
- **Files:** `internal/app/shutdown.go`, `internal/app/app.go` (modify), `internal/app/app_integration_test.go`
- **Description:** When `ctx` is done (or a component fails, e.g. listener error ≠ `http.ErrServerClosed`), run the
  steps of SPEC §12.2 under one deadline `SHUTDOWN_TIMEOUT`: (1) `ready=false`, INFO `shutting down`; (2) stop the
  scheduler and wait for it to release unstarted jobs; (3) close pool intake, wait for in-flight checks, and call
  `CancelInFlight()` when 1 s of the deadline remains; (4) `http.Server.Shutdown` with the remaining time; (7) close
  the DB pool, INFO `stopped`. Steps 5–6 are added by T-82 and T-69. Return `ErrShutdownTimeout` if the deadline was
  exceeded and a wrapped error if a component failed (both → exit 1). Integration test (`integration` tag,
  testcontainers): start `Run`, wait for `/readyz` 200, cancel, assert `nil` returned within the timeout and logs
  `shutting down` → `stopped`.
- **Definition of done:**
  - [ ] Integration test above passes and contributes `internal/app` coverage.
  - [ ] Unit test with fakes: steps run in order; a hung in-flight check is cancelled at deadline−1 s; `Run` returns `ErrShutdownTimeout` only when the deadline is exceeded.
  - [ ] `/readyz` returns 503 right after cancellation (checked in the integration test).
- **Verification:** `go test -race ./internal/app/...`; `go test -race -tags integration ./internal/app/...`
- **Commit message:** `feat(app): add ordered graceful shutdown with a single deadline`

### T-27: Implement CLI commands
- **Phase:** P1 — MVP
- **Requirements:** FR-35 (AC1–AC4), FR-32 (AC2), FR-31 (AC1 flag, exit code 2), FR-33 (second signal, exit codes)
- **Depends on:** T-26
- **Files:** `cmd/upwatch/main.go` (modify), `cmd/upwatch/main_test.go`, `cmd/upwatch/main_integration_test.go`, `Makefile` (modify: ldflags in `build`, `migrate-up`, `migrate-down`)
- **Description:** `main` calls `run(ctx, args, stdout, stderr) int`. `main.go` declares `var version = "dev", commit = "none",
  date = "unknown"`; the Makefile `build` target sets them with `-ldflags -X` from `git describe --tags --always`,
  `git rev-parse --short HEAD` and `date -u +%Y-%m-%dT%H:%M:%SZ`. Commands: `serve` (also no args), `migrate
  up|down|status`, `healthcheck`, `version`; each command parses its own `flag.FlagSet` with `-config`. Config errors
  → message on stderr, exit 2; unknown command → usage on stderr, exit 2. `serve` uses
  `signal.NotifyContext(SIGINT, SIGTERM)`; a second signal during shutdown exits 1 immediately; `app.Run` error → 1,
  nil → 0. `healthcheck` does `GET http://127.0.0.1:<port of HTTP_ADDR>/healthz` with a 2 s timeout. `version` prints
  `upwatch <version> (commit <sha>, built <date>, <runtime.Version()>)`.
- **Definition of done:**
  - [ ] FR-35 AC2: output matches the regex of the spec (test).
  - [ ] AC1: unknown command → 2; invalid config → 2.
  - [ ] AC3: healthcheck → 0 against an `httptest` server on the configured port, 1 when nothing listens, 1 when the handler sleeps 3 s.
  - [ ] AC4: `migrate status` with an unreachable DB (`DB_CONNECT_TIMEOUT=1s`) → 1; with a migrated DB → 0 (integration-tagged test in `main_integration_test.go`).
- **Verification:** `go test -race ./cmd/...`; `make build && ./bin/upwatch version`; `./bin/upwatch nope; echo $?` → `2`
- **Commit message:** `feat(cli): add serve, migrate, healthcheck and version commands`

### T-28: Add e2e harness with E2E-1 and E2E-2 (Stage 1 part)
- **Phase:** P1 — MVP
- **Requirements:** FR-16 (AC2), FR-1 (AC1), FR-5, FR-10, FR-11 (end to end)
- **Depends on:** T-27
- **Files:** `test/e2e/harness_test.go`, `test/e2e/stage1_test.go`, `Makefile` (modify: `test-e2e`, `test-all`), `.github/workflows/ci.yml` (modify: `e2e` job)
- **Description:** Build tag `e2e`. `TestMain` starts one Postgres container. `startApp(t, mutate func(*config.Config))`
  builds config from `config.Defaults()` + common e2e overrides of SPEC §13.3 (`MIN_INTERVAL=1s`,
  `DEFAULT_TIMEOUT=1s`, thresholds 3/2, `HTTP_ADDR=127.0.0.1:0`) without `Validate` (S-1), runs `app.Run` in a goroutine,
  gets the address via `WithStartedHook`, and registers cleanup (cancel + wait). Helpers: JSON API client, a target
  server with a switchable status code, `waitFor(t, d, cond)`, and a pgx pool for DB assertions. E2E-1: site with
  interval 1 s is `up` within 3 s with ≥ 1 check. E2E-2 (Stage 1): switch target to 500 → `status_changed_at` equals
  `checked_at` of the 3rd failed check; back to 200 → equals the 2nd successful check.
- **Definition of done:**
  - [ ] `make test-e2e` passes locally and in the new CI `e2e` job.
  - [ ] No fixed sleeps in tests; all waits have deadlines.
- **Verification:** `make test-e2e`; `go test -race -tags e2e -run 'E2E1|E2E2' ./test/e2e/... -v`
- **Commit message:** `test(e2e): add harness and happy-path and outage scenarios`

### T-29: Add e2e scheduling and shutdown tests
- **Phase:** P1 — MVP
- **Requirements:** FR-10 (AC4, AC5), FR-33 (AC1, AC2, AC3), NFR-17
- **Depends on:** T-28
- **Files:** `test/e2e/scheduling_test.go`, `test/e2e/shutdown_test.go`
- **Description:** FR-10 AC4: five sites with interval 2 s against an instant target for 20 s → each has 9–11
  checks. FR-10 AC5: first `checks.checked_at − sites.created_at ≤ SCHEDULER_TICK + 1 s`. FR-33 AC1/AC2: register a
  test handler via `app.WithHandler` that sleeps 500 ms; start a request, cancel the run context, assert `/readyz`
  answers 503 during the drain, the in-flight request gets 200, and a new TCP connection after `Run` returned is
  refused. E2E-6: `MAX_TIMEOUT=30s`, site interval 60 / timeout 30, target sleeps 60 s, `SHUTDOWN_TIMEOUT=5s`; cancel
  1 s after the check starts → `Run` returns within 5.5 s and no `checks` row exists for the site.
- **Definition of done:**
  - [ ] All four tests pass 5 times in a row (`-count=5`) locally.
- **Verification:** `go test -race -tags e2e -count=5 -run 'Scheduling|Shutdown|E2E6' ./test/e2e/...`
- **Commit message:** `test(e2e): cover scheduling cadence and graceful shutdown`

### T-30: Add the Dockerfile
- **Phase:** P1 — MVP
- **Requirements:** NFR-10 (image), FR-35 (Docker `HEALTHCHECK`)
- **Depends on:** T-27
- **Files:** `Dockerfile`, `.dockerignore`, `Makefile` (modify: `docker-build`)
- **Description:** Multi-stage Dockerfile per SPEC §14.2: `golang:1.25-alpine` builder with module cache mount,
  `CGO_ENABLED=0`, `-trimpath -ldflags "-s -w -X main.version=… -X main.commit=… -X main.date=…"` from build args;
  final `gcr.io/distroless/static-debian12:nonroot`, `USER 65532:65532`, `EXPOSE 8080`,
  `HEALTHCHECK CMD ["/upwatch","healthcheck"]`, `ENTRYPOINT ["/upwatch"]`, `CMD ["serve"]`. No `latest` tags.
  `make docker-build` passes the version build args.
- **Definition of done:**
  - [ ] Image builds; uncompressed size ≤ 40 MB; `.Config.User` is `65532:65532`.
  - [ ] `docker run --rm upwatch:dev version` prints the version line; `docker run --rm upwatch:dev serve` without env exits 2 naming `DATABASE_URL`.
- **Verification:** `make docker-build && docker image inspect upwatch:dev --format '{{.Size}} {{.Config.User}}'`; `docker run --rm upwatch:dev version`
- **Commit message:** `build: add multi-stage distroless Dockerfile`

### T-31: Add the compose stack and example configuration files
- **Phase:** P1 — MVP
- **Requirements:** NFR-16 (Stage 1 part), FR-31 (example files)
- **Depends on:** T-30
- **Files:** `docker-compose.yml`, `.env.example`, `config.example.yaml`, `internal/config/examples_test.go`, `Makefile` (modify: `up`, `down`, `logs`)
- **Description:** Compose services `postgres` (`postgres:17-alpine`, named volume, `pg_isready` healthcheck) and
  `upwatch` (build from the Dockerfile, `depends_on: postgres: condition: service_healthy`,
  `env_file: {path: .env, required: false}`, `UPWATCH_DATABASE_URL` set, port `8080:8080`). No `latest` tags.
  `.env.example` and `config.example.yaml` list every current key with its default; `examples_test.go` fails if any
  key in the config registry is missing from either file or if a file names an unknown key.
- **Definition of done:**
  - [ ] `docker compose up -d --build` → `curl localhost:8080/readyz` returns 200 within 60 s.
  - [ ] `examples_test.go` passes.
- **Verification:** `make up && curl -s localhost:8080/readyz`; `go test -race ./internal/config/...`; `make down`
- **Commit message:** `build: add docker compose stack and example configs`

### T-32: Write the Stage 1 README
- **Phase:** P1 — MVP
- **Requirements:** SPEC §14.3 (Stage 1 subset), §15 Stage 1 DoD
- **Depends on:** T-31
- **Files:** `README.md`
- **Description:** README with the sections of SPEC §14.3 that apply now: title/description/badges, features that exist,
  architecture diagram (Stage 1 components), quick start (`cp .env.example .env`, `docker compose up -d`, the curl
  commands of the Stage 1 DoD), configuration table for existing keys, development (`make` targets, test levels), and a
  prominent note "Stage 1 build — do not expose to untrusted users" (no SSRF protection yet).
- **Definition of done:**
  - [ ] Every command in Quick start was executed on a clean clone and works as written.
- **Verification:** follow the README Quick start verbatim on a fresh clone (`git clone … /tmp/x && cd /tmp/x`)
- **Commit message:** `docs: add Stage 1 README with quick start`

---

### Phase P2 — Site management, history, safety (Stage 2)

### T-33: Implement the blocked IP range table
- **Phase:** P2 — Management, history, safety
- **Requirements:** NFR-7
- **Depends on:** T-07
- **Files:** `internal/urlguard/blocked.go`, `internal/urlguard/blocked_test.go`
- **Description:** `IsBlocked(addr netip.Addr) bool` checks `addr.Unmap()` against a `[]netip.Prefix` parsed once
  from the exact table of NFR-7 (`netip.MustParsePrefix`). No allocations on the hot path.
- **Definition of done:**
  - [ ] Table test with ≥ 1 address inside and 1 just outside every range, including IPv4-mapped IPv6 (`::ffff:10.0.0.1`).
  - [ ] Package coverage ≥ 95 %.
- **Verification:** `go test -race -cover ./internal/urlguard/...`
- **Commit message:** `feat(urlguard): add blocked address ranges`

### T-34: Implement the registration-time host check
- **Phase:** P2 — Management, history, safety
- **Requirements:** FR-3 (AC1–AC4), NFR-7
- **Depends on:** T-33
- **Files:** `internal/urlguard/resolve.go`, `internal/urlguard/resolve_test.go`
- **Description:** `CheckHost(ctx, r interface{ LookupNetIP(ctx, network, host string) ([]netip.Addr, error) }, host
  string, allowPrivate bool) *Error`. IP literal (brackets stripped) → blocked? `address_blocked`. Name → resolve with a
  3 s timeout (`LookupNetIP(ctx, "ip", host)`); error or empty → `unresolvable_host`; any blocked address →
  `address_blocked` (message names the address). `allowPrivate` skips blocking but keeps resolution errors.
- **Definition of done:**
  - [ ] FR-3 AC3: `localhost`, `127.0.0.1`, `[::1]`, `169.254.169.254`, `10.0.0.1`, `[::ffff:127.0.0.1]`, `0.0.0.0` all rejected with a fake resolver.
  - [ ] Mixed public+private resolution → `address_blocked`; resolver timeout → `unresolvable_host`; AC4 behavior.
- **Verification:** `go test -race -cover ./internal/urlguard/...`
- **Commit message:** `feat(urlguard): reject hosts that resolve to blocked addresses`

### T-35: Add the dial-time SSRF guard to the checker
- **Phase:** P2 — Management, history, safety
- **Requirements:** FR-14 (AC1, AC2), FR-13 (`blocked_address`), NFR-7
- **Depends on:** T-33, T-09
- **Files:** `internal/urlguard/dial.go`, `internal/urlguard/dial_test.go`, `internal/checker/checker.go` (modify), `internal/checker/classify.go` (modify), `internal/checker/checker_test.go` (modify)
- **Description:** `urlguard.Control(blocked func(netip.AddrPort) bool) func(network, address string, c syscall.RawConn) error`
  parses the dialed `ip:port` and returns `ErrBlockedAddress` before the socket connects. `checker.Config` gains
  `Blocked func(netip.AddrPort) bool` (nil = allow all); the dialer's `Control` is set when non-nil, so redirects and
  DNS rebinding are covered. `classify` maps `ErrBlockedAddress` → `blocked_address`.
- **Definition of done:**
  - [ ] FR-14 AC2: server A redirects to server B, predicate blocks only B's port → failed check with `blocked_address`, B's `ConnState` sees no connection.
  - [ ] Unit tests of `Control` for blocked/allowed and malformed addresses.
  - [ ] `urlguard` coverage ≥ 95 %.
- **Verification:** `go test -race -cover ./internal/urlguard/... ./internal/checker/...`
- **Commit message:** `feat(checker): block connections to internal addresses at dial time`

### T-36: Add the SSRF_ALLOW_PRIVATE setting
- **Phase:** P2 — Management, history, safety
- **Requirements:** NFR-7, FR-31
- **Depends on:** T-31
- **Files:** `internal/config/config.go` (modify), `internal/config/load_test.go` (modify), `.env.example`, `config.example.yaml`
- **Description:** Add key `SSRF_ALLOW_PRIVATE` (bool, default false) to the registry. It is consumed by T-37 and
  T-38.
- **Definition of done:**
  - [ ] Load test covers default, YAML and env values; examples test passes.
- **Verification:** `go test -race ./internal/config/...`
- **Commit message:** `feat(config): add SSRF_ALLOW_PRIVATE setting`

### T-37: Enable the dial guard in the app
- **Phase:** P2 — Management, history, safety
- **Requirements:** FR-14 (AC3), NFR-7
- **Depends on:** T-35, T-36
- **Files:** `internal/app/app.go` (modify), `internal/app/app_integration_test.go` (modify), `test/e2e/harness_test.go` (modify)
- **Description:** `app` passes `Blocked = urlguard.IsBlocked` (adapted to `AddrPort`) to the checker unless
  `SSRF_ALLOW_PRIVATE` is true, in which case it logs WARN at startup. The e2e harness sets `SSRF_ALLOW_PRIVATE=true`
  (its targets are on 127.0.0.1).
- **Definition of done:**
  - [ ] FR-14 AC3 (integration test in `internal/app`): check of an `httptest` server on 127.0.0.1 succeeds with the flag true and fails with `blocked_address` when false.
  - [ ] WARN log asserted when the flag is true; existing e2e tests still pass.
- **Verification:** `go test -race -tags integration ./internal/app/...`; `make test-e2e`
- **Commit message:** `feat(app): enable SSRF dial guard with SSRF_ALLOW_PRIVATE override`

### T-38: Reject blocked hosts at registration
- **Phase:** P2 — Management, history, safety
- **Requirements:** FR-3, NFR-7
- **Depends on:** T-34, T-37, T-23
- **Files:** `internal/httpapi/sites_validate.go` (modify), `internal/httpapi/sites_test.go` (modify), `internal/app/app.go` (modify), `test/e2e/ssrf_test.go`
- **Description:** Declare `Resolver` in `httpapi` (SPEC §5.2). After `Normalize` succeeds, `validateCreate` calls
  `urlguard.CheckHost(ctx, deps.Resolver, host, deps.AllowPrivate)` and adds `address_blocked` /
  `unresolvable_host` field errors. `app` injects `net.DefaultResolver`. E2E-7: with `SSRF_ALLOW_PRIVATE=false`,
  `POST http://127.0.0.1:<port>/` → `422` with field `url`, code `address_blocked`.
- **Definition of done:**
  - [ ] Handler tests with a fake resolver for both error codes and the allow-private path.
  - [ ] E2E-7 passes.
- **Verification:** `go test -race ./internal/httpapi/...`; `go test -race -tags e2e -run E2E7 ./test/e2e/...`
- **Commit message:** `feat(httpapi): reject sites whose host resolves to a blocked address`

### T-39: Add retries inside a check
- **Phase:** P2 — Management, history, safety
- **Requirements:** FR-12 (AC1–AC3)
- **Depends on:** T-09
- **Files:** `internal/checker/checker.go` (modify), `internal/checker/retry_test.go`
- **Description:** `checker.Config` gains `Retries int` and `RetryDelay time.Duration`. Loop per SPEC §8.3: retry
  only for `timeout`, `dns`, `connection` or status 500–599; wait `RetryDelay` with `select` on the parent ctx (cancel →
  return ctx error, result discarded). The result is the last attempt's; `Attempts` = attempts made; `CheckedAt` = start
  of the first attempt.
- **Definition of done:**
  - [ ] AC1: 503 then 200 → success, `attempts = 2`; AC2: 404 → failed, `attempts = 1`; AC3: last attempt stored.
  - [ ] Cancellation during the retry delay returns an error promptly (test with 10 ms delays, no synctest + network mix).
- **Verification:** `go test -race ./internal/checker/...`
- **Commit message:** `feat(checker): retry transient failures within a check`

### T-40: Add retry settings and the full budget rule to the configuration
- **Phase:** P2 — Management, history, safety
- **Requirements:** FR-12, FR-31 (AC3)
- **Depends on:** T-31
- **Files:** `internal/config/config.go` (modify), `internal/config/validate.go` (modify), `internal/config/validate_test.go` (modify), `.env.example`, `config.example.yaml`
- **Description:** Add `CHECK_RETRIES` (0–3, default 1) and `CHECK_RETRY_DELAY` (0–10s, default 2s). The cross-key
  budget rule for `DEFAULT_TIMEOUT` against `MIN_INTERVAL` now uses them instead of the Stage 1 constant 0.
- **Definition of done:**
  - [ ] Validation tests for both keys and for the budget rule with retries (e.g. `DEFAULT_TIMEOUT=10s`, `MIN_INTERVAL=20s`, retries 1, delay 2s → violation); examples test passes.
- **Verification:** `go test -race ./internal/config/...`
- **Commit message:** `feat(config): add check retry settings and enforce the timeout budget`

### T-41: Wire retry settings into the checker and the API budget rule
- **Phase:** P2 — Management, history, safety
- **Requirements:** FR-12, FR-1 / FR-6 (budget rule)
- **Depends on:** T-39, T-40
- **Files:** `internal/app/app.go` (modify), `internal/httpapi/sites_validate_test.go` (modify), `test/e2e/harness_test.go` (modify)
- **Description:** `app` passes `CHECK_RETRIES`/`CHECK_RETRY_DELAY` to `checker.Config` and to `httpapi.Limits`, so the
  API budget rule of §7.4.2 uses the real values. The e2e harness sets `CHECK_RETRIES=0` (SPEC §13.3 common setup).
- **Definition of done:**
  - [ ] Handler test: `timeout_seconds=15`, `interval_seconds=30`, retries 1, delay 2 → `timeout_budget_exceeded`.
  - [ ] `make test-e2e` still green.
- **Verification:** `go test -race ./internal/httpapi/...`; `make test-e2e`
- **Commit message:** `feat(app): apply retry settings to checks and the API budget rule`

### T-42: Add the incidents migration and domain type
- **Phase:** P2 — Management, history, safety
- **Requirements:** FR-17 (schema), FR-32
- **Depends on:** T-12
- **Files:** `migrations/00002_incidents.sql`, `internal/domain/incident.go`, `internal/storage/postgres/migrate_integration_test.go` (modify)
- **Description:** Migration creates `incidents` exactly as SPEC §6.3 (partial unique index, both CHECKs, both indexes)
  with a Down section. `domain.Incident{ID, SiteID, StartedAt, ResolvedAt *time.Time, Cause, CloseReason *string}`.
  `pgtest.Reset` truncates the new table via `CASCADE`.
- **Definition of done:**
  - [ ] FR-17 AC3: inserting a second open incident for one site fails with a unique violation (integration test).
  - [ ] up/down/up test now covers version 2.
- **Verification:** `go test -race -tags integration ./internal/storage/postgres/... -run 'Migrat|Incident'`
- **Commit message:** `feat(migrations): add incidents table`

### T-43: Extend Evaluate with incident decisions
- **Phase:** P2 — Management, history, safety
- **Requirements:** FR-17 (AC1, AC2)
- **Depends on:** T-17
- **Files:** `internal/monitor/evaluate.go` (modify), `internal/monitor/evaluate_test.go` (modify)
- **Description:** `Decision` gains `OpenIncident *IncidentOpen{StartedAt; Cause}` and `CloseIncident *time.Time`.
  Transition to `down` (rows 3, 6) → open with `StartedAt = streak_started_at` and `Cause = "<error_kind>: <error>"`
  (≤ 600 bytes); row 9 → close at `streak_started_at` of the success streak.
- **Definition of done:**
  - [ ] Table rows 3, 6, 9 assert incident fields; all other rows assert nil.
  - [ ] Coverage ≥ 95 %.
- **Verification:** `go test -race -cover ./internal/monitor/...`
- **Commit message:** `feat(monitor): decide incident opening and closing`

### T-44: Persist incidents in RecordResult
- **Phase:** P2 — Management, history, safety
- **Requirements:** FR-17, FR-15 (AC2 with incidents)
- **Depends on:** T-42, T-43, T-19
- **Files:** `internal/storage/postgres/results.go` (modify), `internal/storage/postgres/results_integration_test.go` (modify)
- **Description:** Inside the same transaction: on `CloseIncident`, `UPDATE incidents SET resolved_at, close_reason =
  'recovered' WHERE site_id = $1 AND resolved_at IS NULL`; on `OpenIncident`, `INSERT INTO incidents`.
- **Definition of done:**
  - [ ] Sequence of results down → up creates one incident with `started_at` = first failed check and `resolved_at` = first successful check, `close_reason = recovered`.
  - [ ] Rollback test still holds with an incident decision present.
- **Verification:** `go test -race -tags integration -run RecordResult ./internal/storage/postgres/...`
- **Commit message:** `feat(storage): open and close incidents with check results`

### T-45: Implement UpdateSite with pause and resume semantics
- **Phase:** P2 — Management, history, safety
- **Requirements:** FR-6 (AC3, AC4), FR-7 (AC1, AC3)
- **Depends on:** T-44
- **Files:** `internal/domain/domain.go` (modify: `SiteUpdate`), `internal/storage/postgres/sites.go` (modify), `internal/storage/postgres/update_integration_test.go`
- **Description:** `domain.SiteUpdate` has pointer fields `Name`, `IntervalSeconds`, `TimeoutSeconds`, `Enabled`.
  `UpdateSite(ctx, id, u, now)` in one transaction with `SELECT … FOR UPDATE`: empty update → return unchanged
  (`updated_at` unchanged); interval change → `next_check_at = min(next_check_at, now + new_interval)`; enabled
  true→false → close open incident (`resolved_at = now`, `close_reason = 'paused'`), reset status/counters/streak/
  flapping, no notification; false→true → `next_check_at = now`. Missing → `ErrNotFound`.
- **Definition of done:**
  - [ ] Integration tests for FR-6 AC3/AC4 and FR-7 AC1/AC3, including the paused incident.
- **Verification:** `go test -race -tags integration -run Update ./internal/storage/postgres/...`
- **Commit message:** `feat(storage): update sites with pause and resume semantics`

### T-46: Implement DeleteSite and the site limit
- **Phase:** P2 — Management, history, safety
- **Requirements:** FR-8 (AC2), FR-9 (AC1)
- **Depends on:** T-45
- **Files:** `internal/storage/postgres/sites.go` (modify), `internal/storage/postgres/delete_integration_test.go`
- **Description:** `DeleteSite` → `DELETE … RETURNING id`; no row → `ErrNotFound`; cascade removes checks and
  incidents. `CreateSite` enforces `maxSites > 0` race-free: in its transaction take
  `pg_advisory_xact_lock(<const>)`, `SELECT count(*)`, and return `domain.ErrLimitReached` when `count ≥ maxSites`.
- **Definition of done:**
  - [ ] FR-8 AC2: counts of `checks` and `incidents` for the site are 0 after delete (notifications added in T-67).
  - [ ] FR-9: creating site `max+1` → `ErrLimitReached`; 10 concurrent creates with `max=5` create exactly 5.
- **Verification:** `go test -race -tags integration -run 'Delete|Limit' ./internal/storage/postgres/...`
- **Commit message:** `feat(storage): delete sites with cascade and enforce the site limit`

### T-47: Add the PATCH /api/v1/sites/{id} handler
- **Phase:** P2 — Management, history, safety
- **Requirements:** FR-6 (AC1–AC4), FR-7 (AC1, AC3)
- **Depends on:** T-45, T-41
- **Files:** `internal/httpapi/sites_patch.go`, `internal/httpapi/sites_patch_test.go`, `internal/httpapi/router.go` (modify)
- **Description:** Decode the body into `map[string]json.RawMessage` (still strict: malformed/trailing → `invalid_json`);
  unknown key → `invalid_json`; `url` present → field error `immutable`; any JSON `null` → `null_not_allowed`; then
  decode each known key with type checks and validate with the same rules as create, including the budget rule
  against the *resulting* interval/timeout (existing site loaded first). Calls `UpdateSite`; `ErrNotFound` → 404.
- **Definition of done:**
  - [ ] Tests: `{}` → 200 unchanged; `url` → 422 `immutable`; `{"name":null}` → 422 `null_not_allowed`; budget rule using existing values; 404; invalid id.
  - [ ] `internal/httpapi` coverage ≥ 85 %.
- **Verification:** `go test -race -cover ./internal/httpapi/...`
- **Commit message:** `feat(httpapi): add PATCH endpoint with merge semantics`

### T-48: Add the DELETE handler and site-limit error mapping
- **Phase:** P2 — Management, history, safety
- **Requirements:** FR-8 (AC1), FR-9 (AC1)
- **Depends on:** T-46, T-47
- **Files:** `internal/httpapi/sites.go` (modify), `internal/httpapi/sites_test.go` (modify)
- **Description:** `DELETE /api/v1/sites/{id}` → 204 with empty body, `ErrNotFound` → `404 site_not_found`. `POST`
  passes `Limits.MaxSites` (0 = unlimited until T-49) to `CreateSite` and maps `ErrLimitReached` →
  `409 site_limit_reached`.
- **Definition of done:**
  - [ ] Handler tests: 204 then 404 on the second call; 409 `site_limit_reached` from a fake repository.
- **Verification:** `go test -race -cover ./internal/httpapi/...`
- **Commit message:** `feat(httpapi): add DELETE endpoint and site limit error`

### T-49: Add the MAX_SITES setting
- **Phase:** P2 — Management, history, safety
- **Requirements:** FR-9, FR-31
- **Depends on:** T-48, T-31
- **Files:** `internal/config/config.go` (modify), `internal/config/validate_test.go` (modify), `.env.example`, `config.example.yaml`, `internal/app/app.go` (modify)
- **Description:** Add key `MAX_SITES` (1–100000, default 1000); `app` puts it into `httpapi.Limits.MaxSites`.
- **Definition of done:**
  - [ ] Validation test for `MAX_SITES`; examples test passes; app passes the value (covered by the e2e check in T-56).
- **Verification:** `go test -race ./internal/config/...`; `make test-integration`
- **Commit message:** `feat(config): add MAX_SITES setting`

### T-50: Implement check and incident history queries
- **Phase:** P2 — Management, history, safety
- **Requirements:** FR-24 (AC1, AC2), FR-26 (AC1–AC3)
- **Depends on:** T-44
- **Files:** `internal/storage/postgres/history.go`, `internal/storage/postgres/history_integration_test.go`
- **Description:** `ListChecks(ctx, siteID, from, to, page)`: `checked_at >= from AND checked_at < to`, keyset
  `(checked_at, id) < (cursor.T, cursor.ID)`, `ORDER BY checked_at DESC, id DESC`, `LIMIT page.Limit`.
  `ListIncidents(ctx, siteID, open *bool, page)`: optional `resolved_at IS [NOT] NULL`, keyset on
  `(started_at, id)` descending. Missing site → `ErrNotFound` (checked with `EXISTS` first).
- **Definition of done:**
  - [ ] FR-24 AC2: 250 checks, limit 100 (101 requested) → 100/100/50, no duplicates, ties on `checked_at` handled by `id`.
  - [ ] FR-26 AC3: 7 incidents, limit 3 → 3/3/1; `open=true` returns only open ones.
- **Verification:** `go test -race -tags integration -run 'ListChecks|ListIncidents' ./internal/storage/postgres/...`
- **Commit message:** `feat(storage): query check and incident history with keyset pagination`

### T-51: Implement the uptime statistics query
- **Phase:** P2 — Management, history, safety
- **Requirements:** FR-25 (AC2–AC4)
- **Depends on:** T-50
- **Files:** `internal/domain/domain.go` (modify: `UptimeStats`), `internal/storage/postgres/uptime.go`, `internal/storage/postgres/uptime_integration_test.go`
- **Description:** `Uptime(ctx, siteID, from, to, now)` returns `domain.UptimeStats` in at most two queries:
  counts, `round(100.0 * succ / total, 3)` (NULL when 0), `avg` and `percentile_cont(0.95)` of `response_time_ms` over
  successful checks (rounded, NULL if none); incidents overlapping `[from, to)` (`incident_count`) and the sum of
  `least(coalesce(resolved_at, least(now,to)), to) − greatest(started_at, from)` floored to seconds
  (`downtime_seconds`).
- **Definition of done:**
  - [ ] FR-25 AC2: 997 successes + 3 failures → 99.7; 0 checks → null percent.
  - [ ] AC3: open incident and incidents straddling both ends; AC4: avg/p95 over successes only, null if none.
- **Verification:** `go test -race -tags integration -run Uptime ./internal/storage/postgres/...`
- **Commit message:** `feat(storage): compute uptime statistics for a time range`

### T-52: Add checks and incidents history endpoints
- **Phase:** P2 — Management, history, safety
- **Requirements:** FR-24 (AC1), FR-26 (AC1, AC2)
- **Depends on:** T-50, T-23
- **Files:** `internal/httpapi/history.go`, `internal/httpapi/history_test.go`, `internal/httpapi/router.go` (modify)
- **Description:** Declare `HistoryRepository` (SPEC §5.2). `GET /api/v1/sites/{id}/checks` with `from`/`to` defaults
  (`to = now`, `from = to − 24h`), `from ≥ to` → `400 invalid_query_param`, cursor `{"t","id"}`.
  `GET /api/v1/sites/{id}/incidents` with `open` filter and `duration_seconds = floor(resolved − started)` (null when
  open). Views per §7.4.6 and §7.4.8.
- **Definition of done:**
  - [ ] Fake-repo tests for every query error, defaults, 404, cursor round-trip, and `duration_seconds = 182` for 08:12:00 → 08:15:02.
- **Verification:** `go test -race -cover ./internal/httpapi/...`
- **Commit message:** `feat(httpapi): add check and incident history endpoints`

### T-53: Add the uptime endpoint
- **Phase:** P2 — Management, history, safety
- **Requirements:** FR-25 (AC1)
- **Depends on:** T-51, T-52
- **Files:** `internal/httpapi/uptime.go`, `internal/httpapi/uptime_test.go`, `internal/httpapi/router.go` (modify)
- **Description:** `GET /api/v1/sites/{id}/uptime`: `period` ∈ {1h, 24h, 7d, 30d} ending now, or `from`+`to` (both
  required if either is given); both forms → 400; neither → `period=24h`; `to > now` clamped to now; `from ≥ to` →
  400. Response per §7.4.7.
- **Definition of done:**
  - [ ] Tests for every parameter combination and the response shape (nulls included).
- **Verification:** `go test -race -cover ./internal/httpapi/...`
- **Commit message:** `feat(httpapi): add uptime report endpoint`

### T-54: Add request ID, access log and panic recovery middleware
- **Phase:** P2 — Management, history, safety
- **Requirements:** FR-34 (AC1–AC3), NFR-11
- **Depends on:** T-23, T-24
- **Files:** `internal/httpapi/middleware.go`, `internal/httpapi/middleware_test.go`, `internal/httpapi/router.go` (modify)
- **Description:** Chain (outermost first): request ID (reuse `X-Request-ID` matching `^[A-Za-z0-9_-]{1,64}$`, else 16
  random bytes from `crypto/rand` hex-encoded; set response header; store in context so `Problem.request_id` is
  filled), recover (panic → `500 internal_error`, ERROR log with stack), access log (one INFO `http request` with
  `method`, `route` = `r.Pattern` or `unmatched`, `status`, `duration_ms`, `bytes`, `request_id`) via a status/bytes
  capturing `ResponseWriter`.
- **Definition of done:**
  - [ ] Tests: valid ID reused, invalid replaced (32 hex chars), header on every response including 404/405; problem body contains it.
  - [ ] Panicking handler → 500 JSON, ERROR log with stack, next request served.
  - [ ] Access log line fields asserted from a captured JSON handler.
- **Verification:** `go test -race -cover ./internal/httpapi/...`
- **Commit message:** `feat(httpapi): add request IDs, access logging and panic recovery`

### T-55: Enforce request body limit and content type
- **Phase:** P2 — Management, history, safety
- **Requirements:** NFR-8
- **Depends on:** T-47, T-54
- **Files:** `internal/httpapi/json.go` (modify), `internal/httpapi/hardening_test.go`
- **Description:** `POST`/`PATCH` require `Content-Type: application/json` (parsed with `mime.ParseMediaType`,
  charset allowed) → else `415 unsupported_media_type`. Bodies are wrapped in `http.MaxBytesReader(64 KiB)`;
  `*http.MaxBytesError` → `413 payload_too_large`.
- **Definition of done:**
  - [ ] Tests: missing / `text/plain` content type → 415; `application/json; charset=utf-8` accepted; 64 KiB + 1 → 413.
- **Verification:** `go test -race ./internal/httpapi/...`
- **Commit message:** `feat(httpapi): enforce JSON content type and 64 KiB body limit`

### T-56: Add Stage 2 e2e scenarios and update the README
- **Phase:** P2 — Management, history, safety
- **Requirements:** FR-7 (AC2), FR-17, FR-25 (e2e), E2E-2 (Stage 2 part)
- **Depends on:** T-38, T-49, T-53, T-55
- **Files:** `test/e2e/stage2_test.go`, `README.md` (modify)
- **Description:** E2E-2 Stage 2 part: after outage and recovery there is exactly one incident with
  `close_reason = recovered`, and `/uptime?period=1h` counts equal `SELECT count(*)` from `checks`. FR-7 AC2: a paused
  site (interval 1 s) gets 0 new checks in 3 s. README: remove the Stage 1 warning, document new endpoints, demo
  commands of §15 Stage 2.
- **Definition of done:**
  - [ ] `make test-e2e` passes; README demo commands verified against `docker compose up -d`.
- **Verification:** `make test-e2e`
- **Commit message:** `test(e2e): cover incidents, uptime and pausing; update README for Stage 2`

---

### Phase P3 — Telegram notifications (Stage 3)

### T-57: Add the notifications migration and domain types
- **Phase:** P3 — Telegram notifications
- **Requirements:** FR-19 (schema), FR-32
- **Depends on:** T-42
- **Files:** `migrations/00003_notifications.sql`, `internal/domain/notification.go`, `internal/storage/postgres/migrate_integration_test.go` (modify)
- **Description:** Migration creates `notifications` exactly as SPEC §6.4 (both partial indexes, FKs with
  `ON DELETE CASCADE` / `SET NULL`), with Down. `domain.NotificationKind` (`down`, `up`, `flapping_start`,
  `flapping_end`, `Valid()`) and `domain.Notification{ID, SiteID, IncidentID *int64, Kind, Message, State, Attempts,
  NextAttemptAt, LastError *string, CreatedAt, SentAt *time.Time}`.
- **Definition of done:**
  - [ ] up/down/up integration test covers version 3; `Valid()` table test.
- **Verification:** `go test -race -tags integration -run Migrat ./internal/storage/postgres/...`; `go test -race ./internal/domain/...`
- **Commit message:** `feat(migrations): add notifications outbox table`

### T-58: Render down and up messages from embedded templates
- **Phase:** P3 — Telegram notifications
- **Requirements:** FR-22 (down, up), FR-19 (AC2 rendering input)
- **Depends on:** T-57
- **Files:** `internal/notify/templates/messages.tmpl`, `internal/notify/render.go`, `internal/notify/render_test.go`, `internal/notify/testdata/down.golden`, `internal/notify/testdata/up.golden`
- **Description:** One embedded `text/template` file with a `{{define "<kind>"}}` block per kind (still
  `templates/*.tmpl`), reproducing SPEC §9.3 byte-for-byte without trailing newline (trim markers reviewed).
  `Render(kind, MessageData) (string, error)`: `html.EscapeString` for name/url/reason, UTC format
  `2006-01-02 15:04:05 UTC`, `Duration.Round(time.Second).String()`, reason truncated to 300 bytes, result ≤ 4096
  chars. Golden tests support an `-update` flag.
- **Definition of done:**
  - [ ] `down.golden` equals the §9.3 example exactly; `up.golden` matches its template; no trailing newline asserted.
- **Verification:** `go test -race -run Render ./internal/notify/...`
- **Commit message:** `feat(notify): render down and up messages from embedded templates`

### T-59: Add flapping templates and the HTML-escaping golden
- **Phase:** P3 — Telegram notifications
- **Requirements:** FR-22 (AC1 complete)
- **Depends on:** T-58
- **Files:** `internal/notify/templates/messages.tmpl` (modify), `internal/notify/render_test.go` (modify), `internal/notify/testdata/flapping_start.golden`, `internal/notify/testdata/flapping_end.golden`, `internal/notify/testdata/down_escaped.golden`
- **Description:** Add `flapping_start` and `flapping_end` blocks per §9.3 (`{n}`, `{FLAP_WINDOW}`, `{STATUS}` as
  `UP`/`DOWN`) and a golden for a site named `<b>&` proving HTML escaping.
- **Definition of done:**
  - [ ] Golden tests for all 4 kinds plus the escaping case pass (FR-22 AC1).
- **Verification:** `go test -race -run Render ./internal/notify/...`
- **Commit message:** `feat(notify): add flapping message templates`

### T-60: Extend Evaluate with flapping and notification decisions
- **Phase:** P3 — Telegram notifications
- **Requirements:** FR-18 (AC1–AC4), FR-19 (AC1)
- **Depends on:** T-43, T-57
- **Files:** `internal/monitor/evaluate.go` (modify), `internal/monitor/evaluate_flap_test.go`
- **Description:** `Policy` gains `FlapThreshold`, `FlapWindow`; `Decision` gains `Notification
  *domain.NotificationKind` (final shape = SPEC §5.2). Rules of SPEC §8.6 and §9.1: transition + not flapping +
  `transitionsInWindow + 1 ≥ FlapThreshold` → `flapping = true`, `flapping_start`; transition while flapping → no
  notification; no transition + flapping + `StatusChangedAt ≤ CheckedAt − FlapWindow` → `flapping = false`,
  `flapping_end`; otherwise `down` for rows 3/6, `up` for row 9, none for `unknown → up`. `FlapThreshold = 0`
  disables detection. At most one notification per check.
- **Definition of done:**
  - [ ] The §8.6 example timeline is a table test (10:00 … 10:52) with the expected notifications.
  - [ ] AC4 (threshold 0) and `unknown → up` / `unknown → down` cases covered; coverage ≥ 95 %.
- **Verification:** `go test -race -cover ./internal/monitor/...`
- **Commit message:** `feat(monitor): detect flapping and decide notifications`

### T-61: Persist notifications and flapping in RecordResult
- **Phase:** P3 — Telegram notifications
- **Requirements:** FR-19 (AC1, AC2), FR-18 (transition counting), FR-15 (AC2)
- **Depends on:** T-59, T-60, T-44
- **Files:** `internal/storage/postgres/results.go` (modify), `internal/storage/postgres/results_integration_test.go` (modify), `internal/monitor/processor.go` (modify), `internal/monitor/processor_test.go` (modify)
- **Description:** Store: when `flapWindow > 0`, count transitions from `incidents` per SPEC §6.5 before calling `eval`;
  when `Decision.Notification` is set, insert into `notifications` (`state='pending'`, `next_attempt_at = created_at
  = clock.Now()`, `incident_id` = opened/closed incident) with the rendered message, in the same transaction.
  Processor: gains a `Render func(domain.NotificationKind, notify.MessageData) (string, error)` field (injected by
  `app`) and builds `MessageData` inside the eval closure; render errors abort the transaction.
- **Definition of done:**
  - [ ] Integration: `unknown → down` creates one `down` row; `unknown → up` creates none; renaming the site after enqueue leaves `message` unchanged (FR-19 AC2).
  - [ ] Integration: 4 transitions within the window produce `flapping_start` instead of the 4th transition message.
- **Verification:** `go test -race -tags integration -run RecordResult ./internal/storage/postgres/...`; `go test -race -cover ./internal/monitor/...`
- **Commit message:** `feat(storage): enqueue notifications in the result transaction`

### T-62: Add flapping configuration and wire policy and rendering
- **Phase:** P3 — Telegram notifications
- **Requirements:** FR-18, FR-31
- **Depends on:** T-61
- **Files:** `internal/config/config.go` (modify), `internal/config/validate_test.go` (modify), `.env.example`, `config.example.yaml`, `internal/app/app.go` (modify)
- **Description:** Add `FLAP_THRESHOLD` (0 or 2–20, default 4) and `FLAP_WINDOW` (1m–24h, default 30m). `app` builds
  the full `monitor.Policy`, passes `flapWindow` to the processor, and injects `notify.Render`. e2e common config sets
  `FLAP_THRESHOLD=0`.
- **Definition of done:**
  - [ ] Validation tests incl. `FLAP_THRESHOLD=1` rejected; examples test passes; `make test-e2e` still green.
- **Verification:** `go test -race ./internal/config/...`; `make test-e2e`
- **Commit message:** `feat(config): add flapping settings and wire notification rendering`

### T-63: Implement backoff and notifier error types
- **Phase:** P3 — Telegram notifications
- **Requirements:** FR-21 (AC1 backoff), NFR-5
- **Depends on:** T-57
- **Files:** `internal/notify/backoff.go`, `internal/notify/errors.go`, `internal/notify/backoff_test.go`
- **Description:** `Backoff(n int, base, max time.Duration, rnd func() float64) time.Duration` =
  `min(base × 2^(n−1) × J, max)` with `J ∈ [0.8, 1.2]` applied before the cap; overflow-safe for large `n`.
  `Notifier` interface (SPEC §5.2), `PermanentError{Status int; Description string}` and `RetryAfterError{After
  time.Duration}` with `Error()` strings used for `last_error` (`telegram <code>: <description>`).
- **Definition of done:**
  - [ ] Nominal sequence 5s,10s,20s,40s,80s,160s,300s,300s with `J=1`; bounds hold for `J` at 0.8 and 1.2; never exceeds max; `n=100` does not overflow.
- **Verification:** `go test -race ./internal/notify/... -run Backoff`
- **Commit message:** `feat(notify): add jittered exponential backoff and notifier errors`

### T-64: Implement the Telegram notifier
- **Phase:** P3 — Telegram notifications
- **Requirements:** FR-20 (AC1, AC3), FR-21 (AC2, AC3 mapping), NFR-9 (Telegram token)
- **Depends on:** T-63
- **Files:** `internal/notify/telegram.go`, `internal/notify/telegram_test.go`
- **Description:** `Telegram{apiURL, token, chatID string; client *http.Client}` with `Send(ctx, text)` doing `POST
  {apiURL}/bot{token}/sendMessage` with JSON `{"chat_id","text","parse_mode":"HTML","link_preview_options":
  {"is_disabled":true}}`. Mapping per SPEC §9.2: 200 + `ok:true` → nil; 429 → `RetryAfterError` from
  `parameters.retry_after` (30 s default); 400/401/403/404 → `PermanentError`; else retryable error. Every returned error
  text has the token replaced with `<redacted>` (path shows `bot<redacted>`).
- **Definition of done:**
  - [ ] FR-20 AC3: fake server receives exactly the expected JSON (decoded comparison) on `/bot<token>/sendMessage`.
  - [ ] Cases 200, 200 with `ok:false`, 429 with/without `retry_after`, 400, 500, timeout.
  - [ ] NFR-9: errors from a closed-port URL and a 500 response do not contain the token string.
- **Verification:** `go test -race ./internal/notify/... -run Telegram`
- **Commit message:** `feat(notify): add Telegram Bot API notifier with token redaction`

### T-65: Implement the log notifier and context metadata
- **Phase:** P3 — Telegram notifications
- **Requirements:** FR-23 (AC1)
- **Depends on:** T-63
- **Files:** `internal/notify/log.go`, `internal/notify/log_test.go`
- **Description:** `WithMeta(ctx, kind, siteID)` / `metaFrom(ctx)` carry notification metadata (S-2). `LogNotifier.Send`
  writes one INFO line `msg="notification"` with `kind`, `site_id`, `text`, and returns nil.
- **Definition of done:**
  - [ ] Test captures the JSON log line and asserts all fields; `Send` returns nil.
- **Verification:** `go test -race ./internal/notify/... -run Log`
- **Commit message:** `feat(notify): add log notifier for disabled Telegram mode`

### T-66: Implement the notification dispatcher
- **Phase:** P3 — Telegram notifications
- **Requirements:** FR-20 (AC2), FR-21 (AC1–AC5), NFR-5, NFR-11
- **Depends on:** T-63, T-65
- **Files:** `internal/notify/dispatcher.go`, `internal/notify/dispatcher_test.go`
- **Description:** Declare `Outbox` and `Outcome` (SPEC §5.2). `Dispatcher.Run(ctx)` loops: `WithNextPending` with a
  closure that (a) returns "not due" (`Attempted=false`, unchanged) when `next_attempt_at > now` — the loop then
  waits `NOTIFY_POLL_INTERVAL`; (b) expires by age (`failed`, `last_error="expired"`); (c) calls `Send` with
  `TELEGRAM_TIMEOUT` and `WithMeta`, mapping nil → `sent`, `RetryAfterError` → pending at `now + after`,
  `PermanentError` → failed, other → pending at `now + Backoff(attempts+1)` or failed when `attempts+1 ≥ MAX_ATTEMPTS`.
  No row → wait poll interval; store error → log ERROR, wait, continue. Logs per NFR-11 (INFO sent, WARN retry, ERROR
  failed). Stops after the current send when `ctx` is done.
- **Definition of done:**
  - [ ] `synctest` + fake outbox + fake notifier: FR-21 AC5 order 1,2,3 when the 1st fails twice; AC3 permanent failure continues with next; AC4 attempts and age expiry; AC2 429 delay.
  - [ ] NFR-5 simulation: notifier fails for 10 fake minutes, then succeeds → every message delivered ≤ 6 fake minutes after recovery.
- **Verification:** `go test -race -cover ./internal/notify/...`
- **Commit message:** `feat(notify): deliver outbox notifications in strict FIFO order`

### T-67: Implement the Postgres outbox
- **Phase:** P3 — Telegram notifications
- **Requirements:** FR-21 (AC6 store part), FR-8 (AC2 notifications), NFR-4
- **Depends on:** T-66, T-61
- **Files:** `internal/storage/postgres/outbox.go`, `internal/storage/postgres/outbox_integration_test.go`
- **Description:** `WithNextPending`: begin; `SELECT … FROM notifications WHERE state='pending' ORDER BY id LIMIT 1 FOR
  UPDATE SKIP LOCKED`; none → commit, `ok=false`; call `fn`; `UPDATE` state, `attempts = attempts + 1` iff
  `Attempted`, `next_attempt_at`, `last_error` (≤ 512 bytes), `sent_at` when sent; commit. `fn` error → rollback.
- **Definition of done:**
  - [ ] Integration: oldest pending row is passed; outcome persisted; a concurrently locked row is skipped by a second caller.
  - [ ] FR-8 AC2 completed: deleting a site removes its notifications, including pending ones.
- **Verification:** `go test -race -tags integration -run 'Outbox|Delete' ./internal/storage/postgres/...`
- **Commit message:** `feat(storage): implement transactional outbox for notifications`

### T-68: Add notification configuration keys
- **Phase:** P3 — Telegram notifications
- **Requirements:** FR-23 (AC2), FR-31 (AC3), NFR-9 (Telegram token)
- **Depends on:** T-62
- **Files:** `internal/config/config.go` (modify), `internal/config/validate.go` (modify: cross-key rules), `internal/config/validate_test.go` (modify), `.env.example`, `config.example.yaml`
- **Description:** Add `TELEGRAM_BOT_TOKEN` (secret), `TELEGRAM_CHAT_ID` (integer or `@channelname`),
  `TELEGRAM_API_URL` (absolute http(s) URL), `TELEGRAM_TIMEOUT` (1s–60s), `NOTIFY_POLL_INTERVAL` (100ms–1m),
  `NOTIFY_BACKOFF_BASE` (100ms–1m), `NOTIFY_BACKOFF_MAX` (≥ base), `NOTIFY_MAX_ATTEMPTS` (1–100), `NOTIFY_MAX_AGE`
  (1m–168h). Exactly one of token/chat set → validation error (exit 2). The bot token is flagged `secret`, so `Summary()` masks it.
- **Definition of done:**
  - [ ] Validation tests for every new rule; summary test asserts the token is absent; examples test passes.
- **Verification:** `go test -race ./internal/config/...`
- **Commit message:** `feat(config): add Telegram and notification delivery settings`

### T-69: Wire notifications into the application
- **Phase:** P3 — Telegram notifications
- **Requirements:** FR-20, FR-23, FR-33 (shutdown step 6), NFR-5
- **Depends on:** T-64, T-67, T-68
- **Files:** `internal/app/app.go` (modify), `internal/app/shutdown.go` (modify), `internal/app/app_integration_test.go` (modify)
- **Description:** Select the notifier: Telegram when token and chat are set, otherwise `LogNotifier`. Start the
  dispatcher in its own goroutine; during shutdown stop it after its current send (SPEC §12.2 step 6), before closing
  the pool.
- **Definition of done:**
  - [ ] Integration test: with Telegram unset, a pending row inserted directly is marked `sent` and the `notification` log line appears.
  - [ ] Shutdown order test updated (dispatcher stops after HTTP server shutdown).
- **Verification:** `go test -race -tags integration ./internal/app/...`
- **Commit message:** `feat(app): run the notification dispatcher with Telegram or log notifier`

### T-70: Add Stage 3 e2e scenarios
- **Phase:** P3 — Telegram notifications
- **Requirements:** FR-18, FR-19, FR-20, FR-21, NFR-18, E2E-2 (Stage 3 part), E2E-3, E2E-5
- **Depends on:** T-69
- **Files:** `test/e2e/harness_test.go` (modify: fake Telegram), `test/e2e/stage3_test.go`
- **Description:** Harness gains a fake Telegram server (records messages, switchable 200/500) and sets
  `TELEGRAM_API_URL`, token, chat. E2E-2 Stage 3: `down` message ≤ 6 s after switching the target to 500 (NFR-18), then
  `up`. E2E-3: Telegram returns 500 for 5 s during an outage → message delivered afterwards, `attempts > 1`, order
  preserved (small `NOTIFY_BACKOFF_BASE` in config). E2E-5: `FLAP_THRESHOLD=4`, `FLAP_WINDOW=20s` (S-1) → messages
  `down`, `up`, `down`, `flapping_start`, then `flapping_end` after 20 s of stability.
- **Definition of done:**
  - [ ] All three pass with `-count=3` locally and in CI.
- **Verification:** `go test -race -tags e2e -count=3 -run 'E2E2|E2E3|E2E5' ./test/e2e/...`
- **Commit message:** `test(e2e): cover notification delivery, Telegram outage and flapping`

### T-71: Add the crash-durability e2e test
- **Phase:** P3 — Telegram notifications
- **Requirements:** NFR-4, FR-21 (AC6), E2E-4
- **Depends on:** T-70
- **Files:** `test/e2e/crash_test.go`, `test/e2e/subprocess_test.go`
- **Description:** `TestMain` builds the binary once (`go build -o $TMP/upwatch ./cmd/upwatch`). The test runs it as a
  subprocess with env config (validated, so values are within §11 ranges), fake Telegram returning 500, causes a
  `down` transition, sends SIGKILL, snapshots site state + open incident, makes Telegram healthy, starts a second
  process on the same DB, and waits for delivery.
- **Definition of done:**
  - [ ] Pending notification delivered by the second process; site status, counters and open incident identical to the snapshot.
- **Verification:** `go test -race -tags e2e -run E2E4 ./test/e2e/... -v`
- **Commit message:** `test(e2e): verify pending notifications survive a crash`

### T-72: Document Telegram setup and delivery guarantees
- **Phase:** P3 — Telegram notifications
- **Requirements:** NFR-5 (documented duplicates), SPEC §14.3 item 5
- **Depends on:** T-71
- **Files:** `README.md` (modify)
- **Description:** Add "Telegram setup" (@BotFather, finding the chat ID, the two variables, log mode when unset),
  the at-least-once guarantee and the duplicate window (NFR-5), message examples, and the Stage 3 demo.
- **Definition of done:**
  - [ ] Demo from §15 Stage 3 performed once with a real bot or with log mode, as described.
- **Verification:** manual, see Checkpoint P3
- **Commit message:** `docs: document Telegram setup and delivery guarantees`

---

### Phase P4 — Observability and hardening (Stage 4)

### T-73: Add the metrics registry and definitions
- **Phase:** P4 — Observability and hardening
- **Requirements:** NFR-12, FR-28 (definitions), NFR-15
- **Depends on:** T-27
- **Files:** `internal/metrics/metrics.go`, `internal/metrics/metrics_test.go`
- **Description:** `New(info BuildInfo) *Metrics` creates a custom `prometheus.Registry` with
  `collectors.NewGoCollector()`, `collectors.NewProcessCollector(...)` and every metric of SPEC §10 except the
  DB-backed gauges (T-74), with exact names, types, labels and buckets; `upwatch_build_info` set to 1.
  Pre-initialise label combinations that tests expect (e.g. `checks_total` for every `error_kind`) only where the spec
  implies them. `Handler()` returns `promhttp.HandlerFor(reg, …)`.
- **Definition of done:**
  - [ ] Test gathers the registry and asserts each name and type (`mf.GetType().String()`, S-6) and label names.
  - [ ] No new direct dependency except `client_golang`.
- **Verification:** `go test -race ./internal/metrics/...`
- **Commit message:** `feat(metrics): define Prometheus metrics in a custom registry`

### T-74: Add DB-backed metrics collector
- **Phase:** P4 — Observability and hardening
- **Requirements:** NFR-12 (`site_up`, `sites`, `notifications_pending`, `db_pool_conns`), FR-28
- **Depends on:** T-73, T-67
- **Files:** `internal/metrics/collector.go`, `internal/metrics/collector_test.go`, `internal/storage/postgres/stats.go`, `internal/storage/postgres/stats_integration_test.go`
- **Description:** `metrics` declares `StatsSource{SiteUp(ctx) ([]SiteUpRow, error); SiteCounts(ctx) ([]SiteCountRow,
  error); PendingNotifications(ctx) (int64, error); PoolStat() PoolStat}`. A `prometheus.Collector` queries it at
  scrape time with a 2 s timeout; on error it emits nothing for that scrape and logs WARN. `site_up` only for enabled
  sites with status ≠ unknown. `postgres` implements the queries and `PoolStat` from `pgxpool.Stat()`.
- **Definition of done:**
  - [ ] Unit test with fake source: values and labels; error → no samples + WARN.
  - [ ] Integration test: deleted site disappears from `site_up` on the next gather.
- **Verification:** `go test -race ./internal/metrics/...`; `go test -race -tags integration -run Stats ./internal/storage/postgres/...`
- **Commit message:** `feat(metrics): collect site and pool gauges from the database at scrape time`

### T-75: Instrument the scheduler and worker pool
- **Phase:** P4 — Observability and hardening
- **Requirements:** NFR-12, NFR-1 (lag metric)
- **Depends on:** T-73
- **Files:** `internal/scheduler/scheduler.go` (modify), `internal/scheduler/pool.go` (modify), `internal/scheduler/metrics_test.go`
- **Description:** Scheduler: `scheduler_lag_seconds` (claim time − `DueAt`) per job, `scheduler_claimed_total`,
  `scheduler_skipped_ticks_total`. Pool: `workers_busy`, `workers_total` (= `WORKER_COUNT`), and
  `result_store_errors_total` for recovered panics. Components take a small metrics struct; a nil-safe no-op default
  keeps existing tests unchanged.
- **Definition of done:**
  - [ ] `testutil.ToFloat64` assertions for each metric in synctest scenarios.
- **Verification:** `go test -race ./internal/scheduler/...`
- **Commit message:** `feat(scheduler): export scheduler and worker pool metrics`

### T-76: Instrument the monitor and the dispatcher
- **Phase:** P4 — Observability and hardening
- **Requirements:** NFR-12, FR-28 (AC1 counter)
- **Depends on:** T-73, T-66
- **Files:** `internal/monitor/processor.go` (modify), `internal/monitor/processor_test.go` (modify), `internal/notify/dispatcher.go` (modify), `internal/notify/dispatcher_test.go` (modify)
- **Description:** After a successful commit the processor increments `checks_total{result, error_kind}` (`none` for
  success), observes `check_duration_seconds{result}` (`now − CheckedAt`, i.e. incl. retries), adds `Attempts` to
  `check_attempts_total`, increments `state_transitions_total{to}` and `notifications_created_total{kind}`. Store errors
  increment `result_store_errors_total`. The dispatcher increments `notifications_send_total{kind, outcome}`.
- **Definition of done:**
  - [ ] Unit tests assert each counter; nothing is counted for discarded or failed transactions (except the error counter).
- **Verification:** `go test -race -cover ./internal/monitor/... ./internal/notify/...`
- **Commit message:** `feat(monitor): export check, transition and notification metrics`

### T-77: Add HTTP metrics middleware and the /metrics endpoint
- **Phase:** P4 — Observability and hardening
- **Requirements:** FR-28 (AC1), FR-27 (AC3 for `/metrics`), NFR-12
- **Depends on:** T-74, T-75, T-76, T-54
- **Files:** `internal/httpapi/middleware.go` (modify), `internal/httpapi/metrics_test.go`, `internal/app/app.go` (modify), `internal/app/app_integration_test.go` (modify)
- **Description:** Middleware records `http_requests_total{method, route, code}` and
  `http_request_duration_seconds{method, route}` with `route = r.Pattern` or `unmatched`. `GET /metrics` serves the
  registry. `app` creates `metrics.New`, registers the DB collector, and passes metrics to all components.
- **Definition of done:**
  - [ ] FR-28 AC1: integration test scrapes `/metrics` after one successful check and finds `upwatch_checks_total{error_kind="none",result="success"} 1`.
  - [ ] Every metric name of §10 present in the scrape (NFR-12, end-to-end).
- **Verification:** `go test -race ./internal/httpapi/...`; `go test -race -tags integration ./internal/app/...`; `curl -s localhost:8080/metrics | grep ^upwatch_`
- **Commit message:** `feat(httpapi): serve Prometheus metrics and instrument HTTP requests`

### T-78: Add the bearer-token authentication middleware
- **Phase:** P4 — Observability and hardening
- **Requirements:** FR-29 (AC1), FR-27 (AC3), NFR-9 (API token)
- **Depends on:** T-77
- **Files:** `internal/httpapi/auth.go`, `internal/httpapi/auth_test.go`, `internal/httpapi/router.go` (modify)
- **Description:** Middleware on `/api/v1/*` only, token from `Deps.APIToken` (empty = no auth): compares
  `Authorization: Bearer <token>` with `subtle.ConstantTimeCompare`; mismatch → `401 unauthorized` with
  `WWW-Authenticate: Bearer`. `/healthz`, `/readyz`, `/metrics` stay open.
- **Definition of done:**
  - [ ] Tests: missing/wrong/right token; health and metrics open; token never appears in problem bodies or logs.
- **Verification:** `go test -race -cover ./internal/httpapi/...`
- **Commit message:** `feat(httpapi): add bearer token authentication middleware`

### T-79: Add the API_TOKEN setting
- **Phase:** P4 — Observability and hardening
- **Requirements:** FR-29 (AC2, AC3), NFR-9 (API token), FR-31
- **Depends on:** T-78, T-31
- **Files:** `internal/config/config.go` (modify), `internal/config/validate_test.go` (modify), `.env.example`, `config.example.yaml`, `internal/app/app.go` (modify)
- **Description:** Add `API_TOKEN` (empty or ≥ 32 chars, flagged `secret` so `Summary()` masks it). `app` passes it to
  `httpapi.Deps` and logs WARN `API authentication disabled` at startup when empty.
- **Definition of done:**
  - [ ] 31-char token → config error (exit 2); WARN logged when empty; token absent from the startup summary; examples test passes.
- **Verification:** `go test -race ./internal/config/... ./internal/app/...`
- **Commit message:** `feat(config): add API_TOKEN setting`

### T-80: Implement the retention job loop
- **Phase:** P4 — Observability and hardening
- **Requirements:** FR-30 (AC2, loop), NFR-12 (`retention_deleted_total`)
- **Depends on:** T-73
- **Files:** `internal/retention/retention.go`, `internal/retention/retention_test.go`
- **Description:** Declare `retention.Store` (SPEC §5.2). `Job.Run(ctx)` every interval deletes checks and then
  non-pending notifications older than `now − retention`, calling the store repeatedly until a batch returns fewer than
  `batch` rows; checks `ctx` between batches; errors are logged and retried next interval; increments
  `retention_deleted_total{table}`. Retention 0 → `Run` returns immediately. Settings come in as a plain struct (keys
  in T-81).
- **Definition of done:**
  - [ ] `synctest` + fake store: batching loop, stop between batches, error path, disabled mode.
- **Verification:** `go test -race -cover ./internal/retention/...`
- **Commit message:** `feat(retention): add periodic batched retention job`

### T-81: Add retention settings
- **Phase:** P4 — Observability and hardening
- **Requirements:** FR-30, FR-31
- **Depends on:** T-31
- **Files:** `internal/config/config.go` (modify), `internal/config/validate_test.go` (modify), `.env.example`, `config.example.yaml`
- **Description:** Add `RETENTION` (0 or ≥ 1h, default 720h), `RETENTION_INTERVAL` (1m–24h, default 1h),
  `RETENTION_BATCH` (100–100000, default 10000).
- **Definition of done:**
  - [ ] Validation tests for the three keys including `RETENTION=0` and `RETENTION=30m` (invalid); examples test passes.
- **Verification:** `go test -race ./internal/config/...`
- **Commit message:** `feat(config): add retention settings`

### T-82: Implement retention deletes in Postgres and wire the job
- **Phase:** P4 — Observability and hardening
- **Requirements:** FR-30 (AC1), FR-33 (shutdown step 5)
- **Depends on:** T-80, T-81, T-67
- **Files:** `internal/storage/postgres/retention.go`, `internal/storage/postgres/retention_integration_test.go`, `internal/app/app.go` (modify), `internal/app/shutdown.go` (modify)
- **Description:** `DeleteChecksBefore` / `DeleteNotificationsBefore` delete with `WHERE id IN (SELECT id … LIMIT
  $batch)` in one transaction per call; notifications only in state `sent`/`failed`. `app` starts the job and stops it
  in shutdown step 5.
- **Definition of done:**
  - [ ] FR-30 AC1 with `RETENTION=1h`: older rows deleted, newer kept, pending notifications kept, incidents untouched.
- **Verification:** `go test -race -tags integration -run Retention ./internal/storage/postgres/...`; `go test -race -tags integration ./internal/app/...`
- **Commit message:** `feat(storage): delete expired checks and notifications in batches`

### T-83: Harden the runtime against database outages
- **Phase:** P4 — Observability and hardening
- **Requirements:** NFR-6
- **Depends on:** T-82, T-69
- **Files:** `internal/app/outage_integration_test.go`, `internal/app/tcpproxy_test.go`, plus at most 2 files of fixes in loops if the test exposes them
- **Description:** Integration test (S-5): the app connects through an in-test TCP proxy to the testcontainers Postgres;
  the container is stopped, then started again; the proxy dials the container's current mapped port for each new
  connection. Assert during the outage: process keeps running, `/readyz` = 503, at most one ERROR line per scheduler
  tick, no checks stored; after restart: checks resume within 10 s, `/readyz` = 200. Fix any loop that exits or
  spams logs.
- **Definition of done:**
  - [ ] Test passes 3 times in a row; any code fixes are covered by it.
- **Verification:** `go test -race -tags integration -count=3 -run Outage ./internal/app/... -v`
- **Commit message:** `test(app): verify recovery from a database outage`

### T-84: Add Prometheus to the compose stack
- **Phase:** P4 — Observability and hardening
- **Requirements:** NFR-16
- **Depends on:** T-77
- **Files:** `docker-compose.yml` (modify), `deploy/prometheus/prometheus.yml`
- **Description:** Add service `prometheus` with an exact version tag, config mounted from
  `deploy/prometheus/prometheus.yml` (job `upwatch`, target `upwatch:8080`, `scrape_interval: 15s`), port `9090:9090`.
- **Definition of done:**
  - [ ] After `docker compose up -d`, `curl -s localhost:9090/api/v1/targets` shows job `upwatch` with `"health":"up"` within 60 s.
- **Verification:** `make up && sleep 30 && curl -s localhost:9090/api/v1/targets | grep -o '"health":"up"'`
- **Commit message:** `build: add Prometheus to docker compose`

### T-85: Add CI vulnerability and Docker image jobs
- **Phase:** P4 — Observability and hardening
- **Requirements:** NFR-10
- **Depends on:** T-30
- **Files:** `.github/workflows/ci.yml` (modify), `Makefile` (modify: `vuln`)
- **Description:** Job `vuln`: `go run golang.org/x/vuln/cmd/govulncheck@<pinned> ./...` (S-7). Job `docker`: build the
  image, assert uncompressed size ≤ 40 MB (`docker image inspect --format '{{.Size}}'`), assert `.Config.User` is
  `65532:65532`, run `version`. `make vuln` mirrors the CI command.
- **Definition of done:**
  - [ ] Both jobs green; total CI wall time ≤ 10 min (note it in the PR).
- **Verification:** `make vuln`; `make docker-build && docker image inspect upwatch:dev --format '{{.Size}} {{.Config.User}}'`
- **Commit message:** `ci: add govulncheck and Docker image size jobs`

### T-86: Add Stage 4 e2e checks and update the README
- **Phase:** P4 — Observability and hardening
- **Requirements:** E2E-2 (Stage 4 part), FR-28, FR-29, NFR-16
- **Depends on:** T-79, T-83, T-84, T-85
- **Files:** `test/e2e/stage4_test.go`, `README.md` (modify)
- **Description:** E2E-2 Stage 4 part: after the outage scenario `/metrics` contains
  `upwatch_state_transitions_total{to="down"} 1`. Add an auth e2e check (token set → 401 without header, 200 with).
  README: metrics, Prometheus, auth, retention, Stage 4 demo.
- **Definition of done:**
  - [ ] `make test-e2e` green; README demo verified.
- **Verification:** `make test-e2e`
- **Commit message:** `test(e2e): check metrics and auth end to end; update README for Stage 4`

---

### Phase P5 — Performance proof and portfolio polish (Stage 5)

### T-87: Build the load-test harness for check throughput
- **Phase:** P5 — Performance proof and polish
- **Requirements:** NFR-1, NFR-2
- **Depends on:** T-86
- **Files:** `test/load/load_test.go`, `test/load/report_test.go`, `Makefile` (modify: `loadtest`), `.github/workflows/ci.yml` (modify: `loadtest` job on `workflow_dispatch` only)
- **Description:** Build tag `load`. Starts Postgres (testcontainers) and a stub target (200 after 200 ms); builds and
  runs the app as a **subprocess** (so its RSS/CPU are measured alone) with `WORKER_COUNT=50`,
  `SSRF_ALLOW_PRIVATE=true`; creates 1000 sites at interval 60 s via the API; runs for `LOAD_DURATION` (default 10m,
  shorter values allowed for dry runs). Report: scheduler lag p99 from `upwatch_scheduler_lag_seconds` buckets, checks
  per site (min/max), non-success check count, peak RSS (`/proc/<pid>/status` VmHWM; skipped with a warning on
  non-Linux), average CPU (`process_cpu_seconds_total` delta), max `upwatch_db_pool_conns{state="total"}`. The test fails
  when any NFR-1/NFR-2 threshold is violated.
- **Definition of done:**
  - [ ] `LOAD_DURATION=2m make loadtest` runs end to end and prints the report (thresholds scaled: checks per site 1–3).
  - [ ] Report helpers (percentile from buckets, parsing `/proc` status) are unit-tested in `report_test.go`.
- **Verification:** `LOAD_DURATION=2m make loadtest`
- **Commit message:** `test(load): add load test for 1000 sites at 60 s interval`

### T-88: Add the API latency load test
- **Phase:** P5 — Performance proof and polish
- **Requirements:** NFR-3
- **Depends on:** T-87
- **Files:** `test/load/api_latency_test.go`
- **Description:** Seeds 1000 sites and 43 200 checks for one site (30 days at 60 s) with `pgx.CopyFrom`, then runs 10
  concurrent clients for 60 s alternating `GET /api/v1/sites?limit=50` and `GET /api/v1/sites/{id}/uptime?period=30d`,
  recording per-endpoint latencies; asserts p95 ≤ 50 ms and ≤ 150 ms respectively and prints them in the report.
- **Definition of done:**
  - [ ] Test runs under `make loadtest`; latency percentiles appear in the report.
- **Verification:** `go test -tags load -run APILatency -v ./test/load/...`
- **Commit message:** `test(load): measure API latency with 30 days of check history`

### T-89: Run the load test, tune, and commit the report
- **Phase:** P5 — Performance proof and polish
- **Requirements:** NFR-1, NFR-2, NFR-3
- **Depends on:** T-88
- **Files:** `docs/loadtest.md`, plus at most 2 files of targeted fixes if a threshold fails (e.g. a query or an index hint — schema changes need a new migration and human approval)
- **Description:** Run the full 10-minute `make loadtest` on a 2-vCPU / 4 GiB Linux machine (or CI runner via
  `workflow_dispatch`). Commit the report: environment, configuration, every NFR-1–NFR-3 measurement against its
  threshold, and any tuning made. If a threshold fails, fix the cause in this task only if the fix is small; otherwise
  stop and raise it with the human.
- **Definition of done:**
  - [ ] All NFR-1, NFR-2, NFR-3 thresholds met and recorded in `docs/loadtest.md`.
- **Verification:** `make loadtest`
- **Commit message:** `docs: add load test report`

### T-90: Write OpenAPI for site endpoints and lint it in CI
- **Phase:** P5 — Performance proof and polish
- **Requirements:** SPEC §15 Stage 5 deliverable (OpenAPI), §7
- **Depends on:** T-86
- **Files:** `api/openapi.yaml`, `.github/workflows/ci.yml` (modify: `openapi` job)
- **Description:** OpenAPI 3.1 document with shared components (Site, Check, Problem, FieldError, page envelope,
  `limit`/`cursor` parameters, bearer security scheme) and the five `/api/v1/sites[/{id}]` operations with every
  response code of §7.2 that applies. CI job runs `npx @redocly/cli@<pinned> lint api/openapi.yaml`.
- **Definition of done:**
  - [ ] Lint passes with 0 errors; examples match §7.4.1–7.4.5.
- **Verification:** `npx @redocly/cli@<pinned> lint api/openapi.yaml`
- **Commit message:** `docs(api): add OpenAPI description of site endpoints`

### T-91: Complete OpenAPI with history, uptime and operational endpoints
- **Phase:** P5 — Performance proof and polish
- **Requirements:** SPEC §15 Stage 5 deliverable, §7.4.6–7.4.9
- **Depends on:** T-90
- **Files:** `api/openapi.yaml` (modify)
- **Description:** Add `/checks`, `/uptime`, `/incidents`, `/healthz`, `/readyz`, `/metrics` (the last three without
  security), with schemas `UptimeStats`, `Incident`, and examples from the spec.
- **Definition of done:**
  - [ ] All 11 endpoints of §7.4 documented; lint passes.
- **Verification:** `npx @redocly/cli@<pinned> lint api/openapi.yaml`
- **Commit message:** `docs(api): document history, uptime and operational endpoints`

### T-92: Write the architecture decision records
- **Phase:** P5 — Performance proof and polish
- **Requirements:** SPEC §14.3 item 9, §15 Stage 5 (≥ 5 ADRs)
- **Depends on:** T-89
- **Files:** `docs/adr/0001-db-driven-scheduler.md`, `docs/adr/0002-transactional-outbox.md`, `docs/adr/0003-hysteresis-and-flap-detection.md`, `docs/adr/0004-ssrf-guard-at-dial-time.md`, `docs/adr/0005-minimal-dependencies.md`
- **Description:** MADR format (context, decision drivers, options considered, decision, consequences). Each ADR links
  the relevant SPEC sections and, where available, the load-test numbers.
- **Definition of done:**
  - [ ] Five ADRs exist with status "accepted" and all MADR sections filled.
- **Verification:** `ls docs/adr/*.md | wc -l` → `5`
- **Commit message:** `docs(adr): record key architecture decisions`

### T-93: Add the release workflow
- **Phase:** P5 — Performance proof and polish
- **Requirements:** SPEC §14.1 `release.yml`, §15 Stage 5
- **Depends on:** T-85
- **Files:** `.github/workflows/release.yml`
- **Description:** On tag `v*`: build the Docker image with version/commit/date build args and push
  `ghcr.io/sergeosn/upwatch:<tag>` using `GITHUB_TOKEN` with `packages: write`. All actions pinned to exact versions.
- **Definition of done:**
  - [ ] Workflow validates (`actionlint` locally if available, or a dry run on a test tag in a fork); the human approves before the first real tag push.
- **Verification:** push tag `v0.0.0-rc1` on a branch after human approval; image appears in GHCR and `docker run ghcr.io/sergeosn/upwatch:v0.0.0-rc1 version` prints that version
- **Commit message:** `ci: publish container image to GHCR on version tags`

### T-94: Finalize the README
- **Phase:** P5 — Performance proof and polish
- **Requirements:** SPEC §14.3 (all 11 items)
- **Depends on:** T-91, T-92, T-93
- **Files:** `README.md` (modify)
- **Description:** Rewrite to the exact section order of §14.3: badges (CI, Go version, license, Go Report Card),
  ≤ 10 features, component diagram + 5-line flow explanation, verified quick start, Telegram setup, API table with
  links to `api/openapi.yaml` and SPEC §7, top-10 configuration table, development, design decisions linking ADRs,
  known limitations and roadmap, license.
- **Definition of done:**
  - [ ] Section order matches §14.3; every command re-run on a clean clone.
- **Verification:** follow the README on a fresh clone; `grep -n '^## ' README.md` shows the required order
- **Commit message:** `docs: finalize README`

---

## 4. Traceability matrix

Every requirement maps to at least one task. "+ all" means the requirement is also enforced by the standard
definition of done (§1.2) in every task.

### 4.1 Functional requirements

| Req | Title | Tasks |
|-----|-------|-------|
| FR-1 | Create a site | T-07, T-13, T-22, T-23, T-28, T-41 |
| FR-2 | URL validation and normalization | T-07, T-22 |
| FR-3 | SSRF check at registration | T-34, T-38 |
| FR-4 | List sites | T-13, T-21, T-23 |
| FR-5 | Get a site | T-13, T-19, T-23, T-28 |
| FR-6 | Update a site | T-41, T-45, T-47 |
| FR-7 | Pause and resume | T-16, T-19, T-45, T-47, T-56 |
| FR-8 | Delete a site | T-46, T-48, T-67 |
| FR-9 | Site limit | T-13, T-46, T-48, T-49 |
| FR-10 | Scheduling | T-14, T-15, T-16, T-28, T-29 |
| FR-11 | HTTP check execution | T-09, T-28 |
| FR-12 | Retries inside a check | T-39, T-40, T-41 |
| FR-13 | Error classification | T-08, T-09, T-35 |
| FR-14 | Dial-time SSRF guard | T-35, T-37 |
| FR-15 | Check result persistence | T-02, T-18, T-19, T-44, T-61 |
| FR-16 | Status state machine | T-02, T-17, T-18, T-28 |
| FR-17 | Incidents | T-42, T-43, T-44, T-56 |
| FR-18 | Flapping detection | T-60, T-61, T-62, T-70 |
| FR-19 | Outbox enqueue | T-57, T-58, T-60, T-61, T-70 |
| FR-20 | Telegram delivery | T-64, T-66, T-69, T-70 |
| FR-21 | Delivery retries and failure | T-63, T-64, T-66, T-67, T-70, T-71 |
| FR-22 | Message format | T-58, T-59 |
| FR-23 | Notifier disabled mode | T-65, T-68, T-69 |
| FR-24 | Check history | T-50, T-52 |
| FR-25 | Uptime report | T-51, T-53, T-56 |
| FR-26 | Incident history | T-50, T-52 |
| FR-27 | Health and readiness | T-11, T-24, T-26, T-77, T-78 |
| FR-28 | Metrics endpoint | T-73, T-74, T-76, T-77, T-86 |
| FR-29 | API authentication | T-78, T-79, T-86 |
| FR-30 | Data retention | T-80, T-81, T-82 |
| FR-31 | Configuration loading | T-04, T-05, T-27, T-31, T-36, T-40, T-49, T-62, T-68, T-79, T-81 (+ every task adding a key) |
| FR-32 | Database migrations | T-10, T-11, T-12, T-25, T-27, T-42, T-57 |
| FR-33 | Graceful shutdown | T-09, T-14, T-15, T-26, T-27, T-29, T-69, T-82 |
| FR-34 | Request logging and request IDs | T-54 |
| FR-35 | CLI | T-27, T-30 |

### 4.2 Non-functional requirements

| Req | Title | Tasks |
|-----|-------|-------|
| NFR-1 | Capacity | T-75, T-87, T-89 |
| NFR-2 | Resource usage | T-87, T-89 |
| NFR-3 | API latency | T-88, T-89 |
| NFR-4 | Durability across restarts | T-67, T-71 |
| NFR-5 | Notification delivery guarantee | T-63, T-66, T-69, T-72 |
| NFR-6 | DB outage tolerance | T-15, T-83 |
| NFR-7 | SSRF protection | T-33, T-34, T-35, T-36, T-37, T-38 |
| NFR-8 | Input hardening | T-20, T-25, T-55 |
| NFR-9 | Secret handling | T-05, T-25, T-64, T-68, T-78, T-79 (+ all) |
| NFR-10 | Supply chain and container | T-30, T-85 |
| NFR-11 | Logging | T-06, T-14, T-18, T-25, T-54, T-66 |
| NFR-12 | Metrics | T-73, T-74, T-75, T-76, T-77, T-80 |
| NFR-13 | Static analysis | T-01, T-02, T-12 (+ all) |
| NFR-14 | Test coverage | T-03, T-12, T-26 (+ all) |
| NFR-15 | Dependencies | T-01, T-04, T-11, T-12, T-73 (+ all) |
| NFR-16 | Reproducible local run | T-31, T-84, T-86 |
| NFR-17 | Bounded shutdown | T-26, T-29 |
| NFR-18 | Detection latency | T-70 |

### 4.3 e2e scenarios

| Scenario | Tasks |
|----------|-------|
| E2E-1 | T-28 |
| E2E-2 | T-28 (Stage 1), T-56 (Stage 2), T-70 (Stage 3), T-86 (Stage 4) |
| E2E-3 | T-70 |
| E2E-4 | T-71 |
| E2E-5 | T-70 |
| E2E-6 | T-29 |
| E2E-7 | T-38 |

---

## 5. Checkpoints (manual smoke tests after each phase)

Run from the repository root on a clean clone (`git clone https://github.com/sergeosn/upwatch && cd upwatch`).
Every checkpoint starts with the automated gates:

```bash
make lint test test-integration test-e2e cover-check
```

Expected: all pass, coverage gate prints totals ≥ thresholds.

### Checkpoint P1 — MVP

```bash
cp .env.example .env
docker compose up -d --build
curl -s localhost:8080/healthz          # {"status":"ok"}
curl -s localhost:8080/readyz           # {"status":"ready"} (within 60 s)
curl -s -X POST localhost:8080/api/v1/sites -H 'Content-Type: application/json' \
  -d '{"url":"https://example.com","interval_seconds":30}'
# 201, body has "id":1, "status":"unknown", "last_check":null, "url":"https://example.com/"
sleep 3; curl -s localhost:8080/api/v1/sites/1
# "status":"up", "last_check":{... "success":true, "status_code":200 ...}
curl -s 'localhost:8080/api/v1/sites?limit=1'   # {"items":[{...}],"next_cursor":null}
curl -s -X POST localhost:8080/api/v1/sites -H 'Content-Type: application/json' -d '{"url":"ftp://x"}'
# 422 application/problem+json, errors[0].code = "scheme_not_allowed"
curl -si -X DELETE localhost:8080/api/v1/sites/1 | head -1   # HTTP/1.1 405 (method_not_allowed problem)
docker compose run --rm upwatch version          # upwatch <ver> (commit <sha>, built <ts>, go1.25.x)
docker compose stop upwatch && docker compose logs upwatch | grep -E 'shutting down|stopped'
docker compose down
```

### Checkpoint P2 — Management, history, safety

```bash
docker compose up -d --build
curl -s -X POST localhost:8080/api/v1/sites -H 'Content-Type: application/json' -d '{"url":"https://example.com","interval_seconds":30}'
curl -s -X PATCH localhost:8080/api/v1/sites/1 -H 'Content-Type: application/json' -d '{"enabled":false}'
# 200, "enabled":false, "status":"unknown"
curl -s -X PATCH localhost:8080/api/v1/sites/1 -H 'Content-Type: application/json' -d '{"url":"https://x.org"}'
# 422, errors[0].code = "immutable"
curl -s -X PATCH localhost:8080/api/v1/sites/1 -H 'Content-Type: application/json' -d '{"enabled":true}'
sleep 35; curl -s 'localhost:8080/api/v1/sites/1/checks?limit=5'     # items newest first
curl -s 'localhost:8080/api/v1/sites/1/uptime?period=24h'             # total_checks ≥ 1, uptime_percent 100
curl -s 'localhost:8080/api/v1/sites/1/incidents'                     # {"items":[],"next_cursor":null}
curl -s -X POST localhost:8080/api/v1/sites -H 'Content-Type: application/json' -d '{"url":"http://127.0.0.1/"}'
# 422, errors[0].code = "address_blocked"
curl -si -X POST localhost:8080/api/v1/sites -H 'Content-Type: text/plain' -d '{}' | head -1   # 415
curl -si localhost:8080/api/v1/sites -H 'X-Request-ID: demo-123' | grep -i x-request-id        # demo-123
curl -si -X DELETE localhost:8080/api/v1/sites/1 | head -1    # 204
curl -si -X DELETE localhost:8080/api/v1/sites/1 | head -1    # 404
docker compose logs upwatch | grep '"msg":"http request"' | tail -1   # route, status, duration_ms, request_id
docker compose down
```

### Checkpoint P3 — Telegram notifications

Option A (real bot): put `UPWATCH_TELEGRAM_BOT_TOKEN` and `UPWATCH_TELEGRAM_CHAT_ID` into `.env`.
Option B (log mode): leave both empty; notifications appear as `"msg":"notification"` log lines.

```bash
# .env additionally: UPWATCH_SSRF_ALLOW_PRIVATE=true (demo only, target runs on the host)
docker compose up -d --build
python3 -m http.server 9000 &                     # target on the host
curl -s -X POST localhost:8080/api/v1/sites -H 'Content-Type: application/json' \
  -d '{"url":"http://host.docker.internal:9000/","interval_seconds":30}'
kill %1                                            # stop the target
# within ~2 min: DOWN message (Telegram) or log line with "kind":"down"
python3 -m http.server 9000 &                      # restore
# within ~1 min: UP message with "Downtime: …"
docker compose logs upwatch | grep '"msg":"notification"'   # (option B)
docker compose exec postgres psql -U upwatch -c "select id,kind,state,attempts from notifications"
# rows down/up with state = sent
kill %1; docker compose down
```

### Checkpoint P4 — Observability and hardening

```bash
# .env: UPWATCH_API_TOKEN=<32+ random chars>
docker compose up -d --build
curl -si localhost:8080/api/v1/sites | head -1                                  # 401, WWW-Authenticate: Bearer
curl -s localhost:8080/api/v1/sites -H "Authorization: Bearer $UPWATCH_API_TOKEN"   # 200
curl -s -X POST localhost:8080/api/v1/sites -H "Authorization: Bearer $UPWATCH_API_TOKEN" \
  -H 'Content-Type: application/json' -d '{"url":"https://example.com","interval_seconds":30}'
sleep 5; curl -s localhost:8080/metrics | grep -E '^upwatch_(checks_total|site_up|sites|build_info)'
curl -s localhost:9090/api/v1/targets | grep -o '"health":"up"'                 # Prometheus target UP
# open http://localhost:9090 and query: upwatch_site_up
curl -s localhost:8080/metrics | grep -c "$UPWATCH_API_TOKEN"                    # 0
docker compose stop postgres; sleep 3; curl -si localhost:8080/readyz | head -1  # 503, process still running
docker compose start postgres; sleep 10; curl -s localhost:8080/readyz          # {"status":"ready"}
make vuln                                                                        # No vulnerabilities found
docker compose down
```

### Checkpoint P5 — Performance proof and polish

```bash
make loadtest                     # report: lag p99 ≤ 2 s, 9–11 checks/site, 0 failures, RSS ≤ 150 MiB,
                                  # CPU ≤ 0.5 core, p95 list ≤ 50 ms, p95 uptime ≤ 150 ms; exit 0
npx @redocly/cli@<pinned> lint api/openapi.yaml   # no errors
ls docs/adr                       # ≥ 5 ADRs
cat docs/loadtest.md              # committed report
grep -n '^## ' README.md          # sections in §14.3 order
```

---

## 6. Risks and tricky areas

| # | Area | Risk | Mitigation |
|---|------|------|-----------|
| R-1 | Graceful shutdown | Deriving the checks' context from the signal context would cancel in-flight checks instantly and violate FR-33 AC3 / §12.2 step 3. Overrunning the single deadline breaks NFR-17. | Pool owns a separate `checkCtx`, cancelled only by `CancelInFlight()` at deadline − 1 s (T-14, T-26). One `deadline` value is computed once and every step uses the remaining time. E2E-6 and the shutdown-order unit test guard it. |
| R-2 | Cancellation vs timeout | Confusing "attempt deadline exceeded" (a failed check, `timeout`) with "parent cancelled" (discard) stores shutdown artifacts as failures. | Checker inspects `parentCtx.Err()` first; only attempt-ctx deadlines map to `timeout` (T-08, T-09); explicit tests for both. |
| R-3 | Concurrency of claims and limits | Double-claiming sites; races in the site limit (count-then-insert). | Normative `FOR UPDATE SKIP LOCKED` claim with a 2-claimer test (T-16); `pg_advisory_xact_lock` around count+insert with a concurrent-create test (T-46). Everything runs with `-race`. |
| R-4 | SSRF protection | Bypass via redirects, DNS rebinding, IPv4-mapped IPv6, NAT64, or environment proxies; Happy Eyeballs may try a second address after one is blocked. | Guard in `net.Dialer.Control` (sees the real IP for every connection incl. redirects), `Unmap()` before matching, NAT64 ranges in the table, `Proxy: nil`, `DisableKeepAlives`. Registration rejects a host if *any* address is blocked. Tests T-33–T-38. |
| R-5 | Timestamp precision | Go has nanoseconds, `timestamptz` microseconds: equality checks, cursors and `streak_started_at` comparisons drift. | `clock` truncates to µs (T-02); cursors encode µs (T-21); never use SQL `now()`. |
| R-6 | Flaky integration/e2e tests | Container startup time, timing assertions, shuffled order, port reuse. | One container per package; `TRUNCATE … RESTART IDENTITY` between tests; `waitFor` polling with deadlines, no fixed sleeps; ephemeral ports (`127.0.0.1:0`); assertions on DB timestamps (`status_changed_at` vs `checked_at`) instead of wall-clock counts where possible; `-count=3/5` runs required for timing-sensitive tasks. |
| R-7 | `synctest` limits | Real network I/O inside a `synctest` bubble does not block "durably" → hangs or flakiness. | `synctest` only for pure loops with fakes (pool, scheduler, dispatcher, retention, backoff); checker retry tests use real time with 10 ms delays. |
| R-8 | `ServeMux` JSON 404/405 | Go's mux writes plain-text 404/405; FR/§7.2 require problem JSON with `Allow`. | Catch-all `/` route for 404; detect mux-internal handler (empty pattern) and rewrite 405 bodies while keeping `Allow` (T-20); tests for both. |
| R-9 | Outbox semantics | Head-of-line FIFO with `SKIP LOCKED` could skip a not-yet-due head and send later messages first; row lock held during `Send`. | Dispatcher waits when the head is not due instead of skipping (T-66); single dispatcher (A-3); `Send` bounded by `TELEGRAM_TIMEOUT`; FIFO test FR-21 AC5. |
| R-10 | Secrets leakage | `*url.Error` from the Telegram client contains the token; DSN password in connect errors or config dumps. | Redaction in the Telegram client (T-64), `Summary()` masking (T-05, T-68, T-79), dedicated tests asserting absence in logs, `last_error`, problem bodies, `/metrics`. |
| R-11 | Coverage gate | `internal/app` (only exercised end to end) and new packages can drag totals below 80 %; merging profiles from different tags double-counts blocks. | Integration test for `app` (T-26, S-10); merge by block key (T-03); every task runs `make cover-check`. |
| R-12 | DB outage test | Restarted container gets a new host port (S-5). pgxpool keeps dead connections. | In-test TCP proxy (T-83); rely on pgxpool health checks; ensure loops log once per tick and never exit. |
| R-13 | Template byte-exactness | `text/template` whitespace and trailing newlines break golden tests; emoji encoding. | Templates stored as files without trailing newline, trim markers reviewed, golden comparison byte-for-byte (T-58). |
| R-14 | Lint noise | `gosec` G107 (request with variable URL) and G112 on the checker / server; `noctx`. | Server timeouts from Stage 1 (S-3); requests built with `NewRequestWithContext`; justified `//nolint:gosec // reason` only where the URL is user-supplied by design. |
| R-15 | Load-test realism | macOS Docker Desktop distorts RSS/CPU; 10-minute runs are too slow for PR CI. | Subprocess app on Linux for measurements; `LOAD_DURATION` for dry runs; full run only via `workflow_dispatch` (T-87, T-89). |
| R-16 | Dependency creep | `expfmt`, `client_model`, tool directives, assertion libs slip into `go.mod` (NFR-15). | S-6/S-7 decisions; the standard DoD runs the `go list -m` check on every task. |
| R-17 | Budget rule interplay | Changing `CHECK_RETRIES`, interval or timeout can make an existing site violate the budget; overlapping checks of one site. | Validation at config load and on create/patch against resulting values (T-22, T-40, T-41, T-47); claim moves `next_check_at` forward before the check starts. |

---

## 7. Proposed additions (not part of the plan)

These are suggestions only; no task implements them unless the human approves and SPEC.md is updated.

1. **Dependency allowlist check in CI** — a script that fails when `go list -m` shows a direct dependency outside the
   NFR-15 table, instead of relying on the manual DoD check.
2. **Relax the `FLAP_WINDOW` minimum (e.g. ≥ 10 s)** — would remove the S-1 special case and let E2E-5 run through
   `config.Load` as well.
3. **Include the e2e coverage profile in the NFR-14 merge** — more honest coverage for `internal/app` than a
   dedicated integration test.
4. **Fix the glossary reference** "Section 7.6.2" → "Section 7.4.7" in SPEC.md (S-11).
5. **Dependabot (or Renovate) for GitHub Actions, base images and Go modules** — keeps the pinned versions of
   NFR-10 current; it touches only CI config.
6. **"Check now" endpoint (SPEC Q-2)** — useful for demos; would be FR-36 in Stage 5 if accepted.
