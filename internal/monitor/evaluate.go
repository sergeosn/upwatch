// Package monitor turns check results into site status changes (SPEC §5.1, §8.4).
package monitor

import (
	"time"

	"github.com/sergeosn/upwatch/internal/domain"
)

// Policy holds the thresholds of the status state machine (SPEC §5.2, §8.4).
//
// Flapping fields (FlapThreshold, FlapWindow) are added in Stage 3 (PLAN S-9).
type Policy struct {
	FailureThreshold  int
	RecoveryThreshold int
}

// SiteState is the part of a site that the state machine reads and writes (SPEC §5.2).
type SiteState struct {
	Status               domain.Status
	ConsecutiveFailures  int
	ConsecutiveSuccesses int
	StreakStartedAt      *time.Time
	Flapping             bool
	StatusChangedAt      *time.Time
}

// Transition is a change of status (SPEC §5.2, glossary).
type Transition struct {
	From, To domain.Status
	At       time.Time
}

// Decision is the outcome of evaluating one check (SPEC §5.2).
//
// Incident fields are added in T-43 and notification fields in T-60 (PLAN S-9).
type Decision struct {
	Next       SiteState
	Transition *Transition // nil = status unchanged
}

// Evaluate applies one check result to the site state using the transition
// table of SPEC §8.4. It is pure: no I/O, no clock.
//
// transitionsInWindow counts transitions in (r.CheckedAt - FlapWindow, r.CheckedAt],
// excluding the current check. It is ignored until flapping protection lands (T-60).
func Evaluate(p Policy, s SiteState, r domain.CheckResult, transitionsInWindow int) Decision {
	_ = transitionsInWindow // used from T-60 (flapping protection)

	next := s
	if r.Success {
		next.ConsecutiveFailures = 0
		next.ConsecutiveSuccesses++
		if next.ConsecutiveSuccesses == 1 {
			next.StreakStartedAt = timePtr(r.CheckedAt)
		}
	} else {
		next.ConsecutiveSuccesses = 0
		next.ConsecutiveFailures++
		if next.ConsecutiveFailures == 1 {
			next.StreakStartedAt = timePtr(r.CheckedAt)
		}
	}

	to := nextStatus(p, next)
	if to == s.Status {
		return Decision{Next: next}
	}

	next.Status = to
	next.StatusChangedAt = timePtr(r.CheckedAt)
	return Decision{
		Next:       next,
		Transition: &Transition{From: s.Status, To: to, At: r.CheckedAt},
	}
}

// nextStatus returns the status after the counters of s were updated
// (rows 1–9 of SPEC §8.4). Conditions use ≥ so that lowering a threshold
// between restarts cannot leave a site stuck.
func nextStatus(p Policy, s SiteState) domain.Status {
	success := s.ConsecutiveSuccesses > 0
	switch s.Status {
	case domain.StatusDown:
		if success && s.ConsecutiveSuccesses >= p.RecoveryThreshold {
			return domain.StatusUp // row 9
		}
		return domain.StatusDown // rows 7, 8
	case domain.StatusUp:
		if !success && s.ConsecutiveFailures >= p.FailureThreshold {
			return domain.StatusDown // row 6
		}
		return domain.StatusUp // rows 4, 5
	default: // domain.StatusUnknown
		if success {
			return domain.StatusUp // row 1
		}
		if s.ConsecutiveFailures >= p.FailureThreshold {
			return domain.StatusDown // row 3
		}
		return s.Status // row 2
	}
}

func timePtr(t time.Time) *time.Time { return &t }
