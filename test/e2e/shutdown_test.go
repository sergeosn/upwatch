//go:build e2e

package e2e

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/sergeosn/upwatch/internal/app"
	"github.com/sergeosn/upwatch/internal/config"
)

// slowTarget is a target that holds every request until Release is called,
// the request is cancelled, or hold passes, and then answers 200.
type slowTarget struct {
	started chan time.Time // receives the arrival time of each request
	release chan struct{}
	once    sync.Once
	server  *httptest.Server
}

func newSlowTarget(t *testing.T, hold time.Duration) *slowTarget {
	t.Helper()
	tg := &slowTarget{started: make(chan time.Time, 16), release: make(chan struct{})}
	tg.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case tg.started <- time.Now():
		default:
		}
		timer := time.NewTimer(hold)
		defer timer.Stop()
		select {
		case <-tg.release:
		case <-r.Context().Done():
			return
		case <-timer.C:
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(func() {
		tg.Release()
		tg.server.Close()
	})
	return tg
}

// URL is the address sites use to reach the target.
func (tg *slowTarget) URL() string { return tg.server.URL + "/" }

// Release lets every held and future request answer.
func (tg *slowTarget) Release() { tg.once.Do(func() { close(tg.release) }) }

// waitStarted returns the arrival time of the next request at the target.
func (tg *slowTarget) waitStarted(t *testing.T, timeout time.Duration) time.Time {
	t.Helper()
	select {
	case at := <-tg.started:
		return at
	case <-time.After(timeout):
		t.Fatalf("target received no request within %v", timeout)
	case <-t.Context().Done():
		t.Fatalf("test context done: %v", t.Context().Err())
	}
	return time.Time{}
}

// freshClient opens a new TCP connection for every request, so a request
// shows whether the listener still accepts connections.
func freshClient() *http.Client {
	return &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: requestTimeout}
}

// dialRefused reports whether a new TCP connection to addr fails.
func dialRefused(ctx context.Context, addr string) bool {
	d := net.Dialer{Timeout: time.Second}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return true
	}
	_ = conn.Close()
	return false
}

// FR-33 AC1, AC2, AC3: after the run context is cancelled /readyz answers
// 503 while the shutdown drains an in-flight check; a request that was in
// progress when the shutdown started gets 200 even though it is still
// running when the server stops accepting connections; a check that
// finishes during the drain is stored; and once Run has returned, new TCP
// connections are refused.
func TestShutdownDrainsInFlightWork(t *testing.T) {
	entered := make(chan struct{}, 1)
	gate := make(chan struct{})
	var gateOnce sync.Once
	openGate := func() { gateOnce.Do(func() { close(gate) }) }
	t.Cleanup(openGate)
	slow := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
		time.Sleep(500 * time.Millisecond) // the slow handler of FR-33 AC2
		w.WriteHeader(http.StatusOK)
	})

	svc := startApp(t, func(c *config.Config) { c.ShutdownTimeout = 10 * time.Second },
		app.WithHandler("GET /test/slow", slow))
	tg := newSlowTarget(t, 30*time.Second)
	db := dbPool(t)
	client := freshClient()

	// A check in flight keeps the shutdown in its drain (step 3) while the
	// HTTP server still accepts connections.
	s := svc.api.CreateSite(map[string]any{"url": tg.URL(), "interval_seconds": 30, "timeout_seconds": 20})
	tg.waitStarted(t, 5*time.Second)

	// A request in progress when the shutdown starts.
	type result struct {
		code int
		err  error
	}
	slowResult := make(chan result, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, svc.api.base+"/test/slow", nil)
		if err != nil {
			slowResult <- result{err: err}
			return
		}
		resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
		if err != nil {
			slowResult <- result{err: err}
			return
		}
		_ = resp.Body.Close()
		slowResult <- result{code: resp.StatusCode}
	}()
	select {
	case <-entered:
	case <-time.After(requestTimeout):
		t.Fatal("slow handler was not reached")
	}

	// Ready before the shutdown.
	if code := getStatus(t, client, svc.api.base+"/readyz"); code != http.StatusOK {
		t.Fatalf("/readyz before shutdown = %d, want 200", code)
	}

	stopped := make(chan error, 1)
	go func() { stopped <- svc.stop() }()

	// AC1: not ready during the drain.
	waitFor(t, 2*time.Second, func() bool {
		return getStatus(t, client, svc.api.base+"/readyz") == http.StatusServiceUnavailable
	})

	// Let the check finish; the shutdown moves on to http.Server.Shutdown,
	// which closes the listener while the slow request is still running.
	tg.Release()
	waitFor(t, 5*time.Second, func() bool { return dialRefused(t.Context(), svc.addr) })
	openGate()

	// AC2: the in-progress request completes.
	select {
	case r := <-slowResult:
		if r.err != nil || r.code != http.StatusOK {
			t.Errorf("in-progress request: code %d, error %v; want 200", r.code, r.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("in-progress request did not complete")
	}

	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("app.Run = %v, want nil", err)
		}
	case <-time.After(stopTimeout + time.Second):
		t.Fatal("app.Run did not return")
	}

	// AC2: no new connections after Run returned.
	if !dialRefused(t.Context(), svc.addr) {
		t.Errorf("a new TCP connection to %s succeeded after app.Run returned", svc.addr)
	}

	// AC3: a check that finished during the drain is stored.
	checks := siteChecks(t, db, s.ID)
	if len(checks) != 1 || !checks[0].Success {
		t.Errorf("checks %+v: want exactly one successful check", checks)
	}
}

// getStatus sends GET url and returns the status code; a transport error
// fails the test.
func getStatus(t *testing.T, client *http.Client, url string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("build GET %s: %v", url, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// E2E-6 (SPEC §13.3), NFR-17, FR-33 AC3: a check of a target that sleeps
// 60 s is in flight when the run context is cancelled; with
// SHUTDOWN_TIMEOUT = 5 s, Run returns within 5.5 s and the cancelled check
// is not stored.
func TestE2E6ShutdownCancelsCheck(t *testing.T) {
	const (
		shutdownTimeout = 5 * time.Second
		maxStop         = 5500 * time.Millisecond
	)
	svc := startApp(t, func(c *config.Config) {
		c.MaxTimeout = 30 * time.Second
		c.ShutdownTimeout = shutdownTimeout
	})
	tg := newSlowTarget(t, 60*time.Second)
	db := dbPool(t)

	s := svc.api.CreateSite(map[string]any{"url": tg.URL(), "interval_seconds": 60, "timeout_seconds": 30})
	checkStarted := tg.waitStarted(t, 5*time.Second)

	// The scenario cancels 1 s after the check starts; this timer is part
	// of the scenario, not a synchronisation wait.
	timer := time.NewTimer(time.Until(checkStarted.Add(time.Second)))
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-t.Context().Done():
		t.Fatalf("test context done: %v", t.Context().Err())
	}

	begin := time.Now()
	err := svc.stop()
	elapsed := time.Since(begin)
	if err != nil {
		t.Errorf("app.Run = %v, want nil (FR-33 AC5)", err)
	}
	if elapsed > maxStop {
		t.Errorf("app.Run returned %v after cancel, want ≤ %v", elapsed, maxStop)
	}

	if checks := siteChecks(t, db, s.ID); len(checks) != 0 {
		t.Errorf("checks %+v: want none (a cancelled check is not stored)", checks)
	}
}
