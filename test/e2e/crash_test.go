//go:build e2e

package e2e

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// siteState is the durable state of a site that NFR-4 requires to survive
// a crash unchanged.
type siteState struct {
	Status               string
	ConsecutiveFailures  int
	ConsecutiveSuccesses int
	StreakStartedAt      *time.Time
	Flapping             bool
	StatusChangedAt      *time.Time
	LastCheckedAt        *time.Time
}

// openIncident is the site's unresolved incident.
type openIncident struct {
	ID        int64
	StartedAt time.Time
	Cause     string
}

// crashSnapshot is everything compared before and after the restart.
type crashSnapshot struct {
	Site     siteState
	Incident openIncident
	Checks   int64
}

// takeSnapshot reads the site's state, its single open incident and its
// check count.
func takeSnapshot(t *testing.T, db *pgxpool.Pool, siteID int64) crashSnapshot {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), requestTimeout)
	defer cancel()
	var s crashSnapshot
	err := db.QueryRow(ctx, `SELECT status, consecutive_failures, consecutive_successes, streak_started_at,
		       flapping, status_changed_at, last_checked_at
		FROM sites WHERE id = $1`, siteID).Scan(
		&s.Site.Status, &s.Site.ConsecutiveFailures, &s.Site.ConsecutiveSuccesses, &s.Site.StreakStartedAt,
		&s.Site.Flapping, &s.Site.StatusChangedAt, &s.Site.LastCheckedAt)
	if err != nil {
		t.Fatalf("read site: %v", err)
	}
	err = db.QueryRow(ctx, `SELECT id, started_at, cause FROM incidents
		WHERE site_id = $1 AND resolved_at IS NULL`, siteID).Scan(
		&s.Incident.ID, &s.Incident.StartedAt, &s.Incident.Cause)
	if err != nil {
		t.Fatalf("read the open incident: %v", err)
	}
	s.Checks = countChecks(t, db, siteID).Total
	return s
}

// E2E-4 (SPEC §13.3), NFR-4, FR-21 AC6: a down notification that Telegram
// keeps refusing is still pending when the process is killed with SIGKILL.
// A second process on the same database delivers it once Telegram is back,
// and the site's status, counters and open incident are what they were at
// the crash.
func TestE2E4CrashDurability(t *testing.T) {
	testDB.Reset(t)
	tgm := newFakeTelegram(t)
	tgm.SetStatus(http.StatusInternalServerError)
	tg := newTarget(t)
	db := dbPool(t)
	env := subprocessEnv(tgm)

	first := startProcess(t, env)
	s := first.api.CreateSite(newSiteRequest(tg.URL()))
	waitFor(t, 6*time.Second, func() bool { return first.api.GetSite(s.ID).Status == "up" })
	tg.SetStatus(http.StatusInternalServerError)
	waitFor(t, 20*time.Second, func() bool { return first.api.GetSite(s.ID).Status == "down" })
	// The down notification has been tried and refused at least once.
	var before []storedNotification
	waitFor(t, 5*time.Second, func() bool {
		before = siteNotifications(t, db, s.ID)
		return len(before) == 1 && before[0].Attempts >= 1
	})

	first.kill(t)

	// The second process must not check the site before the comparison:
	// every check of a still failing target would change the counters. The
	// schedule (next_check_at) is not part of the state under test.
	ctx, cancel := context.WithTimeout(t.Context(), requestTimeout)
	defer cancel()
	if _, err := db.Exec(ctx,
		`UPDATE sites SET next_check_at = next_check_at + interval '1 hour' WHERE id = $1`, s.ID); err != nil {
		t.Fatalf("postpone the next check: %v", err)
	}
	snap := takeSnapshot(t, db, s.ID)
	pending := siteNotifications(t, db, s.ID)
	if len(pending) != 1 || pending[0].Kind != "down" || pending[0].State != "pending" {
		t.Fatalf("notifications after the crash = %+v, want one pending down", pending)
	}
	if snap.Site.Status != "down" || snap.Site.ConsecutiveFailures < 3 {
		t.Fatalf("site at the crash = %+v, want down with ≥ 3 failures", snap.Site)
	}
	if n := len(tgm.Messages()); n != 0 {
		t.Fatalf("Telegram accepted %d messages before the crash, want 0", n)
	}

	tgm.SetStatus(http.StatusOK)
	second := startProcess(t, env)

	delivered := waitAllSent(t, db, s.ID, 1, 10*time.Second)
	msgs := tgm.Messages()
	if len(msgs) != 1 || msgs[0].Text != pending[0].Message {
		t.Fatalf("Telegram messages = %q, want exactly the pending down message %q",
			messageKinds(msgs), pending[0].Message)
	}
	if delivered[0].Attempts <= pending[0].Attempts {
		t.Errorf("attempts = %d after delivery, want > %d at the crash", delivered[0].Attempts, pending[0].Attempts)
	}

	after := takeSnapshot(t, db, s.ID)
	if !equalSnapshots(snap, after) {
		t.Errorf("state after the restart = %+v, want the state at the crash %+v", after, snap)
	}
	if got := second.api.GetSite(s.ID); got.Status != "down" || got.ConsecutiveFailures != snap.Site.ConsecutiveFailures {
		t.Errorf("GET site after the restart: status %q, consecutive_failures %d; want down and %d",
			got.Status, got.ConsecutiveFailures, snap.Site.ConsecutiveFailures)
	}
}

// equalSnapshots compares two snapshots, timestamps with time.Equal.
func equalSnapshots(a, b crashSnapshot) bool {
	return a.Site.Status == b.Site.Status &&
		a.Site.ConsecutiveFailures == b.Site.ConsecutiveFailures &&
		a.Site.ConsecutiveSuccesses == b.Site.ConsecutiveSuccesses &&
		equalTime(a.Site.StreakStartedAt, b.Site.StreakStartedAt) &&
		a.Site.Flapping == b.Site.Flapping &&
		equalTime(a.Site.StatusChangedAt, b.Site.StatusChangedAt) &&
		equalTime(a.Site.LastCheckedAt, b.Site.LastCheckedAt) &&
		a.Incident.ID == b.Incident.ID &&
		a.Incident.StartedAt.Equal(b.Incident.StartedAt) &&
		a.Incident.Cause == b.Incident.Cause &&
		a.Checks == b.Checks
}

// equalTime reports whether two nullable timestamps are both null or equal.
func equalTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}
