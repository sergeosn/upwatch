package scheduler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sergeosn/upwatch/internal/checker"
	"github.com/sergeosn/upwatch/internal/domain"
)

// fakeChecker panics for site panicOn; otherwise, if gate is non-nil, it
// blocks until gate is closed. It honours ctx cancellation the way
// checker.Checker does: a non-nil error means the result must be discarded.
type fakeChecker struct {
	gate    chan struct{}
	panicOn int64

	mu      sync.Mutex
	started []int64
	ctxs    []context.Context
}

func (c *fakeChecker) Check(ctx context.Context, t checker.Target) (domain.CheckResult, error) {
	c.mu.Lock()
	c.started = append(c.started, t.SiteID)
	c.ctxs = append(c.ctxs, ctx)
	c.mu.Unlock()
	if t.SiteID == c.panicOn {
		panic("boom")
	}
	if c.gate != nil {
		select {
		case <-c.gate:
		case <-ctx.Done():
			return domain.CheckResult{}, ctx.Err()
		}
	}
	return domain.CheckResult{SiteID: t.SiteID, Success: true, Attempts: 1}, nil
}

func (c *fakeChecker) contexts() []context.Context {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]context.Context(nil), c.ctxs...)
}

func (c *fakeChecker) startedIDs() []int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]int64(nil), c.started...)
}

type fakeProcessor struct {
	err error

	mu        sync.Mutex
	processed []int64
}

func (p *fakeProcessor) Process(_ context.Context, r domain.CheckResult) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.processed = append(p.processed, r.SiteID)
	return p.err
}

func (p *fakeProcessor) ids() []int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]int64(nil), p.processed...)
}

// logBuffer is a goroutine-safe sink for a JSON slog handler.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) lines(t *testing.T) []map[string]any {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []map[string]any
	for line := range strings.Lines(b.buf.String()) {
		m := map[string]any{}
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line is not JSON: %q: %v", line, err)
		}
		out = append(out, m)
	}
	return out
}

func job(id int64) Job {
	return Job{Target: checker.Target{SiteID: id, URL: "https://example.com", Timeout: time.Second}}
}

func newPool(t *testing.T, n int, c Checker, p ResultProcessor, logs *logBuffer) *Pool {
	t.Helper()
	cfg := PoolConfig{Workers: n, Checker: c, Processor: p}
	if logs != nil {
		cfg.Logger = slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	pool, err := NewPool(cfg)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	return pool
}

func jobIDs(jobs []Job) []int64 {
	ids := make([]int64, 0, len(jobs))
	for _, j := range jobs {
		ids = append(ids, j.Target.SiteID)
	}
	return ids
}

func TestNewPoolValidation(t *testing.T) {
	t.Parallel()
	c, p := &fakeChecker{}, &fakeProcessor{}
	tests := []struct {
		name string
		cfg  PoolConfig
	}{
		{"zero workers", PoolConfig{Workers: 0, Checker: c, Processor: p}},
		{"negative workers", PoolConfig{Workers: -1, Checker: c, Processor: p}},
		{"nil checker", PoolConfig{Workers: 1, Processor: p}},
		{"nil processor", PoolConfig{Workers: 1, Checker: c}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if _, err := NewPool(tt.cfg); err == nil {
				t.Fatal("NewPool: want error, got nil")
			}
		})
	}
}

func TestPoolFreeAccountingUnderLoad(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const n = 3
		c := &fakeChecker{gate: make(chan struct{})}
		proc := &fakeProcessor{}
		pool := newPool(t, n, c, proc, nil)
		pool.Start()

		if got := pool.Free(); got != n {
			t.Fatalf("Free() on idle pool = %d, want %d", got, n)
		}
		for i := range n {
			if !pool.Submit(job(int64(i + 1))) {
				t.Fatalf("Submit(%d) = false with free capacity", i+1)
			}
			if got, want := pool.Free(), n-i-1; got != want {
				t.Fatalf("Free() after %d submits = %d, want %d", i+1, got, want)
			}
		}
		synctest.Wait() // every worker is now blocked inside Check
		if got := len(c.startedIDs()); got != n {
			t.Fatalf("running checks = %d, want %d", got, n)
		}
		if got := pool.Free(); got != 0 {
			t.Fatalf("Free() with all workers busy = %d, want 0", got)
		}
		if pool.Submit(job(99)) {
			t.Fatal("Submit with no free capacity = true, want false")
		}

		close(c.gate) // let every check finish
		synctest.Wait()
		if got := pool.Free(); got != n {
			t.Fatalf("Free() after checks finished = %d, want %d", got, n)
		}
		if got := len(proc.ids()); got != n {
			t.Fatalf("processed results = %d, want %d", got, n)
		}

		if left := pool.Close(); len(left) != 0 {
			t.Fatalf("Close() on idle pool returned %v", jobIDs(left))
		}
		pool.Wait()
	})
}

func TestPoolSubmitNeverBlocks(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := &fakeChecker{gate: make(chan struct{})}
		pool := newPool(t, 2, c, &fakeProcessor{}, nil)
		// Workers not started: accepted jobs stay queued, so the queue is full.
		for i := range 2 {
			if !pool.Submit(job(int64(i + 1))) {
				t.Fatalf("Submit(%d) = false", i+1)
			}
		}
		start := time.Now()
		for i := range 100 {
			if pool.Submit(job(int64(100 + i))) {
				t.Fatalf("Submit into a full queue = true, want false")
			}
		}
		if d := time.Since(start); d != 0 {
			t.Fatalf("Submit into a full queue took %v of fake time, want 0", d)
		}

		left := pool.Close()
		if pool.Submit(job(7)) {
			t.Fatal("Submit after Close = true, want false")
		}
		if got := pool.Free(); got != 0 {
			t.Fatalf("Free() after Close = %d, want 0", got)
		}
		if !slices.Equal(jobIDs(left), []int64{1, 2}) {
			t.Fatalf("Close() = %v, want [1 2]", jobIDs(left))
		}
		pool.Start()
		pool.Wait()
		if got := c.startedIDs(); len(got) != 0 {
			t.Fatalf("jobs returned by Close were started: %v", got)
		}
	})
}

func TestPoolCloseReturnsUnstartedJobs(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const n = 4
		c := &fakeChecker{gate: make(chan struct{})}
		proc := &fakeProcessor{}
		pool := newPool(t, n, c, proc, nil)
		for i := range n {
			pool.Submit(job(int64(i + 1)))
		}

		left := pool.Close()
		if !slices.Equal(jobIDs(left), []int64{1, 2, 3, 4}) {
			t.Fatalf("Close() = %v, want [1 2 3 4]", jobIDs(left))
		}
		if again := pool.Close(); again != nil {
			t.Fatalf("second Close() = %v, want nil", jobIDs(again))
		}
		pool.Start()
		pool.Start() // idempotent
		pool.Wait()
		if got := proc.ids(); len(got) != 0 {
			t.Fatalf("unstarted jobs were processed: %v", got)
		}
	})
}

func TestPoolInFlightChecksFinishAfterClose(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := &fakeChecker{gate: make(chan struct{})}
		proc := &fakeProcessor{}
		pool := newPool(t, 2, c, proc, nil)
		pool.Start()
		pool.Submit(job(1))
		pool.Submit(job(2))
		synctest.Wait()

		if left := pool.Close(); len(left) != 0 {
			t.Fatalf("Close() returned running jobs: %v", jobIDs(left))
		}
		synctest.Wait()
		for _, ctx := range c.contexts() {
			if ctx.Err() != nil {
				t.Fatal("Close cancelled the context of in-flight checks")
			}
		}
		close(c.gate)
		pool.Wait()
		if got := len(proc.ids()); got != 2 {
			t.Fatalf("processed = %d, want 2 (in-flight checks must be stored)", got)
		}
	})
}

func TestPoolCancelledCheckIsNotProcessed(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := &fakeChecker{gate: make(chan struct{})} // never opened
		proc := &fakeProcessor{}
		logs := &logBuffer{}
		pool := newPool(t, 2, c, proc, logs)
		pool.Start()
		pool.Submit(job(1))
		pool.Submit(job(2))
		synctest.Wait()

		pool.Close()
		pool.CancelInFlight()
		pool.Wait()

		if got := proc.ids(); len(got) != 0 {
			t.Fatalf("cancelled checks were processed: %v (FR-33 AC3)", got)
		}
		var discarded int
		for _, l := range logs.lines(t) {
			if l["msg"] == "check cancelled, result discarded" && l["level"] == "DEBUG" {
				discarded++
			}
		}
		if discarded != 2 {
			t.Fatalf("discard log lines = %d, want 2", discarded)
		}
	})
}

func TestPoolWorkerSurvivesPanic(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := &fakeChecker{panicOn: 13}
		proc := &fakeProcessor{}
		logs := &logBuffer{}
		pool := newPool(t, 1, c, proc, logs)
		pool.Start()

		if !pool.Submit(job(13)) {
			t.Fatal("Submit(13) = false")
		}
		synctest.Wait()
		if got := pool.Free(); got != 1 {
			t.Fatalf("Free() after panic = %d, want 1", got)
		}
		// The single worker must still be alive to run the next job.
		if !pool.Submit(job(14)) {
			t.Fatal("Submit(14) after panic = false")
		}
		synctest.Wait()
		if got := proc.ids(); !slices.Equal(got, []int64{14}) {
			t.Fatalf("processed = %v, want [14]", got)
		}
		pool.Close()
		pool.Wait()

		var found bool
		for _, l := range logs.lines(t) {
			if l["msg"] != "worker panic recovered" {
				continue
			}
			found = true
			if l["level"] != "ERROR" {
				t.Errorf("panic log level = %v, want ERROR", l["level"])
			}
			if l["site_id"] != float64(13) || l["panic"] != "boom" {
				t.Errorf("panic log attrs = %v", l)
			}
			if s, _ := l["stack"].(string); !strings.Contains(s, "runtime/debug.Stack") {
				t.Errorf("panic log has no stack trace: %q", s)
			}
		}
		if !found {
			t.Fatal("no ERROR log line for the recovered panic")
		}
	})
}

func TestPoolLogsProcessError(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		proc := &fakeProcessor{err: errors.New("db down")}
		logs := &logBuffer{}
		pool := newPool(t, 1, &fakeChecker{}, proc, logs)
		pool.Start()
		pool.Submit(job(5))
		synctest.Wait()
		if got := pool.Free(); got != 1 {
			t.Fatalf("Free() after failed Process = %d, want 1", got)
		}
		pool.Close()
		pool.Wait()

		for _, l := range logs.lines(t) {
			if l["msg"] == "processing check result failed" {
				if l["level"] != "ERROR" || l["site_id"] != float64(5) || l["error"] != "db down" {
					t.Fatalf("process error log = %v", l)
				}
				return
			}
		}
		t.Fatal("no log line for the Process error")
	})
}

func TestPoolNilLoggerDiscards(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		pool := newPool(t, 1, &fakeChecker{panicOn: 1}, &fakeProcessor{}, nil)
		pool.Start()
		pool.Submit(job(1)) // panics and logs through the discard logger
		synctest.Wait()
		pool.Close()
		pool.Wait()
	})
}
