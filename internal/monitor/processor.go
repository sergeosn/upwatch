package monitor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/sergeosn/upwatch/internal/clock"
	"github.com/sergeosn/upwatch/internal/domain"
	"github.com/sergeosn/upwatch/internal/metrics"
	"github.com/sergeosn/upwatch/internal/notify"
)

// ResultStore persists a check result together with the site state it causes
// (SPEC §5.2, §8.5).
type ResultStore interface {
	// RecordResult runs in one transaction: SELECT site FOR UPDATE; if missing or
	// disabled return (false, nil); count transitions in window; call eval;
	// INSERT check; UPDATE site; open/close incident; INSERT notification.
	// The site passed to eval carries OpenIncidentStartedAt. A decision with a
	// notification and an empty message is an error that rolls back.
	RecordResult(ctx context.Context, r domain.CheckResult, flapWindow time.Duration,
		eval func(site domain.Site, transitionsInWindow int) (Decision, string /*rendered message*/)) (applied bool, err error)
}

// RenderFunc renders the text of a notification (notify.Render, SPEC §9.3).
type RenderFunc func(domain.NotificationKind, notify.MessageData) (string, error)

// Metrics are the processor's metrics (SPEC §10). A nil field is replaced by
// an unregistered collector, so the zero value records nothing visible.
type Metrics struct {
	Checks               *prometheus.CounterVec   // upwatch_checks_total{result, error_kind}
	CheckDuration        *prometheus.HistogramVec // upwatch_check_duration_seconds{result}
	Attempts             prometheus.Counter       // upwatch_check_attempts_total
	Transitions          *prometheus.CounterVec   // upwatch_state_transitions_total{to}
	NotificationsCreated *prometheus.CounterVec   // upwatch_notifications_created_total{kind}
	StoreErrors          prometheus.Counter       // upwatch_result_store_errors_total
}

// withDefaults fills nil fields with unregistered collectors.
func (m Metrics) withDefaults() Metrics {
	if m.Checks == nil {
		m.Checks = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "checks_total"}, []string{"result", "error_kind"})
	}
	if m.CheckDuration == nil {
		m.CheckDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "check_duration_seconds"}, []string{"result"})
	}
	if m.Attempts == nil {
		m.Attempts = prometheus.NewCounter(prometheus.CounterOpts{Name: "check_attempts_total"})
	}
	if m.Transitions == nil {
		m.Transitions = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "state_transitions_total"}, []string{"to"})
	}
	if m.NotificationsCreated == nil {
		m.NotificationsCreated = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "notifications_created_total"}, []string{"kind"})
	}
	if m.StoreErrors == nil {
		m.StoreErrors = prometheus.NewCounter(prometheus.CounterOpts{Name: "result_store_errors_total"})
	}
	return m
}

// ProcessorConfig holds the dependencies of a Processor.
type ProcessorConfig struct {
	Store  ResultStore // persists results and site state
	Policy Policy      // state machine and flap detection thresholds
	// Render renders the message of each notification the policy decides on;
	// the text is stored with the notification (FR-19 AC2). Required.
	Render RenderFunc
	// Logger receives the processor's log lines; it should already carry
	// component=monitor (NFR-11). nil discards logs.
	Logger *slog.Logger
	// Clock supplies the end time of check_duration_seconds; nil means
	// clock.Real().
	Clock clock.Clock
	// Metrics receives the processor's metrics; the zero value records nothing.
	Metrics Metrics
}

// Processor evaluates finished checks and persists them through a ResultStore
// (SPEC §5.4 step 4). It satisfies scheduler.ResultProcessor.
type Processor struct {
	store   ResultStore
	policy  Policy
	render  RenderFunc
	logger  *slog.Logger
	clock   clock.Clock
	metrics Metrics
}

// NewProcessor validates cfg and returns a Processor.
func NewProcessor(cfg ProcessorConfig) (*Processor, error) {
	if cfg.Store == nil {
		return nil, errors.New("monitor: processor needs a result store")
	}
	if cfg.Policy.FailureThreshold < 1 || cfg.Policy.RecoveryThreshold < 1 {
		return nil, fmt.Errorf("monitor: thresholds must be at least 1, got failure=%d recovery=%d",
			cfg.Policy.FailureThreshold, cfg.Policy.RecoveryThreshold)
	}
	if cfg.Policy.FlapThreshold < 0 || (cfg.Policy.FlapThreshold > 0 && cfg.Policy.FlapWindow <= 0) {
		return nil, fmt.Errorf("monitor: flap detection needs threshold >= 0 and a positive window, got threshold=%d window=%s",
			cfg.Policy.FlapThreshold, cfg.Policy.FlapWindow)
	}
	if cfg.Render == nil {
		return nil, errors.New("monitor: processor needs a message renderer")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	clk := cfg.Clock
	if clk == nil {
		clk = clock.Real()
	}
	return &Processor{
		store:   cfg.Store,
		policy:  cfg.Policy,
		render:  cfg.Render,
		logger:  logger,
		clock:   clk,
		metrics: cfg.Metrics.withDefaults(),
	}, nil
}

// flapWindow is the window the store counts transitions in: the policy's
// window when flap detection is on, else 0 so the store skips counting
// (SPEC §8.5).
func (p *Processor) flapWindow() time.Duration {
	if p.policy.FlapThreshold <= 0 {
		return 0
	}
	return p.policy.FlapWindow
}

// Process evaluates r against the stored site state and persists the result,
// the new state and any notification in one transaction. The notification
// text is rendered inside that transaction; a render error aborts it. A result
// for a missing or disabled site is discarded without error (FR-7 AC4). Log
// lines are written only after the store returns, so a transition is logged
// only once it is committed, and metrics are updated only after a commit
// (a failed transaction counts only as a store error).
func (p *Processor) Process(ctx context.Context, r domain.CheckResult) error {
	var (
		decision  Decision
		renderErr error
	)
	applied, err := p.store.RecordResult(ctx, r, p.flapWindow(),
		func(site domain.Site, transitionsInWindow int) (Decision, string) {
			decision = Evaluate(p.policy, siteState(site), r, transitionsInWindow)
			if decision.Notification == nil {
				return decision, ""
			}
			msg, err := p.render(*decision.Notification, p.messageData(site, r, decision, transitionsInWindow))
			if err != nil {
				// An empty message makes the store roll back (ResultStore contract).
				renderErr = err
				return decision, ""
			}
			return decision, msg
		})
	if renderErr != nil {
		err = fmt.Errorf("render %s notification: %w", *decision.Notification, renderErr)
	}
	if err != nil {
		p.metrics.StoreErrors.Inc()
		p.logger.Error("recording check result failed", "site_id", r.SiteID, "error", err)
		return fmt.Errorf("monitor: record result for site %d: %w", r.SiteID, err)
	}
	if !applied {
		p.logger.Debug("result discarded", "site_id", r.SiteID)
		return nil
	}
	p.observe(r, decision)

	p.logger.Debug("check result",
		"site_id", r.SiteID,
		"success", r.Success,
		"status_code", r.StatusCode,
		"response_time_ms", responseTimeMS(r.ResponseTime),
		"error_kind", string(r.ErrorKind),
	)
	if t := decision.Transition; t != nil {
		p.logger.Info("status changed", "site_id", r.SiteID, "from", string(t.From), "to", string(t.To))
	}
	return nil
}

// observe updates the metrics for a committed result and its decision.
func (p *Processor) observe(r domain.CheckResult, d Decision) {
	result := metrics.ResultFailure
	if r.Success {
		result = metrics.ResultSuccess
	}
	p.metrics.Checks.WithLabelValues(result, metrics.ErrorKindLabel(r.ErrorKind)).Inc()
	p.metrics.CheckDuration.WithLabelValues(result).Observe(max(p.clock.Now().Sub(r.CheckedAt), 0).Seconds())
	p.metrics.Attempts.Add(float64(r.Attempts))
	if d.Transition != nil {
		p.metrics.Transitions.WithLabelValues(string(d.Transition.To)).Inc()
	}
	if d.Notification != nil {
		p.metrics.NotificationsCreated.WithLabelValues(string(*d.Notification)).Inc()
	}
}

// messageData collects the values of every message template (SPEC §9.3) for
// the notification of decision; Render uses the ones its kind needs.
func (p *Processor) messageData(site domain.Site, r domain.CheckResult, d Decision, transitionsInWindow int) notify.MessageData {
	md := notify.MessageData{
		Name:                site.Name,
		URL:                 site.URL,
		ErrorKind:           r.ErrorKind,
		Error:               r.Error,
		ConsecutiveFailures: d.Next.ConsecutiveFailures,
		Transitions:         transitionsInWindow + 1, // this check's transition is the n-th
		FlapWindow:          p.policy.FlapWindow,
		Status:              d.Next.Status,
	}
	switch {
	case d.OpenIncident != nil: // down
		md.StartedAt = d.OpenIncident.StartedAt
	case d.CloseIncident != nil: // up: downtime of the incident being closed
		md.ResolvedAt = *d.CloseIncident
		md.StartedAt = md.ResolvedAt
		if site.OpenIncidentStartedAt != nil {
			md.StartedAt = *site.OpenIncidentStartedAt
		}
	}
	return md
}

// siteState extracts the fields of site that the state machine reads.
func siteState(site domain.Site) SiteState {
	return SiteState{
		Status:               site.Status,
		ConsecutiveFailures:  site.ConsecutiveFailures,
		ConsecutiveSuccesses: site.ConsecutiveSuccesses,
		StreakStartedAt:      site.StreakStartedAt,
		Flapping:             site.Flapping,
		StatusChangedAt:      site.StatusChangedAt,
	}
}

// responseTimeMS returns the response time in milliseconds, or nil (logged as
// null) when it was not measured.
func responseTimeMS(d time.Duration) any {
	if d < 0 {
		return nil
	}
	return d.Milliseconds()
}
