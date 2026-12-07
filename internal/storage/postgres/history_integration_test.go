//go:build integration

package postgres

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sergeosn/upwatch/internal/domain"
)

// historyBase is the reference time of the history tests (µs precision).
var historyBase = time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)

// insertChecksSeries stores n successful checks of siteID; check i (0-based)
// has checked_at = start + (i / 2) seconds, so every two checks share a
// checked_at and only the id breaks the tie.
func insertChecksSeries(t *testing.T, conn *pgx.Conn, siteID int64, start time.Time, n int) {
	t.Helper()
	_, err := conn.Exec(t.Context(),
		`INSERT INTO checks (site_id, checked_at, success, status_code, response_time_ms, attempts)
		 SELECT $1, $2::timestamptz + ((i / 2) * interval '1 second'), true, 200, 100, 1
		 FROM generate_series(0, $3 - 1) AS i
		 ORDER BY i`,
		siteID, start, n)
	if err != nil {
		t.Fatalf("insert %d checks: %v", n, err)
	}
}

// insertIncident stores an incident row directly and returns its id.
// resolved nil makes it open.
func insertIncident(t *testing.T, conn *pgx.Conn, siteID int64, started time.Time, resolved *time.Time) int64 {
	t.Helper()
	var reason *string
	if resolved != nil {
		reason = ptr(domain.CloseReasonRecovered)
	}
	var id int64
	err := conn.QueryRow(t.Context(),
		`INSERT INTO incidents (site_id, started_at, resolved_at, cause, close_reason)
		 VALUES ($1, $2, $3, 'timeout: deadline exceeded', $4) RETURNING id`,
		siteID, started, resolved, reason).Scan(&id)
	if err != nil {
		t.Fatalf("insert incident: %v", err)
	}
	return id
}

// before reports whether key a sorts after b in DESC order, i.e. (a.t, a.id) < (b.t, b.id).
func before(at time.Time, aid int64, bt time.Time, bid int64) bool {
	return at.Before(bt) || (at.Equal(bt) && aid < bid)
}

// FR-24 AC2: 250 checks, pages of 100 (101 requested) → 100, 100, 50 in
// checked_at DESC, id DESC order, no duplicates; ties on checked_at are
// split by id. Checks of another site are never listed.
func TestListChecksPagination(t *testing.T) {
	s := newSiteStore(t)
	conn := rawConn(t)
	site := mustCreateSite(t, s, newSite("https://example.com/a", true))
	other := mustCreateSite(t, s, newSite("https://example.com/b", true))
	const total, limit = 250, 100
	insertChecksSeries(t, conn, site.ID, historyBase, total)
	insertChecksSeries(t, conn, other.ID, historyBase, 10)

	from, to := historyBase.Add(-time.Hour), historyBase.Add(time.Hour)
	var (
		sizes []int
		seen  = map[int64]bool{}
		after *domain.Cursor
		prev  *domain.Check
		ties  int
	)
	for page := 0; ; page++ {
		if page > 3 {
			t.Fatal("pagination did not terminate")
		}
		got, err := s.ListChecks(t.Context(), site.ID, from, to, domain.Page{Limit: limit + 1, After: after})
		if err != nil {
			t.Fatalf("ListChecks page %d: %v", page, err)
		}
		more := len(got) > limit
		if more {
			got = got[:limit]
		}
		sizes = append(sizes, len(got))
		for i := range got {
			c := got[i]
			if c.SiteID != site.ID {
				t.Fatalf("check %d belongs to site %d", c.ID, c.SiteID)
			}
			if seen[c.ID] {
				t.Fatalf("check %d returned twice", c.ID)
			}
			seen[c.ID] = true
			if c.CheckedAt.Location() != time.UTC {
				t.Errorf("checked_at %v is not UTC", c.CheckedAt)
			}
			if prev != nil {
				if !before(c.CheckedAt, c.ID, prev.CheckedAt, prev.ID) {
					t.Fatalf("check %d (%s) listed after %d (%s): not in DESC order",
						c.ID, c.CheckedAt, prev.ID, prev.CheckedAt)
				}
				if c.CheckedAt.Equal(prev.CheckedAt) {
					ties++
				}
			}
			prev = &c
		}
		if !more {
			break
		}
		last := got[len(got)-1]
		after = &domain.Cursor{T: last.CheckedAt, ID: last.ID}
	}

	if fmt.Sprint(sizes) != "[100 100 50]" {
		t.Errorf("page sizes = %v, want [100 100 50]", sizes)
	}
	if len(seen) != total {
		t.Errorf("saw %d distinct checks, want %d", len(seen), total)
	}
	if ties != total/2 {
		t.Errorf("adjacent checks with equal checked_at = %d, want %d", ties, total/2)
	}
}

// FR-24 AC1 (store part): the range is [from, to) on checked_at, and every
// column of a stored check is returned.
func TestListChecksRangeAndColumns(t *testing.T) {
	s := newSiteStore(t)
	conn := rawConn(t)
	site := mustCreateSite(t, s, newSite("https://example.com/a", true))

	at := func(minutes int) time.Time { return historyBase.Add(time.Duration(minutes) * time.Minute) }
	kind := domain.ErrorKindHTTPStatus
	failed := domain.Check{
		SiteID: site.ID, CheckedAt: at(1), Success: false, StatusCode: ptr(503), ResponseTimeMS: ptr(87),
		ErrorKind: &kind, Error: ptr("unexpected status 503"), Attempts: 2,
	}
	failed.ID = insertCheck(t, conn, failed)
	timeout := domain.ErrorKindTimeout
	noResponse := domain.Check{
		SiteID: site.ID, CheckedAt: at(2), Success: false, ErrorKind: &timeout,
		Error: ptr("deadline exceeded"), Attempts: 1,
	}
	noResponse.ID = insertCheck(t, conn, noResponse)
	ok := domain.Check{SiteID: site.ID, CheckedAt: at(3), Success: true, StatusCode: ptr(200), ResponseTimeMS: ptr(12), Attempts: 1}
	ok.ID = insertCheck(t, conn, ok)

	got, err := s.ListChecks(t.Context(), site.ID, at(1), at(3), domain.Page{Limit: 10})
	if err != nil {
		t.Fatalf("ListChecks: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d checks in [1m, 3m), want 2: %v", len(got), got)
	}
	assertCheck(t, "first", got[0], noResponse)
	assertCheck(t, "second", got[1], failed)

	got, err = s.ListChecks(t.Context(), site.ID, at(3), at(4), domain.Page{Limit: 10})
	if err != nil || len(got) != 1 {
		t.Fatalf("ListChecks [3m, 4m) = %v, %v; want one check", got, err)
	}
	assertCheck(t, "only", got[0], ok)

	got, err = s.ListChecks(t.Context(), site.ID, at(10), at(20), domain.Page{Limit: 10})
	if err != nil || got == nil || len(got) != 0 {
		t.Errorf("ListChecks of an empty range = %#v, %v; want an empty non-nil slice", got, err)
	}
}

// FR-26 AC3: 7 incidents (two sharing started_at), pages of 3 → 3, 3, 1 in
// started_at DESC, id DESC order, no duplicates. open=true lists only the
// open one; open=false the six resolved ones.
func TestListIncidentsPaginationAndFilter(t *testing.T) {
	s := newSiteStore(t)
	conn := rawConn(t)
	site := mustCreateSite(t, s, newSite("https://example.com/a", true))
	other := mustCreateSite(t, s, newSite("https://example.com/b", true))

	starts := []int{0, 10, 20, 20, 30, 40} // minutes; two incidents tie on 20
	for _, m := range starts {
		started := historyBase.Add(time.Duration(m) * time.Minute)
		resolved := started.Add(3*time.Minute + 2*time.Second)
		insertIncident(t, conn, site.ID, started, &resolved)
	}
	openID := insertIncident(t, conn, site.ID, historyBase.Add(50*time.Minute), nil)
	insertIncident(t, conn, other.ID, historyBase, nil)

	const limit = 3
	var (
		sizes []int
		seen  = map[int64]bool{}
		after *domain.Cursor
		prev  *domain.Incident
	)
	for page := 0; ; page++ {
		if page > 3 {
			t.Fatal("pagination did not terminate")
		}
		got, err := s.ListIncidents(t.Context(), site.ID, nil, domain.Page{Limit: limit + 1, After: after})
		if err != nil {
			t.Fatalf("ListIncidents page %d: %v", page, err)
		}
		more := len(got) > limit
		if more {
			got = got[:limit]
		}
		sizes = append(sizes, len(got))
		for i := range got {
			in := got[i]
			if in.SiteID != site.ID || seen[in.ID] {
				t.Fatalf("incident %d (site %d) unexpected or duplicate", in.ID, in.SiteID)
			}
			seen[in.ID] = true
			if prev != nil && !before(in.StartedAt, in.ID, prev.StartedAt, prev.ID) {
				t.Fatalf("incident %d listed after %d: not in DESC order", in.ID, prev.ID)
			}
			prev = &in
		}
		if !more {
			break
		}
		last := got[len(got)-1]
		after = &domain.Cursor{T: last.StartedAt, ID: last.ID}
	}
	if fmt.Sprint(sizes) != "[3 3 1]" {
		t.Errorf("page sizes = %v, want [3 3 1]", sizes)
	}
	if len(seen) != 7 {
		t.Errorf("saw %d distinct incidents, want 7", len(seen))
	}

	open, err := s.ListIncidents(t.Context(), site.ID, ptr(true), domain.Page{Limit: 10})
	if err != nil {
		t.Fatalf("ListIncidents(open=true): %v", err)
	}
	if len(open) != 1 {
		t.Fatalf("open incidents = %d, want 1", len(open))
	}
	assertIncident(t, "open incident", open[0], domain.Incident{
		ID: openID, SiteID: site.ID, StartedAt: historyBase.Add(50 * time.Minute),
		Cause: "timeout: deadline exceeded",
	})

	closed, err := s.ListIncidents(t.Context(), site.ID, ptr(false), domain.Page{Limit: 10})
	if err != nil {
		t.Fatalf("ListIncidents(open=false): %v", err)
	}
	if len(closed) != len(starts) {
		t.Fatalf("resolved incidents = %d, want %d", len(closed), len(starts))
	}
	for _, in := range closed {
		if in.ResolvedAt == nil || in.CloseReason == nil || *in.CloseReason != domain.CloseReasonRecovered {
			t.Errorf("incident %d: resolved_at %v, close_reason %v; want resolved and recovered",
				in.ID, in.ResolvedAt, in.CloseReason)
		}
		if in.ResolvedAt != nil && in.ResolvedAt.Location() != time.UTC {
			t.Errorf("resolved_at %v is not UTC", in.ResolvedAt)
		}
	}
}

// A site without incidents yields an empty slice, not ErrNotFound.
func TestListIncidentsEmpty(t *testing.T) {
	s := newSiteStore(t)
	site := mustCreateSite(t, s, newSite("https://example.com/a", true))
	got, err := s.ListIncidents(t.Context(), site.ID, nil, domain.Page{Limit: 10})
	if err != nil || got == nil || len(got) != 0 {
		t.Errorf("ListIncidents = %#v, %v; want an empty non-nil slice", got, err)
	}
}

// A missing site yields ErrNotFound; a non-positive limit ErrInvalidPage;
// database errors are returned as such.
func TestListChecksAndListIncidentsErrors(t *testing.T) {
	s := newSiteStore(t)
	site := mustCreateSite(t, s, newSite("https://example.com/a", true))
	from, to := historyBase, historyBase.Add(time.Hour)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	tests := []struct {
		name string
		call func(ctx context.Context, id int64, p domain.Page) error
	}{
		{"ListChecks", func(ctx context.Context, id int64, p domain.Page) error {
			_, err := s.ListChecks(ctx, id, from, to, p)
			return err
		}},
		{"ListIncidents", func(ctx context.Context, id int64, p domain.Page) error {
			_, err := s.ListIncidents(ctx, id, nil, p)
			return err
		}},
	}
	for _, tt := range tests {
		if err := tt.call(t.Context(), site.ID+1, domain.Page{Limit: 10}); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("%s(missing site) error = %v, want ErrNotFound", tt.name, err)
		}
		if err := tt.call(t.Context(), site.ID, domain.Page{Limit: 0}); !errors.Is(err, ErrInvalidPage) {
			t.Errorf("%s(limit 0) error = %v, want ErrInvalidPage", tt.name, err)
		}
		err := tt.call(canceled, site.ID, domain.Page{Limit: 10})
		if err == nil || errors.Is(err, domain.ErrNotFound) {
			t.Errorf("%s(canceled ctx) error = %v, want a database error", tt.name, err)
		}
	}
}
