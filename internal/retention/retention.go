// Package retention periodically deletes old checks and delivered or failed
// notifications (FR-30).
package retention

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/sergeosn/upwatch/internal/clock"
	"github.com/sergeosn/upwatch/internal/metrics"
)

// Store deletes expired rows (SPEC §5.2); *postgres.Store implements it.
// Each call deletes at most batch rows older than t in one transaction and
// returns the number of rows deleted.
type Store interface {
	DeleteChecksBefore(ctx context.Context, t time.Time, batch int) (int64, error)
	DeleteNotificationsBefore(ctx context.Context, t time.Time, batch int) (int64, error)
}

// Metrics are the job's metrics (SPEC §10). A nil field is replaced by an
// unregistered collector, so the zero value records nothing visible.
type Metrics struct {
	// Deleted is upwatch_retention_deleted_total{table}.
	Deleted *prometheus.CounterVec
}

func (m Metrics) withDefaults() Metrics {
	if m.Deleted == nil {
		m.Deleted = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "retention_deleted_total"},
			[]string{"table"})
	}
	return m
}

// Config configures a Job (SPEC §11: RETENTION, RETENTION_INTERVAL,
// RETENTION_BATCH).
type Config struct {
	Store Store
	// Retention is how long rows are kept; 0 disables the job (FR-30 AC2).
	Retention time.Duration
	// Interval is the time between two deletion passes; must be positive
	// unless Retention is 0.
	Interval time.Duration
	// Batch is the maximum number of rows deleted per transaction; must be
	// positive unless Retention is 0.
	Batch int

	// Clock supplies "now"; nil means clock.Real().
	Clock clock.Clock
	// Logger should already carry component=retention (NFR-11); nil discards
	// logs.
	Logger *slog.Logger
	// Metrics receives the job's metrics; the zero value records nothing.
	Metrics Metrics
}

// Job deletes expired rows every Interval. Run it in a single goroutine.
type Job struct {
	store     Store
	retention time.Duration
	interval  time.Duration
	batch     int
	clock     clock.Clock
	logger    *slog.Logger
	metrics   Metrics
}

// New validates cfg and returns a Job.
func New(cfg Config) (*Job, error) {
	if cfg.Store == nil {
		return nil, errors.New("retention: job needs a store")
	}
	if cfg.Retention < 0 {
		return nil, fmt.Errorf("retention: retention must not be negative, got %v", cfg.Retention)
	}
	if cfg.Retention > 0 {
		if cfg.Interval <= 0 {
			return nil, fmt.Errorf("retention: interval must be positive, got %v", cfg.Interval)
		}
		if cfg.Batch <= 0 {
			return nil, fmt.Errorf("retention: batch must be positive, got %d", cfg.Batch)
		}
	}
	clk := cfg.Clock
	if clk == nil {
		clk = clock.Real()
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Job{
		store:     cfg.Store,
		retention: cfg.Retention,
		interval:  cfg.Interval,
		batch:     cfg.Batch,
		clock:     clk,
		logger:    logger,
		metrics:   cfg.Metrics.withDefaults(),
	}, nil
}

// Run deletes expired rows once at start and then every Interval until ctx is
// done. With Retention 0 it returns immediately (FR-30 AC2). ctx is checked
// between batches; a batch in progress when ctx is done is completed, so its
// transaction is never interrupted (SPEC §12.2 step 5). Store errors are
// logged and the pass is retried at the next interval (SPEC §12.3).
func (j *Job) Run(ctx context.Context) {
	if j.retention == 0 {
		return
	}
	t := time.NewTimer(0)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		j.pass(ctx)
		t.Reset(j.interval)
	}
}

// table is one kind of expired rows and the store method that deletes them.
type table struct {
	name   string // metrics label and log attribute
	delete func(ctx context.Context, t time.Time, batch int) (int64, error)
}

// pass deletes expired checks and then expired notifications.
func (j *Job) pass(ctx context.Context) {
	cutoff := j.clock.Now().Add(-j.retention)
	attrs := make([]slog.Attr, 0, 3)
	attrs = append(attrs, slog.Time("before", cutoff))
	for _, tb := range []table{
		{metrics.TableChecks, j.store.DeleteChecksBefore},
		{metrics.TableNotifications, j.store.DeleteNotificationsBefore},
	} {
		n, err := j.deleteAll(ctx, cutoff, tb)
		attrs = append(attrs, slog.Int64(tb.name, n))
		if err != nil {
			j.logger.LogAttrs(ctx, slog.LevelError, "retention pass failed",
				slog.String("table", tb.name), slog.Int64("deleted", n), slog.String("error", err.Error()))
			return
		}
		if ctx.Err() != nil {
			return // stopping: the remaining tables wait for the next start
		}
	}
	j.logger.LogAttrs(ctx, slog.LevelInfo, "retention pass done", attrs...)
}

// deleteAll calls tb.delete until a batch deletes fewer than batch rows, ctx is
// done, or the store fails. It returns the number of rows deleted.
func (j *Job) deleteAll(ctx context.Context, cutoff time.Time, tb table) (int64, error) {
	// A batch runs to completion even when ctx is cancelled during it.
	bctx := context.WithoutCancel(ctx)
	var total int64
	for ctx.Err() == nil {
		n, err := tb.delete(bctx, cutoff, j.batch)
		if n > 0 {
			total += n
			j.metrics.Deleted.WithLabelValues(tb.name).Add(float64(n))
		}
		if err != nil {
			return total, fmt.Errorf("delete %s before %s: %w", tb.name, cutoff.Format(time.RFC3339), err)
		}
		if n < int64(j.batch) {
			break
		}
	}
	return total, nil
}
