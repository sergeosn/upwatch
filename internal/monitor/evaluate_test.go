package monitor

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/sergeosn/upwatch/internal/domain"
)

func TestEvaluate(t *testing.T) {
	t.Parallel()

	// Thresholds as in SPEC defaults: 3 failures to go down, 2 successes to come up.
	policy := Policy{FailureThreshold: 3, RecoveryThreshold: 2}

	streak := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)  // start of the running streak
	changed := time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC) // previous status change
	now := time.Date(2026, 12, 6, 10, 0, 0, 123000, time.UTC)

	ok := domain.CheckResult{SiteID: 7, CheckedAt: now, Success: true, StatusCode: 200, Attempts: 1}
	fail := domain.CheckResult{
		SiteID: 7, CheckedAt: now, StatusCode: 500,
		ErrorKind: domain.ErrorKindHTTPStatus, Error: "500 Internal Server Error", Attempts: 2,
	}
	// Rows 3 and 6 open an incident at the failure streak's start (FR-17 AC1).
	const failCause = "http_status: 500 Internal Server Error"
	openAtStreak := &IncidentOpen{StartedAt: streak, Cause: failCause}

	tests := []struct {
		name   string
		policy Policy
		state  SiteState
		result domain.CheckResult
		want   Decision
	}{
		// Row 1: unknown + success → up.
		{
			name:   "row1 unknown success first check",
			policy: policy,
			state:  SiteState{Status: domain.StatusUnknown},
			result: ok,
			want: Decision{
				Next: SiteState{
					Status: domain.StatusUp, ConsecutiveSuccesses: 1,
					StreakStartedAt: &now, StatusChangedAt: &now,
				},
				Transition: &Transition{From: domain.StatusUnknown, To: domain.StatusUp, At: now},
			},
		},
		{
			name:   "row1 unknown success after failures resets failure streak",
			policy: policy,
			state: SiteState{
				Status: domain.StatusUnknown, ConsecutiveFailures: 2, StreakStartedAt: &streak,
			},
			result: ok,
			want: Decision{
				Next: SiteState{
					Status: domain.StatusUp, ConsecutiveSuccesses: 1,
					StreakStartedAt: &now, StatusChangedAt: &now,
				},
				Transition: &Transition{From: domain.StatusUnknown, To: domain.StatusUp, At: now},
			},
		},
		// Row 2: unknown + failure below threshold → unknown.
		{
			name:   "row2 unknown first failure starts streak",
			policy: policy,
			state:  SiteState{Status: domain.StatusUnknown},
			result: fail,
			want: Decision{Next: SiteState{
				Status: domain.StatusUnknown, ConsecutiveFailures: 1, StreakStartedAt: &now,
			}},
		},
		{
			name:   "row2 unknown failure at threshold-1",
			policy: policy,
			state: SiteState{
				Status: domain.StatusUnknown, ConsecutiveFailures: 1, StreakStartedAt: &streak,
			},
			result: fail,
			want: Decision{Next: SiteState{
				Status: domain.StatusUnknown, ConsecutiveFailures: 2, StreakStartedAt: &streak,
			}},
		},
		// Row 3: unknown + failure at/above threshold → down.
		{
			name:   "row3 unknown failure at threshold",
			policy: policy,
			state: SiteState{
				Status: domain.StatusUnknown, ConsecutiveFailures: 2, StreakStartedAt: &streak,
			},
			result: fail,
			want: Decision{
				Next: SiteState{
					Status: domain.StatusDown, ConsecutiveFailures: 3,
					StreakStartedAt: &streak, StatusChangedAt: &now,
				},
				Transition:   &Transition{From: domain.StatusUnknown, To: domain.StatusDown, At: now},
				OpenIncident: openAtStreak,
				Notification: kindPtr(domain.NotificationDown),
			},
		},
		{
			name:   "row3 unknown failure above lowered threshold",
			policy: Policy{FailureThreshold: 1, RecoveryThreshold: 2},
			state: SiteState{
				Status: domain.StatusUnknown, ConsecutiveFailures: 4, StreakStartedAt: &streak,
			},
			result: fail,
			want: Decision{
				Next: SiteState{
					Status: domain.StatusDown, ConsecutiveFailures: 5,
					StreakStartedAt: &streak, StatusChangedAt: &now,
				},
				Transition:   &Transition{From: domain.StatusUnknown, To: domain.StatusDown, At: now},
				OpenIncident: openAtStreak,
				Notification: kindPtr(domain.NotificationDown),
			},
		},
		// Row 4: up + success → up.
		{
			name:   "row4 up success continues streak",
			policy: policy,
			state: SiteState{
				Status: domain.StatusUp, ConsecutiveSuccesses: 4,
				StreakStartedAt: &streak, StatusChangedAt: &changed,
			},
			result: ok,
			want: Decision{Next: SiteState{
				Status: domain.StatusUp, ConsecutiveSuccesses: 5,
				StreakStartedAt: &streak, StatusChangedAt: &changed,
			}},
		},
		{
			name:   "row4 up success after failures resets failure streak",
			policy: policy,
			state: SiteState{
				Status: domain.StatusUp, ConsecutiveFailures: 2,
				StreakStartedAt: &streak, StatusChangedAt: &changed,
			},
			result: ok,
			want: Decision{Next: SiteState{
				Status: domain.StatusUp, ConsecutiveSuccesses: 1,
				StreakStartedAt: &now, StatusChangedAt: &changed,
			}},
		},
		// Row 5: up + failure below threshold → up.
		{
			name:   "row5 up first failure starts streak",
			policy: policy,
			state: SiteState{
				Status: domain.StatusUp, ConsecutiveSuccesses: 9,
				StreakStartedAt: &streak, StatusChangedAt: &changed,
			},
			result: fail,
			want: Decision{Next: SiteState{
				Status: domain.StatusUp, ConsecutiveFailures: 1,
				StreakStartedAt: &now, StatusChangedAt: &changed,
			}},
		},
		{
			name:   "row5 up failure at threshold-1",
			policy: policy,
			state: SiteState{
				Status: domain.StatusUp, ConsecutiveFailures: 1,
				StreakStartedAt: &streak, StatusChangedAt: &changed,
			},
			result: fail,
			want: Decision{Next: SiteState{
				Status: domain.StatusUp, ConsecutiveFailures: 2,
				StreakStartedAt: &streak, StatusChangedAt: &changed,
			}},
		},
		// Row 6: up + failure at/above threshold → down.
		{
			name:   "row6 up failure at threshold",
			policy: policy,
			state: SiteState{
				Status: domain.StatusUp, ConsecutiveFailures: 2,
				StreakStartedAt: &streak, StatusChangedAt: &changed,
			},
			result: fail,
			want: Decision{
				Next: SiteState{
					Status: domain.StatusDown, ConsecutiveFailures: 3,
					StreakStartedAt: &streak, StatusChangedAt: &now,
				},
				Transition:   &Transition{From: domain.StatusUp, To: domain.StatusDown, At: now},
				OpenIncident: openAtStreak,
				Notification: kindPtr(domain.NotificationDown),
			},
		},
		{
			name:   "row6 up failure above lowered threshold",
			policy: Policy{FailureThreshold: 2, RecoveryThreshold: 2},
			state: SiteState{
				Status: domain.StatusUp, ConsecutiveFailures: 5,
				StreakStartedAt: &streak, StatusChangedAt: &changed,
			},
			result: fail,
			want: Decision{
				Next: SiteState{
					Status: domain.StatusDown, ConsecutiveFailures: 6,
					StreakStartedAt: &streak, StatusChangedAt: &now,
				},
				Transition:   &Transition{From: domain.StatusUp, To: domain.StatusDown, At: now},
				OpenIncident: openAtStreak,
				Notification: kindPtr(domain.NotificationDown),
			},
		},
		// Row 7: down + failure → down.
		{
			name:   "row7 down failure continues streak",
			policy: policy,
			state: SiteState{
				Status: domain.StatusDown, ConsecutiveFailures: 3,
				StreakStartedAt: &streak, StatusChangedAt: &changed,
			},
			result: fail,
			want: Decision{Next: SiteState{
				Status: domain.StatusDown, ConsecutiveFailures: 4,
				StreakStartedAt: &streak, StatusChangedAt: &changed,
			}},
		},
		{
			name:   "row7 down failure after success resets success streak",
			policy: policy,
			state: SiteState{
				Status: domain.StatusDown, ConsecutiveSuccesses: 1,
				StreakStartedAt: &streak, StatusChangedAt: &changed,
			},
			result: fail,
			want: Decision{Next: SiteState{
				Status: domain.StatusDown, ConsecutiveFailures: 1,
				StreakStartedAt: &now, StatusChangedAt: &changed,
			}},
		},
		// Row 8: down + success below threshold → down (also threshold-1 for recovery).
		{
			name:   "row8 down first success at threshold-1",
			policy: policy,
			state: SiteState{
				Status: domain.StatusDown, ConsecutiveFailures: 7,
				StreakStartedAt: &streak, StatusChangedAt: &changed,
			},
			result: ok,
			want: Decision{Next: SiteState{
				Status: domain.StatusDown, ConsecutiveSuccesses: 1,
				StreakStartedAt: &now, StatusChangedAt: &changed,
			}},
		},
		// Row 9: down + success at/above threshold → up.
		{
			name:   "row9 down success at threshold",
			policy: policy,
			state: SiteState{
				Status: domain.StatusDown, ConsecutiveSuccesses: 1,
				StreakStartedAt: &streak, StatusChangedAt: &changed,
			},
			result: ok,
			want: Decision{
				Next: SiteState{
					Status: domain.StatusUp, ConsecutiveSuccesses: 2,
					StreakStartedAt: &streak, StatusChangedAt: &now,
				},
				Transition:    &Transition{From: domain.StatusDown, To: domain.StatusUp, At: now},
				CloseIncident: &streak,
				Notification:  kindPtr(domain.NotificationUp),
			},
		},
		{
			name:   "row9 down success above lowered threshold",
			policy: Policy{FailureThreshold: 3, RecoveryThreshold: 1},
			state: SiteState{
				Status: domain.StatusDown, ConsecutiveSuccesses: 4,
				StreakStartedAt: &streak, StatusChangedAt: &changed,
			},
			result: ok,
			want: Decision{
				Next: SiteState{
					Status: domain.StatusUp, ConsecutiveSuccesses: 5,
					StreakStartedAt: &streak, StatusChangedAt: &now,
				},
				Transition:    &Transition{From: domain.StatusDown, To: domain.StatusUp, At: now},
				CloseIncident: &streak,
				Notification:  kindPtr(domain.NotificationUp),
			},
		},
		// Unrelated fields pass through unchanged.
		{
			name:   "flapping flag is preserved",
			policy: policy,
			state: SiteState{
				Status: domain.StatusUp, ConsecutiveFailures: 2, Flapping: true,
				StreakStartedAt: &streak, StatusChangedAt: &changed,
			},
			result: fail,
			want: Decision{
				Next: SiteState{
					Status: domain.StatusDown, ConsecutiveFailures: 3, Flapping: true,
					StreakStartedAt: &streak, StatusChangedAt: &now,
				},
				Transition:   &Transition{From: domain.StatusUp, To: domain.StatusDown, At: now},
				OpenIncident: openAtStreak,
				Notification: kindPtr(domain.NotificationDown),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			before := cloneState(tt.state)
			got := Evaluate(tt.policy, tt.state, tt.result, 0)

			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Evaluate() =\n  %s\nwant\n  %s", fmtDecision(got), fmtDecision(tt.want))
			}
			if !reflect.DeepEqual(tt.state, before) {
				t.Errorf("Evaluate() modified its input state: got %+v, want %+v", tt.state, before)
			}
		})
	}
}

// FR-18 AC4: with FLAP_THRESHOLD = 0 the window count never changes the
// decision, and a stored flapping flag is neither cleared nor acted on.
func TestEvaluateFlapDisabledIgnoresTransitionsInWindow(t *testing.T) {
	t.Parallel()

	p := Policy{FailureThreshold: 3, RecoveryThreshold: 2, FlapThreshold: 0, FlapWindow: time.Minute}
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	long := now.Add(-time.Hour)
	r := domain.CheckResult{SiteID: 1, CheckedAt: now, ErrorKind: domain.ErrorKindTimeout}

	for _, s := range []SiteState{
		{Status: domain.StatusUp, ConsecutiveFailures: 2, StreakStartedAt: &now},                                           // transition
		{Status: domain.StatusUp, ConsecutiveFailures: 2, StreakStartedAt: &now, Flapping: true},                           // transition while flagged
		{Status: domain.StatusDown, ConsecutiveFailures: 4, StreakStartedAt: &now, Flapping: true, StatusChangedAt: &long}, // stable
	} {
		want := Evaluate(p, s, r, 0)
		for _, n := range []int{1, 5, 100} {
			if got := Evaluate(p, s, r, n); !reflect.DeepEqual(got, want) {
				t.Errorf("state %+v: Evaluate(transitionsInWindow=%d) = %s, want %s", s, n, fmtDecision(got), fmtDecision(want))
			}
		}
		if want.Next.Flapping != s.Flapping {
			t.Errorf("state %+v: flapping changed to %t with detection disabled", s, want.Next.Flapping)
		}
		if want.Notification != nil && *want.Notification != domain.NotificationDown {
			t.Errorf("state %+v: notification %s, want down or none", s, *want.Notification)
		}
	}
}

// TestEvaluateTimestampsDoNotAlias checks that returned timestamps are copies:
// a later change to the result's time must not leak into a stored decision.
func TestEvaluateTimestampsDoNotAlias(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	r := domain.CheckResult{SiteID: 1, CheckedAt: now, Success: true}
	got := Evaluate(Policy{FailureThreshold: 3, RecoveryThreshold: 2}, SiteState{Status: domain.StatusUnknown}, r, 0)

	if got.Next.StreakStartedAt == got.Next.StatusChangedAt {
		t.Error("StreakStartedAt and StatusChangedAt share one pointer")
	}
	*got.Next.StreakStartedAt = now.Add(time.Hour)
	if !got.Next.StatusChangedAt.Equal(now) || !got.Transition.At.Equal(now) {
		t.Errorf("changing StreakStartedAt changed other timestamps: %s", fmtDecision(got))
	}

	// Recovery: the incident's resolved_at must not share the streak pointer.
	streak := now.Add(-time.Minute)
	down := SiteState{Status: domain.StatusDown, ConsecutiveSuccesses: 1, StreakStartedAt: &streak}
	rec := Evaluate(Policy{FailureThreshold: 3, RecoveryThreshold: 2}, down, r, 0)
	if rec.CloseIncident == nil || rec.CloseIncident == rec.Next.StreakStartedAt {
		t.Fatalf("CloseIncident = %v aliases StreakStartedAt or is nil", rec.CloseIncident)
	}
	*rec.Next.StreakStartedAt = now.Add(time.Hour)
	if !rec.CloseIncident.Equal(now.Add(-time.Minute)) {
		t.Errorf("changing StreakStartedAt changed CloseIncident: %s", fmtDecision(rec))
	}
}

// FR-17 AC1: the cause is "<error_kind>: <error>" and never exceeds the
// incidents.cause limit, even for an error text longer than the checker emits.
func TestEvaluateIncidentCause(t *testing.T) {
	t.Parallel()

	p := Policy{FailureThreshold: 1, RecoveryThreshold: 1}
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

	tests := []struct {
		name string
		kind domain.ErrorKind
		err  string
		want string
	}{
		{"short", domain.ErrorKindDNS, "no such host", "dns: no such host"},
		{
			name: "exactly the limit",
			kind: domain.ErrorKindOther,
			err:  strings.Repeat("x", MaxCauseBytes-len("other: ")),
			want: "other: " + strings.Repeat("x", MaxCauseBytes-len("other: ")),
		},
		{
			name: "ascii over the limit",
			kind: domain.ErrorKindOther,
			err:  strings.Repeat("x", 1000),
			want: "other: " + strings.Repeat("x", MaxCauseBytes-len("other: ")),
		},
		{
			// "other: " is 7 bytes; 3-byte runes end at byte 598, the next
			// one would straddle 600 and must be dropped whole.
			name: "multibyte rune at the limit",
			kind: domain.ErrorKindOther,
			err:  strings.Repeat("€", 300),
			want: "other: " + strings.Repeat("€", (MaxCauseBytes-len("other: "))/3),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			r := domain.CheckResult{SiteID: 1, CheckedAt: now, ErrorKind: tt.kind, Error: tt.err, Attempts: 1}
			got := Evaluate(p, SiteState{Status: domain.StatusUp}, r, 0)
			if got.OpenIncident == nil {
				t.Fatalf("Evaluate() = %s, want an incident to open", fmtDecision(got))
			}
			c := got.OpenIncident.Cause
			if c != tt.want {
				t.Errorf("cause = %q (%d bytes), want %q (%d bytes)", c, len(c), tt.want, len(tt.want))
			}
			if len(c) > MaxCauseBytes || !utf8.ValidString(c) {
				t.Errorf("cause has %d bytes (valid UTF-8: %t), want ≤ %d valid bytes",
					len(c), utf8.ValidString(c), MaxCauseBytes)
			}
		})
	}
}

// A stored state without a streak start (not produced by Evaluate) still
// yields incident timestamps: the current check's time is used.
func TestEvaluateIncidentWithoutStreakStart(t *testing.T) {
	t.Parallel()

	p := Policy{FailureThreshold: 3, RecoveryThreshold: 2}
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

	fail := domain.CheckResult{SiteID: 1, CheckedAt: now, ErrorKind: domain.ErrorKindTimeout, Error: "t", Attempts: 1}
	down := Evaluate(p, SiteState{Status: domain.StatusUp, ConsecutiveFailures: 2}, fail, 0)
	want := &IncidentOpen{StartedAt: now, Cause: "timeout: t"}
	if !reflect.DeepEqual(down.OpenIncident, want) || down.CloseIncident != nil {
		t.Errorf("down: Evaluate() = %s, want open %+v", fmtDecision(down), *want)
	}

	ok := domain.CheckResult{SiteID: 1, CheckedAt: now, Success: true, StatusCode: 200, Attempts: 1}
	up := Evaluate(p, SiteState{Status: domain.StatusDown, ConsecutiveSuccesses: 1}, ok, 0)
	if up.CloseIncident == nil || !up.CloseIncident.Equal(now) || up.OpenIncident != nil {
		t.Errorf("up: Evaluate() = %s, want close at %s", fmtDecision(up), now.Format(time.RFC3339))
	}
}

func cloneState(s SiteState) SiteState {
	c := s
	if s.StreakStartedAt != nil {
		v := *s.StreakStartedAt
		c.StreakStartedAt = &v
	}
	if s.StatusChangedAt != nil {
		v := *s.StatusChangedAt
		c.StatusChangedAt = &v
	}
	return c
}

func fmtDecision(d Decision) string {
	ts := func(p *time.Time) string {
		if p == nil {
			return "<nil>"
		}
		return p.Format(time.RFC3339Nano)
	}
	tr := "<nil>"
	if d.Transition != nil {
		tr = fmt.Sprintf("%s->%s@%s", d.Transition.From, d.Transition.To, d.Transition.At.Format(time.RFC3339Nano))
	}
	open := "<nil>"
	if d.OpenIncident != nil {
		open = fmt.Sprintf("%s %q", d.OpenIncident.StartedAt.Format(time.RFC3339Nano), d.OpenIncident.Cause)
	}
	notif := "<nil>"
	if d.Notification != nil {
		notif = string(*d.Notification)
	}
	n := d.Next
	return fmt.Sprintf("{status=%s failures=%d successes=%d streak=%s flapping=%t changed=%s transition=%s "+
		"open=%s close=%s notification=%s}",
		n.Status, n.ConsecutiveFailures, n.ConsecutiveSuccesses, ts(n.StreakStartedAt), n.Flapping,
		ts(n.StatusChangedAt), tr, open, ts(d.CloseIncident), notif)
}
