package httpapi

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// fakeReadiness is a Readiness whose Ping runs fn and counts calls.
type fakeReadiness struct {
	fn    func(ctx context.Context) error
	calls atomic.Int32
}

func (f *fakeReadiness) Ping(ctx context.Context) error {
	f.calls.Add(1)
	return f.fn(ctx)
}

func pingOK(context.Context) error { return nil }

// newHealthHandler returns the API handler with the given readiness
// dependencies; logs go to logs.
func newHealthHandler(ready func() bool, rd Readiness, logs *bytes.Buffer) http.Handler {
	return New(Deps{
		Ready:     ready,
		Readiness: rd,
		Logger:    slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
}

func get(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
	return rec
}

// assertStatusBody checks a 200 JSON response whose body is exactly
// {"status":want}.
func assertStatusBody(t *testing.T, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	m := decodeJSONBody(t, rec)
	if len(m) != 1 || m["status"] != want {
		t.Errorf("body = %v, want {\"status\":%q}", m, want)
	}
}

// FR-27 AC1: /healthz is 200 without consulting any dependency, even when
// the service is not ready and the database is down.
func TestHealthz(t *testing.T) {
	t.Parallel()
	rd := &fakeReadiness{fn: func(context.Context) error { return errDB }}
	for _, h := range []http.Handler{
		New(Deps{}),
		newHealthHandler(func() bool { return false }, rd, &bytes.Buffer{}),
	} {
		assertStatusBody(t, get(t, h, "/healthz"), "ok")
	}
	if n := rd.calls.Load(); n != 0 {
		t.Errorf("Ping calls = %d, want 0", n)
	}
}

// FR-27 AC2: ready and the ping succeeds → 200; the ping gets a 1 s deadline.
func TestReadyzReady(t *testing.T) {
	t.Parallel()
	var deadline time.Duration
	rd := &fakeReadiness{fn: func(ctx context.Context) error {
		d, ok := ctx.Deadline()
		if !ok {
			return errors.New("ping context has no deadline")
		}
		deadline = time.Until(d)
		return nil
	}}
	rec := get(t, newHealthHandler(func() bool { return true }, rd, &bytes.Buffer{}), "/readyz")
	assertStatusBody(t, rec, "ready")
	if deadline <= 0 || deadline > readyPingTimeout {
		t.Errorf("ping deadline in %v, want within (0, %v]", deadline, readyPingTimeout)
	}
}

// FR-27 AC2: every not-ready condition → 503 not_ready, without leaking the
// ping error.
func TestReadyzNotReady(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		ready    func() bool
		ping     func(context.Context) error // nil = no Readiness
		wantPing bool
	}{
		{name: "not started", ready: func() bool { return false }, ping: pingOK},
		{name: "no ready func", ready: nil, ping: pingOK},
		{name: "no readiness", ready: func() bool { return true }, ping: nil},
		{
			name: "ping error", ready: func() bool { return true }, wantPing: true,
			ping: func(context.Context) error { return errDB },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var rd *fakeReadiness
			var dep Readiness
			if tt.ping != nil {
				rd = &fakeReadiness{fn: tt.ping}
				dep = rd
			}
			var logs bytes.Buffer
			rec := get(t, newHealthHandler(tt.ready, dep, &logs), "/readyz")
			assertProblem(t, rec, http.StatusServiceUnavailable, CodeNotReady)
			if strings.Contains(rec.Body.String(), "secret") {
				t.Errorf("response leaks the ping error: %s", rec.Body.String())
			}
			if rd != nil {
				if got := rd.calls.Load() == 1; got != tt.wantPing {
					t.Errorf("Ping called = %v, want %v", got, tt.wantPing)
				}
			}
			if tt.wantPing && !strings.Contains(logs.String(), "readiness ping failed") {
				t.Errorf("ping failure not logged: %q", logs.String())
			}
		})
	}
}

// FR-27 AC2: a ping that takes longer than 1 s → 503 after exactly 1 s.
// httptest.ResponseRecorder involves no network, so it may run in a bubble.
func TestReadyzPingTimeout(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		ping        func(ctx context.Context) error
		wantElapsed time.Duration
	}{
		{
			name: "ping honours the deadline", wantElapsed: readyPingTimeout,
			ping: func(ctx context.Context) error {
				<-ctx.Done()
				return ctx.Err()
			},
		},
		{
			name: "ping ignores the deadline and succeeds late", wantElapsed: 2 * readyPingTimeout,
			ping: func(context.Context) error {
				time.Sleep(2 * readyPingTimeout)
				return nil
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				h := newHealthHandler(func() bool { return true }, &fakeReadiness{fn: tt.ping}, &bytes.Buffer{})
				start := time.Now()
				rec := get(t, h, "/readyz")
				assertProblem(t, rec, http.StatusServiceUnavailable, CodeNotReady)
				if elapsed := time.Since(start); elapsed != tt.wantElapsed {
					t.Errorf("answered after %v, want %v", elapsed, tt.wantElapsed)
				}
			})
		})
	}
}

// Readiness follows the flag: 503 before startup, 200 once ready, 503 again
// after shutdown starts (SPEC §12.1 step 7, §12.2 step 1).
func TestReadyzFollowsFlag(t *testing.T) {
	t.Parallel()
	var flag atomic.Bool
	h := newHealthHandler(flag.Load, &fakeReadiness{fn: pingOK}, &bytes.Buffer{})

	assertProblem(t, get(t, h, "/readyz"), http.StatusServiceUnavailable, CodeNotReady)
	flag.Store(true)
	assertStatusBody(t, get(t, h, "/readyz"), "ready")
	flag.Store(false)
	assertProblem(t, get(t, h, "/readyz"), http.StatusServiceUnavailable, CodeNotReady)
}

// Health endpoints are GET-only: other methods get a JSON 405 with Allow.
func TestHealthRoutesMethodNotAllowed(t *testing.T) {
	t.Parallel()
	h := New(Deps{})
	for _, path := range []string{"/healthz", "/readyz"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, nil))
		assertProblem(t, rec, http.StatusMethodNotAllowed, CodeMethodNotAllowed)
		if allow := rec.Header().Get("Allow"); !strings.Contains(allow, http.MethodGet) {
			t.Errorf("%s: Allow = %q, want it to contain GET", path, allow)
		}
	}
}
