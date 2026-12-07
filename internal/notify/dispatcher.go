package notify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/sergeosn/upwatch/internal/clock"
	"github.com/sergeosn/upwatch/internal/domain"
	"github.com/sergeosn/upwatch/internal/metrics"
)

// DispatcherMetrics are the dispatcher's metrics (SPEC §10). A nil field is
// replaced by an unregistered collector, so the zero value records nothing
// visible.
type DispatcherMetrics struct {
	// Sends is upwatch_notifications_send_total{kind, outcome}: one per
	// committed delivery attempt, outcome sent, retry or failed.
	Sends *prometheus.CounterVec
}

// withDefaults fills nil fields with unregistered collectors.
func (m DispatcherMetrics) withDefaults() DispatcherMetrics {
	if m.Sends == nil {
		m.Sends = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "notifications_send_total"},
			[]string{"kind", "outcome"})
	}
	return m
}

// Outbox is the notification queue the dispatcher drains (SPEC §5.2);
// *postgres.Store implements it.
type Outbox interface {
	// WithNextPending opens a transaction, locks the pending notification with the
	// smallest id (FOR UPDATE SKIP LOCKED), calls fn, writes the returned Outcome
	// (attempts += 1 when Outcome.Attempted), and commits. ok=false if there is
	// no pending row.
	WithNextPending(ctx context.Context, fn func(n domain.Notification) (Outcome, error)) (ok bool, err error)
}

// Outcome is the result of handling one notification, written back by the Outbox
// (SPEC §5.2).
type Outcome struct {
	Attempted bool   // a Send call was made (false for "not yet due" and age expiry)
	State     string // "sent" | "pending" | "failed"
	// NextAttemptAt is when to retry when State == "pending". For "sent" and
	// "failed" the dispatcher sets it to the time the outcome was decided, which
	// the store may use as sent_at.
	NextAttemptAt time.Time
	LastError     string
}

// lastErrorExpired is last_error for a notification older than NOTIFY_MAX_AGE
// (FR-21 AC4).
const lastErrorExpired = "expired"

// DispatcherConfig configures a Dispatcher. Every duration and MaxAttempts
// must be positive (SPEC §11 gives the defaults and ranges).
type DispatcherConfig struct {
	Outbox   Outbox
	Notifier Notifier

	PollInterval time.Duration // NOTIFY_POLL_INTERVAL
	SendTimeout  time.Duration // TELEGRAM_TIMEOUT
	BackoffBase  time.Duration // NOTIFY_BACKOFF_BASE
	BackoffMax   time.Duration // NOTIFY_BACKOFF_MAX
	MaxAttempts  int           // NOTIFY_MAX_ATTEMPTS
	MaxAge       time.Duration // NOTIFY_MAX_AGE

	// Clock supplies "now"; nil means clock.Real().
	Clock clock.Clock
	// Logger receives the dispatcher's log lines; it should already carry
	// component=notifier (NFR-11). nil discards logs.
	Logger *slog.Logger
	// Rand returns the backoff jitter source in [0, 1); nil means
	// math/rand/v2.Float64.
	Rand func() float64
	// Metrics receives the dispatcher's metrics; the zero value records nothing.
	Metrics DispatcherMetrics
}

// Dispatcher delivers pending notifications one at a time in strict id order
// (FR-20, FR-21, SPEC §9.2). Run it in a single goroutine.
type Dispatcher struct {
	outbox      Outbox
	notifier    Notifier
	poll        time.Duration
	sendTimeout time.Duration
	backoffBase time.Duration
	backoffMax  time.Duration
	maxAttempts int
	maxAge      time.Duration
	clock       clock.Clock
	logger      *slog.Logger
	rnd         func() float64
	metrics     DispatcherMetrics
}

// NewDispatcher validates cfg and returns a Dispatcher.
func NewDispatcher(cfg DispatcherConfig) (*Dispatcher, error) {
	if cfg.Outbox == nil {
		return nil, errors.New("notify: dispatcher needs an outbox")
	}
	if cfg.Notifier == nil {
		return nil, errors.New("notify: dispatcher needs a notifier")
	}
	for _, d := range []struct {
		name string
		v    time.Duration
	}{
		{"poll interval", cfg.PollInterval},
		{"send timeout", cfg.SendTimeout},
		{"backoff base", cfg.BackoffBase},
		{"backoff max", cfg.BackoffMax},
		{"max age", cfg.MaxAge},
	} {
		if d.v <= 0 {
			return nil, fmt.Errorf("notify: dispatcher %s must be positive, got %v", d.name, d.v)
		}
	}
	if cfg.MaxAttempts <= 0 {
		return nil, fmt.Errorf("notify: dispatcher max attempts must be positive, got %d", cfg.MaxAttempts)
	}
	clk := cfg.Clock
	if clk == nil {
		clk = clock.Real()
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	rnd := cfg.Rand
	if rnd == nil {
		rnd = rand.Float64
	}
	return &Dispatcher{
		outbox:      cfg.Outbox,
		notifier:    cfg.Notifier,
		poll:        cfg.PollInterval,
		sendTimeout: cfg.SendTimeout,
		backoffBase: cfg.BackoffBase,
		backoffMax:  cfg.BackoffMax,
		maxAttempts: cfg.MaxAttempts,
		maxAge:      cfg.MaxAge,
		clock:       clk,
		logger:      logger,
		rnd:         rnd,
		metrics:     cfg.Metrics.withDefaults(),
	}, nil
}

// Run delivers notifications until ctx is done (SPEC §9.2). After each handled
// notification it continues at once; when the outbox is empty, the head is not
// due yet, or the outbox fails, it waits PollInterval. A notification that is
// being sent when ctx is done is finished and its outcome committed before Run
// returns (SPEC §12.2 step 6); the send is bounded by SendTimeout.
func (d *Dispatcher) Run(ctx context.Context) {
	t := time.NewTimer(0)
	defer t.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		if d.step(ctx) {
			continue
		}
		t.Reset(d.poll)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// handled describes what step did with the head notification, for logging after
// the outcome is committed.
type handled struct {
	n   domain.Notification
	out Outcome
}

// step handles the head of the outbox once. It reports whether a notification
// was handled, in which case the next one is taken without waiting.
func (d *Dispatcher) step(ctx context.Context) bool {
	var h *handled
	// The outbox transaction and the send run under a context that ignores
	// ctx's cancellation, so a send in progress at shutdown completes and its
	// outcome is committed (SPEC §12.2 step 6).
	wctx := context.WithoutCancel(ctx)
	ok, err := d.outbox.WithNextPending(wctx, func(n domain.Notification) (Outcome, error) {
		h = nil
		if ctx.Err() == nil { // shutting down before the send started: leave the row as it is
			h = d.handle(wctx, n)
		}
		if h == nil {
			return unchanged(n), nil
		}
		return h.out, nil
	})
	if err != nil {
		d.logger.Error("notification outbox failed", "error", err)
		return false
	}
	if !ok || h == nil {
		return false // nothing pending, head not due, or shutting down
	}
	d.observe(h)
	d.logOutcome(h)
	return true
}

// observe counts a committed delivery attempt. An outcome without a Send call
// (age expiry) is not a delivery attempt and is not counted.
func (d *Dispatcher) observe(h *handled) {
	if !h.out.Attempted {
		return
	}
	var outcome string
	switch h.out.State {
	case string(domain.NotificationSent):
		outcome = metrics.OutcomeSent
	case string(domain.NotificationPending):
		outcome = metrics.OutcomeRetry
	default:
		outcome = metrics.OutcomeFailed
	}
	d.metrics.Sends.WithLabelValues(string(h.n.Kind), outcome).Inc()
}

// handle decides the outcome for n, sending it if it is due and not expired.
// It returns nil when n is not due yet.
func (d *Dispatcher) handle(ctx context.Context, n domain.Notification) *handled {
	now := d.clock.Now()
	if n.NextAttemptAt.After(now) {
		return nil
	}
	if now.Sub(n.CreatedAt) > d.maxAge {
		return &handled{n: n, out: Outcome{
			State:         string(domain.NotificationFailed),
			NextAttemptAt: now,
			LastError:     lastErrorExpired,
		}}
	}

	sctx, cancel := context.WithTimeout(WithMeta(ctx, n.Kind, n.SiteID), d.sendTimeout)
	err := d.notifier.Send(sctx, n.Message)
	cancel()

	now = d.clock.Now()
	attempts := n.Attempts + 1
	h := &handled{n: n, out: Outcome{Attempted: true, NextAttemptAt: now}}
	var permanent *PermanentError
	var retryAfter *RetryAfterError
	switch {
	case err == nil:
		h.out.State = string(domain.NotificationSent)
	case errors.As(err, &permanent):
		h.out.State = string(domain.NotificationFailed)
		h.out.LastError = err.Error()
	case attempts >= d.maxAttempts:
		h.out.State = string(domain.NotificationFailed)
		h.out.LastError = err.Error()
	case errors.As(err, &retryAfter):
		h.out.State = string(domain.NotificationPending)
		h.out.NextAttemptAt = now.Add(retryAfter.After)
		h.out.LastError = err.Error()
	default:
		h.out.State = string(domain.NotificationPending)
		h.out.NextAttemptAt = now.Add(Backoff(attempts, d.backoffBase, d.backoffMax, d.rnd))
		h.out.LastError = err.Error()
	}
	return h
}

// unchanged is the outcome that leaves n as it is (not due, or not sent because
// of shutdown).
func unchanged(n domain.Notification) Outcome {
	out := Outcome{State: string(n.State), NextAttemptAt: n.NextAttemptAt}
	if n.LastError != nil {
		out.LastError = *n.LastError
	}
	return out
}

// logOutcome writes the NFR-11 line for a committed outcome.
func (d *Dispatcher) logOutcome(h *handled) {
	attempts := h.n.Attempts
	if h.out.Attempted {
		attempts++
	}
	switch h.out.State {
	case string(domain.NotificationSent):
		d.logger.Info("notification sent",
			"notification_id", h.n.ID, "kind", string(h.n.Kind))
	case string(domain.NotificationPending):
		d.logger.Warn("notification retry scheduled",
			"notification_id", h.n.ID, "attempts", attempts,
			"next_attempt_at", h.out.NextAttemptAt, "error", h.out.LastError)
	default:
		d.logger.Error("notification failed",
			"notification_id", h.n.ID, "kind", string(h.n.Kind), "attempts", attempts,
			"error", h.out.LastError)
	}
}
