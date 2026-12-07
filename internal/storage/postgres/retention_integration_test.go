//go:build integration

package postgres

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sergeosn/upwatch/internal/domain"
)

// ids returns the ids of table in ascending order.
func ids(t *testing.T, conn *pgx.Conn, table string) []int64 {
	t.Helper()
	// table is a constant of the test, never input.
	rows, err := conn.Query(t.Context(), `SELECT id FROM `+table+` ORDER BY id`)
	if err != nil {
		t.Fatalf("select %s: %v", table, err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		t.Fatalf("collect %s: %v", table, err)
	}
	return out
}

// deleteUntilShort calls del until a batch returns fewer than batch rows and
// returns the per-call counts, as the retention job does.
func deleteUntilShort(t *testing.T, del func(context.Context, time.Time, int) (int64, error), cutoff time.Time, batch int) []int64 {
	t.Helper()
	var counts []int64
	for {
		n, err := del(t.Context(), cutoff, batch)
		if err != nil {
			t.Fatalf("delete: %v", err)
		}
		counts = append(counts, n)
		if n < int64(batch) || len(counts) > 100 {
			return counts
		}
	}
}

// FR-30 AC1 with RETENTION = 1h: checks and sent/failed notifications older
// than 1 h are deleted in batches; newer rows, pending notifications of any
// age and incidents remain.
func TestRetentionDeletesExpiredRows(t *testing.T) {
	s := newSiteStore(t)
	conn := rawConn(t)
	a := mustCreateSite(t, s, newSite("https://example.com/a", true))
	b := mustCreateSite(t, s, newSite("https://example.com/b", true))
	now := siteTestNow
	cutoff := now.Add(-time.Hour)

	check := func(siteID int64, at time.Time) int64 {
		return insertCheck(t, conn, domain.Check{
			SiteID: siteID, CheckedAt: at, Success: true,
			StatusCode: ptr(200), ResponseTimeMS: ptr(10), Attempts: 1,
		})
	}
	var keepChecks []int64
	for _, site := range []int64{a.ID, b.ID} {
		check(site, now.Add(-48*time.Hour))
		check(site, now.Add(-2*time.Hour))
		check(site, cutoff.Add(-time.Microsecond))
		keepChecks = append(keepChecks,
			check(site, cutoff), // exactly at the cutoff: not older, kept
			check(site, now.Add(-59*time.Minute)),
			check(site, now))
	}
	slices.Sort(keepChecks)

	old := now.Add(-2 * time.Hour)
	notif := func(siteID int64, state domain.NotificationState, created time.Time) int64 {
		r := outboxRow{siteID: siteID, state: state, created: created, next: created}
		switch state {
		case domain.NotificationSent:
			r.sentAt = &created
		case domain.NotificationFailed:
			r.lastError = ptr("telegram 400")
		}
		return insertOutboxRow(t, conn, r)
	}
	notif(a.ID, domain.NotificationSent, old)
	notif(a.ID, domain.NotificationFailed, old)
	notif(b.ID, domain.NotificationSent, now.Add(-30*24*time.Hour))
	keepNotifs := []int64{
		notif(a.ID, domain.NotificationPending, old), // pending: never deleted
		notif(b.ID, domain.NotificationPending, now.Add(-30*24*time.Hour)),
		notif(a.ID, domain.NotificationSent, now.Add(-time.Minute)),
		notif(b.ID, domain.NotificationFailed, now),
	}
	slices.Sort(keepNotifs)

	incidents := []int64{
		insertIncident(t, conn, a.ID, now.Add(-72*time.Hour), ptr(now.Add(-71*time.Hour))),
		insertIncident(t, conn, a.ID, now.Add(-3*time.Hour), nil),
		insertIncident(t, conn, b.ID, now.Add(-time.Minute), nil),
	}

	// 6 expired checks in batches of 4: 4, 2.
	if got := deleteUntilShort(t, s.DeleteChecksBefore, cutoff, 4); !slices.Equal(got, []int64{4, 2}) {
		t.Errorf("check batches = %v, want [4 2]", got)
	}
	// 3 expired notifications in batches of 3: 3, 0.
	if got := deleteUntilShort(t, s.DeleteNotificationsBefore, cutoff, 3); !slices.Equal(got, []int64{3, 0}) {
		t.Errorf("notification batches = %v, want [3 0]", got)
	}

	if got := ids(t, conn, "checks"); !slices.Equal(got, keepChecks) {
		t.Errorf("checks left = %v, want %v", got, keepChecks)
	}
	if got := ids(t, conn, "notifications"); !slices.Equal(got, keepNotifs) {
		t.Errorf("notifications left = %v, want %v", got, keepNotifs)
	}
	if got := ids(t, conn, "incidents"); !slices.Equal(got, incidents) {
		t.Errorf("incidents left = %v, want %v (untouched)", got, incidents)
	}

	// A second pass finds nothing.
	if n, err := s.DeleteChecksBefore(t.Context(), cutoff, 100); n != 0 || err != nil {
		t.Errorf("second DeleteChecksBefore = (%d, %v), want (0, nil)", n, err)
	}
	if n, err := s.DeleteNotificationsBefore(t.Context(), cutoff, 100); n != 0 || err != nil {
		t.Errorf("second DeleteNotificationsBefore = (%d, %v), want (0, nil)", n, err)
	}
}

// A non-positive batch deletes nothing; a database error is returned and
// deletes nothing.
func TestRetentionBatchLimitsAndErrors(t *testing.T) {
	s := newSiteStore(t)
	conn := rawConn(t)
	site := mustCreateSite(t, s, newSite("https://example.com/a", true))
	old := siteTestNow.Add(-2 * time.Hour)
	insertCheck(t, conn, domain.Check{SiteID: site.ID, CheckedAt: old, Success: true, Attempts: 1})
	insertOutboxRow(t, conn, outboxRow{siteID: site.ID, state: domain.NotificationSent, created: old, sentAt: &old})

	for name, del := range map[string]func(context.Context, time.Time, int) (int64, error){
		"checks":        s.DeleteChecksBefore,
		"notifications": s.DeleteNotificationsBefore,
	} {
		if n, err := del(t.Context(), siteTestNow, 0); n != 0 || err != nil {
			t.Errorf("%s batch 0 = (%d, %v), want (0, nil)", name, n, err)
		}
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		if n, err := del(canceled, siteTestNow, 10); n != 0 || err == nil {
			t.Errorf("%s with cancelled ctx = (%d, %v), want (0, error)", name, n, err)
		}
	}
	if got := len(ids(t, conn, "checks")); got != 1 {
		t.Errorf("checks left = %d, want 1", got)
	}
	if got := len(ids(t, conn, "notifications")); got != 1 {
		t.Errorf("notifications left = %d, want 1", got)
	}

	// A closed pool fails at begin.
	s.Close()
	if _, err := s.DeleteChecksBefore(t.Context(), siteTestNow, 10); err == nil {
		t.Error("DeleteChecksBefore on a closed store succeeded, want an error")
	}
}
