package monitor

import (
	"reflect"
	"testing"
	"time"

	"github.com/sergeosn/upwatch/internal/domain"
)

// flapPolicy is the default policy of SPEC §11 with flap detection on:
// 3 failures, 2 successes, 4 transitions in 30 minutes.
var flapPolicy = Policy{FailureThreshold: 3, RecoveryThreshold: 2, FlapThreshold: 4, FlapWindow: 30 * time.Minute}

// simIncident is an incident as the store would hold it, for counting
// transitions the way SPEC §6.5 defines them.
type simIncident struct {
	startedAt  time.Time
	resolvedAt *time.Time
}

// transitionsIn counts incident starts and recoveries in (t − w, t] (SPEC §6.5).
func transitionsIn(incidents []simIncident, t time.Time, w time.Duration) int {
	in := func(x time.Time) bool { return x.After(t.Add(-w)) && !x.After(t) }
	n := 0
	for _, i := range incidents {
		if in(i.startedAt) {
			n++
		}
		if i.resolvedAt != nil && in(*i.resolvedAt) {
			n++
		}
	}
	return n
}

// FR-18 AC1–AC3: the example timeline of SPEC §8.6. One check per minute from
// 09:50 to 10:55; the target fails in [09:58, 10:03], [10:08, 10:13] and
// [10:18, 10:20], so with 3 failures / 2 successes the status changes at
// DOWN 10:00, UP 10:05, DOWN 10:10, UP 10:15, DOWN 10:20, UP 10:22.
func TestEvaluateFlapTimeline(t *testing.T) {
	t.Parallel()

	at := func(hh, mm int) time.Time { return time.Date(2026, 12, 6, hh, mm, 0, 0, time.UTC) }
	failing := func(x time.Time) bool {
		for _, w := range [][2]time.Time{
			{at(9, 58), at(10, 3)}, {at(10, 8), at(10, 13)}, {at(10, 18), at(10, 20)},
		} {
			if !x.Before(w[0]) && !x.After(w[1]) {
				return true
			}
		}
		return false
	}

	type event struct {
		at     time.Time
		to     domain.Status
		notify domain.NotificationKind // "" = none
	}
	wantTransitions := []event{
		{at(9, 50), domain.StatusUp, ""}, // unknown → up: no notification (FR-19 AC1)
		{at(10, 0), domain.StatusDown, domain.NotificationDown},
		{at(10, 5), domain.StatusUp, domain.NotificationUp},
		{at(10, 10), domain.StatusDown, domain.NotificationDown},
		{at(10, 15), domain.StatusUp, domain.NotificationFlappingStart}, // 4th transition (AC1)
		{at(10, 20), domain.StatusDown, ""},                             // silent while flapping (AC2)
		{at(10, 22), domain.StatusUp, ""},
	}
	wantNotifications := map[time.Time]domain.NotificationKind{
		at(10, 0): domain.NotificationDown, at(10, 5): domain.NotificationUp,
		at(10, 10): domain.NotificationDown, at(10, 15): domain.NotificationFlappingStart,
		at(10, 52): domain.NotificationFlappingEnd, // stable for FLAP_WINDOW since 10:22 (AC3)
	}

	state := SiteState{Status: domain.StatusUnknown}
	var incidents []simIncident
	var gotTransitions []event
	gotNotifications := map[time.Time]domain.NotificationKind{}

	for now := at(9, 50); !now.After(at(10, 55)); now = now.Add(time.Minute) {
		r := domain.CheckResult{SiteID: 1, CheckedAt: now, Success: true, StatusCode: 200, Attempts: 1}
		if failing(now) {
			r = domain.CheckResult{
				SiteID: 1, CheckedAt: now, StatusCode: 503, Attempts: 1,
				ErrorKind: domain.ErrorKindHTTPStatus, Error: "unexpected status 503",
			}
		}
		d := Evaluate(flapPolicy, state, r, transitionsIn(incidents, now, flapPolicy.FlapWindow))

		// Incidents are recorded regardless of flapping (§8.6).
		if d.CloseIncident != nil {
			incidents[len(incidents)-1].resolvedAt = d.CloseIncident
		}
		if d.OpenIncident != nil {
			incidents = append(incidents, simIncident{startedAt: d.OpenIncident.StartedAt})
		}
		if d.Transition != nil {
			e := event{at: now, to: d.Transition.To}
			if d.Notification != nil {
				e.notify = *d.Notification
			}
			gotTransitions = append(gotTransitions, e)
		}
		if d.Notification != nil {
			gotNotifications[now] = *d.Notification
		}
		if wantFlapping := !now.Before(at(10, 15)) && now.Before(at(10, 52)); d.Next.Flapping != wantFlapping {
			t.Errorf("%s: flapping = %t, want %t", now.Format("15:04"), d.Next.Flapping, wantFlapping)
		}
		state = d.Next
	}

	if !reflect.DeepEqual(gotTransitions, wantTransitions) {
		t.Errorf("transitions =\n  %+v\nwant\n  %+v", gotTransitions, wantTransitions)
	}
	if !reflect.DeepEqual(gotNotifications, wantNotifications) {
		t.Errorf("notifications = %v, want %v", gotNotifications, wantNotifications)
	}
	if len(incidents) != 3 {
		t.Fatalf("incidents = %d, want 3 (one per outage, flapping or not)", len(incidents))
	}
	for i, in := range incidents {
		if in.resolvedAt == nil {
			t.Errorf("incident %d opened at %s is still open", i, in.startedAt.Format("15:04"))
		}
	}
}

// FR-18 AC1–AC3 and FR-19 AC1, one decision at a time: which notification a
// check produces and how the flapping flag changes.
func TestEvaluateFlapDecisions(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	streak := now.Add(-2 * time.Minute)
	recent := now.Add(-10 * time.Minute)                        // inside the window
	edge := now.Add(-flapPolicy.FlapWindow)                     // exactly FLAP_WINDOW ago
	justInside := now.Add(-flapPolicy.FlapWindow + time.Second) // one second short
	long := now.Add(-time.Hour)                                 // well past the window

	ok := domain.CheckResult{SiteID: 1, CheckedAt: now, Success: true, StatusCode: 200, Attempts: 1}
	fail := domain.CheckResult{SiteID: 1, CheckedAt: now, ErrorKind: domain.ErrorKindTimeout, Error: "t", Attempts: 1}

	// States one check before a transition.
	upAboutToFail := SiteState{Status: domain.StatusUp, ConsecutiveFailures: 2, StreakStartedAt: &streak, StatusChangedAt: &recent}
	downAboutToRecover := SiteState{Status: domain.StatusDown, ConsecutiveSuccesses: 1, StreakStartedAt: &streak, StatusChangedAt: &recent}
	unknownAboutToFail := SiteState{Status: domain.StatusUnknown, ConsecutiveFailures: 2, StreakStartedAt: &streak}
	flagged := func(s SiteState) SiteState { s.Flapping = true; return s }
	stableUp := func(changed *time.Time) SiteState {
		return SiteState{
			Status: domain.StatusUp, ConsecutiveSuccesses: 5, StreakStartedAt: &streak,
			StatusChangedAt: changed, Flapping: true,
		}
	}

	tests := []struct {
		name         string
		state        SiteState
		result       domain.CheckResult
		transitions  int
		wantNotify   domain.NotificationKind // "" = none
		wantFlapping bool
	}{
		{"down below threshold notifies down", upAboutToFail, fail, 2, domain.NotificationDown, false},
		{"up below threshold notifies up", downAboutToRecover, ok, 2, domain.NotificationUp, false},
		{"4th transition starts flapping instead of down", upAboutToFail, fail, 3, domain.NotificationFlappingStart, true},
		{"4th transition starts flapping instead of up", downAboutToRecover, ok, 3, domain.NotificationFlappingStart, true},
		{"more than threshold also starts flapping", upAboutToFail, fail, 10, domain.NotificationFlappingStart, true},
		{"transition while flapping is silent (down)", flagged(upAboutToFail), fail, 9, "", true},
		{"transition while flapping is silent (up)", flagged(downAboutToRecover), ok, 9, "", true},
		{"unknown to down notifies down", unknownAboutToFail, fail, 0, domain.NotificationDown, false},
		{"unknown to down can start flapping", unknownAboutToFail, fail, 3, domain.NotificationFlappingStart, true},
		{"unknown to up never notifies", SiteState{Status: domain.StatusUnknown}, ok, 3, "", false},
		{"stable for exactly the window ends flapping", stableUp(&edge), ok, 0, domain.NotificationFlappingEnd, false},
		{"stable for longer ends flapping", stableUp(&long), fail, 0, domain.NotificationFlappingEnd, false},
		{"failure without transition inside the window keeps flapping", stableUp(&streak), fail, 0, "", true},
		{"one second short keeps flapping", stableUp(&justInside), ok, 0, "", true},
		{"flapping without status_changed_at ends", stableUp(nil), ok, 0, domain.NotificationFlappingEnd, false},
		{"no transition and not flapping is silent", SiteState{Status: domain.StatusUp, ConsecutiveSuccesses: 1, StatusChangedAt: &edge}, ok, 5, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			before := cloneState(tt.state)
			d := Evaluate(flapPolicy, tt.state, tt.result, tt.transitions)

			var got domain.NotificationKind
			if d.Notification != nil {
				got = *d.Notification
			}
			if got != tt.wantNotify || d.Next.Flapping != tt.wantFlapping {
				t.Errorf("Evaluate() = %s, want notification %q, flapping %t", fmtDecision(d), tt.wantNotify, tt.wantFlapping)
			}
			if !reflect.DeepEqual(tt.state, before) {
				t.Errorf("Evaluate() modified its input state: got %+v, want %+v", tt.state, before)
			}
		})
	}
}

// §8.6: incidents are recorded while flapping; flapping only changes the
// notification, never the status, counters or incident fields.
func TestEvaluateFlappingKeepsIncidents(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	streak := now.Add(-2 * time.Minute)
	fail := domain.CheckResult{SiteID: 1, CheckedAt: now, ErrorKind: domain.ErrorKindTimeout, Error: "t", Attempts: 1}
	ok := domain.CheckResult{SiteID: 1, CheckedAt: now, Success: true, StatusCode: 200, Attempts: 1}
	noFlap := Policy{FailureThreshold: 3, RecoveryThreshold: 2}

	for _, tc := range []struct {
		name  string
		state SiteState
		r     domain.CheckResult
	}{
		{"down", SiteState{Status: domain.StatusUp, ConsecutiveFailures: 2, StreakStartedAt: &streak, Flapping: true}, fail},
		{"up", SiteState{Status: domain.StatusDown, ConsecutiveSuccesses: 1, StreakStartedAt: &streak, Flapping: true}, ok},
	} {
		got := Evaluate(flapPolicy, tc.state, tc.r, 9)
		base := Evaluate(noFlap, tc.state, tc.r, 0)
		if got.Notification != nil {
			t.Errorf("%s: notification %s while flapping, want none", tc.name, *got.Notification)
		}
		got.Notification, base.Notification = nil, nil
		if !reflect.DeepEqual(got, base) {
			t.Errorf("%s: flapping decision %s differs from the plain one %s beyond the notification",
				tc.name, fmtDecision(got), fmtDecision(base))
		}
		if got.OpenIncident == nil && got.CloseIncident == nil {
			t.Errorf("%s: no incident change while flapping: %s", tc.name, fmtDecision(got))
		}
	}
}
