package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
)

// PoolMetrics are the worker pool's metrics (SPEC §10). A nil field is
// replaced by an unregistered collector, so the zero value records nothing
// visible.
type PoolMetrics struct {
	Busy  prometheus.Gauge // upwatch_workers_busy: workers running a check
	Total prometheus.Gauge // upwatch_workers_total: WORKER_COUNT
	// Panics counts recovered worker panics; wired to
	// upwatch_result_store_errors_total, since the result is lost.
	Panics prometheus.Counter
}

// withDefaults fills nil fields with unregistered collectors.
func (m PoolMetrics) withDefaults() PoolMetrics {
	if m.Busy == nil {
		m.Busy = prometheus.NewGauge(prometheus.GaugeOpts{Name: "workers_busy"})
	}
	if m.Total == nil {
		m.Total = prometheus.NewGauge(prometheus.GaugeOpts{Name: "workers_total"})
	}
	if m.Panics == nil {
		m.Panics = prometheus.NewCounter(prometheus.CounterOpts{Name: "result_store_errors_total"})
	}
	return m
}

// PoolConfig configures a Pool.
type PoolConfig struct {
	Workers   int             // WORKER_COUNT; must be ≥ 1
	Checker   Checker         // runs each job's check
	Processor ResultProcessor // persists each finished check
	// Logger receives the pool's log lines; it should already carry
	// component=worker (NFR-11). nil discards logs.
	Logger *slog.Logger
	// Metrics receives the pool's metrics; the zero value records nothing.
	Metrics PoolMetrics
}

// Pool runs checks on a fixed number of worker goroutines (SPEC §5.1).
//
// Jobs wait in a buffered queue of capacity Workers. Submit never blocks: it
// accepts a job only while Free() > 0, so the queue can never overflow.
//
// Checks run under a context owned by the pool, not by the caller: in-flight
// checks keep running after shutdown starts until they finish or
// CancelInFlight is called (SPEC §12.2 step 3).
//
// Lifecycle: NewPool, Start, any number of Submit/Free calls, then Close
// (stops intake, returns unstarted jobs), optionally CancelInFlight, and Wait.
type Pool struct {
	workers   int
	checker   Checker
	processor ResultProcessor
	logger    *slog.Logger
	metrics   PoolMetrics

	jobs      chan Job
	checkCtx  context.Context // pool-owned lifetime of in-flight checks; cancelled only by CancelInFlight or Wait
	cancelRun context.CancelFunc

	mu       sync.Mutex
	inFlight int // queued + running jobs
	started  bool
	closed   bool

	wg sync.WaitGroup
}

// NewPool validates cfg and returns a pool whose workers are not yet running.
func NewPool(cfg PoolConfig) (*Pool, error) {
	if cfg.Workers < 1 {
		return nil, fmt.Errorf("scheduler: pool needs at least 1 worker, got %d", cfg.Workers)
	}
	if cfg.Checker == nil {
		return nil, errors.New("scheduler: pool needs a checker")
	}
	if cfg.Processor == nil {
		return nil, errors.New("scheduler: pool needs a result processor")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	// Deliberately not derived from any caller context: a shutdown signal must
	// not abort in-flight checks (SPEC §12.2 step 3).
	checkCtx, cancel := context.WithCancel(context.Background())
	m := cfg.Metrics.withDefaults()
	m.Total.Set(float64(cfg.Workers))
	return &Pool{
		workers:   cfg.Workers,
		checker:   cfg.Checker,
		processor: cfg.Processor,
		logger:    logger,
		metrics:   m,
		jobs:      make(chan Job, cfg.Workers),
		checkCtx:  checkCtx,
		cancelRun: cancel,
	}, nil
}

// Start launches the worker goroutines. Calls after the first are no-ops.
func (p *Pool) Start() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.started {
		return
	}
	p.started = true
	for range p.workers {
		p.wg.Go(p.work)
	}
}

// Free returns the number of jobs the pool can accept right now:
// workers − busy − queued. It is 0 after Close.
func (p *Pool) Free() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return 0
	}
	return p.workers - p.inFlight
}

// Submit queues j and reports whether it was accepted. It never blocks; it
// returns false when the pool has no free capacity or is closed.
func (p *Pool) Submit(j Job) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.inFlight >= p.workers {
		return false
	}
	select {
	case p.jobs <- j:
		p.inFlight++
		return true
	default: // unreachable while inFlight < workers = cap(jobs); kept so Submit can never block
		return false
	}
}

// Close stops intake and returns the jobs that were queued but not started,
// in submission order. Running checks continue. Calls after the first return nil.
func (p *Pool) Close() []Job {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	p.closed = true
	// Workers may receive concurrently, so drain without blocking.
	var unstarted []Job
drain:
	for {
		select {
		case j := <-p.jobs:
			unstarted = append(unstarted, j)
			p.inFlight--
		default:
			break drain
		}
	}
	close(p.jobs)
	return unstarted
}

// CancelInFlight cancels the context of running checks. Their results are
// discarded, never stored (FR-33 AC3).
func (p *Pool) CancelInFlight() { p.cancelRun() }

// Wait blocks until every worker has exited, which happens after Close once
// the running checks are done. It releases the pool's context.
func (p *Pool) Wait() {
	p.wg.Wait()
	p.cancelRun()
}

func (p *Pool) work() {
	for j := range p.jobs {
		p.run(j)
	}
}

// run executes one job. A panic is recovered and logged so the worker keeps
// serving jobs (SPEC §12.3).
func (p *Pool) run(j Job) {
	siteID := j.Target.SiteID
	p.metrics.Busy.Inc()
	defer func() {
		p.metrics.Busy.Dec()
		if v := recover(); v != nil {
			p.metrics.Panics.Inc()
			p.logger.Error("worker panic recovered",
				"site_id", siteID, "panic", fmt.Sprint(v), "stack", string(debug.Stack()))
		}
		p.mu.Lock()
		p.inFlight--
		p.mu.Unlock()
	}()

	r, err := p.checker.Check(p.checkCtx, j.Target)
	if err != nil {
		// Only a cancelled context yields an error; the result must not be stored (FR-33 AC3).
		p.logger.Debug("check cancelled, result discarded", "site_id", siteID, "error", err)
		return
	}
	if err := p.processor.Process(p.checkCtx, r); err != nil {
		p.logger.Error("processing check result failed", "site_id", siteID, "error", err)
	}
}
