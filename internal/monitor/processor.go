package monitor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/sergeosn/upwatch/internal/domain"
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
}

// Processor evaluates finished checks and persists them through a ResultStore
// (SPEC §5.4 step 4). It satisfies scheduler.ResultProcessor.
type Processor struct {
	store  ResultStore
	policy Policy
	render RenderFunc
	logger *slog.Logger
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
	return &Processor{store: cfg.Store, policy: cfg.Policy, render: cfg.Render, logger: logger}, nil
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
// only once it is committed.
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
		p.logger.Error("recording check result failed", "site_id", r.SiteID, "error", err)
		return fmt.Errorf("monitor: record result for site %d: %w", r.SiteID, err)
	}
	if !applied {
		p.logger.Debug("result discarded", "site_id", r.SiteID)
		return nil
	}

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
