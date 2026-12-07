package app

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/sergeosn/upwatch/internal/checker"
	"github.com/sergeosn/upwatch/internal/config"
	"github.com/sergeosn/upwatch/internal/httpapi"
	"github.com/sergeosn/upwatch/internal/monitor"
	"github.com/sergeosn/upwatch/internal/notify"
	"github.com/sergeosn/upwatch/internal/scheduler"
	"github.com/sergeosn/upwatch/internal/storage/postgres"
	"github.com/sergeosn/upwatch/internal/urlguard"
)

// maxHeaderBytes caps request headers (NFR-8).
const maxHeaderBytes = 16 << 10

// BuildInfo identifies the running binary; the CLI fills it from ldflags.
type BuildInfo struct {
	Version string
	Commit  string
	Date    string
}

// store is everything the application needs from storage; *postgres.Store
// implements it.
type store interface {
	scheduler.JobSource
	monitor.ResultStore
	httpapi.SiteRepository
	httpapi.HistoryRepository
	httpapi.Readiness
	Close()
}

var _ store = (*postgres.Store)(nil)

// Run starts the service as described in SPEC §12.1 and blocks until ctx is
// done or a component fails, then shuts down in the order of SPEC §12.2
// within cfg.ShutdownTimeout. It returns nil after a timely shutdown caused
// by ctx, an error wrapping ErrShutdownTimeout when the deadline was
// exceeded, and a wrapped error when startup or a component failed. Errors
// and log lines never contain the database password (NFR-9).
func Run(ctx context.Context, cfg config.Config, info BuildInfo, opts ...Option) error {
	o := defaultOptions()
	for _, opt := range opts {
		opt(&o)
	}

	// Step 2: logger and the startup line with a redacted config summary.
	base := NewLogger(o.logWriter, cfg.LogLevel, cfg.LogFormat)
	logger := componentLogger(base, componentApp)
	logger.LogAttrs(ctx, slog.LevelInfo, "starting",
		slog.String("version", info.Version),
		slog.String("commit", info.Commit),
		slog.String("date", info.Date),
		slog.Attr{Key: "config", Value: slog.GroupValue(cfg.Summary()...)})
	if cfg.SSRFAllowPrivate {
		logger.WarnContext(ctx, "SSRF guard disabled: checks may connect to internal addresses; use only in development and tests",
			slog.String("key", "SSRF_ALLOW_PRIVATE"))
	}

	// Step 3: connect, retrying until DB_CONNECT_TIMEOUT.
	st, err := o.connect(ctx, cfg, logger, o.clock)
	if err != nil {
		logger.ErrorContext(ctx, "connecting to the database failed", slog.String("error", err.Error()))
		return fmt.Errorf("app: %w", err)
	}
	closeStore := sync.OnceFunc(st.Close) // closed by the shutdown, or on a startup error
	defer closeStore()

	// Step 4: migrations.
	if cfg.MigrateOnStart {
		if err := migrate(ctx, cfg.DatabaseURL, logger); err != nil {
			logger.ErrorContext(ctx, "applying migrations failed", slog.String("error", err.Error()))
			return fmt.Errorf("app: %w", err)
		}
	}

	// Step 5: components.
	var ready atomic.Bool
	c, err := build(cfg, info, o, base, st, ready.Load)
	if err != nil {
		logger.ErrorContext(ctx, "building components failed", slog.String("error", err.Error()))
		return fmt.Errorf("app: %w", err)
	}

	// Step 6: bind first, so a bind error stops startup before anything runs.
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", cfg.HTTPAddr)
	if err != nil {
		c.pool.CancelInFlight() // never started; releases its context
		logger.ErrorContext(ctx, "binding the HTTP address failed",
			slog.String("addr", cfg.HTTPAddr), slog.String("error", err.Error()))
		return fmt.Errorf("app: listen on %s: %w", cfg.HTTPAddr, err)
	}

	// A failing component cancels runCtx with its error, which starts the
	// shutdown just like the caller's cancellation (SPEC §12.3).
	runCtx, stop := context.WithCancelCause(ctx)
	defer stop(nil)

	// The scheduler gets its own context so the shutdown decides when it
	// stops (SPEC §12.2 step 2).
	schedCtx, stopScheduler := context.WithCancel(context.WithoutCancel(ctx))
	defer stopScheduler()

	var schedWG, serverWG sync.WaitGroup
	c.pool.Start()
	schedWG.Go(func() {
		if err := c.scheduler.Run(schedCtx); err != nil {
			logger.ErrorContext(schedCtx, "scheduler stopped with an error", slog.String("error", err.Error()))
		}
	})
	serverWG.Go(func() {
		if err := c.server.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			logger.ErrorContext(runCtx, "HTTP server failed", slog.String("error", err.Error()))
			stop(fmt.Errorf("http server: %w", err))
		}
	})

	// Step 7: ready.
	ready.Store(true)
	logger.InfoContext(ctx, "started", slog.String("addr", ln.Addr().String()))
	if o.started != nil {
		o.started(ln.Addr())
	}

	<-runCtx.Done()
	var cause error
	if ctx.Err() == nil { // stopped by a failing component, not by the caller
		cause = context.Cause(runCtx)
	}
	shutdownErr := shutdownSteps{
		timeout:       cfg.ShutdownTimeout,
		logger:        logger,
		markNotReady:  func() { ready.Store(false) },
		stopScheduler: stopScheduler,
		waitScheduler: schedWG.Wait,
		pool:          c.pool,
		server:        c.server,
		waitServer:    serverWG.Wait,
		closeStore:    closeStore,
	}.run(ctx)
	return joinShutdown(cause, shutdownErr)
}

// components are the long-running parts built in SPEC §12.1 step 5.
type components struct {
	pool      *scheduler.Pool
	scheduler *scheduler.Scheduler
	server    *http.Server
}

// build creates the checker, processor, worker pool, scheduler and HTTP
// server. Nothing is started.
func build(cfg config.Config, info BuildInfo, o options, base *slog.Logger, st store, ready func() bool) (components, error) {
	chkCfg := checker.Config{
		UserAgent:    "upwatch/" + info.Version,
		MaxRedirects: cfg.CheckMaxRedirects,
		MaxBodyBytes: cfg.CheckMaxBodyBytes,
		Clock:        o.clock,
		Retries:      cfg.CheckRetries,
		RetryDelay:   cfg.CheckRetryDelay,
	}
	if !cfg.SSRFAllowPrivate {
		chkCfg.Blocked = urlguard.IsBlockedAddrPort // FR-14 dial-time guard
	}
	chk := checker.New(chkCfg)
	proc, err := monitor.NewProcessor(monitor.ProcessorConfig{
		Store: st,
		Policy: monitor.Policy{
			FailureThreshold:  cfg.FailureThreshold,
			RecoveryThreshold: cfg.RecoveryThreshold,
			FlapThreshold:     cfg.FlapThreshold,
			FlapWindow:        cfg.FlapWindow,
		},
		Render: notify.Render,
		Logger: componentLogger(base, componentMonitor),
	})
	if err != nil {
		return components{}, fmt.Errorf("build processor: %w", err)
	}
	pool, err := scheduler.NewPool(scheduler.PoolConfig{
		Workers:   cfg.WorkerCount,
		Checker:   chk,
		Processor: proc,
		Logger:    componentLogger(base, componentWorker),
	})
	if err != nil {
		return components{}, fmt.Errorf("build worker pool: %w", err)
	}
	sched, err := scheduler.New(scheduler.Config{
		Source: st,
		Pool:   pool,
		Tick:   cfg.SchedulerTick,
		Clock:  o.clock,
		Logger: componentLogger(base, componentScheduler),
	})
	if err != nil {
		return components{}, fmt.Errorf("build scheduler: %w", err)
	}

	httpLogger := componentLogger(base, componentHTTP)
	handler := httpapi.New(httpapi.Deps{
		Sites:   st,
		History: st,
		Clock:   o.clock,
		Logger:  httpLogger,
		Limits: httpapi.Limits{
			DefaultInterval: cfg.DefaultInterval,
			MinInterval:     cfg.MinInterval,
			MaxInterval:     cfg.MaxInterval,
			DefaultTimeout:  cfg.DefaultTimeout,
			MaxTimeout:      cfg.MaxTimeout,
			Retries:         cfg.CheckRetries,
			RetryDelay:      cfg.CheckRetryDelay,
			MaxSites:        cfg.MaxSites,
		},
		Resolver:     net.DefaultResolver, // FR-3 registration-time host check
		AllowPrivate: cfg.SSRFAllowPrivate,
		Readiness:    st,
		Ready:        ready,
	})
	if len(o.routes) > 0 {
		mux := http.NewServeMux()
		for _, r := range o.routes {
			mux.Handle(r.pattern, r.handler)
		}
		mux.Handle("/", handler)
		handler = mux
	}

	return components{
		pool:      pool,
		scheduler: sched,
		server: &http.Server{
			Handler:           handler,
			ReadHeaderTimeout: cfg.HTTPReadHeaderTimeout,
			ReadTimeout:       cfg.HTTPReadTimeout,
			WriteTimeout:      cfg.HTTPWriteTimeout,
			IdleTimeout:       cfg.HTTPIdleTimeout,
			MaxHeaderBytes:    maxHeaderBytes,
			ErrorLog:          slog.NewLogLogger(httpLogger.Handler(), slog.LevelError),
		},
	}, nil
}

// migrate applies pending migrations (FR-32 AC1) and logs goose's report one
// line at a time.
func migrate(ctx context.Context, dsn string, logger *slog.Logger) error {
	var report bytes.Buffer
	err := postgres.Migrate(ctx, dsn, postgres.MigrateUp, &report)
	sc := bufio.NewScanner(&report)
	for sc.Scan() {
		if line := bytes.TrimSpace(sc.Bytes()); len(line) > 0 {
			logger.InfoContext(ctx, "migration", slog.String("result", string(line)))
		}
	}
	if err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	return nil
}
