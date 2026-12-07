//go:build integration

package postgres

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sergeosn/upwatch/internal/clock"
	"github.com/sergeosn/upwatch/internal/domain"
	"github.com/sergeosn/upwatch/internal/monitor"
	"github.com/sergeosn/upwatch/internal/notify"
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

// readIncidents returns every incident of siteID ordered by id.
func readIncidents(t *testing.T, conn *pgx.Conn, siteID int64) []domain.Incident {
	t.Helper()
	rows, err := conn.Query(t.Context(),
		`SELECT id, site_id, started_at, resolved_at, cause, close_reason
		 FROM incidents WHERE site_id = $1 ORDER BY id`, siteID)
	if err != nil {
		t.Fatalf("read incidents: %v", err)
	}
	incidents, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Incident, error) {
		var in domain.Incident
		err := row.Scan(&in.ID, &in.SiteID, &in.StartedAt, &in.ResolvedAt, &in.Cause, &in.CloseReason)
		return in, err
	})
	if err != nil {
		t.Fatalf("read incidents: %v", err)
	}
	return incidents
}

func countIncidents(t *testing.T, conn *pgx.Conn) int {
	t.Helper()
	var n int
	if err := conn.QueryRow(t.Context(), `SELECT count(*) FROM incidents`).Scan(&n); err != nil {
		t.Fatalf("count incidents: %v", err)
	}
	return n
}

// assertIncident compares an incident with want; timestamps are compared as instants.
func assertIncident(t *testing.T, label string, got, want domain.Incident) {
	t.Helper()
	eqTime := func(a, b *time.Time) bool {
		if a == nil || b == nil {
			return a == b
		}
		return a.Equal(*b)
	}
	eqStr := func(a, b *string) bool {
		if a == nil || b == nil {
			return a == b
		}
		return *a == *b
	}
	if got.ID != want.ID || got.SiteID != want.SiteID || !got.StartedAt.Equal(want.StartedAt) ||
		!eqTime(got.ResolvedAt, want.ResolvedAt) || got.Cause != want.Cause || !eqStr(got.CloseReason, want.CloseReason) {
		show := func(in domain.Incident) string {
			resolved, reason := "<nil>", "<nil>"
			if in.ResolvedAt != nil {
				resolved = in.ResolvedAt.UTC().Format(time.RFC3339Nano)
			}
			if in.CloseReason != nil {
				reason = *in.CloseReason
			}
			return fmt.Sprintf("{id=%d site=%d started=%s resolved=%s cause=%q reason=%s}", in.ID, in.SiteID,
				in.StartedAt.UTC().Format(time.RFC3339Nano), resolved, in.Cause, reason)
		}
		t.Errorf("%s = %s, want %s", label, show(got), show(want))
	}
}

// recordSequence stores one result per entry (true = success), one minute
// apart starting at start + 1 min, and returns the check times.
func recordSequence(t *testing.T, s *Store, siteID int64, start time.Time, seq ...bool) []time.Time {
	t.Helper()
	times := make([]time.Time, len(seq))
	for i, success := range seq {
		at := start.Add(time.Duration(i+1) * time.Minute)
		times[i] = at
		r := failureResult(siteID, at)
		if success {
			r = successResult(siteID, at)
		}
		if applied, err := s.RecordResult(t.Context(), r, 0, evaluator(r, new(int))); err != nil || !applied {
			t.Fatalf("result %d: RecordResult = (%v, %v), want (true, nil)", i+1, applied, err)
		}
	}
	return times
}

// FR-17 AC1, AC2, FR-15 AC2: a down → up sequence creates exactly one
// incident, started at the first failed check of the streak and resolved at
// the first successful check with close_reason = recovered. A second outage
// opens a new incident and leaves the first one untouched.
func TestRecordResultIncidentLifecycle(t *testing.T) {
	s := newResultStore(t, clock.NewFake(siteTestNow.Add(time.Hour)))
	conn := rawConn(t)
	site := mustCreateSite(t, s, newSite("https://example.com/a", true))
	other := mustCreateSite(t, s, newSite("https://example.com/b", true))
	cause := "timeout: request timed out after 10s"

	// up, fail ×3 → down (row 6), fail (row 7), success (row 8), success → up (row 9).
	at := recordSequence(t, s, site.ID, siteTestNow, true, false, false, false, false, true)
	firstFail := at[1]
	got := readIncidents(t, conn, site.ID)
	if len(got) != 1 {
		t.Fatalf("while down: %d incidents, want 1", len(got))
	}
	assertIncident(t, "open incident", got[0], domain.Incident{ID: 1, SiteID: site.ID, StartedAt: firstFail, Cause: cause})

	more := recordSequence(t, s, site.ID, at[len(at)-1], true)
	firstSuccess := at[5]
	got = readIncidents(t, conn, site.ID)
	if len(got) != 1 {
		t.Fatalf("after recovery: %d incidents, want 1", len(got))
	}
	first := domain.Incident{
		ID: 1, SiteID: site.ID, StartedAt: firstFail, Cause: cause,
		ResolvedAt: &firstSuccess, CloseReason: ptr(domain.CloseReasonRecovered),
	}
	assertIncident(t, "resolved incident", got[0], first)
	if st := mustGetSite(t, s, site.ID); st.Status != domain.StatusUp {
		t.Fatalf("site status = %s, want up", st.Status)
	}

	// Another site going down does not touch this site's incidents.
	recordSequence(t, s, other.ID, siteTestNow, false, false, false)

	// Second outage: unknown/up → down again opens incident 3 (2 belongs to other).
	again := recordSequence(t, s, site.ID, more[0], false, false, false)
	got = readIncidents(t, conn, site.ID)
	if len(got) != 2 {
		t.Fatalf("after second outage: %d incidents, want 2", len(got))
	}
	assertIncident(t, "first incident after second outage", got[0], first)
	assertIncident(t, "second incident", got[1], domain.Incident{ID: 3, SiteID: site.ID, StartedAt: again[0], Cause: cause})
	if n := countIncidents(t, conn); n != 3 {
		t.Errorf("incidents total = %d, want 3", n)
	}
}

// FR-15 AC2 with incidents: a failing statement rolls back the check, the
// site update and the incident change together.
func TestRecordResultRollsBackWithIncidentDecision(t *testing.T) {
	t.Run("site update fails", func(t *testing.T) {
		s := newResultStore(t, clock.NewFake(siteTestNow.Add(time.Hour)))
		conn := rawConn(t)
		site := mustCreateSite(t, s, newSite("https://example.com/a", true))
		before := mustGetSite(t, s, site.ID)

		bad := failureResult(site.ID, siteTestNow.Add(time.Minute))
		applied, err := s.RecordResult(t.Context(), bad, 0, func(domain.Site, int) (monitor.Decision, string) {
			return monitor.Decision{
				Next: monitor.SiteState{
					Status: domain.StatusDown, ConsecutiveFailures: 1, ConsecutiveSuccesses: 1,
				},
				OpenIncident: &monitor.IncidentOpen{StartedAt: bad.CheckedAt, Cause: "timeout: t"},
			}, ""
		})
		if err == nil || applied {
			t.Fatalf("RecordResult = (%v, %v), want (false, constraint violation)", applied, err)
		}
		if n := countChecks(t, conn); n != 0 {
			t.Errorf("checks count = %d, want 0", n)
		}
		if n := countIncidents(t, conn); n != 0 {
			t.Errorf("incidents count = %d, want 0", n)
		}
		assertSite(t, "site", mustGetSite(t, s, site.ID), before)
	})

	t.Run("incident insert fails", func(t *testing.T) {
		s := newResultStore(t, clock.NewFake(siteTestNow.Add(time.Hour)))
		conn := rawConn(t)
		site := mustCreateSite(t, s, newSite("https://example.com/a", true))
		// Bring the site to up with two failures, then plant an open incident
		// so that the down transition's insert violates the one-open index.
		recordSequence(t, s, site.ID, siteTestNow, true, false, false)
		if _, err := conn.Exec(t.Context(),
			`INSERT INTO incidents (site_id, started_at, cause) VALUES ($1, $2, 'other: planted')`,
			site.ID, siteTestNow); err != nil {
			t.Fatalf("plant incident: %v", err)
		}
		before := mustGetSite(t, s, site.ID)
		checksBefore := countChecks(t, conn)

		r := failureResult(site.ID, siteTestNow.Add(10*time.Minute))
		applied, err := s.RecordResult(t.Context(), r, 0, evaluator(r, new(int)))
		if !isUniqueViolation(err, "incidents_one_open_per_site") || applied {
			t.Fatalf("RecordResult = (%v, %v), want (false, unique violation of incidents_one_open_per_site)",
				applied, err)
		}
		if n := countChecks(t, conn); n != checksBefore {
			t.Errorf("checks count = %d, want %d", n, checksBefore)
		}
		if got := readIncidents(t, conn, site.ID); len(got) != 1 || got[0].Cause != "other: planted" {
			t.Errorf("incidents = %+v, want only the planted one", got)
		}
		assertSite(t, "site", mustGetSite(t, s, site.ID), before)
	})
}

// newNotifyProcessor returns a monitor.Processor over s with the real message
// renderer, the way the application wires it.
func newNotifyProcessor(t *testing.T, s *Store, p monitor.Policy) *monitor.Processor {
	t.Helper()
	proc, err := monitor.NewProcessor(monitor.ProcessorConfig{Store: s, Policy: p, Render: notify.Render})
	if err != nil {
		t.Fatalf("NewProcessor: %v", err)
	}
	return proc
}

// processAt processes one result (success or failure) of siteID checked at at.
func processAt(t *testing.T, p *monitor.Processor, siteID int64, at time.Time, success bool) {
	t.Helper()
	r := failureResult(siteID, at)
	if success {
		r = successResult(siteID, at)
	}
	if err := p.Process(t.Context(), r); err != nil {
		t.Fatalf("Process at %s: %v", at.Format(time.RFC3339), err)
	}
}

// processSequence processes one result per entry (true = success), one
// minute apart starting at start + 1 min, and returns the check times.
func processSequence(t *testing.T, p *monitor.Processor, siteID int64, start time.Time, seq ...bool) []time.Time {
	t.Helper()
	times := make([]time.Time, len(seq))
	for i, success := range seq {
		times[i] = start.Add(time.Duration(i+1) * time.Minute)
		processAt(t, p, siteID, times[i], success)
	}
	return times
}

// readNotifications returns every notification of siteID ordered by id.
func readNotifications(t *testing.T, conn *pgx.Conn, siteID int64) []domain.Notification {
	t.Helper()
	rows, err := conn.Query(t.Context(),
		`SELECT id, site_id, incident_id, kind, message, state, attempts, next_attempt_at, last_error, created_at, sent_at
		 FROM notifications WHERE site_id = $1 ORDER BY id`, siteID)
	if err != nil {
		t.Fatalf("read notifications: %v", err)
	}
	ns, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Notification, error) {
		var (
			n           domain.Notification
			kind, state string
		)
		err := row.Scan(&n.ID, &n.SiteID, &n.IncidentID, &kind, &n.Message, &state, &n.Attempts,
			&n.NextAttemptAt, &n.LastError, &n.CreatedAt, &n.SentAt)
		n.Kind, n.State = domain.NotificationKind(kind), domain.NotificationState(state)
		return n, err
	})
	if err != nil {
		t.Fatalf("read notifications: %v", err)
	}
	return ns
}

func countNotifications(t *testing.T, conn *pgx.Conn) int {
	t.Helper()
	var n int
	if err := conn.QueryRow(t.Context(), `SELECT count(*) FROM notifications`).Scan(&n); err != nil {
		t.Fatalf("count notifications: %v", err)
	}
	return n
}

func mustRender(t *testing.T, kind domain.NotificationKind, d notify.MessageData) string {
	t.Helper()
	msg, err := notify.Render(kind, d)
	if err != nil {
		t.Fatalf("Render %s: %v", kind, err)
	}
	return msg
}

// assertNotification compares a stored notification with want. CreatedAt and
// NextAttemptAt are compared as instants.
func assertNotification(t *testing.T, label string, got, want domain.Notification) {
	t.Helper()
	sameID := (got.IncidentID == nil) == (want.IncidentID == nil) &&
		(got.IncidentID == nil || *got.IncidentID == *want.IncidentID)
	if got.SiteID != want.SiteID || !sameID || got.Kind != want.Kind || got.Message != want.Message ||
		got.State != want.State || got.Attempts != want.Attempts || got.LastError != nil || got.SentAt != nil ||
		!got.CreatedAt.Equal(want.CreatedAt) || !got.NextAttemptAt.Equal(want.NextAttemptAt) {
		incident := "NULL"
		if got.IncidentID != nil {
			incident = fmt.Sprint(*got.IncidentID)
		}
		t.Errorf("%s = {site=%d incident=%s kind=%s state=%s attempts=%d next=%s created=%s last_error=%v sent=%v message=%q}, want %+v",
			label, got.SiteID, incident, got.Kind, got.State, got.Attempts,
			got.NextAttemptAt.UTC().Format(time.RFC3339Nano), got.CreatedAt.UTC().Format(time.RFC3339Nano),
			got.LastError, got.SentAt, got.Message, want)
	}
}

// FR-19 AC1, AC2, FR-15 AC2: a transition unknown → down enqueues one pending
// down notification in the result transaction, rendered at enqueue time and
// linked to the opened incident; unknown → up enqueues none; renaming the
// site afterwards leaves the stored text unchanged; recovery enqueues an up
// notification linked to the closed incident with the incident's downtime.
func TestRecordResultEnqueuesNotifications(t *testing.T) {
	clk := clock.NewFake(siteTestNow.Add(time.Hour))
	s := newResultStore(t, clk)
	conn := rawConn(t)
	p := newNotifyProcessor(t, s, resultTestPolicy)
	site := mustCreateSite(t, s, newSite("https://example.com/a", true))
	quiet := mustCreateSite(t, s, newSite("https://example.com/b", true))

	// unknown → up: no notification (FR-19 AC1).
	processSequence(t, p, quiet.ID, siteTestNow, true, true)
	if got := readNotifications(t, conn, quiet.ID); len(got) != 0 {
		t.Fatalf("unknown → up: %d notifications, want 0", len(got))
	}

	// unknown → down after 3 failures: one down notification (FR-19 AC1).
	at := processSequence(t, p, site.ID, siteTestNow, false, false, false)
	incidents := readIncidents(t, conn, site.ID)
	if len(incidents) != 1 {
		t.Fatalf("incidents = %d, want 1", len(incidents))
	}
	fail := failureResult(site.ID, at[2])
	down := domain.Notification{
		SiteID: site.ID, IncidentID: &incidents[0].ID, Kind: domain.NotificationDown,
		Message: mustRender(t, domain.NotificationDown, notify.MessageData{
			Name: site.Name, URL: site.URL, StartedAt: at[0],
			ErrorKind: fail.ErrorKind, Error: fail.Error, ConsecutiveFailures: 3,
		}),
		State: domain.NotificationPending, NextAttemptAt: clk.Now(), CreatedAt: clk.Now(),
	}
	got := readNotifications(t, conn, site.ID)
	if len(got) != 1 {
		t.Fatalf("unknown → down: %d notifications, want 1", len(got))
	}
	assertNotification(t, "down notification", got[0], down)

	// FR-19 AC2: renaming the site does not change the stored text.
	if _, err := s.UpdateSite(t.Context(), site.ID, domain.SiteUpdate{Name: ptr("renamed")}, clk.Now()); err != nil {
		t.Fatalf("rename site: %v", err)
	}
	got = readNotifications(t, conn, site.ID)
	if len(got) != 1 {
		t.Fatalf("after rename: %d notifications, want 1", len(got))
	}
	assertNotification(t, "down notification after rename", got[0], down)

	// Staying down: no further notification.
	clk.Advance(time.Minute)
	more := processSequence(t, p, site.ID, at[2], false, true, true)
	got = readNotifications(t, conn, site.ID)
	if len(got) != 2 {
		t.Fatalf("after recovery: %d notifications, want 2", len(got))
	}
	up := domain.Notification{
		SiteID: site.ID, IncidentID: &incidents[0].ID, Kind: domain.NotificationUp,
		Message: mustRender(t, domain.NotificationUp, notify.MessageData{
			Name: "renamed", URL: site.URL, StartedAt: at[0], ResolvedAt: more[1],
		}),
		State: domain.NotificationPending, NextAttemptAt: clk.Now(), CreatedAt: clk.Now(),
	}
	assertNotification(t, "up notification", got[1], up)
	if !strings.Contains(up.Message, "Downtime: 4m0s") {
		t.Errorf("up message = %q, want the incident downtime 4m0s (first failure → first success)", up.Message)
	}
	if n := countNotifications(t, conn); n != 2 {
		t.Errorf("notifications total = %d, want 2", n)
	}
}

// FR-18 AC1–AC3 through the store: the 4th transition inside the window
// enqueues flapping_start instead of its transition message, transitions
// while flapping enqueue nothing (incidents are still recorded), and the
// first check once the status is stable for the window enqueues flapping_end.
func TestRecordResultFlapping(t *testing.T) {
	clk := clock.NewFake(siteTestNow.Add(time.Hour))
	s := newResultStore(t, clk)
	conn := rawConn(t)
	window := 30 * time.Minute
	p := newNotifyProcessor(t, s, monitor.Policy{
		FailureThreshold: 3, RecoveryThreshold: 2, FlapThreshold: 4, FlapWindow: window,
	})
	site := mustCreateSite(t, s, newSite("https://example.com/a", true))

	// unknown → up (not a transition), down, up, down, up (4th transition).
	at := processSequence(t, p, site.ID, siteTestNow,
		true, false, false, false, true, true, false, false, false, true, true)
	kinds := func() []domain.NotificationKind {
		var out []domain.NotificationKind
		for _, n := range readNotifications(t, conn, site.ID) {
			out = append(out, n.Kind)
		}
		return out
	}
	want := []domain.NotificationKind{
		domain.NotificationDown, domain.NotificationUp, domain.NotificationDown, domain.NotificationFlappingStart,
	}
	if got := kinds(); !reflect.DeepEqual(got, want) {
		t.Fatalf("notification kinds = %v, want %v", got, want)
	}
	ns := readNotifications(t, conn, site.ID)
	incidents := readIncidents(t, conn, site.ID)
	if len(incidents) != 2 {
		t.Fatalf("incidents = %d, want 2", len(incidents))
	}
	assertNotification(t, "flapping_start", ns[3], domain.Notification{
		SiteID: site.ID, IncidentID: &incidents[1].ID, Kind: domain.NotificationFlappingStart,
		Message: mustRender(t, domain.NotificationFlappingStart, notify.MessageData{
			Name: site.Name, URL: site.URL, Transitions: 4, FlapWindow: window, Status: domain.StatusUp,
		}),
		State: domain.NotificationPending, NextAttemptAt: clk.Now(), CreatedAt: clk.Now(),
	})
	if st := mustGetSite(t, s, site.ID); !st.Flapping {
		t.Fatalf("site flapping = false after flapping_start")
	}

	// FR-18 AC2: a transition to down while flapping opens an incident silently.
	down := processSequence(t, p, site.ID, at[len(at)-1], false, false, false)
	if got := kinds(); !reflect.DeepEqual(got, want) {
		t.Fatalf("while flapping: notification kinds = %v, want %v", got, want)
	}
	if n := len(readIncidents(t, conn, site.ID)); n != 3 {
		t.Fatalf("while flapping: incidents = %d, want 3", n)
	}

	// FR-18 AC3: stable just short of the window → still flapping; at the
	// window → flapping_end with the current status.
	changed := down[2]
	processAt(t, p, site.ID, changed.Add(window-time.Minute), false)
	if got := kinds(); !reflect.DeepEqual(got, want) {
		t.Fatalf("before the window: notification kinds = %v, want %v", got, want)
	}
	processAt(t, p, site.ID, changed.Add(window), false)
	ns = readNotifications(t, conn, site.ID)
	if len(ns) != 5 {
		t.Fatalf("after the window: %d notifications, want 5", len(ns))
	}
	assertNotification(t, "flapping_end", ns[4], domain.Notification{
		SiteID: site.ID, Kind: domain.NotificationFlappingEnd,
		Message: mustRender(t, domain.NotificationFlappingEnd, notify.MessageData{
			Name: site.Name, URL: site.URL, FlapWindow: window, Status: domain.StatusDown,
		}),
		State: domain.NotificationPending, NextAttemptAt: clk.Now(), CreatedAt: clk.Now(),
	})
	if st := mustGetSite(t, s, site.ID); st.Flapping {
		t.Errorf("site flapping = true after flapping_end")
	}
}

// SPEC §6.5: transitions in (t − window, t] are incidents started in the
// window plus incidents closed as recovered in it, of this site only; with
// window 0 nothing is counted. The site passed to eval carries the open
// incident's started_at.
func TestRecordResultCountsTransitionsInWindow(t *testing.T) {
	s := newResultStore(t, clock.NewFake(siteTestNow.Add(time.Hour)))
	conn := rawConn(t)
	site := mustCreateSite(t, s, newSite("https://example.com/a", true))
	other := mustCreateSite(t, s, newSite("https://example.com/b", true))

	now := siteTestNow.Add(2 * time.Hour)
	window := 30 * time.Minute
	from := now.Add(-window)
	plant := func(siteID int64, started time.Time, resolved *time.Time, reason *string) {
		t.Helper()
		if _, err := conn.Exec(t.Context(),
			`INSERT INTO incidents (site_id, started_at, resolved_at, cause, close_reason) VALUES ($1, $2, $3, 'other: x', $4)`,
			siteID, started, resolved, reason); err != nil {
			t.Fatalf("plant incident: %v", err)
		}
	}
	recovered, paused := ptr(domain.CloseReasonRecovered), ptr(domain.CloseReasonPaused)
	plant(site.ID, from, ptr(from.Add(time.Minute)), recovered)                        // start excluded, close counted: 1
	plant(site.ID, now.Add(-10*time.Minute), ptr(now.Add(-5*time.Minute)), paused)     // start counted, paused close not: 1
	plant(site.ID, now.Add(-2*time.Hour), ptr(now), recovered)                         // close at t counted: 1
	plant(site.ID, now.Add(-3*time.Hour), ptr(now.Add(time.Microsecond)), recovered)   // close after t: 0
	plant(site.ID, now.Add(-20*time.Minute), nil, nil)                                 // open, start counted: 1
	plant(other.ID, now.Add(-time.Minute), ptr(now.Add(-time.Microsecond)), recovered) // other site: 0

	for _, tt := range []struct {
		window time.Duration
		want   int
	}{{window, 4}, {0, 0}} {
		var (
			gotN    int
			gotSite domain.Site
		)
		r := failureResult(site.ID, now)
		applied, err := s.RecordResult(t.Context(), r, tt.window, func(site domain.Site, n int) (monitor.Decision, string) {
			gotN, gotSite = n, site
			return monitor.Decision{Next: monitor.SiteState{Status: domain.StatusUnknown, ConsecutiveFailures: 1}}, ""
		})
		if err != nil || !applied {
			t.Fatalf("window %s: RecordResult = (%v, %v), want (true, nil)", tt.window, applied, err)
		}
		if gotN != tt.want {
			t.Errorf("window %s: transitions = %d, want %d", tt.window, gotN, tt.want)
		}
		if want := now.Add(-20 * time.Minute); gotSite.OpenIncidentStartedAt == nil || !gotSite.OpenIncidentStartedAt.Equal(want) ||
			gotSite.OpenIncidentStartedAt.Location() != time.UTC {
			t.Errorf("window %s: OpenIncidentStartedAt = %v, want %v UTC", tt.window, gotSite.OpenIncidentStartedAt, want)
		}
	}
}

// FR-15 AC2 with a notification: a notification without a message (failed
// render) or one the database rejects rolls back the check, the site update,
// the incident change and the notification together.
func TestRecordResultRollsBackWithNotification(t *testing.T) {
	for _, tt := range []struct {
		name    string
		message string
		wantErr string
	}{
		{name: "empty message", message: "", wantErr: "without a message"},
		{name: "message over the limit", message: strings.Repeat("x", 4097), wantErr: "insert notification"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newResultStore(t, clock.NewFake(siteTestNow.Add(time.Hour)))
			conn := rawConn(t)
			site := mustCreateSite(t, s, newSite("https://example.com/a", true))
			recordSequence(t, s, site.ID, siteTestNow, true, false, false)
			before := mustGetSite(t, s, site.ID)
			checksBefore, notificationsBefore := countChecks(t, conn), countNotifications(t, conn)

			r := failureResult(site.ID, siteTestNow.Add(10*time.Minute))
			eval := evaluator(r, new(int))
			applied, err := s.RecordResult(t.Context(), r, 0, func(site domain.Site, n int) (monitor.Decision, string) {
				d, _ := eval(site, n)
				if d.Notification == nil || d.OpenIncident == nil {
					t.Fatalf("decision = %+v, want a down transition", d)
				}
				return d, tt.message
			})
			if err == nil || applied || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("RecordResult = (%v, %v), want (false, error containing %q)", applied, err, tt.wantErr)
			}
			if n := countChecks(t, conn); n != checksBefore {
				t.Errorf("checks count = %d, want %d", n, checksBefore)
			}
			if n := countIncidents(t, conn); n != 0 {
				t.Errorf("incidents count = %d, want 0", n)
			}
			if n := countNotifications(t, conn); n != notificationsBefore {
				t.Errorf("notifications count = %d, want %d", n, notificationsBefore)
			}
			assertSite(t, "site", mustGetSite(t, s, site.ID), before)
		})
	}
}
