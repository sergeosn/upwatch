package scheduler

import (
	"context"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/sergeosn/upwatch/internal/clock"
)

// recordingObserver records every observed value.
type recordingObserver struct {
	mu     sync.Mutex
	values []float64
}

func (o *recordingObserver) Observe(v float64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.values = append(o.values, v)
}

func (o *recordingObserver) observed() []float64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.values)
}

func newCounter(name string) prometheus.Counter {
	return prometheus.NewCounter(prometheus.CounterOpts{Name: name})
}

func newGauge(name string) prometheus.Gauge {
	return prometheus.NewGauge(prometheus.GaugeOpts{Name: name})
}

func TestSchedulerMetrics(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		// Jobs were due 0 s, 1.5 s and 3 s before the claim; one earlier than
		// its claim time would be clamped to 0.
		dueBefore := []time.Duration{0, 1500 * time.Millisecond, 3 * time.Second, -time.Second}
		src := &fakeSource{claim: func(_ context.Context, now time.Time, limit int) ([]Job, error) {
			jobs := make([]Job, 0, limit)
			for i := range min(limit, len(dueBefore)) {
				j := job(int64(i + 1))
				j.ClaimedAt, j.DueAt = now, now.Add(-dueBefore[i])
				jobs = append(jobs, j)
			}
			return jobs, nil
		}}
		pool := &fakePool{free: 4}
		lag := &recordingObserver{}
		m := Metrics{Lag: lag, Claimed: newCounter("claimed"), SkippedTicks: newCounter("skipped")}
		s, err := New(Config{Source: src, Pool: pool, Tick: testTick, Clock: clock.NewFake(claimTime), Metrics: m})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		step, stop := run(t, s)

		step()
		if got := testutil.ToFloat64(m.Claimed); got != 4 {
			t.Errorf("claimed_total = %v, want 4", got)
		}
		if got, want := lag.observed(), []float64{0, 1.5, 3, 0}; !slices.Equal(got, want) {
			t.Errorf("lag observations = %v, want %v", got, want)
		}
		if got := testutil.ToFloat64(m.SkippedTicks); got != 0 {
			t.Errorf("skipped_ticks_total = %v, want 0", got)
		}

		pool.setFree(0)
		step()
		step()
		if got := testutil.ToFloat64(m.SkippedTicks); got != 2 {
			t.Errorf("skipped_ticks_total = %v, want 2", got)
		}
		if got := testutil.ToFloat64(m.Claimed); got != 4 {
			t.Errorf("claimed_total after skipped ticks = %v, want 4", got)
		}
		if err := stop(); err != nil {
			t.Fatalf("Run: %v", err)
		}
	})
}

func TestSchedulerMetricsClaimErrorCountsNothing(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		src := &fakeSource{claim: func(context.Context, time.Time, int) ([]Job, error) {
			return nil, context.DeadlineExceeded
		}}
		lag := &recordingObserver{}
		m := Metrics{Lag: lag, Claimed: newCounter("claimed"), SkippedTicks: newCounter("skipped")}
		s, err := New(Config{Source: src, Pool: &fakePool{free: 2}, Tick: testTick, Clock: clock.NewFake(claimTime), Metrics: m})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		step, stop := run(t, s)
		step()
		if got := testutil.ToFloat64(m.Claimed); got != 0 {
			t.Errorf("claimed_total = %v, want 0", got)
		}
		if got := testutil.ToFloat64(m.SkippedTicks); got != 0 {
			t.Errorf("skipped_ticks_total = %v, want 0", got)
		}
		if got := lag.observed(); len(got) != 0 {
			t.Errorf("lag observations = %v, want none", got)
		}
		if err := stop(); err != nil {
			t.Fatalf("Run: %v", err)
		}
	})
}

func TestPoolMetrics(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := &fakeChecker{gate: make(chan struct{}), panicOn: 13}
		m := PoolMetrics{Busy: newGauge("busy"), Total: newGauge("total"), Panics: newCounter("panics")}
		pool, err := NewPool(PoolConfig{Workers: 3, Checker: c, Processor: &fakeProcessor{}, Metrics: m})
		if err != nil {
			t.Fatalf("NewPool: %v", err)
		}
		if got := testutil.ToFloat64(m.Total); got != 3 {
			t.Errorf("workers_total = %v, want 3", got)
		}
		if got := testutil.ToFloat64(m.Busy); got != 0 {
			t.Errorf("workers_busy before start = %v, want 0", got)
		}

		// Queued jobs are not busy until a worker runs them.
		pool.Submit(job(1))
		pool.Submit(job(2))
		synctest.Wait()
		if got := testutil.ToFloat64(m.Busy); got != 0 {
			t.Errorf("workers_busy with queued jobs only = %v, want 0", got)
		}

		pool.Start()
		synctest.Wait()
		if got := testutil.ToFloat64(m.Busy); got != 2 {
			t.Errorf("workers_busy with 2 running checks = %v, want 2", got)
		}

		close(c.gate)
		synctest.Wait()
		if got := testutil.ToFloat64(m.Busy); got != 0 {
			t.Errorf("workers_busy after checks finished = %v, want 0", got)
		}

		// A recovered panic is counted and frees the worker.
		pool.Submit(job(13))
		synctest.Wait()
		if got := testutil.ToFloat64(m.Panics); got != 1 {
			t.Errorf("panics = %v, want 1", got)
		}
		if got := testutil.ToFloat64(m.Busy); got != 0 {
			t.Errorf("workers_busy after panic = %v, want 0", got)
		}

		pool.Close()
		pool.Wait()
	})
}

func TestMetricsZeroValueIsSafe(t *testing.T) {
	t.Parallel()

	sm := Metrics{}.withDefaults()
	sm.Lag.Observe(1)
	sm.Claimed.Inc()
	sm.SkippedTicks.Inc()

	pm := PoolMetrics{}.withDefaults()
	pm.Busy.Inc()
	pm.Total.Set(1)
	pm.Panics.Inc()
}
