# 5. Minimal direct dependencies, standard library first

- Status: accepted
- Date: 2026-12-07
- Requirements: NFR-2, NFR-10, NFR-13, NFR-15
- SPEC: [§4.5 Engineering quality (NFR-15)](../../SPEC.md#45-engineering-quality),
  [§4.3 Security (NFR-10)](../../SPEC.md#43-security), [§5.1 Components](../../SPEC.md#51-components),
  [§14.2 Toolchain and infrastructure files](../../SPEC.md#142-toolchain-and-infrastructure-files);
  PLAN.md §1.4 S-6, S-7, S-12

## Context and problem statement

upwatch is a small, self-hosted service meant to be read and maintained by one person, and to serve as an example of
idiomatic Go. Every direct dependency adds code to audit, CVEs to track (`govulncheck` runs in CI, NFR-10), API churn
to follow and binary size (the runtime image must stay ≤ 40 MB). Modern Go covers much of what used to need a library:
method and path patterns in `net/http.ServeMux` (Go 1.22), `log/slog`, `testing/synctest` (Go 1.25). Which libraries
should the module depend on directly?

## Decision drivers

- **Small attack and maintenance surface**: fewer modules to audit and update.
- **Readable, idiomatic code** that uses the standard library where it is good enough.
- **Do not reinvent what is hard to get right**: a PostgreSQL wire protocol driver, a migration runner, the
  Prometheus exposition format, YAML parsing, disposable databases in tests.
- **Small binary and image** (NFR-10) and low memory use (NFR-2).
- **An enforceable rule**, checkable by a command in every task, not a matter of taste.

## Considered options

1. **Popular framework stack** — an HTTP router/framework, an assertion library, an env/config library, a Telegram
   SDK, a UUID library, an ORM or query builder, a scheduler library.
2. **Standard library only** — including a hand-written PostgreSQL client and Prometheus text format.
3. **Allow-list of a few well-maintained libraries for the hard parts**, standard library for everything else.

## Decision outcome

Chosen option: **3, a fixed allow-list**. `go.mod` may contain only these direct dependencies (NFR-15):

| Module | Why it is worth it |
|--------|--------------------|
| `github.com/jackc/pgx/v5` | PostgreSQL driver and pool; `CopyFrom`, typed errors, context support |
| `github.com/pressly/goose/v3` | migrations from an embedded `migrations` FS, run by `upwatch migrate` |
| `github.com/prometheus/client_golang` | metrics registry and `/metrics` handler; the de-facto standard |
| `go.yaml.in/yaml/v3` | YAML config file (maintained successor of `gopkg.in/yaml.v3`) |
| `github.com/testcontainers/testcontainers-go` (+ `modules/postgres`) | real PostgreSQL in integration, e2e and load tests; tests only |

Everything else uses the standard library: routing with `http.ServeMux` patterns and `r.PathValue`, middleware as
plain `func(http.Handler) http.Handler`, JSON with `encoding/json` (`DisallowUnknownFields`), RFC 9457 problems by
hand, config from env with `os.LookupEnv` and explicit validation, Telegram via `net/http`, logging with `log/slog`,
tests with `testing`, table tests, `httptest` and `testing/synctest`.

Enforcement: PLAN §1.2 requires that
`go list -m -f '{{if not .Indirect}}{{.Path}}{{end}}' all` lists only the module and the libraries above after every
task. Adding a module requires updating the NFR-15 table first. Related choices that keep the rule intact:

- No `tool` directives in `go.mod`: golangci-lint runs through its GitHub Action, `govulncheck` through
  `go run …@<pinned>`, migrations through `upwatch migrate` (PLAN S-7).
- Metric tests use `client_golang/prometheus/testutil` and `Registry.Gather()` instead of importing
  `prometheus/common/expfmt` or `client_model` (PLAN S-6).
- Among non-test code, only `internal/storage/postgres` imports pgx; every other package depends on consumer-side
  interfaces (§5.1). Integration, e2e and load tests use pgx directly to seed and inspect the database.

### Consequences

- Good: the dependency list fits in one table. The `govulncheck` failure seen in CI so far came from the Go standard
  library, not from a third-party module, and was fixed by raising the `toolchain` patch version (PLAN S-12).
- Good: the static binary and distroless image stay small, and memory use is low: peak RSS **30.4 MiB** with 1000
  sites (limit 150 MiB) in the load test ([docs/loadtest.md](../loadtest.md)).
- Good: the code shows standard-library techniques (ServeMux patterns, slog, synctest) that readers can reuse.
- Good: the storage boundary means pgx could be replaced by touching one package.
- Bad: more hand-written code: request decoding and validation, problem responses, config loading, the Telegram
  client, backoff. Each is small and covered by tests, but it is code to maintain.
- Bad: test assertions are more verbose without an assertion library.
- Bad: the allow-list needs discipline; a convenient library cannot be added without a spec change.
- Neutral: indirect dependencies (mostly from testcontainers) are not limited by this rule; they do not end up in
  the production binary unless imported by non-test code.

## Pros and cons of the options

### 1. Popular framework stack

- Good: less code to write, familiar to many developers.
- Bad: a much larger dependency tree for features the standard library already offers; framework idioms hide the
  Go idioms the project wants to show; more CVE and upgrade work.

### 2. Standard library only

- Good: zero third-party risk.
- Bad: writing a PostgreSQL driver, a migration runner and the Prometheus format is a project of its own and a likely
  source of bugs; real-database tests would need hand-rolled Docker management.

### 3. Allow-list

- Good: libraries only where they remove real complexity; a mechanical check keeps it that way.
- Bad: some boilerplate is written by hand.

## More information

- Linters and formatters (dev tooling, not module dependencies): [SPEC §14.2](../../SPEC.md#142-toolchain-and-infrastructure-files).
