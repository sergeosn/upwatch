# 4. SSRF guard at dial time, plus a check at registration

- Status: accepted
- Date: 2026-12-07
- Requirements: FR-3, FR-11 AC1a, FR-13, FR-14, NFR-7, NFR-14
- SPEC: [§3.1 Site management (FR-3)](../../SPEC.md#31-site-management),
  [§3.2 Monitoring (FR-14)](../../SPEC.md#32-monitoring), [§4.3 Security (NFR-7)](../../SPEC.md#43-security),
  [§8.3 Check execution](../../SPEC.md#83-check-execution-summary-of-fr-11fr-14)

## Context and problem statement

upwatch makes HTTP requests to URLs supplied through its API. Without a guard, anyone who can call the API can make
the service request internal addresses — the cloud metadata endpoint `169.254.169.254`, `localhost` admin ports,
the PostgreSQL host on the private network — and read the result through the check status, status code and error
message (server-side request forgery). Validating the URL once when it is registered is not enough: the DNS answer
can change after registration (DNS rebinding), a public URL can redirect to an internal one, and a name can resolve
to several addresses. Where and how should internal addresses be blocked?

## Decision drivers

- **Block what is actually connected to**, not what the URL looked like at some earlier time.
- **Cover redirects and DNS rebinding** (FR-14 AC1–AC2).
- **Give fast feedback** to the API caller when the URL is obviously internal (FR-3).
- **Fail closed**: an address the guard cannot parse is refused.
- **Cover the full list of non-public ranges** of NFR-7, including IPv4-mapped IPv6 and NAT64.
- **Testable** without real internal networks: the predicate is injectable (`func(netip.AddrPort) bool`), and
  `internal/urlguard` must reach ≥ 95 % coverage (NFR-14).
- **Standard library only.**

## Considered options

1. **Registration-time check only** — resolve the host when the site is created or its URL is changed, reject
   blocked addresses.
2. **Pre-request resolution in the checker** — resolve the host before each check and refuse if any address is
   blocked, then let `net/http` dial normally.
3. **Dial-time guard** — a `net.Dialer.Control` function that checks the IP the socket is about to connect to,
   on every connection, including redirect hops.
4. **Egress proxy or network policy** — send checks through a filtering proxy or rely on firewall rules.

## Decision outcome

Chosen option: **3, dial-time guard, combined with 1, a registration-time check**. The dial-time guard is the
security boundary; the registration check only gives the API caller an early, clear error.

- `urlguard.Control(blocked)` (`internal/urlguard/dial.go`) is set as `net.Dialer.Control` on the checker's transport.
  It parses the `ip:port` the kernel is about to connect to, unmaps IPv4-mapped IPv6, and refuses blocked addresses
  before the TCP handshake. The error wraps `urlguard.ErrBlockedAddress`, which the checker classifies as
  `error_kind = blocked_address` (FR-13). Unparsable addresses are refused.
- Because every redirect hop opens a new connection through the same dialer (keep-alives are disabled), redirects to
  internal addresses are blocked too. The transport ignores `HTTP_PROXY`/`HTTPS_PROXY` (`Proxy: nil`, FR-11 AC1a), so a
  proxy cannot be used to bypass the guard.
- At registration, `urlguard.CheckHost` rejects IP literals in a blocked range and resolves names with a 3 s timeout;
  if **any** resolved address is blocked the API returns `422 address_blocked`, if none resolve it returns
  `422 unresolvable_host` (FR-3, A-10).
- The blocked-range table (NFR-7) lives in `internal/urlguard/blocked.go` and has a test with one address inside and
  one just outside each range.
- `SSRF_ALLOW_PRIVATE=true` disables blocking (needed for local demos, e2e tests and the load test, whose stub
  target listens on `127.0.0.1`); name resolution at registration still applies.

### Consequences

- Good: DNS rebinding and redirect-based SSRF are blocked, because the check runs on the address being connected to,
  after resolution, on every connection.
- Good: no time-of-check/time-of-use gap between resolving and connecting.
- Good: no TCP connection is made to a blocked address, so not even a SYN reaches an internal host (tested with a
  predicate that blocks only the second server of a redirect chain: it receives no request).
- Good: obvious mistakes (`http://localhost`, `http://10.0.0.1`) are rejected at the API with a field error.
- Bad: two places to keep consistent (registration and dial). Both use the same `IsBlocked` table, so they cannot
  disagree on ranges.
- Bad: a host that is public at registration and later points inside is accepted at the API and only fails at check
  time (`blocked_address` in the check history). This is the intended behavior.
- Bad: `SSRF_ALLOW_PRIVATE=true` turns the protection off entirely; it must not be set in production. It is off by
  default and is called out in the configuration docs.
- Neutral: the guard does not limit ports; NFR-7 is about addresses only.

## Pros and cons of the options

### 1. Registration-time check only

- Good: simple, gives immediate feedback.
- Bad: bypassed by DNS rebinding, by redirects, and by any later DNS change.

### 2. Pre-request resolution in the checker

- Good: closer to the request.
- Bad: still a time-of-check/time-of-use gap: `net/http` resolves again when dialing and may get a different answer;
  redirects need extra handling.

### 3. Dial-time guard

- Good: checks the real destination of every connection; standard library only; injectable predicate for tests.
- Bad: errors surface at check time rather than at registration (hence the combination with option 1).

### 4. Egress proxy or network policy

- Good: defense in depth outside the process.
- Bad: depends on the deployment; `docker compose up` on a laptop has no such policy; not testable in the repository.
  It can be added by operators on top of this decision.

## More information

- Error kinds and their test stimuli: [SPEC §3.2, FR-13](../../SPEC.md#32-monitoring).
- Checker transport settings: `internal/checker/checker.go`.
