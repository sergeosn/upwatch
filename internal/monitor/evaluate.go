// Package monitor turns check results into site status changes (SPEC §5.1, §8.4).
package monitor

import (
	"time"
	"unicode/utf8"

	"github.com/sergeosn/upwatch/internal/domain"
)

// Policy holds the thresholds of the status state machine and of flap
// detection (SPEC §5.2, §8.4, §8.6).
type Policy struct {
	FailureThreshold  int
	RecoveryThreshold int
	FlapThreshold     int // transitions in FlapWindow that start flapping; 0 = disabled (FR-18 AC4)
	FlapWindow        time.Duration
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

// MaxCauseBytes is the size limit of an incident cause (SPEC §6.3).
const MaxCauseBytes = 600

// IncidentOpen describes an incident to open (SPEC §5.2, FR-17 AC1).
type IncidentOpen struct {
	StartedAt time.Time // first failed check of the triggering streak
	Cause     string    // "<error_kind>: <error>", at most MaxCauseBytes
}

// Decision is the outcome of evaluating one check (SPEC §5.2).
type Decision struct {
	Next          SiteState
	Transition    *Transition              // nil = status unchanged
	OpenIncident  *IncidentOpen            // set on a transition to down (rows 3, 6)
	CloseIncident *time.Time               // resolved_at, close_reason "recovered" (row 9)
	Notification  *domain.NotificationKind // nil = none; at most one per check
}

// Evaluate applies one check result to the site state using the transition
// table of SPEC §8.4. It is pure: no I/O, no clock.
//
// transitionsInWindow counts transitions in (r.CheckedAt - FlapWindow, r.CheckedAt],
// excluding the current check (SPEC §6.5). It is read only when flap detection
// is enabled.
//
// A transition to down opens an incident that starts at the failure streak's
// start; a transition from down to up closes it at the success streak's start
// (FR-17). Incidents are recorded whether or not the site is flapping.
//
// Notifications follow SPEC §8.6 and §9.1: down for rows 3 and 6, up for row 9,
// none for unknown → up; flap detection may replace or suppress them, or emit
// flapping_end on a check without a transition.
func Evaluate(p Policy, s SiteState, r domain.CheckResult, transitionsInWindow int) Decision {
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
		d := Decision{Next: next}
		if flapEnded(p, s, r) {
			d.Next.Flapping = false
			d.Notification = kindPtr(domain.NotificationFlappingEnd)
		}
		return d
	}

	next.Status = to
	next.StatusChangedAt = timePtr(r.CheckedAt)
	d := Decision{
		Next:       next,
		Transition: &Transition{From: s.Status, To: to, At: r.CheckedAt},
	}
	var kind domain.NotificationKind
	switch {
	case to == domain.StatusDown: // rows 3, 6
		d.OpenIncident = &IncidentOpen{StartedAt: streakStart(next, r), Cause: cause(r)}
		kind = domain.NotificationDown
	case s.Status == domain.StatusDown: // row 9
		d.CloseIncident = timePtr(streakStart(next, r))
		kind = domain.NotificationUp
	default: // row 1: unknown → up never notifies and is not a counted transition (§6.5, §9.1)
		return d
	}

	switch {
	case p.FlapThreshold <= 0: // FR-18 AC4: detection disabled
		d.Notification = kindPtr(kind)
	case s.Flapping: // FR-18 AC2: silent while flapping
	case transitionsInWindow+1 >= p.FlapThreshold: // FR-18 AC1
		d.Next.Flapping = true
		d.Notification = kindPtr(domain.NotificationFlappingStart)
	default:
		d.Notification = kindPtr(kind)
	}
	return d
}

// flapEnded reports whether a check without a transition clears flapping
// (FR-18 AC3): the site is flapping and its status has been stable for at
// least FlapWindow (status_changed_at ≤ checked_at − FlapWindow). A flapping
// state without status_changed_at counts as stable.
func flapEnded(p Policy, s SiteState, r domain.CheckResult) bool {
	if p.FlapThreshold <= 0 || !s.Flapping {
		return false
	}
	return s.StatusChangedAt == nil || !s.StatusChangedAt.After(r.CheckedAt.Add(-p.FlapWindow))
}

// streakStart returns the start of the streak that caused a transition
// (FR-17 AC1, AC2). The counters were already updated, so the streak start is
// set; r.CheckedAt is a fallback for a stored state that lacks it.
func streakStart(next SiteState, r domain.CheckResult) time.Time {
	if next.StreakStartedAt != nil {
		return *next.StreakStartedAt
	}
	return r.CheckedAt
}

// cause formats the incident cause of a failed check as "<error_kind>: <error>"
// (FR-17 AC1), cut to at most MaxCauseBytes on a UTF-8 boundary.
func cause(r domain.CheckResult) string {
	c := string(r.ErrorKind) + ": " + r.Error
	if len(c) <= MaxCauseBytes {
		return c
	}
	c = c[:MaxCauseBytes]
	for len(c) > 0 && !utf8.ValidString(c) {
		c = c[:len(c)-1]
	}
	return c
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

func kindPtr(k domain.NotificationKind) *domain.NotificationKind { return &k }
