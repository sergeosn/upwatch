package httpapi

import (
	"bytes"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sergeosn/upwatch/internal/domain"
)

// okUptime returns a fake whose Uptime answers with empty statistics.
func okUptime() *fakeHistory {
	return &fakeHistory{uptime: func(int64, time.Time, time.Time, time.Time) (domain.UptimeStats, error) {
		return domain.UptimeStats{}, nil
	}}
}

// FR-25 AC1: the range reaching the repository for every accepted parameter
// combination; now is always the clock's time.
func TestUptimeRange(t *testing.T) {
	t.Parallel()
	day := func(d, h, m, s, ns int) time.Time { return time.Date(2026, 12, d, h, m, s, ns, time.UTC) }
	tests := []struct {
		name     string
		query    string
		from, to time.Time
	}{
		{name: "neither: period=24h", query: "", from: testNow.Add(-24 * time.Hour), to: testNow},
		{name: "period=1h", query: "?period=1h", from: testNow.Add(-time.Hour), to: testNow},
		{name: "period=24h", query: "?period=24h", from: testNow.Add(-24 * time.Hour), to: testNow},
		{name: "period=7d", query: "?period=7d", from: testNow.Add(-7 * 24 * time.Hour), to: testNow},
		{name: "period=30d", query: "?period=30d", from: testNow.Add(-30 * 24 * time.Hour), to: testNow},
		{
			name:  "from and to, offset converted to UTC",
			query: "?from=2026-12-06T10:00:00%2B02:00&to=2026-12-06T09:30:00.5Z",
			from:  day(6, 8, 0, 0, 0), to: day(6, 9, 30, 0, 500_000_000),
		},
		{
			name:  "to later than now is clamped",
			query: "?from=2026-12-01T00:00:00Z&to=2027-01-01T00:00:00Z",
			from:  day(1, 0, 0, 0, 0), to: testNow,
		},
		{
			name:  "to equal to now",
			query: "?from=2026-12-06T11:00:00Z&to=2026-12-06T12:00:00.123456Z",
			from:  day(6, 11, 0, 0, 0), to: testNow,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			repo := okUptime()
			rec := serve(newHistoryHandler(repo, &bytes.Buffer{}), http.MethodGet, "/api/v1/sites/42/uptime"+tt.query, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
			}
			if len(repo.uptimeCalls) != 1 {
				t.Fatalf("Uptime calls = %d, want 1", len(repo.uptimeCalls))
			}
			c := repo.uptimeCalls[0]
			if c.siteID != 42 {
				t.Errorf("site id = %d, want 42", c.siteID)
			}
			if !c.from.Equal(tt.from) || !c.to.Equal(tt.to) || c.from.Location() != time.UTC || c.to.Location() != time.UTC {
				t.Errorf("range = [%v, %v), want [%v, %v) in UTC", c.from, c.to, tt.from, tt.to)
			}
			if !c.now.Equal(testNow) {
				t.Errorf("now = %v, want %v", c.now, testNow)
			}
			m := decodeJSONBody(t, rec)
			if m["from"] != formatTime(tt.from) || m["to"] != formatTime(tt.to) {
				t.Errorf("body range = %v – %v, want %s – %s", m["from"], m["to"], formatTime(tt.from), formatTime(tt.to))
			}
		})
	}
}

// FR-25 AC1, SPEC §7.2: rejected parameter combinations are 400
// invalid_query_param and never reach the repository.
func TestUptimeQueryErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		query     string
		wantParam string
	}{
		{query: "?period=1h&from=2026-12-06T10:00:00Z&to=2026-12-06T11:00:00Z", wantParam: "period"},
		{query: "?period=1h&from=2026-12-06T10:00:00Z", wantParam: "period"},
		{query: "?period=1h&to=2026-12-06T11:00:00Z", wantParam: "period"},
		{query: "?from=2026-12-06T10:00:00Z", wantParam: "to"},
		{query: "?to=2026-12-06T11:00:00Z", wantParam: "from"},
		{query: "?period=2h", wantParam: "period"},
		{query: "?period=", wantParam: "period"},
		{query: "?period=1H", wantParam: "period"},
		{query: "?period=1h&period=24h", wantParam: "period"},
		{query: "?from=2026-12-06T11:00:00Z&to=2026-12-06T11:00:00Z", wantParam: "from"},
		{query: "?from=2026-12-06T11:00:01Z&to=2026-12-06T11:00:00Z", wantParam: "from"},
		// to is clamped to now, which is then not after from.
		{query: "?from=2026-12-06T13:00:00Z&to=2026-12-06T14:00:00Z", wantParam: "from"},
		{query: "?from=yesterday&to=2026-12-06T11:00:00Z", wantParam: "from"},
		{query: "?from=2026-12-06T10:00:00Z&to=2026-12-06T11:00:00", wantParam: "to"}, // no offset
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			t.Parallel()
			repo := &fakeHistory{}
			rec := serve(newHistoryHandler(repo, &bytes.Buffer{}), http.MethodGet, "/api/v1/sites/1/uptime"+tt.query, "")
			m := assertProblem(t, rec, http.StatusBadRequest, CodeInvalidQueryParam)
			if want := fmt.Sprintf("Query parameter %q ", tt.wantParam); !strings.HasPrefix(fmt.Sprint(m["detail"]), want) {
				t.Errorf("detail = %v, want it to start with %s", m["detail"], want)
			}
			if n, _ := repo.calls(); n != 0 {
				t.Errorf("Uptime called %d times, want 0", n)
			}
		})
	}
}

// SPEC §7.4.7: the full report, and its nulls when there are no checks.
func TestUptimeResponseShape(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		stats domain.UptimeStats
		want  string
	}{
		{
			name: "full",
			stats: domain.UptimeStats{
				TotalChecks: 1440, SuccessfulChecks: 1437, FailedChecks: 3, UptimePercent: ptr(99.792),
				AvgResponseTimeMS: ptr(int64(128)), P95ResponseTimeMS: ptr(int64(241)),
				IncidentCount: 1, DowntimeSeconds: 182,
			},
			want: `{
			  "site_id": 42,
			  "from": "2026-12-05T12:00:00.000Z",
			  "to": "2026-12-06T12:00:00.000Z",
			  "total_checks": 1440,
			  "successful_checks": 1437,
			  "failed_checks": 3,
			  "uptime_percent": 99.792,
			  "avg_response_time_ms": 128,
			  "p95_response_time_ms": 241,
			  "incident_count": 1,
			  "downtime_seconds": 182
			}`,
		},
		{
			name:  "no checks",
			stats: domain.UptimeStats{},
			want: `{
			  "site_id": 42,
			  "from": "2026-12-05T12:00:00.000Z",
			  "to": "2026-12-06T12:00:00.000Z",
			  "total_checks": 0,
			  "successful_checks": 0,
			  "failed_checks": 0,
			  "uptime_percent": null,
			  "avg_response_time_ms": null,
			  "p95_response_time_ms": null,
			  "incident_count": 0,
			  "downtime_seconds": 0
			}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			repo := &fakeHistory{uptime: func(int64, time.Time, time.Time, time.Time) (domain.UptimeStats, error) {
				return tt.stats, nil
			}}
			rec := serve(newHistoryHandler(repo, &bytes.Buffer{}), http.MethodGet,
				"/api/v1/sites/42/uptime?from=2026-12-05T12:00:00Z&to=2026-12-06T12:00:00Z", "")
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d (body %s)", rec.Code, rec.Body.String())
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
				t.Errorf("Content-Type = %q", ct)
			}
			got := decodeAny(t, decodeJSONBody(t, rec))
			if fmt.Sprint(got) != fmt.Sprint(parseAny(t, tt.want)) {
				t.Errorf("body =\n%v\nwant\n%s", got, tt.want)
			}
		})
	}
}
