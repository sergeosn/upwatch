//go:build integration

package postgres

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sergeosn/upwatch/internal/clock"
	"github.com/sergeosn/upwatch/internal/domain"
	"github.com/sergeosn/upwatch/internal/monitor"
)

// resultTestPolicy is the default Stage 1 policy (SPEC §11).
var resultTestPolicy = monitor.Policy{FailureThreshold: 3, RecoveryThreshold: 2}

// newResultStore resets the package database and returns a Store whose clock
// is clk. Tests using it share one database and must not run in parallel.
func newResultStore(t *testing.T, clk clock.Clock) *Store {
	t.Helper()
	testDB.Reset(t)
	s, err := Connect(t.Context(), testDB.DSN(), 4, 10*time.Second,
		slog.New(slog.NewTextHandler(io.Discard, nil)), WithClock(clk))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(s.Close)
	return s
}

// evaluator returns an eval callback that applies monitor.Evaluate and counts
// its calls in *calls.
func evaluator(r domain.CheckResult, calls *int) func(domain.Site, int) (monitor.Decision, string) {
	return func(site domain.Site, transitions int) (monitor.Decision, string) {
		*calls++
		s := monitor.SiteState{
			Status:               site.Status,
			ConsecutiveFailures:  site.ConsecutiveFailures,
			ConsecutiveSuccesses: site.ConsecutiveSuccesses,
			StreakStartedAt:      site.StreakStartedAt,
			Flapping:             site.Flapping,
			StatusChangedAt:      site.StatusChangedAt,
		}
		return monitor.Evaluate(resultTestPolicy, s, r, transitions), "ignored message"
	}
}

func countChecks(t *testing.T, conn *pgx.Conn) int {
	t.Helper()
	var n int
	if err := conn.QueryRow(t.Context(), `SELECT count(*) FROM checks`).Scan(&n); err != nil {
		t.Fatalf("count checks: %v", err)
	}
	return n
}

// readChecks returns every stored check of siteID ordered by id.
func readChecks(t *testing.T, conn *pgx.Conn, siteID int64) []domain.Check {
	t.Helper()
	rows, err := conn.Query(t.Context(),
		`SELECT id, site_id, checked_at, success, status_code, response_time_ms, error_kind, error, attempts
		 FROM checks WHERE site_id = $1 ORDER BY id`, siteID)
	if err != nil {
		t.Fatalf("read checks: %v", err)
	}
	checks, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Check, error) {
		var (
			c    domain.Check
			kind *string
		)
		err := row.Scan(&c.ID, &c.SiteID, &c.CheckedAt, &c.Success, &c.StatusCode, &c.ResponseTimeMS,
			&kind, &c.Error, &c.Attempts)
		if kind != nil {
			k := domain.ErrorKind(*kind)
			c.ErrorKind = &k
		}
		return c, err
	})
	if err != nil {
		t.Fatalf("read checks: %v", err)
	}
	return checks
}

func successResult(siteID int64, at time.Time) domain.CheckResult {
	return domain.CheckResult{
		SiteID: siteID, CheckedAt: at, Success: true,
		StatusCode: 200, ResponseTime: 123456 * time.Microsecond, Attempts: 1,
	}
}

func failureResult(siteID int64, at time.Time) domain.CheckResult {
	return domain.CheckResult{
		SiteID: siteID, CheckedAt: at, Success: false,
		StatusCode: 0, ResponseTime: -1, ErrorKind: domain.ErrorKindTimeout,
		Error: "request timed out after 10s", Attempts: 2,
	}
}

// FR-15 AC1: the stored checked_at equals r.CheckedAt in UTC; every column is
// mapped, unmeasured values are NULL, and the site gets the evaluated state,
// last_checked_at = checked_at and updated_at = clock.Now().
func TestRecordResultStoresCheckAndSiteState(t *testing.T) {
	clk := clock.NewFake(siteTestNow.Add(time.Hour))
	s := newResultStore(t, clk)
	conn := rawConn(t)
	site := mustCreateSite(t, s, newSite("https://example.com/a", true))

	// A non-UTC location must still be stored as the same instant.
	checkedAt := siteTestNow.Add(10 * time.Minute)
	first := failureResult(site.ID, checkedAt.In(time.FixedZone("UTC+3", 3*3600)))
	second := successResult(site.ID, checkedAt.Add(time.Minute))
	second.Error = "" // empty error text → NULL

	var calls int
	for i, r := range []domain.CheckResult{first, second} {
		applied, err := s.RecordResult(t.Context(), r, 0, evaluator(r, &calls))
		if err != nil || !applied {
			t.Fatalf("RecordResult #%d = (%v, %v), want (true, nil)", i+1, applied, err)
		}
	}
	if calls != 2 {
		t.Errorf("eval called %d times, want 2", calls)
	}

	got := readChecks(t, conn, site.ID)
	want := []domain.Check{
		{
			ID: 1, SiteID: site.ID, CheckedAt: checkedAt, Success: false,
			ErrorKind: ptr(domain.ErrorKindTimeout), Error: ptr("request timed out after 10s"), Attempts: 2,
		},
		{
			ID: 2, SiteID: site.ID, CheckedAt: checkedAt.Add(time.Minute), Success: true,
			StatusCode: ptr(200), ResponseTimeMS: ptr(123), Attempts: 1,
		},
	}
	if len(got) != len(want) {
		t.Fatalf("stored %d checks, want %d", len(got), len(want))
	}
	for i := range want {
		got[i].CheckedAt = got[i].CheckedAt.UTC()
		assertCheck(t, "check", got[i], want[i])
	}

	// unknown + success → up (row 1); streak and status change at the success.
	successAt := checkedAt.Add(time.Minute)
	wantSite := site
	wantSite.Status = domain.StatusUp
	wantSite.ConsecutiveSuccesses = 1
	wantSite.StreakStartedAt = &successAt
	wantSite.StatusChangedAt = &successAt
	wantSite.LastCheckedAt = &successAt
	wantSite.UpdatedAt = clk.Now()
	gotSite := mustGetSite(t, s, site.ID)
	gotSite.LastCheck = nil
	assertSite(t, "site", gotSite, wantSite)
}

// FR-15 AC2: an eval whose next state violates the sites CHECK makes
// RecordResult fail, and neither the checks table nor the site row change.
func TestRecordResultRollsBackOnSiteUpdateError(t *testing.T) {
	s := newResultStore(t, clock.NewFake(siteTestNow.Add(time.Hour)))
	conn := rawConn(t)
	site := mustCreateSite(t, s, newSite("https://example.com/a", true))
	r := successResult(site.ID, siteTestNow.Add(time.Minute))
	if applied, err := s.RecordResult(t.Context(), r, 0, evaluator(r, new(int))); err != nil || !applied {
		t.Fatalf("seed RecordResult = (%v, %v)", applied, err)
	}
	before := mustGetSite(t, s, site.ID)
	checksBefore := countChecks(t, conn)

	bad := failureResult(site.ID, siteTestNow.Add(2*time.Minute))
	applied, err := s.RecordResult(t.Context(), bad, 0, func(domain.Site, int) (monitor.Decision, string) {
		return monitor.Decision{Next: monitor.SiteState{
			Status: domain.StatusUp, ConsecutiveFailures: 1, ConsecutiveSuccesses: 1,
		}}, ""
	})
	if err == nil {
		t.Fatal("RecordResult with both counters = 1: got nil error, want constraint violation")
	}
	if applied {
		t.Error("applied = true on error, want false")
	}
	if n := countChecks(t, conn); n != checksBefore {
		t.Errorf("checks count = %d, want %d (insert rolled back)", n, checksBefore)
	}
	assertSite(t, "site after failed RecordResult", mustGetSite(t, s, site.ID), before)
}

// A failing check insert (status code outside 100–599) also rolls back.
func TestRecordResultRollsBackOnCheckInsertError(t *testing.T) {
	s := newResultStore(t, clock.NewFake(siteTestNow.Add(time.Hour)))
	conn := rawConn(t)
	site := mustCreateSite(t, s, newSite("https://example.com/a", true))
	before := mustGetSite(t, s, site.ID)

	r := successResult(site.ID, siteTestNow.Add(time.Minute))
	r.StatusCode = 42
	if applied, err := s.RecordResult(t.Context(), r, 0, evaluator(r, new(int))); err == nil || applied {
		t.Fatalf("RecordResult with status 42 = (%v, %v), want (false, error)", applied, err)
	}
	if n := countChecks(t, conn); n != 0 {
		t.Errorf("checks count = %d, want 0", n)
	}
	assertSite(t, "site", mustGetSite(t, s, site.ID), before)
}

// FR-7 AC4: a result for a deleted, unknown or disabled site is discarded:
// applied=false, nil error, eval not called, no check row, no state change.
func TestRecordResultDiscardsMissingOrDisabledSite(t *testing.T) {
	s := newResultStore(t, clock.NewFake(siteTestNow.Add(time.Hour)))
	conn := rawConn(t)
	deleted := mustCreateSite(t, s, newSite("https://example.com/deleted", true))
	disabled := mustCreateSite(t, s, newSite("https://example.com/disabled", false))
	if _, err := conn.Exec(t.Context(), `DELETE FROM sites WHERE id = $1`, deleted.ID); err != nil {
		t.Fatalf("delete site: %v", err)
	}
	disabledBefore := mustGetSite(t, s, disabled.ID)

	for _, tc := range []struct {
		name string
		id   int64
	}{
		{"deleted", deleted.ID},
		{"never existed", 9999},
		{"disabled", disabled.ID},
	} {
		r := failureResult(tc.id, siteTestNow.Add(time.Minute))
		var calls int
		applied, err := s.RecordResult(t.Context(), r, 0, evaluator(r, &calls))
		if err != nil || applied {
			t.Errorf("%s: RecordResult = (%v, %v), want (false, nil)", tc.name, applied, err)
		}
		if calls != 0 {
			t.Errorf("%s: eval called %d times, want 0", tc.name, calls)
		}
	}
	if n := countChecks(t, conn); n != 0 {
		t.Errorf("checks count = %d, want 0", n)
	}
	assertSite(t, "disabled site", mustGetSite(t, s, disabled.ID), disabledBefore)
}

// FR-5 AC3: after the N-th stored result, GetSite returns that check as
// LastCheck and the status and counters of the sites row.
func TestRecordResultLastCheckAfterNResults(t *testing.T) {
	s := newResultStore(t, clock.NewFake(siteTestNow.Add(time.Hour)))
	conn := rawConn(t)
	site := mustCreateSite(t, s, newSite("https://example.com/a", true))
	other := mustCreateSite(t, s, newSite("https://example.com/b", true))

	steps := []struct {
		success             bool
		status              domain.Status
		failures, successes int
	}{
		{true, domain.StatusUp, 0, 1},    // row 1
		{false, domain.StatusUp, 1, 0},   // row 5
		{false, domain.StatusUp, 2, 0},   // row 5
		{false, domain.StatusDown, 3, 0}, // row 6
		{true, domain.StatusDown, 0, 1},  // row 8
		{true, domain.StatusUp, 0, 2},    // row 9
	}
	for i, st := range steps {
		at := siteTestNow.Add(time.Duration(i+1) * time.Minute)
		r := failureResult(site.ID, at)
		if st.success {
			r = successResult(site.ID, at)
		}
		if applied, err := s.RecordResult(t.Context(), r, 0, evaluator(r, new(int))); err != nil || !applied {
			t.Fatalf("step %d: RecordResult = (%v, %v)", i+1, applied, err)
		}
		// Interleave another site's checks so check ids differ from N.
		o := successResult(other.ID, at)
		if applied, err := s.RecordResult(t.Context(), o, 0, evaluator(o, new(int))); err != nil || !applied {
			t.Fatalf("step %d: RecordResult(other) = (%v, %v)", i+1, applied, err)
		}

		checks := readChecks(t, conn, site.ID)
		if len(checks) != i+1 {
			t.Fatalf("step %d: %d checks stored, want %d", i+1, len(checks), i+1)
		}
		got := mustGetSite(t, s, site.ID)
		if got.LastCheck == nil || got.LastCheck.ID != checks[i].ID {
			t.Fatalf("step %d: LastCheck = %+v, want id %d", i+1, got.LastCheck, checks[i].ID)
		}
		if got.Status != st.status || got.ConsecutiveFailures != st.failures ||
			got.ConsecutiveSuccesses != st.successes {
			t.Errorf("step %d: status=%s failures=%d successes=%d, want %s %d %d", i+1,
				got.Status, got.ConsecutiveFailures, got.ConsecutiveSuccesses,
				st.status, st.failures, st.successes)
		}
	}
}

// Database errors are returned, not swallowed.
func TestRecordResultReportsDatabaseErrors(t *testing.T) {
	s := newResultStore(t, clock.NewFake(siteTestNow))
	site := mustCreateSite(t, s, newSite("https://example.com/a", true))
	r := successResult(site.ID, siteTestNow)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if applied, err := s.RecordResult(ctx, r, 0, evaluator(r, new(int))); err == nil || applied {
		t.Errorf("RecordResult(canceled ctx) = (%v, %v), want (false, error)", applied, err)
	}

	s.Close()
	if applied, err := s.RecordResult(t.Context(), r, 0, evaluator(r, new(int))); err == nil || applied {
		t.Errorf("RecordResult(closed store) = (%v, %v), want (false, error)", applied, err)
	}
}
