//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sergeosn/upwatch/internal/config"
)

// incident is the incident object of SPEC §7.4.8.
type incident struct {
	ID              int64   `json:"id"`
	SiteID          int64   `json:"site_id"`
	StartedAt       string  `json:"started_at"`
	ResolvedAt      *string `json:"resolved_at"`
	DurationSeconds *int64  `json:"duration_seconds"`
	Cause           string  `json:"cause"`
	CloseReason     *string `json:"close_reason"`
}

// uptimeReport is the uptime object of SPEC §7.4.7.
type uptimeReport struct {
	SiteID            int64    `json:"site_id"`
	From              string   `json:"from"`
	To                string   `json:"to"`
	TotalChecks       int64    `json:"total_checks"`
	SuccessfulChecks  int64    `json:"successful_checks"`
	FailedChecks      int64    `json:"failed_checks"`
	UptimePercent     *float64 `json:"uptime_percent"`
	AvgResponseTimeMS *int64   `json:"avg_response_time_ms"`
	P95ResponseTimeMS *int64   `json:"p95_response_time_ms"`
	IncidentCount     int64    `json:"incident_count"`
	DowntimeSeconds   int64    `json:"downtime_seconds"`
}

// enabledSite is the part of the site object the pause scenarios read in
// addition to site.
type enabledSite struct {
	Enabled bool   `json:"enabled"`
	Status  string `json:"status"`
}

// PatchSite sends a PATCH to /api/v1/sites/{id} and expects 200 OK.
func (c *apiClient) PatchSite(id int64, body map[string]any) enabledSite {
	c.t.Helper()
	path := fmt.Sprintf("/api/v1/sites/%d", id)
	code, b := c.do(http.MethodPatch, path, body)
	if code != http.StatusOK {
		c.t.Fatalf("PATCH %s %v = %d, want 200: %s", path, body, code, b)
	}
	var s enabledSite
	c.decodeJSON(b, &s)
	return s
}

// Incidents fetches /api/v1/sites/{id}/incidents and expects 200 OK.
func (c *apiClient) Incidents(id int64) []incident {
	c.t.Helper()
	path := fmt.Sprintf("/api/v1/sites/%d/incidents", id)
	code, b := c.do(http.MethodGet, path, nil)
	if code != http.StatusOK {
		c.t.Fatalf("GET %s = %d, want 200: %s", path, code, b)
	}
	var page struct {
		Items      []incident `json:"items"`
		NextCursor *string    `json:"next_cursor"`
	}
	c.decodeJSON(b, &page)
	if page.NextCursor != nil {
		c.t.Fatalf("GET %s: next_cursor = %q, want null for a single page", path, *page.NextCursor)
	}
	return page.Items
}

// Uptime fetches /api/v1/sites/{id}/uptime with query and expects 200 OK.
func (c *apiClient) Uptime(id int64, query string) uptimeReport {
	c.t.Helper()
	path := fmt.Sprintf("/api/v1/sites/%d/uptime?%s", id, query)
	code, b := c.do(http.MethodGet, path, nil)
	if code != http.StatusOK {
		c.t.Fatalf("GET %s = %d, want 200: %s", path, code, b)
	}
	var u uptimeReport
	c.decodeJSON(b, &u)
	return u
}

// checkCounts is what the database holds for one site's checks.
type checkCounts struct {
	Total, Successful int64
}

// countChecks counts a site's stored checks with SELECT count(*).
func countChecks(t *testing.T, db *pgxpool.Pool, siteID int64) checkCounts {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), requestTimeout)
	defer cancel()
	var c checkCounts
	err := db.QueryRow(ctx,
		`SELECT count(*), count(*) FILTER (WHERE success) FROM checks WHERE site_id = $1`, siteID,
	).Scan(&c.Total, &c.Successful)
	if err != nil {
		t.Fatalf("count checks: %v", err)
	}
	return c
}

// storedIncident is one row of the incidents table.
type storedIncident struct {
	StartedAt   time.Time
	ResolvedAt  *time.Time
	CloseReason *string
}

// siteIncidents returns every stored incident of a site, oldest first.
func siteIncidents(t *testing.T, db *pgxpool.Pool, siteID int64) []storedIncident {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), requestTimeout)
	defer cancel()
	rows, err := db.Query(ctx,
		`SELECT started_at, resolved_at, close_reason FROM incidents WHERE site_id = $1 ORDER BY started_at, id`,
		siteID)
	if err != nil {
		t.Fatalf("query incidents: %v", err)
	}
	defer rows.Close()
	var out []storedIncident
	for rows.Next() {
		var in storedIncident
		if err := rows.Scan(&in.StartedAt, &in.ResolvedAt, &in.CloseReason); err != nil {
			t.Fatalf("scan incident: %v", err)
		}
		out = append(out, in)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read incidents: %v", err)
	}
	return out
}

// holdFor polls cond for the whole duration d and fails the test as soon as
// it returns false. It observes a window instead of sleeping through it.
func holdFor(t *testing.T, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	tick := time.NewTicker(pollInterval)
	defer tick.Stop()
	for time.Now().Before(deadline) {
		if !cond() {
			t.Fatalf("condition stopped holding before %v passed", d)
		}
		select {
		case <-tick.C:
		case <-t.Context().Done():
			t.Fatalf("test context done while observing: %v", t.Context().Err())
		}
	}
	if !cond() {
		t.Fatalf("condition stopped holding at the end of %v", d)
	}
}

// E2E-2 Stage 2 part (SPEC §13.3), FR-17, FR-25: after an outage and its
// recovery there is exactly one incident, closed with reason recovered and
// spanning the first failed to the first successful check, and the uptime
// report for period=1h equals the counts in the checks table.
func TestE2E2Stage2IncidentAndUptime(t *testing.T) {
	svc := startApp(t, nil)
	tg := newTarget(t)
	db := dbPool(t)

	s := svc.api.CreateSite(newSiteRequest(tg.URL()))
	waitFor(t, 6*time.Second, func() bool { return svc.api.GetSite(s.ID).Status == "up" })

	tg.SetStatus(http.StatusInternalServerError)
	waitFor(t, 20*time.Second, func() bool { return svc.api.GetSite(s.ID).Status == "down" })
	if open := svc.api.Incidents(s.ID); len(open) != 1 || open[0].ResolvedAt != nil {
		t.Fatalf("incidents while down = %+v, want exactly one open incident", open)
	}

	tg.SetStatus(http.StatusOK)
	waitFor(t, 20*time.Second, func() bool { return svc.api.GetSite(s.ID).Status == "up" })

	// Pause the site so no further check changes the counts compared below.
	// Results of checks claimed before the pause are discarded (FR-7 AC4).
	svc.api.PatchSite(s.ID, map[string]any{"enabled": false})

	// Exactly one incident, closed by the recovery (pausing an up site has no
	// open incident to close).
	stored := siteIncidents(t, db, s.ID)
	if len(stored) != 1 {
		t.Fatalf("stored incidents = %+v, want exactly 1", stored)
	}
	in := stored[0]
	if in.ResolvedAt == nil || in.CloseReason == nil || *in.CloseReason != "recovered" {
		t.Fatalf("stored incident = %+v, want resolved with close_reason recovered", in)
	}
	checks := siteChecks(t, db, s.ID)
	firstFail, firstRecovered := -1, -1
	for i, c := range checks {
		if !c.Success && firstFail < 0 {
			firstFail = i
		}
		if c.Success && firstFail >= 0 {
			firstRecovered = i
			break
		}
	}
	if firstFail < 0 || firstRecovered < 0 {
		t.Fatalf("checks %+v: want failures followed by a success", checks)
	}
	if !in.StartedAt.Equal(checks[firstFail].CheckedAt) {
		t.Errorf("incident started_at = %s, want checked_at of the first failed check %s",
			in.StartedAt, checks[firstFail].CheckedAt)
	}
	if !in.ResolvedAt.Equal(checks[firstRecovered].CheckedAt) {
		t.Errorf("incident resolved_at = %s, want checked_at of the first successful check %s",
			*in.ResolvedAt, checks[firstRecovered].CheckedAt)
	}

	incidents := svc.api.Incidents(s.ID)
	if len(incidents) != 1 {
		t.Fatalf("GET incidents = %+v, want exactly 1", incidents)
	}
	got := incidents[0]
	wantDowntime := int64(in.ResolvedAt.Sub(in.StartedAt) / time.Second)
	if got.SiteID != s.ID || got.CloseReason == nil || *got.CloseReason != "recovered" ||
		got.ResolvedAt == nil || got.DurationSeconds == nil || *got.DurationSeconds != wantDowntime {
		t.Errorf("GET incidents[0] = %+v, want site %d, close_reason recovered, duration_seconds %d",
			got, s.ID, wantDowntime)
	}
	if !strings.HasPrefix(got.Cause, "http_status: ") {
		t.Errorf("cause = %q, want prefix %q", got.Cause, "http_status: ")
	}
	assertAPITime(t, "incident started_at", &got.StartedAt, in.StartedAt)
	assertAPITime(t, "incident resolved_at", got.ResolvedAt, *in.ResolvedAt)

	// Uptime over the last hour covers every check of this test.
	db1 := countChecks(t, db, s.ID)
	u := svc.api.Uptime(s.ID, "period=1h")
	if u.SiteID != s.ID || u.TotalChecks != db1.Total || u.SuccessfulChecks != db1.Successful ||
		u.FailedChecks != db1.Total-db1.Successful {
		t.Errorf("uptime counts = total %d, successful %d, failed %d; database has total %d, successful %d",
			u.TotalChecks, u.SuccessfulChecks, u.FailedChecks, db1.Total, db1.Successful)
	}
	wantPercent := math.Round(100*float64(db1.Successful)/float64(db1.Total)*1000) / 1000
	if u.UptimePercent == nil || math.Abs(*u.UptimePercent-wantPercent) > 1e-9 {
		t.Errorf("uptime_percent = %v, want %v", u.UptimePercent, wantPercent)
	}
	if u.AvgResponseTimeMS == nil || u.P95ResponseTimeMS == nil {
		t.Errorf("avg/p95 response time = %v/%v, want both set (there are successful checks)",
			u.AvgResponseTimeMS, u.P95ResponseTimeMS)
	}
	if u.IncidentCount != 1 || u.DowntimeSeconds != wantDowntime {
		t.Errorf("incident_count = %d, downtime_seconds = %d; want 1 and %d",
			u.IncidentCount, u.DowntimeSeconds, wantDowntime)
	}
	if again := countChecks(t, db, s.ID); again != db1 {
		t.Errorf("checks changed after the pause: %+v → %+v", db1, again)
	}
}

// FR-7 AC2, AC3: a paused site checked every second gets no new check in
// 3 s (3 × interval); resuming it schedules a check right away.
func TestE2EPausedSiteIsNotChecked(t *testing.T) {
	svc := startApp(t, nil)
	tg := newTarget(t)
	db := dbPool(t)

	s := svc.api.CreateSite(newSiteRequest(tg.URL()))
	waitFor(t, 3*time.Second, func() bool { return countChecks(t, db, s.ID).Total >= 1 })

	paused := svc.api.PatchSite(s.ID, map[string]any{"enabled": false})
	if paused.Enabled || paused.Status != "unknown" {
		t.Fatalf("after pause: enabled %v, status %q; want false and unknown", paused.Enabled, paused.Status)
	}
	// Every result committed before the PATCH is already counted; any later
	// one is discarded (FR-7 AC4), so the count must not move.
	base := countChecks(t, db, s.ID).Total
	holdFor(t, 3*time.Second, func() bool { return countChecks(t, db, s.ID).Total == base })

	resumed := svc.api.PatchSite(s.ID, map[string]any{"enabled": true})
	if !resumed.Enabled {
		t.Fatal("after resume: enabled = false, want true")
	}
	waitFor(t, 3*time.Second, func() bool { return countChecks(t, db, s.ID).Total > base })
}

// FR-8 AC1, FR-9 AC1: the configured MAX_SITES reaches the API; deleting a
// site frees a slot, and a second delete returns 404.
func TestE2ESiteLimitAndDelete(t *testing.T) {
	svc := startApp(t, func(c *config.Config) { c.MaxSites = 1 })
	tg := newTarget(t)

	first := svc.api.CreateSite(newSiteRequest(tg.URL()))

	code, b := svc.api.do(http.MethodPost, "/api/v1/sites", newSiteRequest(tg.URL()))
	if code != http.StatusConflict {
		t.Fatalf("POST over MAX_SITES = %d, want 409: %s", code, b)
	}
	var p problemBody
	svc.api.decodeJSON(b, &p)
	if p.Code != "site_limit_reached" {
		t.Errorf("code = %q, want site_limit_reached", p.Code)
	}

	path := fmt.Sprintf("/api/v1/sites/%d", first.ID)
	if code, b := svc.api.do(http.MethodDelete, path, nil); code != http.StatusNoContent || len(b) != 0 {
		t.Fatalf("DELETE %s = %d %q, want 204 with empty body", path, code, b)
	}
	if code, b := svc.api.do(http.MethodDelete, path, nil); code != http.StatusNotFound {
		t.Fatalf("second DELETE %s = %d, want 404: %s", path, code, b)
	}
	svc.api.CreateSite(newSiteRequest(tg.URL()))
}
