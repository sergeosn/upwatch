package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/sergeosn/upwatch/internal/clock"
)

// DefaultReleaseTimeout bounds the Release calls made when the scheduler stops.
const DefaultReleaseTimeout = 5 * time.Second

// workerPool is the part of *Pool the scheduler uses (consumer-side interface).
type workerPool interface {
	Free() int
	Submit(Job) bool
	Close() []Job
}

// Metrics are the scheduler's metrics (SPEC §10). A nil field is replaced by
// an unregistered collector, so the zero value records nothing visible.
type Metrics struct {
	Lag          prometheus.Observer // upwatch_scheduler_lag_seconds: claim time − DueAt
	Claimed      prometheus.Counter  // upwatch_scheduler_claimed_total
	SkippedTicks prometheus.Counter  // upwatch_scheduler_skipped_ticks_total
}

// withDefaults fills nil fields with unregistered collectors.
func (m Metrics) withDefaults() Metrics {
	if m.Lag == nil {
		m.Lag = prometheus.NewHistogram(prometheus.HistogramOpts{Name: "scheduler_lag_seconds"})
	}
	if m.Claimed == nil {
		m.Claimed = prometheus.NewCounter(prometheus.CounterOpts{Name: "scheduler_claimed_total"})
	}
	if m.SkippedTicks == nil {
		m.SkippedTicks = prometheus.NewCounter(prometheus.CounterOpts{Name: "scheduler_skipped_ticks_total"})
	}
	return m
}

// Config configures a Scheduler.
type Config struct {
	Source JobSource     // claims and releases due sites
	Pool   workerPool    // runs the claimed jobs; usually *Pool
	Tick   time.Duration // SCHEDULER_TICK; must be > 0
	// Clock supplies the claim time; nil means clock.Real().
	Clock clock.Clock
	// Logger receives the scheduler's log lines; it should already carry
	// component=scheduler (NFR-11). nil discards logs.
	Logger *slog.Logger
	// ReleaseTimeout bounds releasing unstarted jobs on stop; 0 means
	// DefaultReleaseTimeout.
	ReleaseTimeout time.Duration
	// Metrics receives the scheduler's metrics; the zero value records nothing.
	Metrics Metrics
}

// Scheduler claims due sites every tick, up to the number of free workers,
// and hands them to the worker pool (SPEC §8.2, FR-10).
type Scheduler struct {
	src            JobSource
	pool           workerPool
	tick           time.Duration
	clock          clock.Clock
	logger         *slog.Logger
	releaseTimeout time.Duration
	metrics        Metrics
}

// New validates cfg and returns a Scheduler.
func New(cfg Config) (*Scheduler, error) {
	if cfg.Source == nil {
		return nil, errors.New("scheduler: needs a job source")
	}
	if cfg.Pool == nil {
		return nil, errors.New("scheduler: needs a worker pool")
	}
	if cfg.Tick <= 0 {
		return nil, fmt.Errorf("scheduler: tick must be positive, got %v", cfg.Tick)
	}
	clk := cfg.Clock
	if clk == nil {
		clk = clock.Real()
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	rt := cfg.ReleaseTimeout
	if rt <= 0 {
		rt = DefaultReleaseTimeout
	}
	return &Scheduler{
		src:            cfg.Source,
		pool:           cfg.Pool,
		tick:           cfg.Tick,
		clock:          clk,
		logger:         logger,
		releaseTimeout: rt,
		metrics:        cfg.Metrics.withDefaults(),
	}, nil
}

// Run ticks every Tick until ctx is done. Each tick claims at most Free() due
// sites and submits them to the pool; with no free worker the tick is skipped
// (FR-10 AC3). A failed claim is logged once and retried on the next tick
// (NFR-6).
//
// When ctx is done, Run closes the pool's intake and releases the jobs that
// were claimed but not started, resetting next_check_at to their claim time
// (FR-33 AC4). It returns the release error, if any, after every group has
// been attempted.
//
// The claim time passed to ClaimDue is the tick's own time on a grid that
// starts when Run is called (see tickTime), not the moment the tick ran.
func (s *Scheduler) Run(ctx context.Context) error {
	// Read before the ticker starts, so every tick fires at or after
	// start + k·tick on the clock and tickTime maps it to tick k.
	start := s.clock.Now()
	t := time.NewTicker(s.tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return s.stop(ctx)
		case <-t.C:
			s.runTick(ctx, tickTime(start, s.clock.Now(), s.tick))
		}
	}
}

// tickTime returns the claim time of the tick running at now: the latest
// point start + k·tick not after now. Claiming at the tick's own time rather
// than at now keeps next_check_at = claim time + interval on the tick grid,
// so a site with an interval that is a multiple of the tick is due exactly
// on a later tick; with now, the few milliseconds each tick runs late would
// push it to the tick after (FR-10 AC4). A clock that moved backwards gives
// now.
func tickTime(start, now time.Time, tick time.Duration) time.Time {
	elapsed := now.Sub(start)
	if elapsed < 0 {
		return now
	}
	return start.Add(elapsed - elapsed%tick)
}

// runTick performs one claim-and-submit round with claim time now.
func (s *Scheduler) runTick(ctx context.Context, now time.Time) {
	free := s.pool.Free()
	if free <= 0 {
		s.metrics.SkippedTicks.Inc()
		s.logger.Debug("no free worker, tick skipped")
		return
	}
	jobs, err := s.src.ClaimDue(ctx, now, free)
	if err != nil {
		if ctx.Err() != nil {
			return // shutting down; not a DB failure
		}
		s.logger.Error("claiming due sites failed", "error", err)
		return
	}
	s.metrics.Claimed.Add(float64(len(jobs)))
	var rejected []Job
	for _, j := range jobs {
		s.metrics.Lag.Observe(max(j.ClaimedAt.Sub(j.DueAt), 0).Seconds())
		if !s.pool.Submit(j) {
			rejected = append(rejected, j)
		}
	}
	if len(rejected) > 0 {
		// Cannot happen while the scheduler is the pool's only producer;
		// handled so a claimed site is never left unchecked for a full interval.
		s.logger.Error("pool rejected claimed jobs, releasing them", "count", len(rejected))
		if err := s.release(ctx, rejected); err != nil {
			s.logger.Error("releasing rejected jobs failed", "error", err)
		}
	}
}

// stop closes the pool's intake and releases the unstarted jobs.
func (s *Scheduler) stop(ctx context.Context) error {
	unstarted := s.pool.Close()
	if len(unstarted) == 0 {
		return nil
	}
	if err := s.release(ctx, unstarted); err != nil {
		s.logger.Error("releasing unstarted jobs failed", "count", len(unstarted), "error", err)
		return err
	}
	s.logger.Info("released unstarted jobs", "count", len(unstarted))
	return nil
}

// release resets next_check_at of jobs to their ClaimedAt, one Release call
// per distinct ClaimedAt. It runs under a short context detached from ctx's
// cancellation, so it works while the caller is shutting down.
func (s *Scheduler) release(ctx context.Context, jobs []Job) error {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.releaseTimeout)
	defer cancel()

	var errs []error
	for _, g := range groupByClaimedAt(jobs) {
		if err := s.src.Release(rctx, g.ids, g.at); err != nil {
			errs = append(errs, fmt.Errorf("scheduler: release %d sites claimed at %s: %w",
				len(g.ids), g.at.Format(time.RFC3339Nano), err))
		}
	}
	return errors.Join(errs...)
}

type releaseGroup struct {
	at  time.Time
	ids []int64
}

// groupByClaimedAt groups site ids by claim time, in order of first appearance.
func groupByClaimedAt(jobs []Job) []releaseGroup {
	var groups []releaseGroup
	idx := map[int64]int{} // keyed by instant, so equal times in other zones share a group
	for _, j := range jobs {
		key := j.ClaimedAt.UnixNano()
		i, ok := idx[key]
		if !ok {
			i = len(groups)
			idx[key] = i
			groups = append(groups, releaseGroup{at: j.ClaimedAt})
		}
		groups[i].ids = append(groups[i].ids, j.Target.SiteID)
	}
	return groups
}
