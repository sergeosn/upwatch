//go:build integration

package postgres

import (
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sergeosn/upwatch/internal/checker"
	"github.com/sergeosn/upwatch/internal/scheduler"
)

// setNextCheckAt moves a site's next_check_at directly.
func setNextCheckAt(t *testing.T, conn *pgx.Conn, id int64, at time.Time) {
	t.Helper()
	if _, err := conn.Exec(t.Context(), `UPDATE sites SET next_check_at = $2 WHERE id = $1`, id, at); err != nil {
		t.Fatalf("set next_check_at of site %d: %v", id, err)
	}
}

// nextCheckAt reads a site's next_check_at directly.
func nextCheckAt(t *testing.T, conn *pgx.Conn, id int64) time.Time {
	t.Helper()
	var at time.Time
	if err := conn.QueryRow(t.Context(), `SELECT next_check_at FROM sites WHERE id = $1`, id).Scan(&at); err != nil {
		t.Fatalf("read next_check_at of site %d: %v", id, err)
	}
	return at.UTC()
}

func jobIDs(jobs []scheduler.Job) []int64 {
	ids := make([]int64, len(jobs))
	for i, j := range jobs {
		ids[i] = j.Target.SiteID
	}
	return ids
}

// FR-10 / FR-7 AC2: only enabled sites with next_check_at <= now are claimed,
// ordered by next_check_at, at most limit, mapped to jobs.
func TestClaimDueSelectsDueEnabledSitesInOrder(t *testing.T) {
	s := newSiteStore(t)
	conn := rawConn(t)
	now := siteTestNow

	// Site ids 1..6 with next_check_at offsets relative to now.
	sites := []struct {
		enabled bool
		offset  time.Duration
	}{
		{true, -time.Second},      // 1: due, 3rd oldest
		{true, -time.Minute},      // 2: due, oldest
		{false, -2 * time.Hour},   // 3: disabled, never claimed
		{true, time.Microsecond},  // 4: not yet due
		{true, 0},                 // 5: due exactly now (<=)
		{true, -30 * time.Second}, // 6: due, 2nd oldest
	}
	for i, st := range sites {
		in := newSite(fmt.Sprintf("https://example.com/%d", i+1), st.enabled)
		in.TimeoutSeconds = 5 + i
		site := mustCreateSite(t, s, in)
		setNextCheckAt(t, conn, site.ID, now.Add(st.offset))
	}

	first, err := s.ClaimDue(t.Context(), now, 3)
	if err != nil {
		t.Fatalf("ClaimDue: %v", err)
	}
	if got, want := jobIDs(first), []int64{2, 6, 1}; !slices.Equal(got, want) {
		t.Fatalf("first claim ids = %v, want %v (oldest first, limit 3)", got, want)
	}
	wantJob := scheduler.Job{
		Target:    checker.Target{SiteID: 6, URL: "https://example.com/6", Timeout: 10 * time.Second},
		ClaimedAt: now,
		DueAt:     now.Add(-30 * time.Second),
	}
	if got := first[1]; got != wantJob || got.DueAt.Location() != time.UTC {
		t.Errorf("job = %+v, want %+v (DueAt in UTC)", got, wantJob)
	}

	rest, err := s.ClaimDue(t.Context(), now, 10)
	if err != nil {
		t.Fatalf("second ClaimDue: %v", err)
	}
	if got, want := jobIDs(rest), []int64{5}; !slices.Equal(got, want) {
		t.Errorf("second claim ids = %v, want %v", got, want)
	}

	again, err := s.ClaimDue(t.Context(), now, 10)
	if err != nil {
		t.Fatalf("third ClaimDue: %v", err)
	}
	if len(again) != 0 {
		t.Errorf("third claim ids = %v, want none (all claimed until now+interval)", jobIDs(again))
	}
}

// FR-10 AC1: each claimed site gets next_check_at = claim time + its interval.
func TestClaimDueSetsNextCheckAt(t *testing.T) {
	s := newSiteStore(t)
	conn := rawConn(t)
	now := siteTestNow.Add(time.Hour)

	intervals := []int{10, 60, 3600}
	for i, iv := range intervals {
		in := newSite(fmt.Sprintf("https://example.com/%d", i), true)
		in.IntervalSeconds = iv
		mustCreateSite(t, s, in) // next_check_at = siteTestNow, due at now
	}

	jobs, err := s.ClaimDue(t.Context(), now, len(intervals))
	if err != nil {
		t.Fatalf("ClaimDue: %v", err)
	}
	if len(jobs) != len(intervals) {
		t.Fatalf("claimed %d sites, want %d", len(jobs), len(intervals))
	}
	for i, iv := range intervals {
		id := int64(i + 1)
		want := now.Add(time.Duration(iv) * time.Second)
		if got := nextCheckAt(t, conn, id); !got.Equal(want) {
			t.Errorf("site %d next_check_at = %v, want now + %ds = %v", id, got, iv, want)
		}
	}
	for _, j := range jobs {
		if !j.DueAt.Equal(siteTestNow) {
			t.Errorf("site %d DueAt = %v, want previous next_check_at %v", j.Target.SiteID, j.DueAt, siteTestNow)
		}
	}
}

// FR-10 AC2: two claimers (separate stores, as two instances) racing over 100
// due sites claim every site exactly once.
func TestClaimDueConcurrentClaimersClaimEachSiteOnce(t *testing.T) {
	s := newSiteStore(t)
	const total = 100
	for i := range total {
		mustCreateSite(t, s, newSite(fmt.Sprintf("https://example.com/%d", i), true))
	}
	other, err := Connect(t.Context(), testDB.DSN(), 4, 10*time.Second, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("connect second store: %v", err)
	}
	t.Cleanup(other.Close)

	now := siteTestNow
	start := make(chan struct{})
	claimed := make([][]int64, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i, src := range []*Store{s, other} {
		wg.Go(func() {
			<-start
			for {
				jobs, err := src.ClaimDue(t.Context(), now, 7)
				if err != nil {
					errs[i] = err
					return
				}
				if len(jobs) == 0 {
					return
				}
				claimed[i] = append(claimed[i], jobIDs(jobs)...)
			}
		})
	}
	close(start)
	wg.Wait()

	seen := make(map[int64]int, total)
	for i, ids := range claimed {
		if errs[i] != nil {
			t.Fatalf("claimer %d: %v", i, errs[i])
		}
		for _, id := range ids {
			seen[id]++
		}
	}
	for id := int64(1); id <= total; id++ {
		if seen[id] != 1 {
			t.Errorf("site %d claimed %d times, want 1", id, seen[id])
		}
	}
	if len(seen) != total {
		t.Errorf("claimed %d distinct sites, want %d", len(seen), total)
	}
	t.Logf("claimer 0 took %d sites, claimer 1 took %d", len(claimed[0]), len(claimed[1]))
}

// FR-7 AC2 (store level): a disabled site is never claimed, however overdue.
func TestClaimDueNeverClaimsDisabledSites(t *testing.T) {
	s := newSiteStore(t)
	conn := rawConn(t)
	site := mustCreateSite(t, s, newSite("https://example.com/", false))
	setNextCheckAt(t, conn, site.ID, siteTestNow.Add(-24*time.Hour))

	for i := range 3 {
		now := siteTestNow.Add(time.Duration(i) * time.Hour)
		jobs, err := s.ClaimDue(t.Context(), now, 10)
		if err != nil {
			t.Fatalf("ClaimDue: %v", err)
		}
		if len(jobs) != 0 {
			t.Errorf("ClaimDue at %v claimed %v, want none", now, jobIDs(jobs))
		}
	}
	if got, want := nextCheckAt(t, conn, site.ID), siteTestNow.Add(-24*time.Hour); !got.Equal(want) {
		t.Errorf("disabled site next_check_at = %v, want unchanged %v", got, want)
	}
}

// A limit below 1 claims nothing and leaves due sites due.
func TestClaimDueNonPositiveLimit(t *testing.T) {
	s := newSiteStore(t)
	mustCreateSite(t, s, newSite("https://example.com/", true))

	for _, limit := range []int{0, -1} {
		jobs, err := s.ClaimDue(t.Context(), siteTestNow, limit)
		if err != nil || len(jobs) != 0 {
			t.Errorf("ClaimDue(limit=%d) = %v, %v; want no jobs, nil", limit, jobIDs(jobs), err)
		}
	}
	jobs, err := s.ClaimDue(t.Context(), siteTestNow, 1)
	if err != nil || len(jobs) != 1 {
		t.Errorf("ClaimDue(limit=1) = %v, %v; want the due site", jobIDs(jobs), err)
	}
}

// FR-33 AC4 (store part): Release resets next_check_at of the given sites only,
// so released sites are due again.
func TestReleaseResetsNextCheckAt(t *testing.T) {
	s := newSiteStore(t)
	conn := rawConn(t)
	for i := range 3 {
		mustCreateSite(t, s, newSite(fmt.Sprintf("https://example.com/%d", i), true))
	}
	now := siteTestNow
	if _, err := s.ClaimDue(t.Context(), now, 3); err != nil {
		t.Fatalf("ClaimDue: %v", err)
	}

	if err := s.Release(t.Context(), []int64{1, 3, 999}, now); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if err := s.Release(t.Context(), nil, now.Add(time.Hour)); err != nil {
		t.Fatalf("Release(no ids): %v", err)
	}

	want := map[int64]time.Time{1: now, 2: now.Add(time.Minute), 3: now}
	for id, at := range want {
		if got := nextCheckAt(t, conn, id); !got.Equal(at) {
			t.Errorf("site %d next_check_at = %v, want %v", id, got, at)
		}
	}

	jobs, err := s.ClaimDue(t.Context(), now, 10)
	if err != nil {
		t.Fatalf("ClaimDue after Release: %v", err)
	}
	if got, want := jobIDs(jobs), []int64{1, 3}; !slices.Equal(got, want) {
		t.Errorf("claimed after Release = %v, want %v", got, want)
	}
}

// Database failures are returned as errors, not as empty results.
func TestClaimDueAndReleaseReportErrors(t *testing.T) {
	s := newSiteStore(t)
	mustCreateSite(t, s, newSite("https://example.com/", true))
	s.Close()

	if _, err := s.ClaimDue(t.Context(), siteTestNow, 1); err == nil {
		t.Error("ClaimDue on closed store: nil error")
	}
	if err := s.Release(t.Context(), []int64{1}, siteTestNow); err == nil {
		t.Error("Release on closed store: nil error")
	}
}
