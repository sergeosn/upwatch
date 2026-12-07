package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/sergeosn/upwatch/internal/scheduler"
)

// ErrShutdownTimeout is returned by Run when the shutdown did not finish
// within SHUTDOWN_TIMEOUT (FR-33 AC5, NFR-17).
var ErrShutdownTimeout = errors.New("app: shutdown deadline exceeded")

// cancelLead is how long before the shutdown deadline in-flight checks are
// cancelled (SPEC §12.2 step 3).
const cancelLead = time.Second

// checkPool is the part of *scheduler.Pool the shutdown uses.
type checkPool interface {
	Close() []scheduler.Job
	CancelInFlight()
	Wait()
}

// httpServer is the part of *http.Server the shutdown uses.
type httpServer interface {
	Shutdown(ctx context.Context) error
	Close() error
}

// shutdownSteps are the handles the ordered shutdown of SPEC §12.2 acts on.
// Functions that wait (waitScheduler, waitServer) block until their
// goroutine has returned; the sequence bounds them by the deadline.
type shutdownSteps struct {
	timeout       time.Duration // SHUTDOWN_TIMEOUT
	logger        *slog.Logger
	markNotReady  func()
	stopScheduler func() // cancels the scheduler's context
	waitScheduler func()
	pool          checkPool
	server        httpServer
	waitServer    func()
	// stopRetention cancels the retention job's context; the job stops
	// between batches, so a batch in progress commits before waitRetention
	// returns.
	stopRetention func()
	waitRetention func()
	// stopDispatcher cancels the dispatcher's context; it finishes the send in
	// progress (bounded by TELEGRAM_TIMEOUT) and commits its outcome before
	// waitDispatcher returns.
	stopDispatcher func()
	waitDispatcher func()
	closeStore     func()
}

// run performs SPEC §12.2 steps 1–7 under one deadline computed once from
// timeout. It returns ErrShutdownTimeout if any step ran past the deadline; every step
// is attempted regardless.
func (s shutdownSteps) run(ctx context.Context) error {
	// Detached from ctx: the caller's cancellation is what started the shutdown.
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.timeout)
	defer cancel()
	deadline, _ := dctx.Deadline()
	exceeded := false

	// Step 1: not ready.
	s.markNotReady()
	s.logger.InfoContext(ctx, "shutting down", slog.Duration("timeout", s.timeout))

	// Step 2: no new claims; the scheduler closes the pool's intake and
	// releases jobs claimed but not started (FR-33 AC4).
	s.stopScheduler()
	if !waitWithin(dctx, s.waitScheduler) {
		exceeded = true
		s.logger.ErrorContext(ctx, "scheduler did not stop before the shutdown deadline")
	}

	// Step 3: intake closed (already done by the scheduler unless it is
	// stuck); in-flight checks run until done or cancelled 1 s before the
	// deadline. Cancelled results are discarded by the pool (FR-33 AC3).
	if lost := s.pool.Close(); len(lost) > 0 {
		s.logger.WarnContext(ctx, "unstarted jobs were not released", slog.Int("count", len(lost)))
	}
	if !s.waitChecks(ctx, dctx, deadline) {
		exceeded = true
	}

	// Step 4: stop accepting connections; let running requests finish.
	if err := s.server.Shutdown(dctx); err != nil {
		exceeded = true
		s.logger.ErrorContext(ctx, "HTTP server did not shut down gracefully", slog.String("error", err.Error()))
		_ = s.server.Close() // force-close the remaining connections
	}
	if !waitWithin(dctx, s.waitServer) {
		exceeded = true
	}

	// Step 5: stop the retention job between batches.
	s.stopRetention()
	if !waitWithin(dctx, s.waitRetention) {
		exceeded = true
		s.logger.ErrorContext(ctx, "retention job did not stop before the shutdown deadline")
	}

	// Step 6: stop the dispatcher after its current send (FR-33).
	s.stopDispatcher()
	if !waitWithin(dctx, s.waitDispatcher) {
		exceeded = true
		s.logger.ErrorContext(ctx, "notification dispatcher did not stop before the shutdown deadline")
	}

	// Step 7: release the database.
	s.closeStore()
	if exceeded || dctx.Err() != nil {
		s.logger.ErrorContext(ctx, "shutdown deadline exceeded", slog.Duration("timeout", s.timeout))
		s.logger.InfoContext(ctx, "stopped")
		return ErrShutdownTimeout
	}
	s.logger.InfoContext(ctx, "stopped")
	return nil
}

// waitChecks waits for the pool's workers, cancelling in-flight checks when
// cancelLead remains before deadline. It reports whether the workers exited
// before the deadline.
func (s shutdownSteps) waitChecks(ctx, dctx context.Context, deadline time.Time) bool {
	done := make(chan struct{})
	go func() {
		s.pool.Wait()
		close(done)
	}()

	cancelTimer := time.NewTimer(time.Until(deadline.Add(-cancelLead)))
	defer cancelTimer.Stop()
	select {
	case <-done:
		return true
	case <-cancelTimer.C:
		s.logger.WarnContext(ctx, "cancelling in-flight checks before the shutdown deadline")
		s.pool.CancelInFlight()
	}
	select {
	case <-done:
		return true
	case <-dctx.Done():
		s.logger.ErrorContext(ctx, "in-flight checks did not stop before the shutdown deadline")
		return false
	}
}

// waitWithin runs wait and reports whether it returned before ctx was done.
// When it did not, wait keeps running in the background until it returns.
func waitWithin(ctx context.Context, wait func()) bool {
	done := make(chan struct{})
	go func() {
		wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

// joinShutdown combines the cause of a component failure with the shutdown
// result into Run's return value.
func joinShutdown(cause, shutdownErr error) error {
	if cause == nil {
		return shutdownErr
	}
	return fmt.Errorf("app: %w", errors.Join(cause, shutdownErr))
}
