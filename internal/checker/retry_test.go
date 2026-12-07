package checker

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sergeosn/upwatch/internal/domain"
)

// steppingClock returns a later time on every call, so a test can tell which
// call produced a timestamp.
type steppingClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *steppingClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := c.now
	c.now = c.now.Add(time.Second)
	return t
}

func newRetryChecker(retries int, delay time.Duration) *HTTPChecker {
	return New(Config{
		UserAgent:    testUserAgent,
		MaxRedirects: 5,
		MaxBodyBytes: 1 << 20,
		Clock:        &steppingClock{now: testCheckedAt},
		Retries:      retries,
		RetryDelay:   delay,
	})
}

// sequenceServer answers the n-th request with codes[n], repeating the last
// code once the list is exhausted. It returns the URL and the request counter.
func sequenceServer(t *testing.T, codes ...int) (string, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := int(hits.Add(1)) - 1
		w.WriteHeader(codes[min(n, len(codes)-1)])
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &hits
}

func TestCheckRetries(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		codes        []int
		retries      int
		wantSuccess  bool
		wantStatus   int
		wantAttempts int
	}{
		// FR-12 AC1: 503 then 200 → one successful check, attempts = 2.
		{name: "AC1 503 then 200", codes: []int{503, 200}, retries: 1, wantSuccess: true, wantStatus: 200, wantAttempts: 2},
		// FR-12 AC2: 404 is not retryable.
		{name: "AC2 404 not retried", codes: []int{404, 200}, retries: 3, wantStatus: 404, wantAttempts: 1},
		// FR-12 AC3: the stored result is the last attempt's.
		{name: "AC3 last attempt stored", codes: []int{503, 502}, retries: 1, wantStatus: 502, wantAttempts: 2},
		{name: "retries exhausted", codes: []int{500}, retries: 3, wantStatus: 500, wantAttempts: 4},
		{name: "5xx then 404 stops", codes: []int{599, 404, 200}, retries: 3, wantStatus: 404, wantAttempts: 2},
		{name: "no retries configured", codes: []int{503, 200}, retries: 0, wantStatus: 503, wantAttempts: 1},
		{name: "success first time", codes: []int{200}, retries: 3, wantSuccess: true, wantStatus: 200, wantAttempts: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			url, hits := sequenceServer(t, tt.codes...)
			c := newRetryChecker(tt.retries, time.Millisecond)

			res, err := c.Check(context.Background(), target(url, 5*time.Second))
			if err != nil {
				t.Fatalf("Check returned error %v, want nil", err)
			}
			if res.Success != tt.wantSuccess || res.StatusCode != tt.wantStatus {
				t.Errorf("Success, StatusCode = %v, %d; want %v, %d", res.Success, res.StatusCode, tt.wantSuccess, tt.wantStatus)
			}
			if res.Success && (res.ErrorKind != domain.ErrorKindNone || res.Error != "") {
				t.Errorf("successful result carries error %q / %q from an earlier attempt", res.ErrorKind, res.Error)
			}
			if !res.Success && res.ErrorKind != domain.ErrorKindHTTPStatus {
				t.Errorf("ErrorKind = %q, want %q", res.ErrorKind, domain.ErrorKindHTTPStatus)
			}
			if res.Attempts != tt.wantAttempts {
				t.Errorf("Attempts = %d, want %d", res.Attempts, tt.wantAttempts)
			}
			if got := int(hits.Load()); got != tt.wantAttempts {
				t.Errorf("server saw %d requests, want %d", got, tt.wantAttempts)
			}
			// CheckedAt is the start of the first attempt: the clock's first value.
			if !res.CheckedAt.Equal(testCheckedAt) {
				t.Errorf("CheckedAt = %v, want %v (start of the first attempt)", res.CheckedAt, testCheckedAt)
			}
			if res.SiteID != 42 {
				t.Errorf("SiteID = %d, want 42", res.SiteID)
			}
		})
	}
}

func TestCheckRetriesConnectionError(t *testing.T) {
	t.Parallel()

	// A port that was just closed refuses connections: error_kind connection.
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	c := newRetryChecker(2, time.Millisecond)
	res, err := c.Check(context.Background(), target("http://"+addr+"/", 5*time.Second))
	if err != nil {
		t.Fatalf("Check returned error %v, want nil", err)
	}
	if res.ErrorKind != domain.ErrorKindConnection || res.Attempts != 3 {
		t.Errorf("ErrorKind, Attempts = %q, %d; want %q, 3", res.ErrorKind, res.Attempts, domain.ErrorKindConnection)
	}
}

func TestCheckRetriesTimeout(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			select { // first attempt: hang until the client gives up
			case <-r.Context().Done():
			case <-release:
			}
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })

	c := newRetryChecker(1, time.Millisecond)
	res, err := c.Check(context.Background(), target(srv.URL, 100*time.Millisecond))
	if err != nil {
		t.Fatalf("Check returned error %v, want nil", err)
	}
	if !res.Success || res.Attempts != 2 {
		t.Errorf("Success, Attempts = %v, %d; want true, 2 (timeout is retryable)", res.Success, res.Attempts)
	}
}

func TestCheckCancelledDuringRetryDelay(t *testing.T) {
	t.Parallel()

	url, hits := sequenceServer(t, http.StatusServiceUnavailable)
	// The delay is far longer than the test: only cancellation can end it.
	c := newRetryChecker(1, time.Hour)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := c.Check(ctx, target(url, 5*time.Second))
	elapsed := time.Since(start)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Check error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > 5*time.Second {
		t.Errorf("Check returned after %s, want promptly after cancellation", elapsed)
	}
	if got := hits.Load(); got != 1 {
		t.Errorf("server saw %d requests, want 1 (no attempt after cancellation)", got)
	}
}

func TestCheckCancelledBetweenShortDelays(t *testing.T) {
	t.Parallel()

	// Cancel from the server while the first response is in flight; with 10 ms
	// delays the check must still stop instead of running the next attempt.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		cancel()
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)

	c := newRetryChecker(3, 10*time.Millisecond)
	_, err := c.Check(ctx, target(srv.URL, 5*time.Second))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Check error = %v, want context.Canceled", err)
	}
	if got := hits.Load(); got != 1 {
		t.Errorf("server saw %d requests, want 1", got)
	}
}

func TestRetryable(t *testing.T) {
	t.Parallel()

	tests := []struct {
		kind   domain.ErrorKind
		status int
		want   bool
	}{
		{domain.ErrorKindTimeout, 0, true},
		{domain.ErrorKindDNS, 0, true},
		{domain.ErrorKindConnection, 0, true},
		{domain.ErrorKindHTTPStatus, 500, true},
		{domain.ErrorKindHTTPStatus, 599, true},
		{domain.ErrorKindHTTPStatus, 499, false},
		{domain.ErrorKindHTTPStatus, 404, false},
		{domain.ErrorKindHTTPStatus, 600, false},
		{domain.ErrorKindTLS, 0, false},
		{domain.ErrorKindTooManyRedirects, 0, false},
		{domain.ErrorKindBlockedAddress, 0, false},
		{domain.ErrorKindOther, 0, false},
	}
	for _, tt := range tests {
		res := domain.CheckResult{ErrorKind: tt.kind, StatusCode: tt.status}
		if got := retryable(res); got != tt.want {
			t.Errorf("retryable(%q, %d) = %v, want %v", tt.kind, tt.status, got, tt.want)
		}
	}
}

func TestSleepZeroDelay(t *testing.T) {
	t.Parallel()

	if err := sleep(context.Background(), 0); err != nil {
		t.Errorf("sleep(0) = %v, want nil", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sleep(ctx, 0); !errors.Is(err, context.Canceled) {
		t.Errorf("sleep(cancelled, 0) = %v, want context.Canceled", err)
	}
}
