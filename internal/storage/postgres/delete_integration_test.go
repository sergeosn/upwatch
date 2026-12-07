//go:build integration

package postgres

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/sergeosn/upwatch/internal/clock"
	"github.com/sergeosn/upwatch/internal/domain"
)

// countRows returns the number of rows of table with the given site_id.
func countRows(t *testing.T, conn *pgx.Conn, table string, siteID int64) int {
	t.Helper()
	var n int
	// table is a constant of the test, never input.
	if err := conn.QueryRow(t.Context(), `SELECT count(*) FROM `+table+` WHERE site_id = $1`, siteID).Scan(&n); err != nil {
		t.Fatalf("count %s of site %d: %v", table, siteID, err)
	}
	return n
}

func countSites(t *testing.T, conn *pgx.Conn) int {
	t.Helper()
	var n int
	if err := conn.QueryRow(t.Context(), `SELECT count(*) FROM sites`).Scan(&n); err != nil {
		t.Fatalf("count sites: %v", err)
	}
	return n
}

// FR-8 AC1, AC2: deleting a site removes it with its checks, incidents and
// notifications, pending ones included; other sites keep theirs. A second
// delete yields ErrNotFound.
func TestDeleteSiteCascades(t *testing.T) {
	s := newResultStore(t, clock.NewFake(siteTestNow))
	conn := rawConn(t)
	site := mustCreateSite(t, s, newSite("https://example.com/a", true))
	other := mustCreateSite(t, s, newSite("https://example.com/b", true))

	// up, then down ×3: checks, an open incident and a pending down
	// notification for both sites, plus one sent notification each.
	recordSequence(t, s, site.ID, siteTestNow, true, false, false, false)
	recordSequence(t, s, other.ID, siteTestNow, true, false, false, false)
	for _, id := range []int64{site.ID, other.ID} {
		insertOutboxRow(t, conn, outboxRow{siteID: id, state: domain.NotificationSent, sentAt: &siteTestNow})
		if countRows(t, conn, "checks", id) != 4 || countRows(t, conn, "incidents", id) != 1 ||
			countRows(t, conn, "notifications", id) != 2 {
			t.Fatalf("arrange: site %d has %d checks, %d incidents, %d notifications; want 4, 1, 2", id,
				countRows(t, conn, "checks", id), countRows(t, conn, "incidents", id),
				countRows(t, conn, "notifications", id))
		}
		var pending int
		if err := conn.QueryRow(t.Context(),
			`SELECT count(*) FROM notifications WHERE site_id = $1 AND state = 'pending'`, id).Scan(&pending); err != nil {
			t.Fatalf("count pending: %v", err)
		}
		if pending != 1 {
			t.Fatalf("arrange: site %d has %d pending notifications, want 1", id, pending)
		}
	}

	if err := s.DeleteSite(t.Context(), site.ID); err != nil {
		t.Fatalf("DeleteSite(%d) error = %v", site.ID, err)
	}

	if n := countRows(t, conn, "notifications", other.ID); n != 2 {
		t.Errorf("notifications of the other site = %d, want 2", n)
	}
	for _, table := range []string{"checks", "incidents", "notifications"} {
		if n := countRows(t, conn, table, site.ID); n != 0 {
			t.Errorf("%s of the deleted site = %d, want 0", table, n)
		}
	}
	if _, err := s.GetSite(t.Context(), site.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("GetSite(deleted) error = %v, want ErrNotFound", err)
	}
	if n := countRows(t, conn, "checks", other.ID); n != 4 {
		t.Errorf("checks of the other site = %d, want 4", n)
	}
	if n := countRows(t, conn, "incidents", other.ID); n != 1 {
		t.Errorf("incidents of the other site = %d, want 1", n)
	}
	mustGetSite(t, s, other.ID)

	if err := s.DeleteSite(t.Context(), site.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("second DeleteSite(%d) error = %v, want ErrNotFound", site.ID, err)
	}
}

// A missing site yields ErrNotFound; database errors are returned as such.
func TestDeleteSiteNotFoundAndErrors(t *testing.T) {
	s := newSiteStore(t)
	site := mustCreateSite(t, s, newSite("https://example.com/a", true))

	if err := s.DeleteSite(t.Context(), site.ID+1); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("DeleteSite(missing) error = %v, want ErrNotFound", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.DeleteSite(ctx, site.ID); err == nil || errors.Is(err, domain.ErrNotFound) {
		t.Errorf("DeleteSite(canceled ctx) error = %v, want a database error", err)
	}
	mustGetSite(t, s, site.ID)
}

// FR-9 AC1: with maxSites set, creating site maxSites+1 yields
// ErrLimitReached and stores nothing. Deleting a site frees a slot; the
// duplicate-URL check still applies under the limit.
func TestCreateSiteLimitReached(t *testing.T) {
	s := newSiteStore(t)
	conn := rawConn(t)
	const maxSites = 3

	var ids []int64
	for i := range maxSites {
		site, err := s.CreateSite(t.Context(), newSite(fmt.Sprintf("https://example.com/%d", i), true), maxSites, siteTestNow)
		if err != nil {
			t.Fatalf("CreateSite #%d error = %v", i+1, err)
		}
		ids = append(ids, site.ID)
	}

	_, err := s.CreateSite(t.Context(), newSite("https://example.com/over", true), maxSites, siteTestNow)
	if !errors.Is(err, domain.ErrLimitReached) {
		t.Fatalf("CreateSite #%d error = %v, want ErrLimitReached", maxSites+1, err)
	}
	if n := countSites(t, conn); n != maxSites {
		t.Errorf("sites = %d after the rejected create, want %d", n, maxSites)
	}

	// A lower limit than the current count is also reached.
	if _, err := s.CreateSite(t.Context(), newSite("https://example.com/low", true), 1, siteTestNow); !errors.Is(err, domain.ErrLimitReached) {
		t.Errorf("CreateSite with maxSites=1 error = %v, want ErrLimitReached", err)
	}

	if err := s.DeleteSite(t.Context(), ids[0]); err != nil {
		t.Fatalf("DeleteSite: %v", err)
	}
	if _, err := s.CreateSite(t.Context(), newSite("https://example.com/1", true), maxSites, siteTestNow); !errors.Is(err, domain.ErrAlreadyExists) {
		t.Errorf("duplicate CreateSite under the limit error = %v, want ErrAlreadyExists", err)
	}
	if _, err := s.CreateSite(t.Context(), newSite("https://example.com/again", true), maxSites, siteTestNow); err != nil {
		t.Errorf("CreateSite after a delete error = %v, want nil", err)
	}
	if n := countSites(t, conn); n != maxSites {
		t.Errorf("sites = %d, want %d", n, maxSites)
	}
}

// FR-9, PLAN R-3: concurrent creates cannot overshoot the limit; 10 creates
// with maxSites=5 store exactly 5 sites and the other 5 get ErrLimitReached.
func TestCreateSiteConcurrentLimit(t *testing.T) {
	s := newSiteStore(t)
	const (
		maxSites = 5
		creators = 10
	)

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		created int
		limited int
		other   []error
	)
	start := make(chan struct{})
	for i := range creators {
		wg.Go(func() {
			<-start
			_, err := s.CreateSite(t.Context(), newSite(fmt.Sprintf("https://example.com/%d", i), true), maxSites, siteTestNow)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				created++
			case errors.Is(err, domain.ErrLimitReached):
				limited++
			default:
				other = append(other, err)
			}
		})
	}
	close(start)
	wg.Wait()

	if len(other) > 0 {
		t.Fatalf("unexpected errors: %v", other)
	}
	if created != maxSites || limited != creators-maxSites {
		t.Errorf("created %d, limited %d; want %d, %d", created, limited, maxSites, creators-maxSites)
	}
	if n := countSites(t, rawConn(t)); n != maxSites {
		t.Errorf("sites = %d, want %d", n, maxSites)
	}
}

// Database errors while enforcing the limit are returned, not reported as
// ErrLimitReached.
func TestCreateSiteLimitDatabaseErrors(t *testing.T) {
	s := newSiteStore(t)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.CreateSite(ctx, newSite("https://example.com/a", true), 5, siteTestNow); err == nil ||
		errors.Is(err, domain.ErrLimitReached) {
		t.Errorf("CreateSite(canceled ctx) error = %v, want a database error", err)
	}

	bad := newSite("https://example.com/b", true)
	bad.Name = "" // violates CHECK (char_length(name) BETWEEN 1 AND 100)
	if _, err := s.CreateSite(t.Context(), bad, 5, siteTestNow); err == nil ||
		errors.Is(err, domain.ErrLimitReached) || errors.Is(err, domain.ErrAlreadyExists) {
		t.Errorf("CreateSite(invalid) error = %v, want a database error", err)
	}
	if n := countSites(t, rawConn(t)); n != 0 {
		t.Errorf("sites = %d, want 0", n)
	}
}
