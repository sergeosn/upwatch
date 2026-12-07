//go:build integration

package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sergeosn/upwatch/internal/domain"
)

// uptimeFrom and uptimeTo bound the range of the uptime tests: one hour.
var (
	uptimeFrom = historyBase
	uptimeTo   = historyBase.Add(time.Hour)
)

// insertUptimeChecks stores n checks of siteID inside the uptime range, one
// millisecond apart from start. Check i has response_time_ms = rt(i).
func insertUptimeChecks(t *testing.T, conn *pgx.Conn, siteID int64, start time.Time, n int, success bool, rt func(i int) int) {
	t.Helper()
	kind := (*domain.ErrorKind)(nil)
	if !success {
		k := domain.ErrorKindTimeout
		kind = &k
	}
	for i := range n {
		insertCheck(t, conn, domain.Check{
			SiteID: siteID, CheckedAt: start.Add(time.Duration(i) * time.Millisecond), Success: success,
			ResponseTimeMS: ptr(rt(i)), ErrorKind: kind, Attempts: 1,
		})
	}
}

// insertUptimeChecksBulk stores n checks with response_time_ms 100 in one
// statement; the first fail checks are failures.
func insertUptimeChecksBulk(t *testing.T, conn *pgx.Conn, siteID int64, n, fail int) {
	t.Helper()
	_, err := conn.Exec(t.Context(),
		`INSERT INTO checks (site_id, checked_at, success, response_time_ms, error_kind, attempts)
		 SELECT $1, $2::timestamptz + i * interval '1 second', i >= $4, 100,
		        CASE WHEN i < $4 THEN 'timeout' END, 1
		 FROM generate_series(0, $3 - 1) AS i`,
		siteID, uptimeFrom, n, fail)
	if err != nil {
		t.Fatalf("insert %d checks: %v", n, err)
	}
}

func mustUptime(t *testing.T, s *Store, siteID int64, now time.Time) domain.UptimeStats {
	t.Helper()
	st, err := s.Uptime(t.Context(), siteID, uptimeFrom, uptimeTo, now)
	if err != nil {
		t.Fatalf("Uptime: %v", err)
	}
	return st
}

func fmtPtr[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

// FR-25 AC2: 997 successes + 3 failures → 99.7; counts add up.
func TestUptimePercent(t *testing.T) {
	s := newSiteStore(t)
	conn := rawConn(t)
	site := mustCreateSite(t, s, newSite("https://example.com/a", true))
	insertUptimeChecksBulk(t, conn, site.ID, 1000, 3)

	st := mustUptime(t, s, site.ID, uptimeTo)
	if st.TotalChecks != 1000 || st.SuccessfulChecks != 997 || st.FailedChecks != 3 {
		t.Errorf("counts = %d/%d/%d, want 1000/997/3", st.TotalChecks, st.SuccessfulChecks, st.FailedChecks)
	}
	if st.UptimePercent == nil || *st.UptimePercent != 99.7 {
		t.Errorf("uptime_percent = %v, want 99.7", fmtPtr(st.UptimePercent))
	}
}

// FR-25 AC2: the percentage is rounded to three decimals (2/3 → 66.667),
// is 0 when every check failed, and null without checks; AC4: avg and p95
// are null without successful checks.
func TestUptimeRoundingAndNulls(t *testing.T) {
	tests := []struct {
		name          string
		succ, fail    int
		wantPercent   any
		wantAvg       any
		wantTotal     int64
		wantSucceeded int64
	}{
		{name: "no checks", wantPercent: nil, wantAvg: nil},
		{name: "two of three", succ: 2, fail: 1, wantPercent: 66.667, wantAvg: int64(50), wantTotal: 3, wantSucceeded: 2},
		{name: "all failed", fail: 4, wantPercent: 0.0, wantAvg: nil, wantTotal: 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newSiteStore(t)
			conn := rawConn(t)
			site := mustCreateSite(t, s, newSite("https://example.com/a", true))
			insertUptimeChecks(t, conn, site.ID, uptimeFrom, tt.succ, true, func(int) int { return 50 })
			insertUptimeChecks(t, conn, site.ID, uptimeFrom.Add(time.Minute), tt.fail, false, func(int) int { return 9000 })

			st := mustUptime(t, s, site.ID, uptimeTo)
			if st.TotalChecks != tt.wantTotal || st.SuccessfulChecks != tt.wantSucceeded {
				t.Errorf("total/successful = %d/%d, want %d/%d",
					st.TotalChecks, st.SuccessfulChecks, tt.wantTotal, tt.wantSucceeded)
			}
			if got := fmtPtr(st.UptimePercent); got != tt.wantPercent {
				t.Errorf("uptime_percent = %v, want %v", got, tt.wantPercent)
			}
			if got := fmtPtr(st.AvgResponseTimeMS); got != tt.wantAvg {
				t.Errorf("avg = %v, want %v", got, tt.wantAvg)
			}
			if got := fmtPtr(st.P95ResponseTimeMS); got != tt.wantAvg {
				t.Errorf("p95 = %v, want %v", got, tt.wantAvg)
			}
		})
	}
}

// FR-25 AC4: avg and p95 (percentile_cont) cover successful checks in range
// only, rounded to integers. Successes take 1…20 ms: avg 10.5 → 11,
// p95 = 19 + 0.05 × (20 − 19) = 19.05 → 19. Slow failures, checks outside
// [from, to) and checks of another site do not count.
func TestUptimeResponseTimes(t *testing.T) {
	s := newSiteStore(t)
	conn := rawConn(t)
	site := mustCreateSite(t, s, newSite("https://example.com/a", true))
	other := mustCreateSite(t, s, newSite("https://example.com/b", true))

	insertUptimeChecks(t, conn, site.ID, uptimeFrom, 20, true, func(i int) int { return i + 1 })
	insertUptimeChecks(t, conn, site.ID, uptimeFrom.Add(time.Minute), 5, false, func(int) int { return 10_000 })
	// Outside the range: just before from, exactly at to (excluded end).
	insertUptimeChecks(t, conn, site.ID, uptimeFrom.Add(-time.Microsecond), 1, true, func(int) int { return 5000 })
	insertUptimeChecks(t, conn, site.ID, uptimeTo, 1, true, func(int) int { return 5000 })
	insertUptimeChecks(t, conn, other.ID, uptimeFrom, 3, true, func(int) int { return 5000 })

	st := mustUptime(t, s, site.ID, uptimeTo)
	if st.TotalChecks != 25 || st.SuccessfulChecks != 20 || st.FailedChecks != 5 {
		t.Errorf("counts = %d/%d/%d, want 25/20/5", st.TotalChecks, st.SuccessfulChecks, st.FailedChecks)
	}
	if got := fmtPtr(st.AvgResponseTimeMS); got != int64(11) {
		t.Errorf("avg = %v, want 11", got)
	}
	if got := fmtPtr(st.P95ResponseTimeMS); got != int64(19) {
		t.Errorf("p95 = %v, want 19", got)
	}
	if got := fmtPtr(st.UptimePercent); got != 80.0 {
		t.Errorf("uptime_percent = %v, want 80", got)
	}
}

// FR-25 AC3: downtime is the overlap of incidents with [from, to), clipped
// at both ends; open incidents end at min(now, to); the total is rounded
// down to whole seconds. incident_count counts the overlapping incidents.
func TestUptimeDowntime(t *testing.T) {
	at := uptimeFrom.Add
	atp := func(d time.Duration) *time.Time { return ptr(at(d)) }
	type incident struct {
		started  time.Duration
		resolved *time.Time
	}
	tests := []struct {
		name          string
		now           time.Time
		incidents     []incident
		wantCount     int64
		wantDowntimes int64
	}{
		{
			name: "none",
			now:  uptimeTo,
		},
		{
			name: "straddles from, inside, open ending at now",
			now:  at(50 * time.Minute),
			incidents: []incident{
				{started: -10 * time.Minute, resolved: atp(5 * time.Minute)},                                       // 300 s
				{started: 10 * time.Minute, resolved: atp(12*time.Minute + 30*time.Second + 700*time.Millisecond)}, // 150.7 s
				{started: 40 * time.Minute}, // open: 600 s
			},
			wantCount:     3,
			wantDowntimes: 1050, // 1050.7 rounded down
		},
		{
			name: "straddles to, open ending at to when now is later",
			now:  at(2 * time.Hour),
			incidents: []incident{
				{started: 30 * time.Minute, resolved: atp(70 * time.Minute)}, // 1800 s
				{started: 55 * time.Minute},                                  // open: 300 s
			},
			wantCount:     2,
			wantDowntimes: 2100,
		},
		{
			name: "covers the whole range",
			now:  at(2 * time.Hour),
			incidents: []incident{
				{started: -time.Hour, resolved: atp(2 * time.Hour)},
			},
			wantCount:     1,
			wantDowntimes: 3600,
		},
		{
			name: "outside the range",
			now:  at(2 * time.Hour),
			incidents: []incident{
				{started: -30 * time.Minute, resolved: atp(-20 * time.Minute)}, // ends before from
				{started: -5 * time.Minute, resolved: atp(0)},                  // ends exactly at from
				{started: time.Hour, resolved: atp(70 * time.Minute)},          // starts exactly at to
				{started: 80 * time.Minute},                                    // open, starts after to
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newSiteStore(t)
			conn := rawConn(t)
			site := mustCreateSite(t, s, newSite("https://example.com/a", true))
			other := mustCreateSite(t, s, newSite("https://example.com/b", true))
			for _, in := range tt.incidents {
				insertIncident(t, conn, site.ID, at(in.started), in.resolved)
			}
			insertIncident(t, conn, other.ID, at(-time.Hour), nil) // another site's open incident

			st := mustUptime(t, s, site.ID, tt.now)
			if st.IncidentCount != tt.wantCount || st.DowntimeSeconds != tt.wantDowntimes {
				t.Errorf("incident_count/downtime_seconds = %d/%d, want %d/%d",
					st.IncidentCount, st.DowntimeSeconds, tt.wantCount, tt.wantDowntimes)
			}
		})
	}
}

// A missing site yields ErrNotFound; database errors are returned as such.
func TestUptimeErrors(t *testing.T) {
	s := newSiteStore(t)
	site := mustCreateSite(t, s, newSite("https://example.com/a", true))

	if _, err := s.Uptime(t.Context(), site.ID+1, uptimeFrom, uptimeTo, uptimeTo); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("Uptime(missing site) error = %v, want ErrNotFound", err)
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := s.Uptime(canceled, site.ID, uptimeFrom, uptimeTo, uptimeTo)
	if err == nil || errors.Is(err, domain.ErrNotFound) {
		t.Errorf("Uptime(canceled ctx) error = %v, want a database error", err)
	}
}
