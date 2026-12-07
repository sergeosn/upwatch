package monitor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/sergeosn/upwatch/internal/domain"
)

// ResultStore persists a check result together with the site state it causes
// (SPEC §5.2, §8.5).
type ResultStore interface {
	// RecordResult runs in one transaction: SELECT site FOR UPDATE; if missing or
	// disabled return (false, nil); count transitions in window; call eval;
	// INSERT check; UPDATE site; open/close incident; INSERT notification.
	RecordResult(ctx context.Context, r domain.CheckResult, flapWindow time.Duration,
		eval func(site domain.Site, transitionsInWindow int) (Decision, string /*rendered message*/)) (applied bool, err error)
}

// ProcessorConfig holds the dependencies of a Processor.
type ProcessorConfig struct {
	Store  ResultStore // persists results and site state
	Policy Policy      // state machine thresholds
	// Logger receives the processor's log lines; it should already carry
	// component=monitor (NFR-11). nil discards logs.
	Logger *slog.Logger
}

// Processor evaluates finished checks and persists them through a ResultStore
// (SPEC §5.4 step 4). It satisfies scheduler.ResultProcessor.
type Processor struct {
	store  ResultStore
	policy Policy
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
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Processor{store: cfg.Store, policy: cfg.Policy, logger: logger}, nil
}

// flapWindow is passed to RecordResult until flapping protection is
// configured (T-62).
const flapWindow time.Duration = 0

// Process evaluates r against the stored site state and persists the result
// and the new state in one transaction. A result for a missing or disabled
// site is discarded without error (FR-7 AC4). Log lines are written only after
// the store returns, so a transition is logged only once it is committed.
func (p *Processor) Process(ctx context.Context, r domain.CheckResult) error {
	var decision Decision
	applied, err := p.store.RecordResult(ctx, r, flapWindow,
		func(site domain.Site, transitionsInWindow int) (Decision, string) {
			decision = Evaluate(p.policy, siteState(site), r, transitionsInWindow)
			// Message rendering arrives with notifications (T-61).
			return decision, ""
		})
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
