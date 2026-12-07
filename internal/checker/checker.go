package checker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"time"

	"github.com/sergeosn/upwatch/internal/clock"
	"github.com/sergeosn/upwatch/internal/domain"
	"github.com/sergeosn/upwatch/internal/urlguard"
)

// maxResponseHeaderBytes caps the size of response headers (SPEC §8.3).
const maxResponseHeaderBytes = 64 << 10

// Target is one site to check (SPEC §5.2).
type Target struct {
	SiteID  int64
	URL     string
	Timeout time.Duration
}

// Checker runs one check of a target (SPEC §5.2).
type Checker interface {
	// Check encodes every check failure (timeout, DNS, status, ...) in the result
	// and returns a nil error. It returns a non-nil error only when ctx was
	// cancelled (shutdown); the caller must then discard the result (FR-33 AC3).
	Check(ctx context.Context, t Target) (domain.CheckResult, error)
}

// Config configures an HTTPChecker.
type Config struct {
	UserAgent    string      // sent as User-Agent, e.g. "upwatch/1.2.3" (FR-11 AC1)
	MaxRedirects int         // CHECK_MAX_REDIRECTS (FR-11 AC2)
	MaxBodyBytes int         // CHECK_MAX_BODY_BYTES (FR-11 AC5)
	Clock        clock.Clock // source of CheckedAt; nil means clock.Real()

	// Retries is the number of extra attempts after a retryable failure
	// (CHECK_RETRIES, FR-12); negative values mean 0. RetryDelay is the pause
	// between attempts (CHECK_RETRY_DELAY).
	Retries    int
	RetryDelay time.Duration

	// Blocked reports whether a connection to an address must be refused
	// (FR-14). It is consulted for every dial, including redirects, with the
	// IP actually dialed. Nil allows every address (SSRF_ALLOW_PRIVATE=true).
	Blocked func(netip.AddrPort) bool
}

// HTTPChecker checks targets with HTTP GET (FR-11). It is safe for concurrent use.
type HTTPChecker struct {
	client       *http.Client
	clock        clock.Clock
	userAgent    string
	maxBodyBytes int64
	retries      int
	retryDelay   time.Duration
}

var _ Checker = (*HTTPChecker)(nil)

// New returns an HTTPChecker with one dedicated http.Client: no proxy, no
// keep-alives, no cookie jar, and a redirect policy limited to cfg.MaxRedirects
// http/https hops. When cfg.Blocked is set, the dialer refuses blocked
// addresses before connecting (FR-14). Per-attempt deadlines (DNS, connect, TLS, redirects, headers)
// come from the attempt context (FR-11 AC6).
func New(cfg Config) *HTTPChecker {
	clk := cfg.Clock
	if clk == nil {
		clk = clock.Real()
	}
	dialer := &net.Dialer{}
	if cfg.Blocked != nil {
		dialer.Control = urlguard.Control(cfg.Blocked)
	}
	transport := &http.Transport{
		Proxy:                  nil, // FR-11 AC1a: ignore HTTP_PROXY/HTTPS_PROXY
		DialContext:            dialer.DialContext,
		DisableKeepAlives:      true,
		MaxResponseHeaderBytes: maxResponseHeaderBytes,
	}
	maxRedirects := cfg.MaxRedirects
	return &HTTPChecker{
		client: &http.Client{
			Transport: transport,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
					return errRedirectScheme
				}
				if len(via) > maxRedirects {
					return errTooManyRedirects
				}
				return nil
			},
		},
		clock:        clk,
		userAgent:    cfg.UserAgent,
		maxBodyBytes: int64(max(cfg.MaxBodyBytes, 0)),
		retries:      max(cfg.Retries, 0),
		retryDelay:   max(cfg.RetryDelay, 0),
	}
}

// Check runs up to 1 + Retries attempts against t (SPEC §8.3, FR-12): a
// failed attempt is retried after RetryDelay only when it is retryable. The
// result is the last attempt's, with Attempts set to the number of attempts
// made and CheckedAt to the start of the first one. Failures are encoded in
// the result; a non-nil error means ctx itself ended and the result must be
// discarded.
func (c *HTTPChecker) Check(ctx context.Context, t Target) (domain.CheckResult, error) {
	checkedAt := c.clock.Now()
	var res domain.CheckResult
	for attempt := 1; ; attempt++ {
		res = domain.CheckResult{
			SiteID:       t.SiteID,
			CheckedAt:    checkedAt,
			ResponseTime: -1,
			Attempts:     attempt,
		}
		if err := ctx.Err(); err != nil {
			return res, fmt.Errorf("check site %d: %w", t.SiteID, err)
		}

		c.attempt(ctx, t, &res)

		// The parent context wins over whatever the attempt observed (PLAN R-2).
		if err := ctx.Err(); err != nil {
			return res, fmt.Errorf("check site %d: %w", t.SiteID, err)
		}
		if res.Success || !retryable(res) || attempt > c.retries {
			return res, nil
		}
		if err := sleep(ctx, c.retryDelay); err != nil {
			return res, fmt.Errorf("check site %d: %w", t.SiteID, err)
		}
	}
}

// retryable reports whether a failed attempt may be retried (SPEC §8.3):
// timeouts, DNS and connection errors, and HTTP 5xx responses.
func retryable(res domain.CheckResult) bool {
	switch res.ErrorKind {
	case domain.ErrorKindTimeout, domain.ErrorKindDNS, domain.ErrorKindConnection:
		return true
	case domain.ErrorKindHTTPStatus:
		return res.StatusCode >= 500 && res.StatusCode <= 599
	default:
		return false
	}
}

// sleep waits for d or until ctx ends, whichever comes first. It returns the
// context error when ctx ended first.
func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// attempt runs one GET under its own deadline and fills res.
func (c *HTTPChecker) attempt(ctx context.Context, t Target, res *domain.CheckResult) {
	attemptCtx, cancel := context.WithTimeout(ctx, t.Timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(attemptCtx, http.MethodGet, t.URL, http.NoBody)
	if err != nil {
		res.ErrorKind = domain.ErrorKindOther
		res.Error = errorMessage(err)
		return
	}
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Accept", "*/*")
	req.Close = true // sends "Connection: close"

	start := time.Now() // monotonic
	resp, err := c.client.Do(req)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		deadlineHit := errors.Is(attemptCtx.Err(), context.DeadlineExceeded)
		res.ErrorKind = classify(err, deadlineHit)
		res.Error = errorMessage(err)
		return
	}
	defer func() { _ = resp.Body.Close() }()

	res.ResponseTime = time.Since(start)
	res.StatusCode = resp.StatusCode

	// Read and discard up to the body limit; errors (including the attempt
	// deadline) do not change the outcome once headers arrived (FR-11 AC5).
	_, _ = io.CopyN(io.Discard, resp.Body, c.maxBodyBytes)

	if resp.StatusCode >= 200 && resp.StatusCode <= 399 {
		res.Success = true
		return
	}
	res.ErrorKind = domain.ErrorKindHTTPStatus
	res.Error = statusMessage(resp.StatusCode)
}
