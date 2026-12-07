//go:build integration

package postgres

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sergeosn/upwatch/internal/clock"
	"github.com/sergeosn/upwatch/internal/domain"
)

// siteTestNow is a fixed creation time with sub-second precision, normalized
// like every clock.Clock value.
var siteTestNow = clock.NewFake(time.Date(2026, 12, 6, 12, 0, 0, 123456789, time.UTC)).Now()

// newSiteStore resets the package database and returns a Store connected to it.
// Tests using it share one database and must not run in parallel.
func newSiteStore(t *testing.T) *Store {
	t.Helper()
	testDB.Reset(t)
	s, err := Connect(t.Context(), testDB.DSN(), 4, 10*time.Second, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(s.Close)
	return s
}

// rawConn opens a plain connection for arranging and inspecting rows directly.
func rawConn(t *testing.T) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), testDB.DSN())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(context.WithoutCancel(t.Context())) })
	return conn
}

func newSite(url string, enabled bool) domain.NewSite {
	return domain.NewSite{Name: "site " + url, URL: url, IntervalSeconds: 60, TimeoutSeconds: 10, Enabled: enabled}
}

func mustCreateSite(t *testing.T, s *Store, n domain.NewSite) domain.Site {
	t.Helper()
	site, err := s.CreateSite(t.Context(), n, 0, siteTestNow)
	if err != nil {
		t.Fatalf("CreateSite(%s): %v", n.URL, err)
	}
	return site
}

func mustGetSite(t *testing.T, s *Store, id int64) domain.Site {
	t.Helper()
	site, err := s.GetSite(t.Context(), id)
	if err != nil {
		t.Fatalf("GetSite(%d): %v", id, err)
	}
	return site
}

// insertCheck stores a check row directly and returns its id.
func insertCheck(t *testing.T, conn *pgx.Conn, c domain.Check) int64 {
	t.Helper()
	var kind *string
	if c.ErrorKind != nil {
		k := string(*c.ErrorKind)
		kind = &k
	}
	var id int64
	err := conn.QueryRow(t.Context(),
		`INSERT INTO checks (site_id, checked_at, success, status_code, response_time_ms, error_kind, error, attempts)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING id`,
		c.SiteID, c.CheckedAt, c.Success, c.StatusCode, c.ResponseTimeMS, kind, c.Error, c.Attempts).Scan(&id)
	if err != nil {
		t.Fatalf("insert check: %v", err)
	}
	return id
}

func ptr[T any](v T) *T { return &v }

// FR-1 AC3: a new site is stored with defaults and next_check_at = created_at.
func TestCreateSiteStoresDefaults(t *testing.T) {
	s := newSiteStore(t)

	for i, enabled := range []bool{true, false} {
		in := newSite(fmt.Sprintf("https://example.com/%d", i), enabled)
		in.IntervalSeconds, in.TimeoutSeconds = 30+i, 5+i

		created := mustCreateSite(t, s, in)
		want := domain.Site{
			ID:              int64(i + 1),
			Name:            in.Name,
			URL:             in.URL,
			IntervalSeconds: in.IntervalSeconds,
			TimeoutSeconds:  in.TimeoutSeconds,
			Enabled:         enabled,
			Status:          domain.StatusUnknown,
			NextCheckAt:     siteTestNow,
			CreatedAt:       siteTestNow,
			UpdatedAt:       siteTestNow,
		}
		assertSite(t, "CreateSite", created, want)
		assertSite(t, "GetSite", mustGetSite(t, s, created.ID), want)
	}
}

// FR-1 AC4: a duplicate URL yields ErrAlreadyExists and stores nothing.
func TestCreateSiteDuplicateURL(t *testing.T) {
	s := newSiteStore(t)
	mustCreateSite(t, s, newSite("https://example.com/", true))

	dup := newSite("https://example.com/", false)
	dup.Name = "other"
	_, err := s.CreateSite(t.Context(), dup, 0, siteTestNow)
	if !errors.Is(err, domain.ErrAlreadyExists) {
		t.Fatalf("duplicate CreateSite error = %v, want ErrAlreadyExists", err)
	}

	var n int
	if err := rawConn(t).QueryRow(t.Context(), "SELECT count(*) FROM sites").Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Errorf("sites = %d after duplicate, want 1", n)
	}
}

// Other database errors are not reported as ErrAlreadyExists.
func TestCreateSiteConstraintViolation(t *testing.T) {
	s := newSiteStore(t)
	bad := newSite("https://example.com/", true)
	bad.Name = "" // violates CHECK (char_length(name) BETWEEN 1 AND 100)

	_, err := s.CreateSite(t.Context(), bad, 0, siteTestNow)
	if err == nil || errors.Is(err, domain.ErrAlreadyExists) {
		t.Fatalf("CreateSite with empty name error = %v, want a non-ErrAlreadyExists error", err)
	}
}

// S-8: maxSites <= 0 means "no limit".
func TestCreateSiteNoLimit(t *testing.T) {
	s := newSiteStore(t)
	for i, maxSites := range []int{0, -1, 0} {
		if _, err := s.CreateSite(t.Context(), newSite(fmt.Sprintf("https://example.com/%d", i), true),
			maxSites, siteTestNow); err != nil {
			t.Fatalf("CreateSite #%d with maxSites=%d: %v", i+1, maxSites, err)
		}
	}
}

func TestGetSiteNotFound(t *testing.T) {
	s := newSiteStore(t)
	mustCreateSite(t, s, newSite("https://example.com/", true))

	for _, id := range []int64{0, 2, 999} {
		if _, err := s.GetSite(t.Context(), id); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("GetSite(%d) error = %v, want ErrNotFound", id, err)
		}
	}
}

// FR-5 AC2/AC3 (store part): LastCheck is nil before the first check and then
// the newest check by (checked_at DESC, id DESC).
func TestGetSiteLastCheck(t *testing.T) {
	s := newSiteStore(t)
	conn := rawConn(t)
	site := mustCreateSite(t, s, newSite("https://example.com/", true))
	other := mustCreateSite(t, s, newSite("https://example.org/", true))

	if got := mustGetSite(t, s, site.ID).LastCheck; got != nil {
		t.Fatalf("LastCheck before any check = %+v, want nil", got)
	}

	t0 := siteTestNow
	steps := []struct {
		name  string
		check domain.Check
		// newest reports whether this check becomes LastCheck.
		newest bool
	}{
		{
			name: "first success",
			check: domain.Check{
				SiteID: site.ID, CheckedAt: t0.Add(time.Minute), Success: true,
				StatusCode: ptr(200), ResponseTimeMS: ptr(132), Attempts: 1,
			},
			newest: true,
		},
		{
			name: "later failure",
			check: domain.Check{
				SiteID: site.ID, CheckedAt: t0.Add(2 * time.Minute), Success: false,
				StatusCode: ptr(503), ResponseTimeMS: ptr(40), ErrorKind: ptr(domain.ErrorKindHTTPStatus),
				Error: ptr("unexpected status 503"), Attempts: 3,
			},
			newest: true,
		},
		{
			name: "older check inserted later",
			check: domain.Check{
				SiteID: site.ID, CheckedAt: t0.Add(30 * time.Second), Success: true,
				StatusCode: ptr(200), ResponseTimeMS: ptr(10), Attempts: 1,
			},
		},
		{
			name: "other site's newer check",
			check: domain.Check{
				SiteID: other.ID, CheckedAt: t0.Add(time.Hour), Success: true,
				StatusCode: ptr(200), ResponseTimeMS: ptr(1), Attempts: 1,
			},
		},
		{
			name: "same checked_at, higher id, no response",
			check: domain.Check{
				SiteID: site.ID, CheckedAt: t0.Add(2 * time.Minute), Success: false,
				ErrorKind: ptr(domain.ErrorKindTimeout), Error: ptr("timeout"), Attempts: 1,
			},
			newest: true,
		},
	}

	var want *domain.Check
	for _, step := range steps {
		c := step.check
		c.ID = insertCheck(t, conn, c)
		if step.newest {
			want = &c
		}
		got := mustGetSite(t, s, site.ID).LastCheck
		if got == nil {
			t.Fatalf("%s: LastCheck = nil, want check %d", step.name, want.ID)
		}
		assertCheck(t, step.name, *got, *want)
	}

	if got := mustGetSite(t, s, other.ID).LastCheck; got == nil || got.SiteID != other.ID {
		t.Errorf("other site's LastCheck = %+v, want its own check", got)
	}
}

// FR-4 AC2: 120 sites in pages of 50 (limit 51 requested) are returned as
// 50/50/20 without duplicates, in id order.
func TestListSitesPagination(t *testing.T) {
	s := newSiteStore(t)
	const total, limit = 120, 50
	for i := range total {
		mustCreateSite(t, s, newSite(fmt.Sprintf("https://example.com/%03d", i), true))
	}

	var (
		sizes  []int
		seen   = make(map[int64]bool)
		after  *domain.Cursor
		lastID int64
	)
	for page := 0; ; page++ {
		if page > 3 {
			t.Fatal("pagination did not terminate")
		}
		got, err := s.ListSites(t.Context(), domain.SiteFilter{}, domain.Page{Limit: limit + 1, After: after})
		if err != nil {
			t.Fatalf("ListSites page %d: %v", page, err)
		}
		more := len(got) > limit
		if more {
			got = got[:limit]
		}
		sizes = append(sizes, len(got))
		for _, site := range got {
			if seen[site.ID] {
				t.Fatalf("site %d returned twice", site.ID)
			}
			if site.ID <= lastID {
				t.Fatalf("site %d after %d: not in id order", site.ID, lastID)
			}
			seen[site.ID], lastID = true, site.ID
		}
		if !more {
			break
		}
		after = &domain.Cursor{ID: got[len(got)-1].ID}
	}

	if fmt.Sprint(sizes) != "[50 50 20]" {
		t.Errorf("page sizes = %v, want [50 50 20]", sizes)
	}
	if len(seen) != total {
		t.Errorf("saw %d distinct sites, want %d", len(seen), total)
	}
}

// FR-4 AC1 (store part): status and enabled filters combine with AND, also
// with the cursor; each listed site carries its LastCheck.
func TestListSitesFilters(t *testing.T) {
	s := newSiteStore(t)
	conn := rawConn(t)

	// id: status, enabled
	// 1: unknown, true   2: up, true   3: down, true
	// 4: unknown, false  5: up, false  6: up, true
	type spec struct {
		status  domain.Status
		enabled bool
	}
	specs := []spec{
		{domain.StatusUnknown, true},
		{domain.StatusUp, true},
		{domain.StatusDown, true},
		{domain.StatusUnknown, false},
		{domain.StatusUp, false},
		{domain.StatusUp, true},
	}
	for i, sp := range specs {
		site := mustCreateSite(t, s, newSite(fmt.Sprintf("https://example.com/%d", i), sp.enabled))
		if _, err := conn.Exec(t.Context(), "UPDATE sites SET status = $1 WHERE id = $2",
			string(sp.status), site.ID); err != nil {
			t.Fatalf("set status: %v", err)
		}
	}
	checkID := insertCheck(t, conn, domain.Check{
		SiteID: 2, CheckedAt: siteTestNow, Success: true,
		StatusCode: ptr(200), ResponseTimeMS: ptr(5), Attempts: 1,
	})

	tests := []struct {
		name    string
		filter  domain.SiteFilter
		after   *domain.Cursor
		wantIDs []int64
	}{
		{name: "none", wantIDs: []int64{1, 2, 3, 4, 5, 6}},
		{name: "status up", filter: domain.SiteFilter{Status: ptr(domain.StatusUp)}, wantIDs: []int64{2, 5, 6}},
		{name: "status down", filter: domain.SiteFilter{Status: ptr(domain.StatusDown)}, wantIDs: []int64{3}},
		{name: "enabled false", filter: domain.SiteFilter{Enabled: ptr(false)}, wantIDs: []int64{4, 5}},
		{
			name:    "up AND enabled",
			filter:  domain.SiteFilter{Status: ptr(domain.StatusUp), Enabled: ptr(true)},
			wantIDs: []int64{2, 6},
		},
		{
			name:    "unknown AND disabled",
			filter:  domain.SiteFilter{Status: ptr(domain.StatusUnknown), Enabled: ptr(false)},
			wantIDs: []int64{4},
		},
		{
			name:    "down AND disabled",
			filter:  domain.SiteFilter{Status: ptr(domain.StatusDown), Enabled: ptr(false)},
			wantIDs: nil,
		},
		{
			name:    "up AND enabled after cursor",
			filter:  domain.SiteFilter{Status: ptr(domain.StatusUp), Enabled: ptr(true)},
			after:   &domain.Cursor{ID: 2},
			wantIDs: []int64{6},
		},
	}
	for _, tc := range tests {
		got, err := s.ListSites(t.Context(), tc.filter, domain.Page{Limit: 200, After: tc.after})
		if err != nil {
			t.Fatalf("%s: ListSites: %v", tc.name, err)
		}
		var ids []int64
		for _, site := range got {
			ids = append(ids, site.ID)
			if tc.filter.Status != nil && site.Status != *tc.filter.Status {
				t.Errorf("%s: site %d status %q", tc.name, site.ID, site.Status)
			}
			switch {
			case site.ID == 2 && (site.LastCheck == nil || site.LastCheck.ID != checkID):
				t.Errorf("%s: site 2 LastCheck = %+v, want check %d", tc.name, site.LastCheck, checkID)
			case site.ID != 2 && site.LastCheck != nil:
				t.Errorf("%s: site %d LastCheck = %+v, want nil", tc.name, site.ID, site.LastCheck)
			}
		}
		if fmt.Sprint(ids) != fmt.Sprint(tc.wantIDs) {
			t.Errorf("%s: ids = %v, want %v", tc.name, ids, tc.wantIDs)
		}
	}
}

func TestListSitesInvalidLimit(t *testing.T) {
	s := newSiteStore(t)
	for _, limit := range []int{0, -1} {
		if _, err := s.ListSites(t.Context(), domain.SiteFilter{}, domain.Page{Limit: limit}); !errors.Is(err, ErrInvalidPage) {
			t.Errorf("ListSites(limit=%d) error = %v, want ErrInvalidPage", limit, err)
		}
	}
}

// assertSite compares every field of got and want; timestamps must be equal
// instants in UTC.
func assertSite(t *testing.T, ctx string, got, want domain.Site) {
	t.Helper()
	for _, ts := range []time.Time{got.NextCheckAt, got.CreatedAt, got.UpdatedAt} {
		if ts.Location() != time.UTC {
			t.Errorf("%s: timestamp %v not in UTC", ctx, ts)
		}
	}
	if got.LastCheck != nil || want.LastCheck != nil {
		if got.LastCheck == nil || want.LastCheck == nil {
			t.Errorf("%s: LastCheck = %+v, want %+v", ctx, got.LastCheck, want.LastCheck)
		} else {
			assertCheck(t, ctx, *got.LastCheck, *want.LastCheck)
		}
	}
	got.LastCheck, want.LastCheck = nil, nil
	if fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
		t.Errorf("%s:\n got  %+v\n want %+v", ctx, got, want)
	}
}

func assertCheck(t *testing.T, ctx string, got, want domain.Check) {
	t.Helper()
	if !got.CheckedAt.Equal(want.CheckedAt) || got.CheckedAt.Location() != time.UTC {
		t.Errorf("%s: CheckedAt = %v, want %v (UTC)", ctx, got.CheckedAt, want.CheckedAt)
	}
	got.CheckedAt, want.CheckedAt = time.Time{}, time.Time{}
	if fmtCheck(got) != fmtCheck(want) {
		t.Errorf("%s: check\n got  %s\n want %s", ctx, fmtCheck(got), fmtCheck(want))
	}
}

// fmtCheck renders a check with pointer fields dereferenced.
func fmtCheck(c domain.Check) string {
	deref := func(p any) string {
		switch v := p.(type) {
		case *int:
			if v != nil {
				return fmt.Sprint(*v)
			}
		case *string:
			if v != nil {
				return fmt.Sprintf("%q", *v)
			}
		case *domain.ErrorKind:
			if v != nil {
				return string(*v)
			}
		}
		return "nil"
	}
	return fmt.Sprintf("id=%d site=%d at=%v success=%t code=%s ms=%s kind=%s err=%s attempts=%d",
		c.ID, c.SiteID, c.CheckedAt, c.Success, deref(c.StatusCode), deref(c.ResponseTimeMS),
		deref(c.ErrorKind), deref(c.Error), c.Attempts)
}
