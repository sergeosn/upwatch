package app

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sergeosn/upwatch/internal/scheduler"
)

// recorder collects the shutdown steps in the order they happen.
type recorder struct {
	mu     sync.Mutex
	events []string
}

func (r *recorder) add(e string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
}

func (r *recorder) list() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.events)
}

// fakePool's Wait blocks until finished is closed. With honorCancel,
// CancelInFlight closes it (checks stop on cancellation).
type fakePool struct {
	rec         *recorder
	honorCancel bool
	finished    chan struct{}
	finishOnce  sync.Once
	unstarted   []scheduler.Job

	mu         sync.Mutex
	cancelTime time.Time
}

func newFakePool(rec *recorder, honorCancel bool) *fakePool {
	return &fakePool{rec: rec, honorCancel: honorCancel, finished: make(chan struct{})}
}

func (p *fakePool) finish() { p.finishOnce.Do(func() { close(p.finished) }) }

func (p *fakePool) Close() []scheduler.Job {
	p.rec.add("pool close")
	return p.unstarted
}

func (p *fakePool) CancelInFlight() {
	p.mu.Lock()
	p.cancelTime = time.Now()
	p.mu.Unlock()
	p.rec.add("cancel in-flight")
	if p.honorCancel {
		p.finish()
	}
}

func (p *fakePool) Wait() {
	<-p.finished
	p.rec.add("checks done")
}

func (p *fakePool) cancelledAt() time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cancelTime
}

// fakeServer shuts down at once unless its context is already done.
type fakeServer struct{ rec *recorder }

func (s fakeServer) Shutdown(ctx context.Context) error {
	s.rec.add("server shutdown")
	return ctx.Err()
}

func (s fakeServer) Close() error {
	s.rec.add("server close")
	return nil
}

// newSteps wires a shutdown sequence to fakes that record every step.
func newSteps(rec *recorder, pool *fakePool, logs *syncBuffer, timeout time.Duration) shutdownSteps {
	return shutdownSteps{
		timeout:       timeout,
		logger:        slog.New(slog.NewJSONHandler(logs, nil)),
		markNotReady:  func() { rec.add("not ready") },
		stopScheduler: func() { rec.add("stop scheduler") },
		waitScheduler: func() { rec.add("scheduler done") },
		pool:          pool,
		server:        fakeServer{rec: rec},
		waitServer:    func() { rec.add("server done") },
		closeStore:    func() { rec.add("store closed") },
	}
}

// SPEC §12.2: steps 1–4 and 7 run in order; nothing is cancelled when the
// checks finish in time.
func TestShutdownStepsRunInOrder(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		rec := &recorder{}
		pool := newFakePool(rec, true)
		var logs syncBuffer
		steps := newSteps(rec, pool, &logs, 5*time.Second)

		go func() {
			time.Sleep(2 * time.Second) // a check finishing well before deadline−1 s
			pool.finish()
		}()
		start := time.Now()
		if err := steps.run(t.Context()); err != nil {
			t.Fatalf("run = %v, want nil", err)
		}
		if elapsed := time.Since(start); elapsed != 2*time.Second {
			t.Errorf("shutdown took %v, want 2s", elapsed)
		}

		want := []string{
			"not ready", "stop scheduler", "scheduler done",
			"pool close", "checks done",
			"server shutdown", "server done",
			"store closed",
		}
		if got := rec.list(); !slices.Equal(got, want) {
			t.Errorf("steps = %q, want %q", got, want)
		}
		out := logs.String()
		if i, j := strings.Index(out, `"msg":"shutting down"`), strings.Index(out, `"msg":"stopped"`); i < 0 || j < i {
			t.Errorf("logs lack shutting down → stopped:\n%s", out)
		}
		if strings.Contains(out, `"level":"ERROR"`) {
			t.Errorf("unexpected ERROR log:\n%s", out)
		}
	})
}

// SPEC §12.2 step 3, FR-33 AC3: a hung check is cancelled when 1 s of the
// deadline remains; if it then stops, the shutdown is in time.
func TestShutdownCancelsHungCheckBeforeDeadline(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const timeout = 5 * time.Second
		rec := &recorder{}
		pool := newFakePool(rec, true)
		var logs syncBuffer
		steps := newSteps(rec, pool, &logs, timeout)

		start := time.Now()
		if err := steps.run(t.Context()); err != nil {
			t.Fatalf("run = %v, want nil (cancelled checks stopped before the deadline)", err)
		}
		if got, want := pool.cancelledAt().Sub(start), timeout-cancelLead; got != want {
			t.Errorf("checks cancelled after %v, want %v", got, want)
		}
		want := []string{
			"not ready", "stop scheduler", "scheduler done",
			"pool close", "cancel in-flight", "checks done",
			"server shutdown", "server done",
			"store closed",
		}
		if got := rec.list(); !slices.Equal(got, want) {
			t.Errorf("steps = %q, want %q", got, want)
		}
	})
}

// FR-33 AC5, NFR-17: a check that ignores cancellation makes the shutdown
// return ErrShutdownTimeout exactly at the deadline, after the remaining
// steps still ran.
func TestShutdownTimeoutWhenDeadlineExceeded(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const timeout = 3 * time.Second
		rec := &recorder{}
		pool := newFakePool(rec, false)
		var logs syncBuffer
		steps := newSteps(rec, pool, &logs, timeout)

		start := time.Now()
		err := steps.run(t.Context())
		if !errors.Is(err, ErrShutdownTimeout) {
			t.Fatalf("run = %v, want ErrShutdownTimeout", err)
		}
		if elapsed := time.Since(start); elapsed != timeout {
			t.Errorf("shutdown took %v, want exactly %v", elapsed, timeout)
		}
		want := []string{
			"not ready", "stop scheduler", "scheduler done",
			"pool close", "cancel in-flight",
			"server shutdown", "server close",
			"store closed",
		}
		// Past the deadline the server waiter may still be running when the
		// store is closed, so its event has no fixed position.
		got := slices.DeleteFunc(rec.list(), func(e string) bool { return e == "server done" })
		if !slices.Equal(got, want) {
			t.Errorf("steps = %q, want %q", got, want)
		}
		out := logs.String()
		if !strings.Contains(out, `"msg":"shutdown deadline exceeded"`) || !strings.Contains(out, `"msg":"stopped"`) {
			t.Errorf("logs lack the deadline error or stopped:\n%s", out)
		}

		pool.finish() // let the background waiter exit
		synctest.Wait()
	})
}

// A scheduler stuck past the deadline does not block the shutdown, and jobs
// the pool still held are reported.
func TestShutdownStuckScheduler(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const timeout = 2 * time.Second
		rec := &recorder{}
		pool := newFakePool(rec, true)
		pool.unstarted = []scheduler.Job{{}}
		var logs syncBuffer
		steps := newSteps(rec, pool, &logs, timeout)
		unblock := make(chan struct{})
		steps.waitScheduler = func() { <-unblock }

		start := time.Now()
		if err := steps.run(t.Context()); !errors.Is(err, ErrShutdownTimeout) {
			t.Fatalf("run = %v, want ErrShutdownTimeout", err)
		}
		if elapsed := time.Since(start); elapsed != timeout {
			t.Errorf("shutdown took %v, want %v", elapsed, timeout)
		}
		if out := logs.String(); !strings.Contains(out, `"msg":"unstarted jobs were not released"`) {
			t.Errorf("lost jobs not logged:\n%s", out)
		}
		close(unblock)
		synctest.Wait()
	})
}

func TestJoinShutdown(t *testing.T) {
	t.Parallel()
	cause := errors.New("http server: boom")
	tests := []struct {
		name         string
		cause, sderr error
		wantNil      bool
		wantIs       []error
	}{
		{name: "clean", wantNil: true},
		{name: "timeout only", sderr: ErrShutdownTimeout, wantIs: []error{ErrShutdownTimeout}},
		{name: "component failure", cause: cause, wantIs: []error{cause}},
		{name: "both", cause: cause, sderr: ErrShutdownTimeout, wantIs: []error{cause, ErrShutdownTimeout}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := joinShutdown(tt.cause, tt.sderr)
			if (err == nil) != tt.wantNil {
				t.Fatalf("joinShutdown = %v, wantNil %v", err, tt.wantNil)
			}
			for _, w := range tt.wantIs {
				if !errors.Is(err, w) {
					t.Errorf("joinShutdown = %v, want it to wrap %v", err, w)
				}
			}
		})
	}
}
