package monitor

import (
	"fmt"
	"reflect"
	"testing"
	"time"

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
				Transition: &Transition{From: domain.StatusUnknown, To: domain.StatusDown, At: now},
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
				Transition: &Transition{From: domain.StatusUnknown, To: domain.StatusDown, At: now},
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
				Transition: &Transition{From: domain.StatusUp, To: domain.StatusDown, At: now},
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
				Transition: &Transition{From: domain.StatusUp, To: domain.StatusDown, At: now},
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
				Transition: &Transition{From: domain.StatusDown, To: domain.StatusUp, At: now},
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
				Transition: &Transition{From: domain.StatusDown, To: domain.StatusUp, At: now},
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
				Transition: &Transition{From: domain.StatusUp, To: domain.StatusDown, At: now},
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

// TestEvaluateIgnoresTransitionsInWindow pins Stage 1 behavior: flapping is
// not evaluated until T-60, so the window count must not change the decision.
func TestEvaluateIgnoresTransitionsInWindow(t *testing.T) {
	t.Parallel()

	p := Policy{FailureThreshold: 3, RecoveryThreshold: 2}
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	s := SiteState{Status: domain.StatusUp, ConsecutiveFailures: 2, StreakStartedAt: &now}
	r := domain.CheckResult{SiteID: 1, CheckedAt: now, ErrorKind: domain.ErrorKindTimeout}

	want := Evaluate(p, s, r, 0)
	for _, n := range []int{1, 5, 100} {
		if got := Evaluate(p, s, r, n); !reflect.DeepEqual(got, want) {
			t.Errorf("Evaluate(transitionsInWindow=%d) = %s, want %s", n, fmtDecision(got), fmtDecision(want))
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
	n := d.Next
	return fmt.Sprintf("{status=%s failures=%d successes=%d streak=%s flapping=%t changed=%s transition=%s}",
		n.Status, n.ConsecutiveFailures, n.ConsecutiveSuccesses, ts(n.StreakStartedAt), n.Flapping,
		ts(n.StatusChangedAt), tr)
}
