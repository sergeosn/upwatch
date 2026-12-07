package scheduler

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sergeosn/upwatch/internal/clock"
)

const testTick = time.Second

var claimTime = time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

type claimCall struct {
	now   time.Time
	limit int
}

type releaseCall struct {
	ids         []int64
	at          time.Time
	ctxErr      error     // ctx.Err() when Release was called
	deadline    time.Time // ctx deadline; zero if none
	calledAtNow time.Time
}

// fakeSource is a JobSource whose ClaimDue answers come from claim.
type fakeSource struct {
	claim      func(ctx context.Context, now time.Time, limit int) ([]Job, error)
	releaseErr error

	mu       sync.Mutex
	claims   []claimCall
	releases []releaseCall
}

func (s *fakeSource) ClaimDue(ctx context.Context, now time.Time, limit int) ([]Job, error) {
	s.mu.Lock()
	s.claims = append(s.claims, claimCall{now: now, limit: limit})
	s.mu.Unlock()
	if s.claim == nil {
		return nil, nil
	}
	return s.claim(ctx, now, limit)
}

func (s *fakeSource) Release(ctx context.Context, ids []int64, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	dl, _ := ctx.Deadline()
	s.releases = append(s.releases, releaseCall{
		ids: slices.Clone(ids), at: at, ctxErr: ctx.Err(), deadline: dl, calledAtNow: time.Now(),
	})
	return s.releaseErr
}

func (s *fakeSource) claimCalls() []claimCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.claims)
}

func (s *fakeSource) releaseCalls() []releaseCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.releases)
}

// claimN returns a claim func handing out limit fresh jobs, ids counting from 1.
func claimN() func(context.Context, time.Time, int) ([]Job, error) {
	var next int64
	return func(_ context.Context, now time.Time, limit int) ([]Job, error) {
		jobs := make([]Job, 0, limit)
		for range limit {
			next++
			j := job(next)
			j.ClaimedAt = now
			jobs = append(jobs, j)
		}
		return jobs, nil
	}
}

// fakePool reports a settable Free() and records submissions.
type fakePool struct {
	mu        sync.Mutex
	free      int
	reject    bool
	submitted []Job
	unstarted []Job
	closed    int
}

func (p *fakePool) Free() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.free
}

func (p *fakePool) setFree(n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.free = n
}

func (p *fakePool) Submit(j Job) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.reject {
		return false
	}
	p.submitted = append(p.submitted, j)
	return true
}

func (p *fakePool) Close() []Job {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed++
	return p.unstarted
}

func (p *fakePool) submittedIDs() []int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return jobIDs(p.submitted)
}

func newScheduler(t *testing.T, src JobSource, pool workerPool, logs *logBuffer) *Scheduler {
	t.Helper()
	cfg := Config{Source: src, Pool: pool, Tick: testTick, Clock: clock.NewFake(claimTime)}
	if logs != nil {
		cfg.Logger = slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

// run starts s.Run in the bubble and parks the test half a tick off the tick
// boundaries, so step never races the ticker. The returned stop cancels Run
// and returns its error.
func run(t *testing.T, s *Scheduler) (step func(), stop func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	time.Sleep(testTick / 2)
	synctest.Wait()
	step = func() {
		time.Sleep(testTick)
		synctest.Wait()
	}
	stop = func() error {
		cancel()
		return <-done
	}
	return step, stop
}

func countLogs(t *testing.T, logs *logBuffer, level, msg string) int {
	t.Helper()
	var n int
	for _, l := range logs.lines(t) {
		if l["level"] == level && l["msg"] == msg {
			n++
		}
	}
	return n
}

func TestNewValidation(t *testing.T) {
	t.Parallel()
	src, pool := &fakeSource{}, &fakePool{}
	tests := []struct {
		name string
		cfg  Config
	}{
		{"nil source", Config{Pool: pool, Tick: time.Second}},
		{"nil pool", Config{Source: src, Tick: time.Second}},
		{"zero tick", Config{Source: src, Pool: pool}},
		{"negative tick", Config{Source: src, Pool: pool, Tick: -time.Second}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if _, err := New(tt.cfg); err == nil {
				t.Fatal("New: want error, got nil")
			}
		})
	}

	s, err := New(Config{Source: src, Pool: pool, Tick: time.Second})
	if err != nil {
		t.Fatalf("New with defaults: %v", err)
	}
	if s.clock == nil || s.logger == nil || s.releaseTimeout != DefaultReleaseTimeout {
		t.Fatalf("defaults not applied: clock=%v logger=%v releaseTimeout=%v", s.clock, s.logger, s.releaseTimeout)
	}
}

func TestSchedulerClaimsUpToFreeWorkers(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		src := &fakeSource{claim: claimN()}
		pool := &fakePool{free: 3}
		step, stop := run(t, newScheduler(t, src, pool, nil))

		if got := src.claimCalls(); len(got) != 0 {
			t.Fatalf("claimed before the first tick: %v", got)
		}
		step()
		pool.setFree(2)
		step()

		claims := src.claimCalls()
		if len(claims) != 2 {
			t.Fatalf("claims = %d, want 2", len(claims))
		}
		for i, want := range []int{3, 2} {
			if claims[i].limit != want {
				t.Errorf("claim %d limit = %d, want %d (= free workers)", i, claims[i].limit, want)
			}
			if !claims[i].now.Equal(claimTime) {
				t.Errorf("claim %d now = %v, want clock time %v", i, claims[i].now, claimTime)
			}
		}
		if got := pool.submittedIDs(); !slices.Equal(got, []int64{1, 2, 3, 4, 5}) {
			t.Fatalf("submitted = %v, want [1 2 3 4 5]", got)
		}
		if err := stop(); err != nil {
			t.Fatalf("Run: %v", err)
		}
	})
}

func TestSchedulerSkipsTickWhenNoWorkerIsFree(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		src := &fakeSource{claim: claimN()}
		pool := &fakePool{free: 0}
		step, stop := run(t, newScheduler(t, src, pool, nil))

		for range 5 {
			step()
		}
		if got := src.claimCalls(); len(got) != 0 {
			t.Fatalf("ClaimDue called with no free worker: %v (FR-10 AC3)", got)
		}

		pool.setFree(1) // a worker frees up: due sites are claimed on a later tick
		step()
		if got := src.claimCalls(); len(got) != 1 || got[0].limit != 1 {
			t.Fatalf("claims after a worker freed up = %v, want one with limit 1", got)
		}
		if err := stop(); err != nil {
			t.Fatalf("Run: %v", err)
		}
	})
}

func TestSchedulerClaimErrorLogsOncePerTick(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var down atomic.Bool // the DB is unreachable while set
		down.Store(true)
		ok := claimN()
		src := &fakeSource{claim: func(ctx context.Context, now time.Time, limit int) ([]Job, error) {
			if down.Load() {
				return nil, errors.New("connection refused")
			}
			return ok(ctx, now, limit)
		}}
		pool := &fakePool{free: 2}
		logs := &logBuffer{}
		step, stop := run(t, newScheduler(t, src, pool, logs))

		const failedTicks = 3
		for range failedTicks {
			step()
		}
		if got := countLogs(t, logs, "ERROR", "claiming due sites failed"); got != failedTicks {
			t.Fatalf("ERROR lines = %d after %d failed ticks, want one per tick (NFR-6)", got, failedTicks)
		}
		if got := len(logs.lines(t)); got != failedTicks {
			t.Fatalf("log lines = %d, want exactly %d", got, failedTicks)
		}
		if got := pool.submittedIDs(); len(got) != 0 {
			t.Fatalf("jobs submitted while claims failed: %v", got)
		}

		down.Store(false) // DB is back: the loop recovers without a restart
		step()
		if got := pool.submittedIDs(); !slices.Equal(got, []int64{1, 2}) {
			t.Fatalf("submitted after recovery = %v, want [1 2]", got)
		}
		if got := countLogs(t, logs, "ERROR", "claiming due sites failed"); got != failedTicks {
			t.Fatalf("ERROR lines after recovery = %d, want %d", got, failedTicks)
		}
		if err := stop(); err != nil {
			t.Fatalf("Run: %v", err)
		}
	})
}

func TestSchedulerReleasesQueuedJobsOnStop(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		// A real pool whose workers are never started: claimed jobs stay queued.
		pool := newPool(t, 3, &fakeChecker{}, &fakeProcessor{}, nil)
		src := &fakeSource{claim: claimN()}
		logs := &logBuffer{}
		step, stop := run(t, newScheduler(t, src, pool, logs))

		step()
		if got := pool.Free(); got != 0 {
			t.Fatalf("Free() after claiming 3 jobs = %d, want 0", got)
		}
		if err := stop(); err != nil {
			t.Fatalf("Run: %v", err)
		}

		rel := src.releaseCalls()
		if len(rel) != 1 {
			t.Fatalf("Release calls = %d, want 1", len(rel))
		}
		if !slices.Equal(rel[0].ids, []int64{1, 2, 3}) {
			t.Errorf("released ids = %v, want [1 2 3]", rel[0].ids)
		}
		if !rel[0].at.Equal(claimTime) {
			t.Errorf("released at = %v, want ClaimedAt %v (FR-33 AC4)", rel[0].at, claimTime)
		}
		if rel[0].ctxErr != nil {
			t.Errorf("Release ran under a cancelled context: %v", rel[0].ctxErr)
		}
		if want := rel[0].calledAtNow.Add(DefaultReleaseTimeout); !rel[0].deadline.Equal(want) {
			t.Errorf("Release context deadline = %v, want %v (DefaultReleaseTimeout from the call)", rel[0].deadline, want)
		}
		if got := pool.Free(); got != 0 {
			t.Errorf("pool still accepts jobs after stop: Free() = %d", got)
		}
		if got := countLogs(t, logs, "INFO", "released unstarted jobs"); got != 1 {
			t.Errorf("INFO release lines = %d, want 1", got)
		}
		pool.Start()
		pool.Wait()
	})
}

func TestSchedulerReleaseGroupsByClaimedAt(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		t1, t2 := claimTime, claimTime.Add(time.Second)
		mk := func(id int64, at time.Time) Job { j := job(id); j.ClaimedAt = at; return j }
		pool := &fakePool{unstarted: []Job{mk(1, t1), mk(2, t2), mk(3, t1.In(time.FixedZone("X", 3600))), mk(4, t2)}}
		src := &fakeSource{}
		_, stop := run(t, newScheduler(t, src, pool, nil))
		if err := stop(); err != nil {
			t.Fatalf("Run: %v", err)
		}

		rel := src.releaseCalls()
		if len(rel) != 2 {
			t.Fatalf("Release calls = %d, want 2 (one per ClaimedAt)", len(rel))
		}
		want := []struct {
			at  time.Time
			ids []int64
		}{{t1, []int64{1, 3}}, {t2, []int64{2, 4}}}
		for i, w := range want {
			if !rel[i].at.Equal(w.at) || !slices.Equal(rel[i].ids, w.ids) {
				t.Errorf("release %d = (%v, %v), want (%v, %v)", i, rel[i].at, rel[i].ids, w.at, w.ids)
			}
		}
	})
}

func TestSchedulerStopWithNothingQueued(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		pool := &fakePool{free: 1}
		src := &fakeSource{}
		_, stop := run(t, newScheduler(t, src, pool, nil))
		if err := stop(); err != nil {
			t.Fatalf("Run: %v", err)
		}
		if pool.closed != 1 {
			t.Fatalf("pool Close calls = %d, want 1", pool.closed)
		}
		if got := src.releaseCalls(); len(got) != 0 {
			t.Fatalf("Release called with nothing queued: %v", got)
		}
	})
}

func TestSchedulerReleaseErrorIsReturnedAndLogged(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dbErr := errors.New("db down")
		j := job(7)
		j.ClaimedAt = claimTime
		pool := &fakePool{unstarted: []Job{j}}
		src := &fakeSource{releaseErr: dbErr}
		logs := &logBuffer{}
		_, stop := run(t, newScheduler(t, src, pool, logs))

		err := stop()
		if !errors.Is(err, dbErr) {
			t.Fatalf("Run = %v, want wrapped %v", err, dbErr)
		}
		if got := countLogs(t, logs, "ERROR", "releasing unstarted jobs failed"); got != 1 {
			t.Fatalf("ERROR release lines = %d, want 1", got)
		}
	})
}

func TestSchedulerClaimCancelledByShutdownIsNotLogged(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		claiming := make(chan struct{})
		src := &fakeSource{claim: func(ctx context.Context, _ time.Time, _ int) ([]Job, error) {
			close(claiming)
			<-ctx.Done()
			return nil, ctx.Err()
		}}
		logs := &logBuffer{}
		pool := &fakePool{free: 1}
		s := newScheduler(t, src, pool, logs)

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- s.Run(ctx) }()
		<-claiming
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Run: %v", err)
		}
		if got := countLogs(t, logs, "ERROR", "claiming due sites failed"); got != 0 {
			t.Fatalf("a claim aborted by shutdown was logged as a failure (%d lines)", got)
		}
	})
}

func TestSchedulerReleasesJobsThePoolRejects(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		src := &fakeSource{claim: claimN()}
		pool := &fakePool{free: 2, reject: true}
		logs := &logBuffer{}
		step, stop := run(t, newScheduler(t, src, pool, logs))

		step()
		rel := src.releaseCalls()
		if len(rel) != 1 || !slices.Equal(rel[0].ids, []int64{1, 2}) || !rel[0].at.Equal(claimTime) {
			t.Fatalf("Release calls = %+v, want ids [1 2] at %v", rel, claimTime)
		}
		if got := countLogs(t, logs, "ERROR", "pool rejected claimed jobs, releasing them"); got != 1 {
			t.Fatalf("rejection ERROR lines = %d, want 1", got)
		}

		src.mu.Lock()
		src.releaseErr = errors.New("db down")
		src.mu.Unlock()
		step()
		if got := countLogs(t, logs, "ERROR", "releasing rejected jobs failed"); got != 1 {
			t.Fatalf("rejected-release ERROR lines = %d, want 1", got)
		}
		if err := stop(); err != nil {
			t.Fatalf("Run: %v", err)
		}
	})
}

// scriptedClock returns its times in order and then repeats the last one.
type scriptedClock struct {
	mu    sync.Mutex
	times []time.Time
}

func (c *scriptedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.times[0]
	if len(c.times) > 1 {
		c.times = c.times[1:]
	}
	return now
}

func TestTickTime(t *testing.T) {
	t.Parallel()
	start := claimTime
	tests := []struct {
		name string
		now  time.Time
		want time.Time
	}{
		{"at start", start, start},
		{"on a tick", start.Add(3 * testTick), start.Add(3 * testTick)},
		{"just after a tick", start.Add(2*testTick + time.Microsecond), start.Add(2 * testTick)},
		{"just before a tick", start.Add(2*testTick - time.Microsecond), start.Add(testTick)},
		{"clock moved backwards", start.Add(-testTick / 2), start.Add(-testTick / 2)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tickTime(start, tt.now, testTick); !got.Equal(tt.want) {
				t.Errorf("tickTime(start, start%+v) = start%+v, want start%+v",
					tt.now.Sub(start), got.Sub(start), tt.want.Sub(start))
			}
		})
	}
}

// FR-10 AC4: the claim time is the tick's own time, however late the tick
// runs, so next_check_at = claim time + interval stays on the tick grid.
func TestSchedulerClaimsAtTickTime(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		start := claimTime
		clk := &scriptedClock{times: []time.Time{
			start, // read by Run before the ticker starts
			start.Add(testTick + 3*testTick/10),
			start.Add(2*testTick + time.Microsecond),
			start.Add(4*testTick - time.Microsecond), // just under a tick late
		}}
		src := &fakeSource{claim: claimN()}
		pool := &fakePool{free: 1}
		s, err := New(Config{Source: src, Pool: pool, Tick: testTick, Clock: clk})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		step, stop := run(t, s)
		step()
		step()
		step()
		if err := stop(); err != nil {
			t.Fatalf("Run: %v", err)
		}

		claims := src.claimCalls()
		want := []time.Time{start.Add(testTick), start.Add(2 * testTick), start.Add(3 * testTick)}
		if len(claims) != len(want) {
			t.Fatalf("claims = %d, want %d", len(claims), len(want))
		}
		for i, w := range want {
			if !claims[i].now.Equal(w) {
				t.Errorf("claim %d at start%+v, want start%+v", i, claims[i].now.Sub(start), w.Sub(start))
			}
		}
	})
}
