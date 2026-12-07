//go:build e2e

package e2e

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// storedCheck is one row of the checks table.
type storedCheck struct {
	ID        int64
	CheckedAt time.Time
	Success   bool
}

// siteChecks returns every stored check of a site, oldest first.
func siteChecks(t *testing.T, db *pgxpool.Pool, siteID int64) []storedCheck {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), requestTimeout)
	defer cancel()
	rows, err := db.Query(ctx,
		`SELECT id, checked_at, success FROM checks WHERE site_id = $1 ORDER BY checked_at, id`, siteID)
	if err != nil {
		t.Fatalf("query checks: %v", err)
	}
	checks, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (storedCheck, error) {
		var c storedCheck
		err := r.Scan(&c.ID, &c.CheckedAt, &c.Success)
		return c, err
	})
	if err != nil {
		t.Fatalf("read checks: %v", err)
	}
	return checks
}

// statusChangedAt reads sites.status_changed_at at full database precision.
func statusChangedAt(t *testing.T, db *pgxpool.Pool, siteID int64) time.Time {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), requestTimeout)
	defer cancel()
	var at *time.Time
	if err := db.QueryRow(ctx, `SELECT status_changed_at FROM sites WHERE id = $1`, siteID).Scan(&at); err != nil {
		t.Fatalf("query status_changed_at: %v", err)
	}
	if at == nil {
		t.Fatalf("site %d: status_changed_at is null", siteID)
	}
	return *at
}

// assertAPITime checks that an API timestamp (SPEC §7.1, millisecond
// precision) shows want.
func assertAPITime(t *testing.T, field string, got *string, want time.Time) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s is null, want %s", field, want.UTC().Format(time.RFC3339Nano))
	}
	parsed, err := time.Parse(time.RFC3339Nano, *got)
	if err != nil {
		t.Fatalf("%s %q: %v", field, *got, err)
	}
	if w := want.Truncate(time.Millisecond); !parsed.Equal(w) {
		t.Errorf("%s = %s, want %s", field, *got, w.UTC().Format(time.RFC3339Nano))
	}
}

// newSiteRequest is the POST body of a site checked every second.
func newSiteRequest(url string) map[string]any {
	return map[string]any{"url": url, "interval_seconds": 1, "timeout_seconds": 1}
}

// E2E-1 (SPEC §13.3), FR-1 AC1, FR-5, FR-10, FR-11: a site checked every
// second is up within 3 s with at least one stored check.
func TestE2E1HappyPath(t *testing.T) {
	svc := startApp(t, nil)
	tg := newTarget(t)
	db := dbPool(t)

	created := svc.api.CreateSite(newSiteRequest(tg.URL()))
	if created.Status != "unknown" || created.LastCheck != nil {
		t.Fatalf("new site: status %q, last_check %v; want unknown and null", created.Status, created.LastCheck)
	}

	var got site
	waitFor(t, 3*time.Second, func() bool {
		got = svc.api.GetSite(created.ID)
		return got.Status == "up"
	})

	if got.LastCheck == nil || !got.LastCheck.Success ||
		got.LastCheck.StatusCode == nil || *got.LastCheck.StatusCode != http.StatusOK {
		t.Errorf("last_check = %+v, want a successful check with status_code 200", got.LastCheck)
	}
	if n := len(siteChecks(t, db, created.ID)); n < 1 {
		t.Errorf("stored checks = %d, want ≥ 1", n)
	}
	if tg.hits.Load() < 1 {
		t.Error("target was never requested")
	}
}

// E2E-2 Stage 1 part (SPEC §13.3), FR-16 AC2: with FAILURE_THRESHOLD = 3 the
// site turns down on exactly the 3rd failed check, and with
// RECOVERY_THRESHOLD = 2 it turns up on exactly the 2nd successful one.
// "Exactly" is asserted through status_changed_at, which equals checked_at
// of the check that caused the transition (SPEC §8.4).
func TestE2E2OutageAndRecovery(t *testing.T) {
	svc := startApp(t, nil)
	tg := newTarget(t)
	db := dbPool(t)

	s := svc.api.CreateSite(newSiteRequest(tg.URL()))
	waitFor(t, 6*time.Second, func() bool { return svc.api.GetSite(s.ID).Status == "up" })

	// Outage.
	tg.SetStatus(http.StatusInternalServerError)
	var down site
	waitFor(t, 20*time.Second, func() bool {
		down = svc.api.GetSite(s.ID)
		return down.Status == "down"
	})

	checks := siteChecks(t, db, s.ID)
	firstFail := -1
	for i, c := range checks {
		if !c.Success {
			firstFail = i
			break
		}
	}
	if firstFail < 1 || firstFail+3 > len(checks) {
		t.Fatalf("checks %+v: want ≥ 1 success followed by ≥ 3 failures", checks)
	}
	for _, c := range checks[firstFail : firstFail+3] {
		if c.Success {
			t.Fatalf("checks %+v: a success interrupts the first 3 failures", checks)
		}
	}
	thirdFail := checks[firstFail+2]
	if got := statusChangedAt(t, db, s.ID); !got.Equal(thirdFail.CheckedAt) {
		t.Errorf("down: status_changed_at = %s, want checked_at of the 3rd failed check %s (2nd: %s)",
			got, thirdFail.CheckedAt, checks[firstFail+1].CheckedAt)
	}
	assertAPITime(t, "down: status_changed_at", down.StatusChangedAt, thirdFail.CheckedAt)

	// Recovery.
	tg.SetStatus(http.StatusOK)
	var up site
	waitFor(t, 20*time.Second, func() bool {
		up = svc.api.GetSite(s.ID)
		return up.Status == "up"
	})

	checks = siteChecks(t, db, s.ID)
	lastFail := -1
	for i, c := range checks {
		if !c.Success {
			lastFail = i
		}
	}
	if lastFail+2 >= len(checks) {
		t.Fatalf("checks %+v: want ≥ 2 successes after the last failure", checks)
	}
	secondSuccess := checks[lastFail+2]
	if got := statusChangedAt(t, db, s.ID); !got.Equal(secondSuccess.CheckedAt) {
		t.Errorf("up: status_changed_at = %s, want checked_at of the 2nd successful check %s (1st: %s)",
			got, secondSuccess.CheckedAt, checks[lastFail+1].CheckedAt)
	}
	assertAPITime(t, "up: status_changed_at", up.StatusChangedAt, secondSuccess.CheckedAt)
}
